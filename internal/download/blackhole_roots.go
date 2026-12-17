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
// path shows of it. An item tree that cannot
// be inspected is refused; the rest of the watch folder is not the
// removal's.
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
	watchForms, err := resolvedForms(watch)
	if err != nil {
		return uninspected{fmt.Sprintf("blackhole watch folder %q", watch), err}
	}
	tree, holders, err := itemFolderIdentities(watch, strings.TrimSpace(downloadID))
	if err != nil {
		return uninspected{fmt.Sprintf("blackhole item %q in watch folder %q", downloadID, watch), err}
	}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		rootForms, err := resolvedForms(root)
		if err != nil {
			return uninspected{fmt.Sprintf("library root %q", root), err}
		}
		if overlaps(watchForms, rootForms) || reachesInto(rootForms, tree) || isOneOf(rootForms, holders) {
			return fmt.Errorf("%w: %w: blackhole watch folder %q overlaps library root %q; its items are not removed", ErrInvalidConfig, ErrWatchFolderInLibrary, watch, root)
		}
	}
	return nil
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

// itemFolderIdentities are the identities on disk of every folder in the
// tree that removing the item id deletes, found as RemoveItem finds it, and
// of the folders between it and the watch folder (its category), which
// hold it. A watch folder that does not exist yet, or holds no such item,
// has none.
func itemFolderIdentities(watch, id string) (tree, holders map[string]bool, _ error) {
	tree, holders = map[string]bool{}, map[string]bool{}
	if id == "" {
		return tree, holders, nil
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(watch))
	if errors.Is(err, fs.ErrNotExist) {
		return tree, holders, nil
	}
	if err != nil {
		return nil, nil, err
	}
	target, err := removalTarget(resolved, id)
	if err != nil || target == "" {
		return tree, holders, err
	}
	for p := filepath.Dir(target); within(p, resolved) && p != resolved; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return nil, nil, err
		}
		if id := identity(info); id != "" {
			holders[id] = true
		}
	}
	err = filepath.WalkDir(target, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if id := identity(info); id != "" {
			tree[id] = true
		}
		return nil
	})
	return tree, holders, err
}

// isOneOf reports whether a library path is on disk one of the folders
// that hold a removed item: removing the item deletes files it shows.
func isOneOf(forms []string, holders map[string]bool) bool {
	for _, f := range forms {
		if info, err := statPath(filepath.Clean(f)); err == nil && holders[identity(info)] {
			return true
		}
	}
	return false
}

// reachesInto reports whether a library path, or a folder holding it, is
// on disk one of the folders a watch folder's removals reach.
func reachesInto(forms []string, tree map[string]bool) bool {
	for _, f := range forms {
		for p := filepath.Clean(f); ; p = filepath.Dir(p) {
			if info, err := statPath(p); err == nil && tree[identity(info)] {
				return true
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	return false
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
func overlaps(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if within(x, y) || within(y, x) || withinOnDisk(x, y) || withinOnDisk(y, x) {
				return true
			}
		}
	}
	return false
}

// resolvedForms are p made absolute and cleaned and, when it exists, with
// symlinks resolved.
func resolvedForms(p string) ([]string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	out := []string{abs}
	if r, err := filepath.EvalSymlinks(abs); err == nil && r != abs {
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
func withinOnDisk(path, dir string) bool {
	d, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		if info, err := os.Stat(p); err == nil && os.SameFile(info, d) {
			return true
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}
