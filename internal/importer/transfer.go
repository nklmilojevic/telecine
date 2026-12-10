package importer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	// TempFileSuffix marks in-progress atomic writes so crashed transfers can be cleaned up safely.
	TempFileSuffix = ".telecine.tmp"
	// BackupFileSuffix marks recoverable pre-promotion backups during same-path upgrades.
	// Unlike TempFileSuffix, backups are never deleted by CleanupStaleTempFiles.
	BackupFileSuffix = ".telecine.bak"
	maxTempNameLen   = 255
)

var (
	// ErrDestinationExists indicates an unexpected non-matching file already occupies the destination path.
	ErrDestinationExists = errors.New("destination file already exists")
)

// TransferMode selects how a media file is placed at its destination.
type TransferMode string

const (
	TransferModeHardlink TransferMode = "hardlink"
	TransferModeCopy     TransferMode = "copy"
	TransferModeMove     TransferMode = "move"
)

// TransferHooks allows tests to inject link/rename behavior (e.g. deterministic EXDEV simulation).
type TransferHooks struct {
	Link   func(oldname, newname string) error
	Rename func(oldpath, newpath string) error
}

func (h TransferHooks) linkFn() func(oldname, newname string) error {
	if h.Link != nil {
		return h.Link
	}
	return os.Link
}

func (h TransferHooks) renameFn() func(oldpath, newpath string) error {
	if h.Rename != nil {
		return h.Rename
	}
	return os.Rename
}

// TransferResult summarizes the outcome of a TransferFile operation.
type TransferResult struct {
	ModeUsed       TransferMode
	AlreadyPresent bool
	FallbackCopied bool
}

// SameFile reports whether src and dst exist on disk and share the same inode and size.
func SameFile(src, dst string) (bool, error) {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return false, err
	}
	dstInfo, err := os.Stat(dst)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return os.SameFile(srcInfo, dstInfo) && srcInfo.Size() == dstInfo.Size(), nil
}

// TransferFile places src at dst atomically according to mode, converging idempotently
// when dst already matches src's inode and size.
func TransferFile(ctx context.Context, src, dst string, mode TransferMode, hooks TransferHooks) (TransferResult, error) {
	if err := ctx.Err(); err != nil {
		return TransferResult{}, err
	}

	same, err := SameFile(src, dst)
	if err != nil {
		return TransferResult{}, err
	}
	if same {
		return TransferResult{ModeUsed: mode, AlreadyPresent: true}, nil
	}

	if _, err := os.Lstat(dst); err == nil {
		return TransferResult{}, fmt.Errorf("%w: %q", ErrDestinationExists, dst)
	} else if !os.IsNotExist(err) {
		return TransferResult{}, fmt.Errorf("stat destination %q: %w", dst, err)
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return TransferResult{}, fmt.Errorf("create destination directory: %w", err)
	}

	// Remove any leftover temp file from a prior crashed attempt.
	dstTmp := tempPathForDest(dst)
	_ = os.Remove(dstTmp)

	linkFn := hooks.linkFn()
	renameFn := hooks.renameFn()

	switch mode {
	case TransferModeHardlink:
		if err := linkFn(src, dstTmp); err == nil {
			if err := renameFn(dstTmp, dst); err != nil {
				_ = os.Remove(dstTmp)
				return TransferResult{}, fmt.Errorf("rename hardlink temp file: %w", err)
			}
			return TransferResult{ModeUsed: TransferModeHardlink}, nil
		} else if !isEXDEV(err) {
			return TransferResult{}, fmt.Errorf("hardlink %q -> %q: %w", src, dstTmp, err)
		}
		if err := copyAtomic(ctx, src, dst, renameFn); err != nil {
			return TransferResult{}, err
		}
		return TransferResult{ModeUsed: TransferModeCopy, FallbackCopied: true}, nil

	case TransferModeCopy:
		if err := copyAtomic(ctx, src, dst, renameFn); err != nil {
			return TransferResult{}, err
		}
		return TransferResult{ModeUsed: TransferModeCopy}, nil

	case TransferModeMove:
		if err := renameFn(src, dst); err == nil {
			return TransferResult{ModeUsed: TransferModeMove}, nil
		} else if !isEXDEV(err) {
			return TransferResult{}, fmt.Errorf("move %q -> %q: %w", src, dst, err)
		}
		if err := copyAtomic(ctx, src, dst, renameFn); err != nil {
			return TransferResult{}, err
		}
		return TransferResult{ModeUsed: TransferModeCopy, FallbackCopied: true}, nil

	default:
		return TransferResult{}, fmt.Errorf("unknown transfer mode %q", mode)
	}
}

