package fsjournal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
)

// ErrDestinationExists means a file the journal did not write occupies a
// destination path.
var ErrDestinationExists = errors.New("destination already exists")

const copyBufferSize = 1 << 20

func exists(fsys pathFS, path string) (fs.FileInfo, bool, error) {
	info, err := fsys.Lstat(path)
	if err == nil {
		return info, true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return nil, false, err
}

// mkdirAllSynced creates dir and any missing parents below root and syncs
// the parent of every directory on the path, created now or by an earlier
// attempt whose sync failed, so the whole path survives a crash.
func mkdirAllSynced(fsys pathFS, root, dir string) error {
	var chain []string
	for d := filepath.Clean(dir); d != root && filepath.Dir(d) != d; d = filepath.Dir(d) {
		chain = append(chain, d)
	}
	for i := len(chain) - 1; i >= 0; i-- {
		d := chain[i]
		info, ok, err := exists(fsys, d)
		if err != nil {
			return err
		}
		if ok && !info.IsDir() {
			return fmt.Errorf("%q is not a directory", d)
		}
		if !ok {
			if err := fsys.Mkdir(d, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("create directory %q: %w", d, err)
			}
		}
		if err := fsys.SyncDir(filepath.Dir(d)); err != nil {
			return fmt.Errorf("flush directory %q: %w", filepath.Dir(d), err)
		}
	}
	return nil
}

// renameNoReplaceOrLink renames a file without replacing an existing entry,
// falling back to link-then-unlink where the filesystem has no such rename.
// The new name is synced before the old one is unlinked, so a crash between
// the two leaves both names rather than neither.
func renameNoReplaceOrLink(fsys pathFS, from, to string) error {
	err := fsys.RenameNoReplace(from, to)
	if !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	info, lerr := fsys.Lstat(from)
	if lerr != nil {
		return lerr
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("rename %q -> %q without replacing: %w", from, to, err)
	}
	if err := fsys.Link(from, to); err != nil {
		return err
	}
	if err := fsys.SyncDir(filepath.Dir(to)); err != nil {
		return fmt.Errorf("flush directory %q: %w", filepath.Dir(to), err)
	}
	return fsys.Remove(from)
}

// copyAtomic copies src to a temp file next to dst, syncs it, and publishes it
// at dst without replacing anything. The copied bytes must hash to want. It
// never touches an entry it did not create: an occupied temp path fails the
// copy. staged, when set, receives the identity of the synced temp file
// before it is published; an error stops the copy.
func copyAtomic(ctx context.Context, fsys pathFS, src, dst string, want Identity, staged func(Identity) error) (Identity, error) {
	if err := ctx.Err(); err != nil {
		return Identity{}, err
	}
	in, err := fsys.Open(src)
	if err != nil {
		return Identity{}, fmt.Errorf("open source %q: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	tmp := tempPathFor(dst)
	out, err := fsys.CreateExcl(tmp, 0o644)
	if err != nil {
		return Identity{}, fmt.Errorf("create temp file %q: %w", tmp, err)
	}
	created, err := out.Stat()
	if err != nil {
		_ = out.Close()
		return Identity{}, fmt.Errorf("stat temp file %q: %w", tmp, err)
	}
	published := false
	defer func() {
		if published {
			return
		}
		_ = out.Close()
		// Remove the temp only while it is still the entry this call made.
		if cur, err := fsys.Lstat(tmp); err == nil && fsys.SysID(cur) != "" && fsys.SysID(cur) == fsys.SysID(created) {
			_ = fsys.Remove(tmp)
		}
	}()

	r := cancellableReader{ctx: ctx, r: in}
	h := newContentHash(want.Size)
	n, err := io.CopyBuffer(io.MultiWriter(out, h), io.LimitReader(r, want.Size), make([]byte, copyBufferSize))
	if err != nil {
		return Identity{}, fmt.Errorf("copy %q -> %q: %w", src, tmp, err)
	}
	var probe [1]byte
	extra, perr := r.Read(probe[:])
	if n != want.Size || extra != 0 || (perr != nil && !errors.Is(perr, io.EOF)) || formatContentHash(h) != want.ContentHash {
		return Identity{}, fmt.Errorf("source %q changed while copying", src)
	}
	if err := out.Sync(); err != nil {
		return Identity{}, fmt.Errorf("sync temp file %q: %w", tmp, err)
	}
	info, err := out.Stat()
	if err != nil {
		return Identity{}, fmt.Errorf("stat temp file %q: %w", tmp, err)
	}
	if err := out.Close(); err != nil {
		return Identity{}, fmt.Errorf("close temp file %q: %w", tmp, err)
	}
	id := statIdentity(fsys, info)
	id.ContentHash = want.ContentHash
	if staged != nil {
		if err := staged(id); err != nil {
			return Identity{}, err
		}
	}
	if err := verifySnapshot(fsys, tmp, info); err != nil {
		return Identity{}, fmt.Errorf("staged copy %q: %w", tmp, err)
	}
	if err := renameNoReplaceOrLink(fsys, tmp, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("%w: %q", ErrDestinationExists, dst)
		}
		return Identity{}, fmt.Errorf("publish %q: %w", dst, err)
	}
	published = true
	if err := verifySnapshot(fsys, dst, info); err != nil {
		return Identity{}, fmt.Errorf("published copy %q: %w", dst, err)
	}
	return id, nil
}
