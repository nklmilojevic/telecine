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

func exists(fsys FS, path string) (fs.FileInfo, bool, error) {
	info, err := fsys.Lstat(path)
	if err == nil {
		return info, true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return nil, false, err
}

// mkdirAllSynced creates dir and any missing parents, syncing each parent
// after a child is created so the new directories survive a crash.
func mkdirAllSynced(fsys FS, dir string) error {
	var missing []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		info, ok, err := exists(fsys, d)
		if err != nil {
			return err
		}
		if ok {
			if !info.IsDir() {
				return fmt.Errorf("%q is not a directory", d)
			}
			break
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		d := missing[i]
		if err := fsys.Mkdir(d, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create directory %q: %w", d, err)
		}
		if err := fsys.SyncDir(filepath.Dir(d)); err != nil {
			return fmt.Errorf("flush directory %q: %w", filepath.Dir(d), err)
		}
	}
	return nil
}

// renameNoReplaceOrLink renames a file without replacing an existing entry,
// falling back to link-then-unlink where the filesystem has no such rename.
func renameNoReplaceOrLink(fsys FS, from, to string) error {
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
	return fsys.Remove(from)
}

// copyAtomic copies src to a temp file next to dst, syncs it, and publishes it
// at dst without replacing anything. The copied bytes must hash to want.
func copyAtomic(ctx context.Context, fsys FS, src, dst string, want Identity) (Identity, error) {
	if err := ctx.Err(); err != nil {
		return Identity{}, err
	}
	in, err := fsys.Open(src)
	if err != nil {
		return Identity{}, fmt.Errorf("open source %q: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	tmp := tempPathFor(dst)
	if err := fsys.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Identity{}, fmt.Errorf("remove stale temp file %q: %w", tmp, err)
	}
	out, err := fsys.CreateExcl(tmp, 0o644)
	if err != nil {
		return Identity{}, fmt.Errorf("create temp file %q: %w", tmp, err)
	}
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = out.Close()
			_ = fsys.Remove(tmp)
		}
	}()

	h := newContentHash(want.Size)
	n, err := io.CopyBuffer(io.MultiWriter(out, h), cancellableReader{ctx: ctx, r: in}, make([]byte, copyBufferSize))
	if err != nil {
		return Identity{}, fmt.Errorf("copy %q -> %q: %w", src, tmp, err)
	}
	if n != want.Size || formatContentHash(h) != want.ContentHash {
		return Identity{}, fmt.Errorf("source %q changed while copying", src)
	}
	if err := out.Sync(); err != nil {
		return Identity{}, fmt.Errorf("sync temp file %q: %w", tmp, err)
	}
	if err := out.Close(); err != nil {
		return Identity{}, fmt.Errorf("close temp file %q: %w", tmp, err)
	}
	if err := renameNoReplaceOrLink(fsys, tmp, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("%w: %q", ErrDestinationExists, dst)
		}
		return Identity{}, fmt.Errorf("publish %q: %w", dst, err)
	}
	keepTmp = true
	info, err := fsys.Lstat(dst)
	if err != nil {
		return Identity{}, err
	}
	id := statIdentity(fsys, info)
	id.ContentHash = want.ContentHash
	return id, nil
}
