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
// betweenRemovalPasses between that pass and the item's move into the
// private folder, beforeStaging just before that move and each later move
// of an entry of the item to the private folder's top, and afterStaging
// just after the item's, before it is checked there.
var (
	afterRemovalChecked  = func() {}
	betweenRemovalPasses = func() {}
	beforeStaging        = func(string) {}
	afterStaging         = func(string) {}
	// beforeUnlink runs before each entry of the item is unlinked inside
	// the private folder, with its path where it was.
	beforeUnlink = func(string) {}
	// afterGraveMade runs between making the private folder and opening
	// it.
	afterGraveMade = func(string) {}
	// mountBoundary reports whether the folder name of the folder dirfd is
	// a mount point, or on another mount than that folder.
	mountBoundary = systemMountBoundary
	// openHeld opens an entry to hold it (openEntry).
	openHeld = openEntry
	// renameExcl moves an entry without replacing one at its new name
	// (renameNoReplace); openDirAt opens a folder relative to another.
	renameExcl = renameNoReplace
	openDirAt  = unix.Openat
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
	case errors.Is(err, errNoDescriptors) && !errors.Is(err, errPartlyRemoved):
		// Nothing was deleted yet.
		return NothingRemoved(c.scrubber.wrapErr(ErrRequestFailed, "remove blackhole item", err))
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
// folder a downloader may change at any moment, holding open at once only
// the item and one folder per level of it, however many entries it has.
//
// The watch folder and each folder on the way to the item are opened
// without following a link, and refused unless each is the folder
// inspected. A first pass then checks the whole item where it lies against
// the inspection, deleting nothing: an entry added, removed, replaced or
// written to since (by identity, modification time and, for a file, size),
// a mount at or in the item (a bind mount of the same filesystem too, on
// Linux), an entry the service may not move or delete (a folder it may not
// write, another user's entry in a sticky folder) refuses the removal.
//
// The item itself is then held open and moved, by a rename relative to its
// open folder, into a private folder made for the removal beside it (on
// the item's own filesystem, since no mount is crossed), and checked there
// against what is held. Identity is a device and inode number, which a
// filesystem may give a new entry once the old one's is freed (ext4 does so
// at once); on a local filesystem an open entry's inode is never freed, so
// while the item is held no other entry can have its identity. A name can
// be replaced between a check of it and an unlink of it, so the item is
// never unlinked where it lies: one that is not the entry held is moved
// back, never over whatever took its name meanwhile, or, its name taken,
// kept in the private folder, whose path the error names.
//
// Inside the private folder, which only the service may enter, no other
// account reaches any entry of the item by path. The whole item is checked
// against the inspection once more there, and then deleted from the bottom
// up. A process holding a handle into the item from before can still
// change it, moving entries out or others in, so no entry is deleted where
// it lies: each is checked, moved to the top of the private folder, beyond
// any such handle, checked again there, and only then deleted, a folder
// after it is emptied the same way (deleteContents). An entry not recorded,
// or one that is not the entry inspected, is never deleted; what is left
// of the item goes back where it was, or is kept in the private folder, as
// above.
//
// What this does not cover: a process running as the service's own user,
// or root, which mode bits do not keep out; and an entry replaced at its
// name, in a moment between its check and its move, by one given the freed
// identity in the same clock tick, with the same size, which nothing on
// disk tells apart. On a network filesystem the identity is the server's,
// which an open handle does not reserve against another host, so there
// size and time tell a file apart too.
//
// A crash leaves what was not yet deleted of the item in the private
// folder (named .telecine-removing-*, which the listing skips and telecine
// doctor reports), side by side at its top: the item, each folder being
// emptied on the way down, and the entry being checked, under their own
// names or, where those clashed, numbered ones (.telecine-entry-N).
func removePinned(it removedItem) error {
	fd, err := unix.Open(it.watch, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if nerr := outOfDescriptors(err, fmt.Sprintf("opening %q", it.watch)); nerr != nil {
		return nerr
	}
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
		if nerr := outOfDescriptors(err, fmt.Sprintf("opening %q", e.name)); nerr != nil {
			return nerr
		}
		if err != nil {
			return errChanged{what: fmt.Sprintf("folder %q holding the blackhole item changed (%v)", e.name, err)}
		}
		_ = dir.Close()
		dir = next
	}
	name := it.path[last].name
	path := filepath.Join(dir.Name(), name)
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return errItemGone
	} else if err != nil {
		return errChanged{what: fmt.Sprintf("blackhole item %q could not be looked at (%v)", name, err)}
	}
	r := &treeRemover{listing: it.listing}
	if err := unix.Faccessat(int(dir.Fd()), ".", unix.W_OK, unix.AT_EACCESS); err != nil {
		return r.refuse(fmt.Sprintf("folder %q holding the blackhole item cannot be changed (%v)", dir.Name(), err))
	}
	if err := r.check(dir, name, it.root); err != nil {
		return err
	}
	held, err := r.hold(dir, name, it.root)
	if err != nil {
		return err
	}
	defer func() {
		if held != nil {
			_ = held.Close()
		}
	}()
	betweenRemovalPasses()
	if err := r.openGrave(dir); err != nil {
		return err
	}
	err = r.removeHeld(dir, name, path, it.root, held, func() { _ = held.Close(); held = nil })
	if len(r.kept) > 0 {
		// Nothing kept in the private folder goes unreported.
		err = errors.Join(err, fmt.Errorf("kept in the private folder: %s", strings.Join(r.kept, ", ")))
	}
	return errors.Join(err, r.closeGrave(dir))
}

