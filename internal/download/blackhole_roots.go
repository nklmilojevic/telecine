package download

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// ErrWatchFolderInLibrary is a blackhole removal refused because the
// client's watch folder could hold library files. The item stays.
var ErrWatchFolderInLibrary = errors.New("blackhole watch folder overlaps the library")

// RemovesFilesItself reports whether removing an item of the client deletes
// files Telecine can see directly, not through the client: a blackhole that
// is not read-only. A read-only one refuses every removal with ErrReadOnly
// before touching a file.
func RemovesFilesItself(cfg domain.DownloadClientConfig) bool {
	if cfg.Kind != domain.DownloadClientKindBlackhole {
		return false
	}
	s, ok := extractBlackholeSettings(cfg.Settings)
	return !ok || !s.ReadOnly
}

// CheckRemovalOutsideRoots refuses removing the item downloadID from a
// client whose own files could be library files: a blackhole whose watch
// folder is, holds or lies inside one of roots, or whose item, as
// RemoveItem would delete it, holds one. Removing a blackhole item deletes
// it from the watch folder directly, not through the file journal. Other
// clients delete only their own data and pass. Paths are compared
// absolute, with symlinks resolved, and by directory identity on disk, so
// a relative or differently cased spelling of a root is caught too, and so
// is a root mounted from a folder inside the item, or from the category
// folder holding it: removing it deletes its whole tree, whatever another
// path shows of it. Where the system says what each mount shows of its
// filesystem, the watch folder and the item are compared with the roots
// there too, so a watch folder mounted from a folder of the library is
// caught though no path or ancestor on this side shares it. An item tree,
// or a library path, that cannot be inspected is refused; the rest of the
// watch folder is not the removal's.
func CheckRemovalOutsideRoots(cfg domain.DownloadClientConfig, downloadID string, roots []string) error {
	if !RemovesFilesItself(cfg) {
		return nil
	}
	s, ok := extractBlackholeSettings(cfg.Settings)
	if !ok {
		return fmt.Errorf("%w: invalid blackhole settings", ErrInvalidConfig)
	}
	watch := strings.TrimSpace(s.WatchFolder)
	if watch == "" {
		return nil
	}
	in := &inspection{stats: map[string]statResult{}}
	_, err := in.check(watch, strings.TrimSpace(downloadID), roots)
	return err
}

// check inspects the item id of the watch folder watch, as RemoveItem
// finds it, and refuses it, as CheckRemovalOutsideRoots does, where
// removing it could reach one of roots. It returns what removing it
// deletes.
func (in *inspection) check(watch, id string, roots []string) (removedItem, error) {
	watchForms, err := in.resolvedForms(watch)
	if err != nil {
		return removedItem{}, uninspected{fmt.Sprintf("blackhole watch folder %q", watch), err}
	}
	// The item is looked for in the watch folder as it was resolved for
	// the overlap checks, never resolved again: what is pinned and deleted
	// is in the folder those checks compared with the library.
	it, err := in.item(watchForms[len(watchForms)-1], id)
	if err != nil {
		return removedItem{}, uninspected{fmt.Sprintf("blackhole item %q in watch folder %q", id, watch), err}
	}
	removed, err := in.removedOrigins(watchForms, it.target)
	if err != nil {
		return removedItem{}, uninspected{fmt.Sprintf("the mounts of blackhole watch folder %q", watch), err}
	}
	if it.target != "" {
		// A mount at or inside the item, of whatever filesystem, shows
		// files that are not the item's: the removal never deletes through
		// one. One an overmount hides is not reached from the item, and is
		// left out, as mountsBelow leaves it out; one whose place cannot be
		// told is not. The removal's own walk
		// refuses one mounted since, too.
		mounts, _ := in.mountsOnce()
		for _, m := range mounts {
			if !within(m.point, it.target) {
				continue
			}
			if top, ok := showing(mounts, m.point); !ok || top.id == m.id {
				return removedItem{}, fmt.Errorf("%w: blackhole item %q is or holds the mount %q; it is not removed", ErrWatchFolderInLibrary, it.target, m.point)
			}
		}
	}
	seen := map[string]bool{}
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		hit, err := in.reaches(watchForms, it, removed, root)
		if err != nil {
			return removedItem{}, uninspected{fmt.Sprintf("library root %q", root), err}
		}
		if hit {
			return removedItem{}, fmt.Errorf("%w: %w: blackhole watch folder %q overlaps library root %q; its items are not removed", ErrInvalidConfig, ErrWatchFolderInLibrary, watch, root)
		}
	}
	return it, nil
}

