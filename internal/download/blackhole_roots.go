package download

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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

// CheckRemovalOutsideRoots refuses a removal from a client whose own files
// could be library files: a blackhole whose watch folder is, holds or lies
// inside one of roots. Removing a blackhole item deletes it from the watch
// folder directly, not through the file journal. Other clients delete only
// their own data and pass. Paths are compared absolute, with symlinks
// resolved, and by directory identity on disk, so a relative or
// differently cased spelling of a root is caught too.
func CheckRemovalOutsideRoots(cfg domain.DownloadClientConfig, roots []string) error {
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
		return fmt.Errorf("%w: %w: blackhole watch folder %q: %w", ErrInvalidConfig, ErrWatchFolderInLibrary, watch, err)
	}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		rootForms, err := resolvedForms(root)
		if err != nil {
			return fmt.Errorf("%w: %w: library root %q: %w", ErrInvalidConfig, ErrWatchFolderInLibrary, root, err)
		}
		if overlaps(watchForms, rootForms) {
			return fmt.Errorf("%w: %w: blackhole watch folder %q overlaps library root %q; its items are not removed", ErrInvalidConfig, ErrWatchFolderInLibrary, watch, root)
		}
	}
	return nil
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
