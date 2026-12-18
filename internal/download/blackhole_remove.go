package download

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Seams tests change the tree at: afterRemovalChecked runs between a
// blackhole removal's check and its first pass over the tree,
// betweenRemovalPasses between that pass and the one that deletes,
// beforeStaging just before an entry is moved aside to be deleted, and
// afterStaging just after, before it is checked.
var (
	afterRemovalChecked  = func() {}
	betweenRemovalPasses = func() {}
	beforeStaging        = func(string) {}
	afterStaging         = func(string) {}
	// mountBoundary reports whether the folder name of the folder dirfd is
	// a mount point, or on another mount than that folder.
	mountBoundary = systemMountBoundary
)

// GuardedRemover is a client that deletes its items' files itself, and
// checks an item against the library roots in the same operation that
// deletes it.
type GuardedRemover interface {
	RemoveItemOutsideRoots(ctx context.Context, downloadID string, roots []string) error
}

// RemoveItemOutsideRoots removes the item downloadID from client with its
// data. A client that deletes its items' files itself, a blackhole, is
// refused, as CheckRemovalOutsideRoots refuses it, where the item could
// reach one of roots, and deletes only the tree it checked, entry by entry
// as it was inspected (removePinned). A client that deletes its own files
// but cannot remove that way is refused.
func RemoveItemOutsideRoots(ctx context.Context, client Client, downloadID string, roots []string) error {
	if g, ok := client.(GuardedRemover); ok {
		return g.RemoveItemOutsideRoots(ctx, downloadID, roots)
	}
	if RemovesFilesItself(client.Config()) {
		return fmt.Errorf("%w: client %q cannot remove an item only as it was checked", ErrWatchFolderInLibrary, client.Config().Name)
	}
	return client.RemoveItem(ctx, downloadID, true)
}

// RemoveItemOutsideRoots removes the item downloadID with its data, as the
// package's RemoveItemOutsideRoots describes. Every failure that deleted
// nothing is marked ErrNothingRemoved; one that deleted part of the item
// is not.
func (c *blackholeClient) RemoveItemOutsideRoots(_ context.Context, downloadID string, roots []string) error {
	err := c.removeItemOutsideRoots(downloadID, roots)
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, errPartlyRemoved) {
		return err
	}
	return NothingRemoved(err)
}

// errPartlyRemoved marks a removal that deleted part of the item.
var errPartlyRemoved = errors.New("part of the item was removed")

func (c *blackholeClient) removeItemOutsideRoots(downloadID string, roots []string) error {
	if c.settings.ReadOnly {
		return c.scrubber.wrap(ErrReadOnly, "cannot remove item from read-only blackhole client")
	}
	id := strings.TrimSpace(downloadID)
	if id == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "downloadID must not be empty")
	}
	watch := strings.TrimSpace(c.settings.WatchFolder)
	if watch == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "blackhole watch folder is not configured")
	}
	// Spelled as the listing spells it.
	watch = filepath.Clean(watch)
	if err := ensureDir(watch); err != nil {
		return c.scrubber.wrap(ErrInvalidConfig, "blackhole watch folder %q: %s", watch, err.Error())
	}
	in := &inspection{stats: map[string]statResult{}}
	it, err := in.check(watch, id, roots)
	switch {
	case errors.Is(err, errTargetEscapes):
		return c.scrubber.wrap(ErrInvalidConfig, "target path escapes blackhole watch folder")
	case err != nil:
		// As CheckRemovalOutsideRoots reports it: what it names are the
		// watch folder and library paths, nothing secret.
		return err
	case it.target == "":
		return c.scrubber.wrap(ErrNotFound, "blackhole item %q not found", id)
	case it.partial:
		// Decided from the tree as inspected, which is what is deleted.
		return c.scrubber.wrap(ErrItemNotReady, "blackhole item %q is being written to again", id)
	}
	afterRemovalChecked()
	err = removePinned(it)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errItemGone):
		return c.scrubber.wrap(ErrNotFound, "blackhole item %q not found", id)
	case errors.Is(err, ErrWatchFolderInLibrary):
		return c.scrubber.wrap(ErrWatchFolderInLibrary, "%s", err.Error())
	case errors.Is(err, ErrItemNotReady):
		return c.scrubber.wrap(ErrItemNotReady, "%s", err.Error())
	}
	// What is left: a removal stopped part-way, or one that deleted the
	// whole item and could not remove its private folder.
	return fmt.Errorf("%w: %w", errPartlyRemoved, c.scrubber.wrapErr(ErrRequestFailed, "remove blackhole item", err))
}

