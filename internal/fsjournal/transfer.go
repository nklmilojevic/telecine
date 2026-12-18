package fsjournal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"syscall"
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
	return dirsSynced(fsys, root, dir, true, nil)
}

// dirsSynced syncs the path to dir as mkdirAllSynced does. Unless create is
// set, a missing directory on it is an error rather than made. mode, when
// set, gives the mode of each directory it makes; otherwise it is 0750.
func dirsSynced(fsys pathFS, root, dir string, create bool, mode func(dir string) fs.FileMode) error {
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
		if ok && info.Mode()&fs.ModeSymlink != 0 {
			return refuse("%q: %w", d, ErrSymlinkInPath)
		}
		if ok && !info.IsDir() {
			return fmt.Errorf("%q is not a directory", d)
		}
		if !ok && !create {
			return fmt.Errorf("directory %q: %w", d, fs.ErrNotExist)
		}
		if !ok {
			perm := fs.FileMode(0o750)
			if mode != nil {
				perm = mode(d)
			}
			err := fsys.Mkdir(d, perm)
			if errors.Is(err, fs.ErrExist) {
				// Something appeared there meanwhile; it must be a directory.
				if info, err = fsys.Lstat(d); err == nil && !info.IsDir() {
					err = fmt.Errorf("%q is not a directory", d)
				}
			}
			if err != nil {
				return fmt.Errorf("create directory %q: %w", d, err)
			}
		}
		if err := fsys.SyncDir(filepath.Dir(d)); err != nil {
			// An existing ancestor the service cannot read, such as a 0711
			// /srv, holds no entry this service created.
			if ok && errors.Is(err, fs.ErrPermission) {
				continue
			}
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
	// The old name goes only while it still names the linked file: a file
	// another program put there since is not the one renamed.
	linked, err := fsys.Lstat(to)
	if err != nil {
		return err
	}
	now, err := fsys.Lstat(from)
	if err != nil {
		return err
	}
	if !sameEntry(fsys, now, linked) || !sameEntry(fsys, info, linked) {
		return refuse("%q was replaced while it was renamed to %q; both are kept", from, to)
	}
	return fsys.Remove(from)
}

// sourceOpenError is a copy that could not open its source.
type sourceOpenError struct{ err error }

func (e *sourceOpenError) Error() string { return e.err.Error() }
func (e *sourceOpenError) Unwrap() error { return e.err }

// copyMeta is which metadata a copy takes from its source.
type copyMeta uint8

const (
	// copyFresh gives the copy a new file's mode under the umask.
	copyFresh copyMeta = iota
	// copyPreserve gives the copy the source's permissions and
	// modification time, and its owner, group and extended attributes
	// where the service may set them.
	copyPreserve
	// copyNoBroader gives the copy a new file's mode, less whatever the
	// source denies others: it stands in for a link or rename, which
	// would have kept the source's mode.
	copyNoBroader
)

// copyAtomic copies src to the temp file tmp next to dst, syncs its data, and
// publishes it at dst without replacing anything. It does not make dst's
// directory entry durable: the caller syncs filepath.Dir(dst) before
// committing. The source must still be the file want
// was captured from, before and after the copy, and the copied bytes must
// hash to want's digest when it has one; the returned identity carries the
// digest of what was copied. It never touches an entry it did not create: an
// occupied temp path fails the copy. meta says which metadata the copy
// takes from the source. staged, when set, receives the
// identity of the synced temp file and the open source and copy before it
// is published, and made, when
// set, the device and inode of the temp file as soon as it exists,
// before anything is written to it; an error from either stops the copy.
func copyAtomic(ctx context.Context, fsys pathFS, src, dst, tmp string, want Identity, meta copyMeta, made func(sysID string) error, staged func(id Identity, src, dst File) error) (Identity, error) {
	preserve := meta == copyPreserve
	if err := ctx.Err(); err != nil {
		return Identity{}, err
	}
	in, err := fsys.Open(src)
	if err != nil {
		return Identity{}, &sourceOpenError{fmt.Errorf("open source %q: %w", src, err)}
	}
	defer func() { _ = in.Close() }()
	unchanged := func() (fs.FileInfo, error) {
		info, err := in.Stat()
		if err != nil {
			return nil, fmt.Errorf("stat source %q: %w", src, err)
		}
		if !want.statMatches(fsys, info) {
			return nil, fmt.Errorf("source %q changed after it was recorded", src)
		}
		return info, nil
	}
	srcInfo, err := unchanged()
	if err != nil {
		return Identity{}, err
	}

	// A copy that takes its source's mode is owner-only until it has it, so
	// no one the source denied can read the bytes while they are written.
	perm := fs.FileMode(0o644)
	switch meta {
	case copyPreserve:
		perm = 0o600
	case copyNoBroader:
		// Others get no access the source does not give them.
		perm = perm&srcInfo.Mode().Perm() | 0o600
	}
	out, err := fsys.CreateExcl(tmp, perm)
	if err != nil {
		return Identity{}, fmt.Errorf("create temp file %q: %w", tmp, err)
	}
	created, err := out.Stat()
	if err != nil {
		_ = out.Close()
		return Identity{}, fmt.Errorf("stat temp file %q: %w", tmp, err)
	}
	if meta == copyNoBroader && created.Mode().Perm()&0o070 != 0 && !sameGroup(srcInfo, created) && !takeGroup(out, srcInfo) {
		// A setgid directory gave the copy another group than the source's,
		// and the service may not give it the source's: the source's group
		// bits say nothing about what that group may read.
		if err := out.Chmod(created.Mode().Perm() &^ 0o070); err != nil {
			_ = out.Close()
			_ = fsys.Remove(tmp)
			return Identity{}, fmt.Errorf("set mode of %q: %w", tmp, err)
		}
	}
	closed, published := false, false
	defer func() {
		if !closed {
			_ = out.Close()
		}
		if published {
			return
		}
		// Remove the temp only while it is still the entry this call made.
		if cur, err := fsys.Lstat(tmp); err == nil && fsys.SysID(cur) != "" && fsys.SysID(cur) == fsys.SysID(created) {
			_ = fsys.Remove(tmp)
		}
	}()
	if made != nil {
		if err := made(fsys.SysID(created)); err != nil {
			return Identity{}, err
		}
	}

	r := cancellableReader{ctx: ctx, r: in}
	h := newContentHash(want.Size)
	n, err := io.CopyBuffer(io.MultiWriter(out, h), io.LimitReader(r, want.Size), make([]byte, copyBufferSize))
	if err != nil {
		return Identity{}, fmt.Errorf("copy %q -> %q: %w", src, tmp, err)
	}
	var probe [1]byte
	extra, perr := r.Read(probe[:])
	if perr != nil && !errors.Is(perr, io.EOF) {
		return Identity{}, fmt.Errorf("read source %q: %w", src, perr)
	}
	digest := formatContentHash(h)
	if n != want.Size || extra != 0 || (want.ContentHash != "" && digest != want.ContentHash) {
		return Identity{}, fmt.Errorf("source %q changed while copying", src)
	}
	if _, err := unchanged(); err != nil {
		return Identity{}, err
	}
	if preserve {
		// Before the mode, which may take the owner's write access away.
		if s, ok := in.(metaFile); ok {
			if d, ok := out.(metaFile); ok {
				carryMeta(s, d)
			}
		}
		if err := out.Chmod(srcInfo.Mode().Perm()); err != nil {
			return Identity{}, fmt.Errorf("set mode of %q: %w", tmp, err)
		}
		if err := out.SetModTime(srcInfo.ModTime()); err != nil {
			return Identity{}, fmt.Errorf("set modification time of %q: %w", tmp, err)
		}
	}
	if err := out.Sync(); err != nil {
		return Identity{}, fmt.Errorf("sync temp file %q: %w", tmp, err)
	}
	info, err := out.Stat()
	if err != nil {
		return Identity{}, fmt.Errorf("stat temp file %q: %w", tmp, err)
	}
	id := statIdentity(fsys, info)
	id.ContentHash = digest
	if staged != nil {
		if err := staged(id, in, out); err != nil {
			return Identity{}, err
		}
	}
	if err := verifySnapshot(fsys, tmp, info); err != nil {
		return Identity{}, fmt.Errorf("staged copy %q: %w", tmp, err)
	}
	if staged != nil {
		// The callback ran outside this function's control; the bytes about
		// to be published must still be the ones copied. They are read
		// through the descriptor that wrote them: the mode the copy was
		// given may not let the service open it by name.
		h := newContentHash(info.Size())
		if _, err := io.CopyBuffer(h, cancellableReader{ctx: ctx, r: io.NewSectionReader(out, 0, info.Size())}, make([]byte, copyBufferSize)); err != nil {
			return Identity{}, fmt.Errorf("staged copy %q: %w", tmp, err)
		}
		if err := verifySnapshot(fsys, tmp, info); err != nil {
			return Identity{}, fmt.Errorf("staged copy %q: %w", tmp, err)
		}
		again := formatContentHash(h)
		if again != digest {
			return Identity{}, fmt.Errorf("staged copy %q changed before publication", tmp)
		}
	}
	closed = true
	if err := out.Close(); err != nil {
		return Identity{}, fmt.Errorf("close temp file %q: %w", tmp, err)
	}
	if err := ctx.Err(); err != nil {
		return Identity{}, err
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

// sameGroup reports whether both files are known to have one group.
func sameGroup(a, b fs.FileInfo) bool {
	sa, ok := a.Sys().(*syscall.Stat_t)
	if !ok || sa == nil {
		return false
	}
	sb, ok := b.Sys().(*syscall.Stat_t)
	return ok && sb != nil && sa.Gid == sb.Gid
}