// removeHeld moves the item name of dir, held open as held, into the
// private folder, checks it there, and deletes it; release closes held
// before the item's own unlink.
func (r *treeRemover) removeHeld(dir *os.File, name, path string, fp fingerprint, held *os.File, release func()) error {
	beforeStaging(name)
	// The private folder is new and holds nothing: the item's own name is
	// free in it.
	staged := name
	err := renameExcl(int(dir.Fd()), name, int(r.grave.Fd()), staged)
	if errors.Is(err, errors.ErrUnsupported) {
		err = unix.Renameat(int(dir.Fd()), name, int(r.grave.Fd()), staged)
	}
	if err != nil {
		var left unix.Stat_t
		if errors.Is(err, unix.ENOENT) && errors.Is(unix.Fstatat(int(dir.Fd()), name, &left, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) {
			return errItemGone
		}
		// The item is still there: the move failed for another reason,
		// the private folder being removed meanwhile among them.
		return r.refuse(fmt.Sprintf("%q could not be moved aside to be deleted (%v)", path, err))
	}
	afterStaging(name)
	var st unix.Stat_t
	if err := unix.Fstatat(int(r.grave.Fd()), staged, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || !isHeld(held, fp, &st) {
		// Not the entry held: something took its name since.
		return r.putBack(dir, name, staged, "was replaced after it was checked")
	}
	if fp.dir {
		err := r.checkContents(held, fp.id, path)
		if err == nil {
			err = r.deleteContents(held, fp.id, path)
		}
		if err != nil {
			// What is left of the item goes back where it was, or, its
			// name taken, stays in the private folder, which the error
			// names.
			if kept, merr := r.moveBack(dir, name, staged); merr != nil {
				return fmt.Errorf("%w; what is left of %q is kept at %q (%v)", err, path, kept, merr)
			}
			return err
		}
	}
	// Released before the unlink: a file still open when it is unlinked
	// on NFS is renamed to a .nfs name in its folder rather than deleted.
	release()
	flags := 0
	if fp.dir {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(int(r.grave.Fd()), staged, flags); err != nil {
		// A folder something was added to through a handle held from
		// before, or an item that cannot be deleted: it goes back.
		return r.putBack(dir, name, staged, fmt.Sprintf("could not be deleted (%v)", err))
	}
	r.deleted = true
	return nil
}

// isHeld reports whether st, the stat result of an entry, is the entry held
// open as held and inspected as fp: its identity, which no other entry can
// have while it is held, and, for anything but a folder, the size and
// modification time inspected, so one written to since is not. A folder's
// own time changes as it is moved.
func isHeld(held *os.File, fp fingerprint, st *unix.Stat_t) bool {
	if held == nil || samePinned(held, statID(st)) != nil {
		return false
	}
	got := fingerprintOfStat(st)
	if fp.dir {
		return got.dir
	}
	return got == fp
}

// treeRemover checks and deletes an inspected item's tree.
type treeRemover struct {
	// listing is the inspection's record of every folder of the tree.
	listing map[string]map[string]fingerprint
	// grave is the private folder the item, and each entry of it in turn,
	// is moved into to be checked and deleted, graveName its name in the
	// folder holding the item, and staged how many entries were staged
	// under a numbered name.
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
	if nerr := r.outOfDescriptors(err, fmt.Sprintf("telling whether %q is a mount", name)); nerr != nil {
		return nerr
	}
	if err != nil {
		return r.refuse(fmt.Sprintf("whether %q in the blackhole item is a mount could not be told (%v)", name, err))
	}
	if mount {
		return errChanged{what: fmt.Sprintf("%q in the blackhole item is a mount", filepath.Join(dir.Name(), name)), deleted: r.deleted, mount: true}
	}
	return nil
}

// check checks the entry name of dir against what the inspection recorded
// of it, fp, and for a folder everything in it, opening one folder at a
// time. It deletes nothing.
func (r *treeRemover) check(dir *os.File, name string, fp fingerprint) error {
	path := filepath.Join(dir.Name(), name)
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return r.refuse(fmt.Sprintf("%q in the blackhole item could not be looked at (%v)", path, err))
	}
	if fingerprintOfStat(&st) != fp {
		return r.refuse(fmt.Sprintf("%q in the blackhole item is not the entry inspected", path))
	}
	if err := r.checkSticky(dir, path, &st); err != nil {
		return err
	}
	if !fp.dir {
		return nil
	}
	if err := r.checkMount(dir, name); err != nil {
		return err
	}
	// Moving a folder to another folder rewrites its "..": the service
	// must be able to write it, as it must to delete what it holds.
	if err := unix.Faccessat(int(dir.Fd()), name, unix.W_OK, unix.AT_EACCESS); err != nil {
		return r.refuse(fmt.Sprintf("folder %q in the blackhole item cannot be changed (%v)", path, err))
	}
	sub, err := r.openFolder(dir, name, fp.id, path)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Close() }()
	return r.checkContents(sub, fp.id, path)
}

// checkContents checks the open folder dir, inspected as id, at path: it
// holds exactly the entries the inspection recorded, each as recorded.
func (r *treeRemover) checkContents(dir *os.File, id, path string) error {
	names, err := r.listFolder(dir, path)
	if err != nil {
		return err
	}
	recorded := r.listing[id]
	for _, n := range names {
		if _, ok := recorded[n]; !ok {
			return r.refuse(fmt.Sprintf("%q appeared in the blackhole item after it was checked and is kept", filepath.Join(path, n)))
		}
	}
	if len(names) != len(recorded) {
		return r.refuse(fmt.Sprintf("folder %q in the blackhole item changed", path))
	}
	for _, n := range names {
		if err := r.check(dir, n, recorded[n]); err != nil {
			return err
		}
	}
	return nil
}

// deleteContents deletes, from the bottom up, what the inspection recorded
// in the open folder dir, inspected as id, at path, the item being inside
// the private folder. A process holding a handle into the item from before
// can still change it, so no entry is deleted where it lies: each is
// checked as inspected, moved to the top of the private folder, beyond any
// such handle, checked again there, and only then deleted, a folder after
// it is emptied the same way. One that is not the entry inspected goes
// back where it was, or is kept and reported. An entry not recorded is
// never deleted, and stops the removal.
func (r *treeRemover) deleteContents(dir *os.File, id, path string) error {
	names, err := r.listFolder(dir, path)
	if err != nil {
		return err
	}
	recorded := r.listing[id]
	for _, n := range names {
		if _, ok := recorded[n]; !ok {
			return r.refuse(fmt.Sprintf("%q appeared in the blackhole item after it was checked and is kept", filepath.Join(path, n)))
		}
	}
	for _, n := range names {
		if err := r.deleteEntry(dir, n, recorded[n], filepath.Join(path, n)); err != nil {
			return err
		}
	}
	return nil
}

// deleteEntry deletes the entry name of dir, inspected as fp, at path, as
// deleteContents describes.
func (r *treeRemover) deleteEntry(dir *os.File, name string, fp fingerprint, path string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		// Deleted, or moved out, by someone else: nothing to delete.
		return nil
	} else if err != nil || fingerprintOfStat(&st) != fp {
		return r.refuse(fmt.Sprintf("%q in the blackhole item changed after it was checked", path))
	}
	beforeStaging(name)
	staged, err := r.stageAside(dir, name)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return r.refuse(fmt.Sprintf("%q could not be moved aside to be deleted (%v)", path, err))
	}
	if err := unix.Fstatat(int(r.grave.Fd()), staged, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameEntry(fp, &st) {
		return r.putBack(dir, name, staged, "was replaced after it was checked")
	}
	if fp.dir {
		sub, err := r.openFolder(r.grave, staged, fp.id, path)
		if err == nil {
			err = r.deleteContents(sub, fp.id, path)
			_ = sub.Close()
		}
		if err != nil {
			if kept, merr := r.moveBack(dir, name, staged); merr != nil {
				return fmt.Errorf("%w; what is left of %q is kept at %q (%v)", err, path, kept, merr)
			}
			return err
		}
	}
	flags := 0
	if fp.dir {
		flags = unix.AT_REMOVEDIR
	}
	beforeUnlink(path)
	if err := unix.Unlinkat(int(r.grave.Fd()), staged, flags); err != nil {
		return r.putBack(dir, name, staged, fmt.Sprintf("could not be deleted (%v)", err))
	}
	r.deleted = true
	return nil
}

