package importer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const fileIdentityFullHashPrefix = "full:"

type fileIdentity struct {
	Size        int64  `json:"size"`
	ModTimeUnix int64  `json:"modTimeUnix"`
	SysID       string `json:"sysId,omitempty"`
	ContentHash string `json:"contentHash,omitempty"`
}

type cancellableHashReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancellableHashReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func computeFileContentHash(ctx context.Context, path string, linfo os.FileInfo) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close()
	}()

	finfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return "", fmt.Errorf("file %q changed while reading identity", path)
	}
	size := finfo.Size()
	if size != linfo.Size() {
		return "", fmt.Errorf("file %q size changed while reading identity", path)
	}

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "size:%d\x00", size)

	if _, err := io.CopyN(h, cancellableHashReader{ctx: ctx, r: f}, size); err != nil {
		return "", err
	}
	var trailing [1]byte
	if n, rerr := f.Read(trailing[:]); n != 0 || (rerr != nil && !errors.Is(rerr, io.EOF)) {
		return "", fmt.Errorf("file %q changed while reading full identity", path)
	}

	afterInfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !afterInfo.Mode().IsRegular() || !os.SameFile(linfo, afterInfo) || afterInfo.Size() != size || !afterInfo.ModTime().Equal(linfo.ModTime()) {
		return "", fmt.Errorf("file %q changed while reading identity", path)
	}
	if err := verifyFileSnapshot(path, linfo); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return fileIdentityFullHashPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

func verifyFileSnapshot(path string, before os.FileInfo) error {
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return fmt.Errorf("file %q changed since verification", path)
	}
	return nil
}

func captureFileIdentity(ctx context.Context, path string) (fileIdentity, error) {
	return captureTransferIdentity(ctx, path, true)
}

func captureTransferIdentity(ctx context.Context, path string, neededForCleanup bool) (fileIdentity, error) {
	if err := ctx.Err(); err != nil {
		return fileIdentity{}, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fileIdentity{}, err
	}
	if !info.Mode().IsRegular() {
		return fileIdentity{}, fmt.Errorf("path %q is not a regular file (mode %s)", path, info.Mode())
	}
	if !neededForCleanup {
		return fileIdentity{}, nil
	}
	return captureFileIdentityFromSnapshot(ctx, path, info)
}

func captureFileIdentityFromSnapshot(ctx context.Context, path string, info os.FileInfo) (fileIdentity, error) {
	sysID := statSysID(info)
	contentHash, err := computeFileContentHash(ctx, path, info)
	if err != nil {
		return fileIdentity{}, fmt.Errorf("compute identity digest for %q: %w", path, err)
	}
	return fileIdentity{
		Size:        info.Size(),
		ModTimeUnix: info.ModTime().UTC().UnixNano(),
		SysID:       sysID,
		ContentHash: contentHash,
	}, nil
}

// matchesFile requires a full digest. An old journal with only a sampled digest
// cannot authorize cleanup of a file that still matches its recorded metadata.
func (id fileIdentity) matchesFile(ctx context.Context, path string, info os.FileInfo) (bool, error) {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, nil
	}
	if info.Size() != id.Size || info.ModTime().UTC().UnixNano() != id.ModTimeUnix {
		return false, nil
	}
	if id.SysID != "" {
		curSysID := statSysID(info)
		if curSysID == "" {
			return false, fmt.Errorf("unable to verify platform file identity for %q", path)
		}
		if curSysID != id.SysID {
			return false, nil
		}
	}
	digest, ok := strings.CutPrefix(id.ContentHash, fileIdentityFullHashPrefix)
	if !ok || len(digest) != hex.EncodedLen(sha256.Size) {
		return false, fmt.Errorf("missing full content digest for %q", path)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return false, fmt.Errorf("invalid content digest for %q: %w", path, err)
	}
	curHash, err := computeFileContentHash(ctx, path, info)
	if err != nil {
		return false, fmt.Errorf("verify content digest for %q: %w", path, err)
	}
	return curHash == id.ContentHash, nil
}

// MatchesRecordedIdentity reports whether path is a regular, non-symlink file
// with the identity a cleanup journal recorded as raw JSON. It only reads.
func MatchesRecordedIdentity(ctx context.Context, path string, recorded json.RawMessage) (bool, error) {
	var id fileIdentity
	if err := json.Unmarshal(recorded, &id); err != nil {
		return false, fmt.Errorf("decode recorded identity: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	return id.matchesFile(ctx, path, info)
}

// RecordedIdentity captures path's identity in the form a cleanup journal
// records it.
func RecordedIdentity(ctx context.Context, path string) (json.RawMessage, error) {
	id, err := captureFileIdentity(ctx, path)
	if err != nil {
		return nil, err
	}
	return json.Marshal(id)
}