// errItemGone is an item deleted by someone else between its inspection
// and its removal: there is nothing left to remove.
var errItemGone = errors.New("blackhole item is gone")

// errChanged is a removal stopped because what it would delete is not the
// tree it checked.
type errChanged struct {
	what string
	// deleted is set when part of the item was deleted before the change
	// was found: the removal was cut short, not refused.
	deleted bool
	// mount is set for a mount found in the item.
	mount bool
}

func (e errChanged) Error() string {
	if e.deleted {
		return fmt.Sprintf("%s; the removal stopped part-way", e.what)
	}
	return fmt.Sprintf("%s, so the item is not removed", e.what)
}

// Unwrap makes a removal that deleted nothing a refusal; one cut short is
// a failure, which the scheduler handles as a removal that failed
// part-way.
func (e errChanged) Unwrap() error {
	switch {
	case e.deleted:
		return nil
	case e.mount:
		return ErrWatchFolderInLibrary
	}
	return ErrItemNotReady
}

// removePinned deletes the item it as it was inspected, against a watch
// folder a downloader may change at any moment.
//
// The watch folder and each folder on the way to the item are opened
// without following a link, and refused unless each is the folder
// inspected. A first pass then checks the whole item against the
// inspection, deleting nothing: an entry added, removed or replaced, a file
// written to since, or a mount at or in the item (a bind mount of the same
// filesystem too, on Linux) refuses the removal.
//
// The second pass deletes. A name can be replaced between a check of it
// and an unlink of it, so no entry is unlinked where it lies: each is
// first moved, by a rename relative to its open folder, into a private
// folder made for the removal beside the item (on the item's own
// filesystem, since no mount is crossed), checked there against the
// inspection, and unlinked only if it is the entry inspected. One that is
// not is moved back, never over whatever took its name meanwhile; if its
// name is taken, it stays in the private folder, whose path the error
// names. Folders are emptied before they are moved, and only of entries
// the inspection recorded: an entry that appeared since is never deleted,
// and leaves its folder in place, the removal stopping part-way.
//
// A crash leaves at most one entry, moved but not yet deleted, in the
// private folder (named .telecine-removing-*, which the listing skips),
// and the rest of the item where it was.
func removePinned(it removedItem) error {
	fd, err := unix.Open(it.watch, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return errChanged{what: fmt.Sprintf("blackhole watch folder %q could not be opened (%v)", it.watch, err)}
	}
	dir := os.NewFile(uintptr(fd), it.watch)
	defer func() { _ = dir.Close() }()
	if err := samePinned(dir, it.watchID); err != nil {
		return errChanged{what: fmt.Sprintf("blackhole watch folder %q changed (%v)", it.watch, err)}
	}
	last := len(it.path) - 1
	for _, e := range it.path[:last] {
		next, err := openPinned(dir, e.name, e.id)
		if err != nil {
			return errChanged{what: fmt.Sprintf("folder %q holding the blackhole item changed (%v)", e.name, err)}
		}
		_ = dir.Close()
		dir = next
	}
	name := it.path[last].name
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return errItemGone
	} else if err != nil {
		return errChanged{what: fmt.Sprintf("blackhole item %q could not be looked at (%v)", name, err)}
	}
	if fingerprintOfStat(&st) != it.root {
		return errChanged{what: fmt.Sprintf("blackhole item %q is not the entry inspected", name)}
	}
	r := &treeRemover{listing: it.listing}
	if it.root.dir {
		if err := r.checkMount(dir, name); err != nil {
			return err
		}
		sub, err := openPinned(dir, name, it.root.id)
		if err != nil {
			return r.refuse(fmt.Sprintf("blackhole item %q changed (%v)", name, err))
		}
		err = r.verify(sub, it.root.id)
		_ = sub.Close()
		if err != nil {
			return err
		}
	}
	betweenRemovalPasses()
	if err := r.openGrave(dir); err != nil {
		return err
	}
	err = r.remove(dir, name, it.root, true)
	return errors.Join(err, r.closeGrave(dir))
}

// treeRemover checks and deletes an inspected item's tree.
type treeRemover struct {
	// listing is the inspection's record of every folder of the tree.
	listing map[string]map[string]fingerprint
	// grave is the private folder entries are moved into to be checked and
	// deleted, graveName its name in the folder holding the item, and
	// staged how many entries were moved into it.
	grave     *os.File
	graveName string
	staged    int
	// deleted is set once any entry is deleted; kept lists entries left
	// in grave because their names were taken.
	deleted bool
	kept    []string
}