// sameEntry reports whether st, the stat result of an entry moved into the
// private folder, is the entry inspected as fp: its identity and kind, and
// for anything but a folder its size and modification time. A folder's
// own time may change as it is moved.
func sameEntry(fp fingerprint, st *unix.Stat_t) bool {
	got := fingerprintOfStat(st)
	if fp.dir {
		return got.dir && got.id == fp.id
	}
	return got == fp
}

// stageAside moves the entry name of dir to the top of the private folder
// under a name free there, its own or a short numbered one of the
// removal's (.telecine-entry-N, never longer than a name allowed beside
// it), and returns that name. Only the service writes the private folder,
// so on a filesystem without a no-replace rename a name found free stays
// free.
func (r *treeRemover) stageAside(dir *os.File, name string) (string, error) {
	staged := name
	for tries := 0; ; tries++ {
		err := renameExcl(int(dir.Fd()), name, int(r.grave.Fd()), staged)
		if errors.Is(err, errors.ErrUnsupported) {
			var st unix.Stat_t
			if serr := unix.Fstatat(int(r.grave.Fd()), staged, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(serr, unix.ENOENT) {
				err = unix.Renameat(int(dir.Fd()), name, int(r.grave.Fd()), staged)
			} else {
				err = unix.EEXIST
			}
		}
		if !errors.Is(err, unix.EEXIST) || tries >= 1000 {
			return staged, err
		}
		staged = fmt.Sprintf(".telecine-entry-%d", r.staged)
		r.staged++
	}
}

// openFolder opens the folder name of dir, at path, without following a
// link, refusing one that is not the folder inspected as id.
func (r *treeRemover) openFolder(dir *os.File, name, id, path string) (*os.File, error) {
	sub, err := openPinned(dir, name, id)
	if nerr := r.outOfDescriptors(err, fmt.Sprintf("opening %q", path)); nerr != nil {
		return nil, nerr
	}
	if err != nil {
		return nil, r.refuse(fmt.Sprintf("folder %q in the blackhole item changed (%v)", path, err))
	}
	return sub, nil
}

// listFolder lists the open folder dir, at path.
func (r *treeRemover) listFolder(dir *os.File, path string) ([]string, error) {
	names, err := readNames(dir)
	if nerr := r.outOfDescriptors(err, fmt.Sprintf("reading %q", path)); nerr != nil {
		return nil, nerr
	}
	if err != nil {
		return nil, r.refuse(fmt.Sprintf("folder %q could not be read (%v)", path, err))
	}
	return names, nil
}

// hold opens the item name of dir, inspected as fp, and keeps it open: the
// entry opened is checked in full, so one made at the name in between with
// a freed identity differs in time or size.
func (r *treeRemover) hold(dir *os.File, name string, fp fingerprint) (*os.File, error) {
	path := filepath.Join(dir.Name(), name)
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, r.refuse(fmt.Sprintf("blackhole item %q could not be looked at (%v)", path, err))
	}
	if fingerprintOfStat(&st) != fp {
		return nil, r.refuse(fmt.Sprintf("blackhole item %q is not the entry inspected", path))
	}
	f, err := openHeld(dir, name, &st)
	if nerr := outOfDescriptors(err, fmt.Sprintf("holding %q open", path)); nerr != nil {
		return nil, nerr
	}
	if err != nil {
		return nil, r.refuse(fmt.Sprintf("blackhole item %q could not be opened (%v)", path, err))
	}
	var now unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &now); err != nil || fingerprintOfStat(&now) != fp {
		_ = f.Close()
		return nil, r.refuse(fmt.Sprintf("blackhole item %q changed as it was opened", path))
	}
	return f, nil
}

