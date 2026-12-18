package importer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// BackupFileSuffix marks the backups same-path upgrades made before
	// imports ran on the file journal. Startup retires a backup only as part
	// of a recorded cleanup it verified; untracked backups are kept.
	BackupFileSuffix = ".telecine.bak"
	maxTempNameLen   = 255

	backupRowTagPrefix = ".id"
	// maxBackupRowTagLen is len(".id") + len("9223372036854775807") = 22 bytes.
	maxBackupRowTagLen = len(backupRowTagPrefix) + 19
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

// TransferResult is how the file journal placed an imported movie file.
type TransferResult struct {
	ModeUsed       TransferMode
	AlreadyPresent bool
	// FallbackCopied is true when the file was copied because the intended
	// link-based placement was unavailable, as across filesystems or at the
	// source's link limit. A move's source is removed only after the commit.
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

// backupPathForDest returns the legacy untagged recovery backup path in the same directory as dst.
func backupPathForDest(dst string) string {
	return suffixedPathForDest(dst, BackupFileSuffix)
}

// backupPrefixForDest returns the directory and deterministic basename prefix shared by all
// row-tagged recovery backups for dst, independent of rowID so backups remain discoverable
// after a replacement row commits with a newer AUTOINCREMENT ID.
func backupPrefixForDest(dst string) (dir, prefix string) {
	dir = filepath.Dir(dst)
	base := filepath.Base(dst)
	if len(base)+maxBackupRowTagLen+len(BackupFileSuffix) <= maxTempNameLen {
		return dir, base
	}
	sum := sha256.Sum256([]byte(base + BackupFileSuffix))
	hashTag := "." + hex.EncodeToString(sum[:8])
	budget := maxTempNameLen - len(hashTag) - maxBackupRowTagLen - len(BackupFileSuffix)
	if budget < 0 {
		budget = 0
	}
	return dir, truncateUTF8Bytes(base, budget) + hashTag
}

type recoveryBackup struct {
	path     string
	rowID    int64
	hasRowID bool
}

type indexedRecoveryBackup struct {
	backup recoveryBackup
	order  int
}

type dirRecoveryBackupIndex struct {
	byTaggedPref map[string][]indexedRecoveryBackup
	byLegacyName map[string]indexedRecoveryBackup
}

var readDirForBackups = os.ReadDir

func indexDirRecoveryBackups(dir string) (*dirRecoveryBackupIndex, error) {
	entries, err := readDirForBackups(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read directory %q for recovery backups: %w", dir, err)
	}

	var idx *dirRecoveryBackupIndex
	for order, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, BackupFileSuffix) {
			continue
		}
		if idx == nil {
			idx = &dirRecoveryBackupIndex{
				byTaggedPref: make(map[string][]indexedRecoveryBackup),
				byLegacyName: make(map[string]indexedRecoveryBackup),
			}
		}

		fullPath := filepath.Join(dir, name)
		withoutSuffix := strings.TrimSuffix(name, BackupFileSuffix)
		if tagPos := strings.LastIndex(withoutSuffix, backupRowTagPrefix); tagPos > 0 {
			idStr := withoutSuffix[tagPos+len(backupRowTagPrefix):]
			if rowID, ok := parsePositiveRowID(idStr); ok {
				prefix := withoutSuffix[:tagPos]
				idx.byTaggedPref[prefix] = append(idx.byTaggedPref[prefix], indexedRecoveryBackup{
					backup: recoveryBackup{
						path:     fullPath,
						rowID:    rowID,
						hasRowID: true,
					},
					order: order,
				})
			}
		}
		idx.byLegacyName[name] = indexedRecoveryBackup{
			backup: recoveryBackup{
				path:     fullPath,
				hasRowID: false,
			},
			order: order,
		}
	}
	return idx, nil
}

func (idx *dirRecoveryBackupIndex) match(dst string) []recoveryBackup {
	if idx == nil || (len(idx.byTaggedPref) == 0 && len(idx.byLegacyName) == 0) {
		return nil
	}

	_, prefix := backupPrefixForDest(dst)
	legacyName := filepath.Base(backupPathForDest(dst))

	tagged := idx.byTaggedPref[prefix]
	legacy, hasLegacy := idx.byLegacyName[legacyName]

	if len(tagged) == 0 {
		if !hasLegacy {
			return nil
		}
		return []recoveryBackup{legacy.backup}
	}

	found := make([]recoveryBackup, 0, len(tagged)+1)
	legacyInserted := !hasLegacy
	for _, item := range tagged {
		if !legacyInserted {
			if legacy.order == item.order {
				legacyInserted = true
			} else if legacy.order < item.order {
				found = append(found, legacy.backup)
				legacyInserted = true
			}
		}
		found = append(found, item.backup)
	}
	if !legacyInserted {
		found = append(found, legacy.backup)
	}
	return found
}

// recoveryBackups finds the pre-journal recovery backups of files,
// reading each directory once.
type recoveryBackups map[string]*dirRecoveryBackupIndex

func (b recoveryBackups) of(dst string) ([]recoveryBackup, error) {
	dir, _ := backupPrefixForDest(dst)
	idx, ok := b[dir]
	if !ok {
		var err error
		if idx, err = indexDirRecoveryBackups(dir); err != nil {
			return nil, err
		}
		b[dir] = idx
	}
	return idx.match(dst), nil
}

func parsePositiveRowID(s string) (int64, bool) {
	if s == "" || s[0] < '1' || s[0] > '9' {
		return 0, false
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, strconv.FormatInt(id, 10) == s
}

func suffixedPathForDest(dst, suffix string) string {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	if len(base)+len(suffix) <= maxTempNameLen {
		return dst + suffix
	}
	sum := sha256.Sum256([]byte(base))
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