func (r *treeRemover) refuse(what string) error {
	return errChanged{what: what, deleted: r.deleted}
}

// checkMount refuses descending into the folder name of dir when it is a
// mount point or on another mount, or when that cannot be told.
func (r *treeRemover) checkMount(dir *os.File, name string) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		return r.refuse(fmt.Sprintf("folder %q could not be looked at (%v)", dir.Name(), err))
	}
	mount, err := mountBoundary(int(dir.Fd()), name, uint64(st.Dev)) //nolint:gosec,unconvert // Dev is int32 on macOS, never negative
	if err != nil {
		return r.refuse(fmt.Sprintf("whether %q in the blackhole item is a mount could not be told (%v)", name, err))
	}
	if mount {
		return errChanged{what: fmt.Sprintf("%q in the blackhole item is a mount", filepath.Join(dir.Name(), name)), deleted: r.deleted, mount: true}
	}
	return nil
}

// verify checks the folder dir, inspected as id, and everything in it
// against the inspection, deleting nothing.
func (r *treeRemover) verify(dir *os.File, id string) error {
	names, err := readNames(dir)
	if err != nil {
		return r.refuse(fmt.Sprintf("folder %q could not be read (%v)", dir.Name(), err))
	}
	recorded := r.listing[id]
	if len(names) != len(recorded) {
		return r.refuse(fmt.Sprintf("folder %q in the blackhole item changed", dir.Name()))
	}
	for _, name := range names {
		fp, ok := recorded[name]
		if !ok {
			return r.refuse(fmt.Sprintf("%q appeared in the blackhole item", filepath.Join(dir.Name(), name)))
		}
		var st unix.Stat_t
		if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return r.refuse(fmt.Sprintf("%q in the blackhole item could not be looked at (%v)", filepath.Join(dir.Name(), name), err))
		}
		if fingerprintOfStat(&st) != fp {
			return r.refuse(fmt.Sprintf("%q in the blackhole item changed", filepath.Join(dir.Name(), name)))
		}
		if !fp.dir {
			continue
		}
		if err := r.checkMount(dir, name); err != nil {
			return err
		}
		sub, err := openPinned(dir, name, fp.id)
		if err != nil {
			return r.refuse(fmt.Sprintf("folder %q in the blackhole item changed (%v)", filepath.Join(dir.Name(), name), err))
		}
		err = r.verify(sub, fp.id)
		_ = sub.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// remove deletes the entry name of dir, inspected as fp, and for a folder
// what the inspection recorded in it first. root is the item itself.
func (r *treeRemover) remove(dir *os.File, name string, fp fingerprint, root bool) error {
	if fp.dir {
		if err := r.checkMount(dir, name); err != nil {
			return err
		}
		sub, err := openPinned(dir, name, fp.id)
		if err != nil {
			return r.refuse(fmt.Sprintf("folder %q in the blackhole item changed (%v)", filepath.Join(dir.Name(), name), err))
		}
		err = r.removeContents(sub, fp.id)
		_ = sub.Close()
		if err != nil {
			return err
		}
	}
	beforeStaging(name)
	staged := fmt.Sprintf("%d", r.staged)
	r.staged++
	if err := unix.Renameat(int(dir.Fd()), name, int(r.grave.Fd()), staged); err != nil {
		var left unix.Stat_t
		if errors.Is(err, unix.ENOENT) && errors.Is(unix.Fstatat(int(dir.Fd()), name, &left, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) {
			if root && !r.deleted {
				return errItemGone
			}
			// Deleted by someone else: nothing is left to delete.
			return nil
		}
		// The entry is still there: the move failed for another reason,
		// the private folder being removed meanwhile among them.
		return r.refuse(fmt.Sprintf("%q could not be moved aside to be deleted (%v)", filepath.Join(dir.Name(), name), err))
	}
	afterStaging(name)
	var st unix.Stat_t
	if err := unix.Fstatat(int(r.grave.Fd()), staged, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || fingerprintOfStat(&st) != fp {
		// Not the entry inspected: something took its name since.
		return r.putBack(dir, name, staged, "was replaced after it was checked")
	}
	flags := 0
	if fp.dir {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(int(r.grave.Fd()), staged, flags); err != nil {
		// A folder something was added to since it was emptied, or an
		// entry that cannot be deleted: it goes back where it was.
		return r.putBack(dir, name, staged, fmt.Sprintf("could not be deleted (%v)", err))
	}
	r.deleted = true
	return nil
}

// removeContents deletes the entries the inspection recorded in the folder
// dir, inspected as id. An entry it did not record is never deleted, and
// stops the removal once the recorded ones are gone.
func (r *treeRemover) removeContents(dir *os.File, id string) error {
	names, err := readNames(dir)
	if err != nil {
		return r.refuse(fmt.Sprintf("folder %q could not be read (%v)", dir.Name(), err))
	}
	recorded := r.listing[id]
	var appeared []string
	for _, name := range names {
		fp, ok := recorded[name]
		if !ok {
			appeared = append(appeared, name)
			continue
		}
		if err := r.remove(dir, name, fp, false); err != nil {
			return err
		}
	}
	if len(appeared) > 0 {
		return r.refuse(fmt.Sprintf("%q appeared in the blackhole item after it was checked and is kept", filepath.Join(dir.Name(), appeared[0])))
	}
	return nil
}

// putBack moves the entry staged back to name in dir, never over an entry
// now there; one whose name is taken stays in the private folder.
func (r *treeRemover) putBack(dir *os.File, name, staged, why string) error {
	path := filepath.Join(dir.Name(), name)
	if err := renameNoReplace(int(r.grave.Fd()), staged, int(dir.Fd()), name); err != nil {
		kept := filepath.Join(r.grave.Name(), staged)
		r.kept = append(r.kept, kept)
		return r.refuse(fmt.Sprintf("%q %s; it is kept at %q (%v)", path, why, kept, err))
	}
	return r.refuse(fmt.Sprintf("%q %s; it is left in place", path, why))
}

// openGrave makes the private folder entries are moved into, in the folder
// dir holding the item.
func (r *treeRemover) openGrave(dir *os.File) error {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return r.refuse(fmt.Sprintf("no name for a private folder (%v)", err))
	}
	r.graveName = ".telecine-removing-" + hex.EncodeToString(b[:])
	if err := unix.Mkdirat(int(dir.Fd()), r.graveName, 0o700); err != nil {
		return r.refuse(fmt.Sprintf("private folder %q could not be made (%v)", filepath.Join(dir.Name(), r.graveName), err))
	}
	fd, err := unix.Openat(int(dir.Fd()), r.graveName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Unlinkat(int(dir.Fd()), r.graveName, unix.AT_REMOVEDIR)
		return r.refuse(fmt.Sprintf("private folder %q could not be opened (%v)", filepath.Join(dir.Name(), r.graveName), err))
	}
	r.grave = os.NewFile(uintptr(fd), filepath.Join(dir.Name(), r.graveName))
	return nil
}

// closeGrave removes the private folder unless an entry was kept in it.
func (r *treeRemover) closeGrave(dir *os.File) error {
	if r.grave == nil {
		return nil
	}
	_ = r.grave.Close()
	if len(r.kept) > 0 {
		return nil
	}
	if err := unix.Unlinkat(int(dir.Fd()), r.graveName, unix.AT_REMOVEDIR); err != nil {
		return fmt.Errorf("remove private folder %q: %w", filepath.Join(dir.Name(), r.graveName), err)
	}
	return nil
}

// readNames lists the folder dir from its start.
func readNames(dir *os.File) ([]string, error) {
	if _, err := dir.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return dir.Readdirnames(-1)
}

// openPinned opens the folder name of dir without following a link, and
// refuses one whose identity is not id.
func openPinned(dir *os.File, name, id string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name))
	if err := samePinned(f, id); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// samePinned refuses an open folder whose identity is not id.
func samePinned(f *os.File, id string) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if got := statID(&st); id == "" || got != id {
		return fmt.Errorf("identity %s, inspected as %s", got, id)
	}
	return nil
}

// statID is the identity of a stat result, as identity gives it.
func statID(st *unix.Stat_t) string {
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

// fingerprintOfStat is the fingerprint of a stat result, as fingerprintOf
// gives it for the same entry's os.FileInfo.
func fingerprintOfStat(st *unix.Stat_t) fingerprint {
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return fingerprint{id: statID(st), dir: true}
	}
	return fingerprint{id: statID(st), size: st.Size, mtime: time.Unix(st.Mtim.Unix()).UnixNano()}
}