// errNoDescriptors is a removal that ran out of file descriptors, before
// deleting anything.
var errNoDescriptors = errors.New("out of file descriptors")

// outOfDescriptors is err, for what, as errNoDescriptors when the process
// or the system ran out of file descriptors, nil otherwise.
func outOfDescriptors(err error, what string) error {
	if errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE) {
		return fmt.Errorf("%w: %s: %w", errNoDescriptors, what, err)
	}
	return nil
}

// outOfDescriptors is outOfDescriptors for a removal that may already have
// deleted part of the item: then the removal was cut short, which says so.
func (r *treeRemover) outOfDescriptors(err error, what string) error {
	nerr := outOfDescriptors(err, what)
	if nerr != nil && r.deleted {
		return fmt.Errorf("%w: %w", errPartlyRemoved, nerr)
	}
	return nerr
}

// checkSticky refuses an entry, st, of the folder dir that the service
// could not move or delete out of it: in a sticky folder (as /tmp is), only
// the entry's owner, the folder's owner or root may.
func (r *treeRemover) checkSticky(dir *os.File, path string, st *unix.Stat_t) error {
	var d unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &d); err != nil {
		return r.refuse(fmt.Sprintf("folder %q could not be looked at (%v)", dir.Name(), err))
	}
	euid := unix.Geteuid()
	if d.Mode&unix.S_ISVTX == 0 || euid == 0 || int(st.Uid) == euid || int(d.Uid) == euid {
		return nil
	}
	return r.refuse(fmt.Sprintf("%q is another user's, in a sticky folder the service may not move it out of", path))
}