func copyAtomic(ctx context.Context, src, dst string, renameFn func(oldpath, newpath string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source %q: %w", src, err)
	}
	defer func() {
		_ = in.Close()
	}()

	dstTmp := tempPathForDest(dst)
	out, err := os.OpenFile(dstTmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create temp file %q: %w", dstTmp, err)
	}

	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = out.Close()
			_ = os.Remove(dstTmp)
		}
	}()

	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				return fmt.Errorf("write temp file %q: %w", dstTmp, writeErr)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read source %q: %w", src, readErr)
		}
	}

	if err := out.Sync(); err != nil {
		return fmt.Errorf("sync temp file %q: %w", dstTmp, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close temp file %q: %w", dstTmp, err)
	}
	if err := renameFn(dstTmp, dst); err != nil {
		return fmt.Errorf("rename temp file %q -> %q: %w", dstTmp, dst, err)
	}
	cleanupTmp = false
	return nil
}

func isEXDEV(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}

// tempPathForDest returns a deterministic temporary file path in the same directory as dst
// that always ends with TempFileSuffix and never exceeds maxTempNameLen (255) bytes for its
// basename, avoiding ENAMETOOLONG when dst itself is near the filesystem filename limit.
func tempPathForDest(dst string) string {
	return suffixedPathForDest(dst, TempFileSuffix)
}

// backupPathForDest returns a deterministic recovery backup path in the same directory as dst
// using BackupFileSuffix so CleanupStaleTempFiles never deletes an interrupted upgrade's original.
func backupPathForDest(dst string) string {
	return suffixedPathForDest(dst, BackupFileSuffix)
}

func suffixedPathForDest(dst, suffix string) string {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	if len(base)+len(suffix) <= maxTempNameLen {
		return dst + suffix
	}
	sum := sha256.Sum256([]byte(base + suffix))
	hashTag := "." + hex.EncodeToString(sum[:8])
	budget := maxTempNameLen - len(hashTag) - len(suffix)
	if budget < 0 {
		budget = 0
	}
	prefix := truncateUTF8Bytes(base, budget)
	return filepath.Join(dir, prefix+hashTag+suffix)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	if n == 0 && len(s) > 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size <= maxBytes {
			return s[:size]
		}
		return ""
	}
	return s[:n]
}

// CleanupStaleTempFiles walks dirs and deletes leftover *.telecine.tmp files from prior crashes.
func CleanupStaleTempFiles(ctx context.Context, dirs []string) ([]string, error) {
	var removed []string
	seen := make(map[string]struct{})

	for _, dir := range dirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return removed, fmt.Errorf("stat cleanup dir %q: %w", dir, err)
		}

		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if strings.HasSuffix(d.Name(), TempFileSuffix) {
				cleaned := filepath.Clean(p)
				if _, dup := seen[cleaned]; dup {
					return nil
				}
				if err := os.Remove(cleaned); err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("remove stale temp file %q: %w", cleaned, err)
				}
				seen[cleaned] = struct{}{}
				removed = append(removed, cleaned)
			}
			return nil
		})
		if err != nil {
			return removed, err
		}
	}

	return removed, nil
}
