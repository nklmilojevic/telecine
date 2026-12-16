package fsjournal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"strings"
)

const fullHashPrefix = "full:"

// Identity pins one file version. The JSON shape matches the importer's
// pending-cleanup identities so those entries convert to file_ops rows as is.
type Identity struct {
	Size        int64  `json:"size"`
	ModTimeUnix int64  `json:"modTimeUnix"`
	SysID       string `json:"sysId,omitempty"`
	ContentHash string `json:"contentHash,omitempty"`
}

func (id Identity) isZero() bool { return id == Identity{} }

func (id Identity) encode() string {
	if id.isZero() {
		return "{}"
	}
	raw, _ := json.Marshal(id)
	return string(raw)
}

func decodeIdentity(raw string) (Identity, error) {
	var id Identity
	if strings.TrimSpace(raw) == "" {
		return id, nil
	}
	if err := json.Unmarshal([]byte(raw), &id); err != nil {
		return Identity{}, fmt.Errorf("decode identity: %w", err)
	}
	return id, nil
}

// recycleCopy is the copy a recycle across filesystems stages: its
// identity and the name it is staged under.
type recycleCopy struct {
	Identity
	Staging string `json:"staging,omitempty"`
}

func (c recycleCopy) encode() string {
	if c.Staging == "" {
		return c.Identity.encode()
	}
	raw, _ := json.Marshal(c)
	return string(raw)
}

func decodeRecycleCopy(raw string) (Identity, string, error) {
	var c recycleCopy
	if strings.TrimSpace(raw) == "" {
		return Identity{}, "", nil
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Identity{}, "", fmt.Errorf("decode identity: %w", err)
	}
	return c.Identity, c.Staging, nil
}

type cancellableReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancellableReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func newContentHash(size int64) hash.Hash {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "size:%d\x00", size)
	return h
}

func formatContentHash(h hash.Hash) string {
	return fullHashPrefix + hex.EncodeToString(h.Sum(nil))
}

func sameStat(fsys pathFS, a, b fs.FileInfo) bool {
	id := fsys.SysID(a)
	return id != "" && id == fsys.SysID(b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func computeContentHash(ctx context.Context, fsys pathFS, path string, linfo fs.FileInfo) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f, err := fsys.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	finfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !finfo.Mode().IsRegular() || !sameStat(fsys, linfo, finfo) {
		return "", fmt.Errorf("file %q changed while reading identity", path)
	}
	size := finfo.Size()
	h := newContentHash(size)
	nread, err := io.Copy(h, io.LimitReader(cancellableReader{ctx: ctx, r: f}, size))
	if err != nil {
		return "", err
	}
	if nread != size {
		return "", io.ErrUnexpectedEOF
	}
	var trailing [1]byte
	n, rerr := f.Read(trailing[:])
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return "", fmt.Errorf("read trailing byte of %q: %w", path, rerr)
	}
	if n != 0 {
		return "", fmt.Errorf("file %q changed while reading full identity", path)
	}
	after, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !after.Mode().IsRegular() || !sameStat(fsys, linfo, after) {
		return "", fmt.Errorf("file %q changed while reading identity", path)
	}
	if err := verifySnapshot(fsys, path, linfo); err != nil {
		return "", err
	}
	return formatContentHash(h), ctx.Err()
}

func verifySnapshot(fsys pathFS, path string, before fs.FileInfo) error {
	after, err := fsys.Lstat(path)
	if err != nil {
		return err
	}
	if !after.Mode().IsRegular() || !sameStat(fsys, before, after) {
		return fmt.Errorf("file %q changed since verification", path)
	}
	return nil
}

// statIdentity pins a file or directory without reading its contents.
func statIdentity(fsys pathFS, info fs.FileInfo) Identity {
	return Identity{
		Size:        info.Size(),
		ModTimeUnix: info.ModTime().UTC().UnixNano(),
		SysID:       fsys.SysID(info),
	}
}