// openEntry opens the entry name of dir, whose stat result st is, to hold
// it: a folder for reading, anything else without following a link and
// without blocking (pinFlags).
func openEntry(dir *os.File, name string, st *unix.Stat_t) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		var err error
		if flags, err = pinFlags(st.Mode); err != nil {
			return nil, err
		}
	}
	fd, err := unix.Openat(int(dir.Fd()), name, flags, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name)), nil
}

// putBack moves the entry staged back to name in dir, never over an entry
// now there; one whose name is taken stays in the private folder.
func (r *treeRemover) putBack(dir *os.File, name, staged, why string) error {
	path := filepath.Join(dir.Name(), name)
	if kept, err := r.moveBack(dir, name, staged); err != nil {
		return r.refuse(fmt.Sprintf("%q %s; it is kept at %q (%v)", path, why, kept, err))
	}
	return r.refuse(fmt.Sprintf("%q %s; it is left in place", path, why))
}

// moveBack moves the entry staged back to name in dir, never over an entry
// now there. One it cannot move back so is kept in the private folder, at
// the path it returns: on a filesystem without a no-replace rename, a
// folder (which has no link) too, since a plain rename would replace an
// empty folder made at its name meanwhile.
func (r *treeRemover) moveBack(dir *os.File, name, staged string) (string, error) {
	err := renameExcl(int(r.grave.Fd()), staged, int(dir.Fd()), name)
	if errors.Is(err, errors.ErrUnsupported) {
		// Anything but a folder goes back by a link, which never replaces
		// an entry, and the staged name is unlinked once it is there.
		var st unix.Stat_t
		if serr := unix.Fstatat(int(r.grave.Fd()), staged, &st, unix.AT_SYMLINK_NOFOLLOW); serr == nil && st.Mode&unix.S_IFMT != unix.S_IFDIR {
			if err = unix.Linkat(int(r.grave.Fd()), staged, int(dir.Fd()), name, 0); err == nil {
				_ = unix.Unlinkat(int(r.grave.Fd()), staged, 0)
			}
		}
	}
	if err != nil {
		kept := filepath.Join(r.grave.Name(), staged)
		r.kept = append(r.kept, kept)
		return kept, err
	}
	return "", nil
}

