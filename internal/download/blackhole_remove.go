package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// afterRemovalChecked runs between a blackhole removal's check and its
// deletion; tests change the tree there.
var afterRemovalChecked = func() {}

// GuardedRemover is a client that deletes its items' files itself, and
// checks an item against the library roots in the same operation that
// deletes it.
type GuardedRemover interface {
	RemoveItemOutsideRoots(ctx context.Context, downloadID string, roots []string) error
}

// RemoveItemOutsideRoots removes the item downloadID from client with its
// data. A client that deletes its items' files itself, a blackhole, is
// refused, as CheckRemovalOutsideRoots refuses it, where the item could
// reach one of roots, and deletes only the tree it checked: the watch
// folder, the folders holding the item and the item are pinned as they
// were inspected, and a removal that finds any of them changed, a folder
// in the item it did not inspect, or a mount inside the item, is refused.
// A client that deletes its own files but cannot remove that way is
// refused.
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
// package's RemoveItemOutsideRoots describes.
func (c *blackholeClient) RemoveItemOutsideRoots(_ context.Context, downloadID string, roots []string) error {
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
	}
	if !targetReady(it.target) {
		return c.scrubber.wrap(ErrItemNotReady, "blackhole item %q is being written to again", id)
	}
	afterRemovalChecked()
	if err := removePinned(it); err != nil {
		if errors.Is(err, errItemGone) {
			return c.scrubber.wrap(ErrNotFound, "blackhole item %q not found", id)
		}
		if errors.Is(err, ErrItemNotReady) {
			return c.scrubber.wrap(ErrItemNotReady, "%s", err.Error())
		}
		return c.scrubber.wrapErr(ErrRequestFailed, "remove blackhole item", err)
	}
	return nil
}

// errItemGone is an item deleted by someone else between its inspection
// and its removal: there is nothing left to remove.
var errItemGone = errors.New("blackhole item is gone")

// errChanged is a removal refused because what it would delete is not the
// tree it checked.
type errChanged struct {
	what string
	// deleted is set when part of the item was deleted before the change
	// was found: the removal was cut short, not refused.
	deleted bool
}

func (e errChanged) Error() string {
	if e.deleted {
		return fmt.Sprintf("%s after it was checked; the removal stopped part-way", e.what)
	}
	return fmt.Sprintf("%s after it was checked, so the item is not removed", e.what)
}

// Unwrap makes a removal that deleted nothing a refusal; one cut short is
// a failure, which the scheduler handles as a removal that failed
// part-way.
func (e errChanged) Unwrap() error {
	if e.deleted {
		return nil
	}
	return ErrItemNotReady
}

// removePinned deletes the item it as it was inspected: it opens the watch
// folder and each folder on the way to the item without following a
// link, and refuses any whose identity on disk is not the one inspected.
// Inside the item it descends only into folders the inspection saw, never
// across a mount, and removes every entry relative to its open folder, so
// no path is looked up again.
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
	item := it.path[last]
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), item.name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return errItemGone
	} else if err != nil {
		return errChanged{what: fmt.Sprintf("blackhole item %q could not be looked at (%v)", item.name, err)}
	}
	if statID(&st) != item.id {
		return errChanged{what: fmt.Sprintf("blackhole item %q is another entry", item.name)}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(int(dir.Fd()), item.name, 0)
	}
	sub, err := openPinned(dir, item.name, item.id)
	if err != nil {
		return errChanged{what: fmt.Sprintf("blackhole item %q changed (%v)", item.name, err)}
	}
	defer func() { _ = sub.Close() }()
	// The whole tree is checked before anything of it is deleted, so a
	// change made before the removal started deletes nothing; the deleting
	// pass checks each folder again.
	for _, remove := range []bool{false, true} {
		r := treeRemover{dev: uint64(st.Dev), tree: it.tree, remove: remove} //nolint:gosec,unconvert // Dev is int32 on macOS, never negative
		if err := r.removeContents(sub); err != nil {
			return err
		}
	}
	return unix.Unlinkat(int(dir.Fd()), item.name, unix.AT_REMOVEDIR)
}

// treeRemover removes the contents of an inspected item's folder.
type treeRemover struct {
	dev     uint64
	tree    map[string]bool
	remove  bool
	deleted bool
}

func (r *treeRemover) removeContents(dir *os.File) error {
	// Each pass lists the folder from its start.
	if _, err := dir.Seek(0, io.SeekStart); err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	fd := int(dir.Fd())
	for _, e := range entries {
		name := e.Name()
		var st unix.Stat_t
		if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			if !r.remove {
				continue
			}
			if err := unix.Unlinkat(fd, name, 0); err != nil {
				return err
			}
			r.deleted = true
			continue
		}
		id := statID(&st)
		if uint64(st.Dev) != r.dev { //nolint:gosec,unconvert // Dev is int32 on macOS, never negative
			return r.refuse(fmt.Sprintf("folder %q in the blackhole item is a mount", name))
		}
		if !r.tree[id] {
			return r.refuse(fmt.Sprintf("folder %q in the blackhole item appeared", name))
		}
		sub, err := openPinned(dir, name, id)
		if err != nil {
			return r.refuse(fmt.Sprintf("folder %q in the blackhole item changed (%v)", name, err))
		}
		err = r.removeContents(sub)
		_ = sub.Close()
		if err != nil {
			return err
		}
		if !r.remove {
			continue
		}
		if err := unix.Unlinkat(fd, name, unix.AT_REMOVEDIR); err != nil {
			return err
		}
		r.deleted = true
	}
	return nil
}

func (r *treeRemover) refuse(what string) error {
	return errChanged{what: what, deleted: r.deleted}
}

// openPinned opens the folder name of dir without following a link, and
// refuses one whose identity is not id.
func openPinned(dir *os.File, name, id string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), dir.Name()+"/"+name)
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