// captureIdentity pins a regular file including a full content digest.
func captureIdentity(ctx context.Context, fsys pathFS, path string) (Identity, fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return Identity{}, nil, err
	}
	info, err := fsys.Lstat(path)
	if err != nil {
		return Identity{}, nil, err
	}
	if !info.Mode().IsRegular() {
		return Identity{}, nil, fmt.Errorf("path %q is not a regular file (mode %s)", path, info.Mode())
	}
	digest, err := computeContentHash(ctx, fsys, path, info)
	if err != nil {
		return Identity{}, nil, fmt.Errorf("compute identity digest for %q: %w", path, err)
	}
	id := statIdentity(fsys, info)
	id.ContentHash = digest
	return id, info, nil
}

type sysIDer interface {
	SysID(info fs.FileInfo) string
}

// Describes reports whether info, from an lstat on the real filesystem, is
// the file id was captured from: the same inode, size and modification time.
func (id Identity) Describes(info fs.FileInfo) bool { return id.statMatches(OS{}, info) }

// statMatches reports whether info is the file id was captured from, by
// inode, size and modification time, without reading it.
func (id Identity) statMatches(fsys sysIDer, info fs.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && id.sameInode(fsys, info) &&
		info.Size() == id.Size && info.ModTime().UTC().UnixNano() == id.ModTimeUnix
}

// matches checks a file against id at the level id was captured at: by
// stat, plus the content digest when id carries one.
func (id Identity) matches(ctx context.Context, fsys pathFS, path string, info fs.FileInfo) (bool, error) {
	if id.ContentHash != "" {
		return id.matchesFile(ctx, fsys, path, info)
	}
	return id.statMatches(fsys, info), nil
}

// matchesFile requires a full digest. An identity without one cannot
// authorize removal of a file that merely matches its recorded metadata.
func (id Identity) matchesFile(ctx context.Context, fsys pathFS, path string, info fs.FileInfo) (bool, error) {
	if info == nil || !info.Mode().IsRegular() {
		return false, nil
	}
	if info.Size() != id.Size || info.ModTime().UTC().UnixNano() != id.ModTimeUnix {
		return false, nil
	}
	if id.SysID != "" {
		cur := fsys.SysID(info)
		if cur == "" {
			return false, fmt.Errorf("unable to verify platform file identity for %q", path)
		}
		if cur != id.SysID {
			return false, nil
		}
	}
	if err := id.checkDigest(path); err != nil {
		return false, err
	}
	cur, err := computeContentHash(ctx, fsys, path, info)
	if err != nil {
		return false, fmt.Errorf("verify content digest for %q: %w", path, err)
	}
	return cur == id.ContentHash, nil
}

// sameContent reports whether the file at path holds the content id was
// captured from, regardless of which inode holds it.
func (id Identity) sameContent(ctx context.Context, fsys pathFS, path string, info fs.FileInfo) (bool, error) {
	if info == nil || !info.Mode().IsRegular() || info.Size() != id.Size {
		return false, nil
	}
	if err := id.checkDigest(path); err != nil {
		return false, err
	}
	cur, err := computeContentHash(ctx, fsys, path, info)
	if err != nil {
		return false, fmt.Errorf("verify content digest for %q: %w", path, err)
	}
	return cur == id.ContentHash, nil
}

func (id Identity) checkDigest(path string) error {
	digest, ok := strings.CutPrefix(id.ContentHash, fullHashPrefix)
	if !ok || len(digest) != hex.EncodedLen(sha256.Size) {
		return fmt.Errorf("missing full content digest for %q", path)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return fmt.Errorf("invalid content digest for %q: %w", path, err)
	}
	return nil
}

// sameInode reports whether info is the inode id was captured from.
func (id Identity) sameInode(fsys sysIDer, info fs.FileInfo) bool {
	return info != nil && id.SysID != "" && fsys.SysID(info) == id.SysID
}