// openGrave makes the private folder entries are moved into, in the folder
// dir holding the item, and refuses one that, once opened, is not an empty
// folder the service owns that no one else may enter.
func (r *treeRemover) openGrave(dir *os.File) error {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return r.refuse(fmt.Sprintf("no name for a private folder (%v)", err))
	}
	r.graveName = ".telecine-removing-" + hex.EncodeToString(b[:])
	path := filepath.Join(dir.Name(), r.graveName)
	if err := unix.Mkdirat(int(dir.Fd()), r.graveName, 0o700); err != nil {
		return r.refuse(fmt.Sprintf("private folder %q could not be made (%v)", path, err))
	}
	afterGraveMade(path)
	fd, err := openDirAt(int(dir.Fd()), r.graveName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if nerr := outOfDescriptors(err, fmt.Sprintf("opening %q", path)); nerr != nil {
		// The folder just made goes: it holds nothing.
		_ = unix.Unlinkat(int(dir.Fd()), r.graveName, unix.AT_REMOVEDIR)
		return nerr
	}
	if err != nil {
		return r.refuse(fmt.Sprintf("private folder %q could not be opened (%v)", path, err))
	}
	grave := os.NewFile(uintptr(fd), path)
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	switch {
	case err != nil:
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		err = errors.New("not a folder")
	case int(st.Uid) != unix.Geteuid():
		err = fmt.Errorf("owned by user %d", st.Uid)
	case st.Mode&0o077 != 0:
		err = fmt.Errorf("mode %o lets others in", st.Mode&0o7777)
	}
	if err == nil {
		var names []string
		if names, err = readNames(grave); err == nil && len(names) > 0 {
			err = fmt.Errorf("holds %q", names[0])
		}
	}
	if err != nil {
		_ = grave.Close()
		// Not the folder made: whatever it is stays.
		return r.refuse(fmt.Sprintf("private folder %q is not the service's own (%v)", path, err))
	}
	r.grave = grave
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
	fd, err := openDirAt(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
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

// samePinned refuses an open entry whose identity is not id.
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
	mtime := time.Unix(st.Mtim.Unix()).UnixNano()
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return fingerprint{id: statID(st), dir: true, mtime: mtime}
	}
	return fingerprint{id: statID(st), size: st.Size, mtime: mtime}
}