// uninspected is a removal refused because what it would delete, or a
// library path, could not be inspected: whether it reaches the library is
// unknown, so it is refused as one that does (I6), saying why.
type uninspected struct {
	what string
	err  error
}

func (e uninspected) Error() string {
	return fmt.Sprintf("%s could not be inspected for library folders, so the item is not removed: %v", e.what, e.err)
}

func (e uninspected) Unwrap() []error { return []error{ErrWatchFolderInLibrary, e.err} }

// statPath stats a library path and its parent folders on disk.
var statPath = os.Stat

// statResult is what statPath gave for a path.
type statResult struct {
	info os.FileInfo
	err  error
}

// inspection is one removal's look at the disk: each path is statted once
// however many roots ask about it. Nothing outlives the decision.
type inspection struct {
	stats    map[string]statResult
	mounts   []mountEntry
	mountErr error
	mounted  bool
}

// stat stats p, or says it does not exist; any other failure is an error,
// so a path that cannot be looked at is never taken for one that is apart.
func (in *inspection) stat(p string) (os.FileInfo, error) {
	r, ok := in.stats[p]
	if !ok {
		r.info, r.err = statPath(p)
		in.stats[p] = r
	}
	if missing(r.err) {
		return nil, nil
	}
	return r.info, r.err
}

// missing reports a path that does not exist: it, or a folder on the way
// to it, is not there.
func missing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// removedItem is what removing an item deletes: the entry of the watch
// folder (none when it holds no such item), the identities on disk of every
// folder in its tree, and of the folders between it and the watch folder
// (its category), which hold it.
type removedItem struct {
	target        string
	tree, holders map[string]bool
	// watch is the resolved watch folder and path the entries from it to
	// the target, the target's last, each with the identity on disk it was
	// inspected with: what the removal pins and deletes.
	watch, watchID string
	path           []pinnedEntry
	// root is the target as inspected, and listing every folder of its
	// tree, by identity, with each entry it held then: the removal deletes
	// these entries and nothing else.
	root    fingerprint
	listing map[string]map[string]fingerprint
	// partial is set when the item, or an entry in it, is named as one a
	// downloader is still writing (blackholePartialSuffixes).
	partial bool
}

// fingerprint is an entry as inspected: its identity on disk, whether it
// is a folder, its modification time and, for anything else, its size.
// Time and size catch a file written to again since, and an entry made
// with a freed identity in a later clock tick than the original was
// written in; they do not catch one made in the same tick, the kernel's
// clock being coarse. Only the removal's pin, held from its first pass,
// makes an identity conclusive (removePinned).
type fingerprint struct {
	id    string
	dir   bool
	size  int64
	mtime int64
}

func fingerprintOf(info os.FileInfo) fingerprint {
	if info.IsDir() {
		return fingerprint{id: identity(info), dir: true, mtime: info.ModTime().UnixNano()}
	}
	return fingerprint{id: identity(info), size: info.Size(), mtime: info.ModTime().UnixNano()}
}

// pinnedEntry is one entry on the way to a removed item, and its identity
// on disk when it was inspected.
type pinnedEntry struct {
	name, id string
}

// item finds the tree removing the item id deletes from the watch folder
// at resolved, the path its symlinks resolved to. A watch folder that does
// not exist yet, or holds no such item, has none.
func (in *inspection) item(resolved, id string) (removedItem, error) {
	it := removedItem{tree: map[string]bool{}, holders: map[string]bool{}}
	if id == "" {
		return it, nil
	}
	target, err := removalTarget(resolved, id)
	if missing(err) {
		return it, nil
	}
	if err != nil || target == "" {
		return it, err
	}
	it.target, it.watch = target, resolved
	info, err := os.Stat(resolved)
	if err != nil {
		return removedItem{}, err
	}
	it.watchID = identity(info)
	info, err = os.Lstat(target)
	if missing(err) {
		// Gone since the folder was read: there is nothing to remove.
		return removedItem{tree: map[string]bool{}, holders: map[string]bool{}}, nil
	}
	if err != nil {
		return removedItem{}, err
	}
	it.path = []pinnedEntry{{name: filepath.Base(target), id: identity(info)}}
	it.root = fingerprintOf(info)
	it.listing = map[string]map[string]fingerprint{}
	for p := filepath.Dir(target); within(p, resolved) && p != resolved; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return removedItem{}, err
		}
		if id := identity(info); id != "" {
			it.holders[id] = true
		}
		it.path = append([]pinnedEntry{{name: filepath.Base(p), id: identity(info)}}, it.path...)
	}
	it.partial = isBlackholeIgnoredEntry(filepath.Base(target))
	dirIDs := map[string]string{}
	err = filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fp := fingerprintOf(info)
		if p != target {
			if hasPartialSuffix(d.Name()) {
				it.partial = true
			}
			it.listing[dirIDs[filepath.Dir(p)]][d.Name()] = fp
		}
		if d.IsDir() {
			dirIDs[p] = fp.id
			it.listing[fp.id] = map[string]fingerprint{}
			if fp.id != "" {
				it.tree[fp.id] = true
			}
		}
		return nil
	})
	if err != nil {
		return removedItem{}, err
	}
	return it, nil
}

// reaches reports whether removing the item can delete what the library
// root shows: the watch folder overlaps it, the item's tree or a folder
// holding the item is it on disk, or their filesystems' own paths overlap.
func (in *inspection) reaches(watchForms []string, it removedItem, removed []origin, root string) (bool, error) {
	rootForms, err := in.resolvedForms(root)
	if err != nil {
		return false, err
	}
	for _, check := range []func() (bool, error){
		func() (bool, error) { return in.overlaps(watchForms, rootForms) },
		func() (bool, error) { return in.reachesInto(rootForms, it.tree) },
		func() (bool, error) { return in.isOneOf(rootForms, it.holders) },
		func() (bool, error) { return in.sharesOrigin(rootForms, removed) },
	} {
		if hit, err := check(); hit || err != nil {
			return hit, err
		}
	}
	return false, nil
}

// isOneOf reports whether a library path is on disk one of the folders
// that hold a removed item: removing the item deletes files it shows.
func (in *inspection) isOneOf(forms []string, holders map[string]bool) (bool, error) {
	if len(holders) == 0 {
		return false, nil
	}
	for _, f := range forms {
		info, err := in.stat(filepath.Clean(f))
		if err != nil {
			return false, err
		}
		if info != nil && holders[identity(info)] {
			return true, nil
		}
	}
	return false, nil
}

// reachesInto reports whether a library path, or a folder holding it, is
// on disk one of the folders a watch folder's removals reach.
func (in *inspection) reachesInto(forms []string, tree map[string]bool) (bool, error) {
	if len(tree) == 0 {
		return false, nil
	}
	for _, f := range forms {
		for p := filepath.Clean(f); ; p = filepath.Dir(p) {
			info, err := in.stat(p)
			if err != nil {
				return false, err
			}
			if info != nil && tree[identity(info)] {
				return true, nil
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	return false, nil
}

// identity is a file's device and inode, or "" where the platform gives
// none.
func identity(info os.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}

// overlaps reports whether any form of a is, holds or lies inside any form
// of b: by whole path components, or by the identity of the directories on
// disk along either path.
func (in *inspection) overlaps(a, b []string) (bool, error) {
	for _, x := range a {
		for _, y := range b {
			if within(x, y) || within(y, x) {
				return true, nil
			}
			for _, pair := range [][2]string{{x, y}, {y, x}} {
				if hit, err := in.withinOnDisk(pair[0], pair[1]); hit || err != nil {
					return hit, err
				}
			}
		}
	}
	return false, nil
}

// resolvedForms are p made absolute and cleaned and, when it exists, with
// symlinks resolved. A path that exists but cannot be resolved is an
// error: where it leads is unknown.
func (in *inspection) resolvedForms(p string) ([]string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	out := []string{abs}
	r, err := filepath.EvalSymlinks(abs)
	switch {
	case missing(err):
	case err != nil:
		return nil, err
	case r != abs:
		out = append(out, r)
	}
	return out, nil
}

// within reports whether path is dir or below it, by whole components.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// withinOnDisk reports whether the directory at dir, as it exists now, is
// path or one of its parent folders.
func (in *inspection) withinOnDisk(path, dir string) (bool, error) {
	d, err := in.stat(dir)
	if err != nil || d == nil {
		return false, err
	}
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		info, err := in.stat(p)
		if err != nil {
			return false, err
		}
		if info != nil && os.SameFile(info, d) {
			return true, nil
		}
		if filepath.Dir(p) == p {
			return false, nil
		}
	}
}
