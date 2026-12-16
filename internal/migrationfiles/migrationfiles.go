// Package migrationfiles checks, before a Radarr or Sonarr migration writes a
// file row, that the file the source catalog lists is on disk here. A row for
// a file that is not would break the "catalog matches disk" invariant, so the
// migration lists such files in its preview, needs the user's confirmation and
// then skips them: their rows are neither added nor updated, and rows
// telecine already has are kept.
package migrationfiles

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ErrUnconfirmed is returned by a migration that would skip missing files the
// user has not confirmed skipping.
var ErrUnconfirmed = errors.New("files listed in the source catalog are missing on disk")

// ErrChangedSincePreview is returned by a migration whose missing files are
// not the ones the user reviewed and confirmed skipping in the preview.
var ErrChangedSincePreview = errors.New("the files missing on disk changed since the preview")

// Fingerprint identifies a set of missing files by the source rows they
// come from and their paths, so a confirmation names the set the user
// reviewed: a source that replaced a file's row since, at the same path, is
// another set. It is never empty: an empty set has a fingerprint too.
func Fingerprint(files []MissingFile) string {
	keys := make([]string, 0, len(files))
	for _, f := range files {
		// Length-prefixed, so no path can pass for another tuple.
		keys = append(keys, fmt.Sprintf("%d:%d:%d:%s", f.SourceParentID, f.SourceFileID, len(f.Path), f.Path))
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "%d:%s", len(k), k) // a hash.Hash never fails to write
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Confirmed reports whether a migration may skip files: none are missing, or
// the user confirmed skipping them. reviewed, when set, is the Fingerprint of
// the preview the user confirmed; the files missing now must be that set.
// Without it, skip is a blanket confirmation (the CLI's --skip-missing-files).
func Confirmed(files []MissingFile, skip bool, reviewed string) error {
	switch {
	case reviewed != "" && reviewed != Fingerprint(files):
		// Also when none is missing now: the import would add the rows the
		// user agreed to skip.
		return fmt.Errorf("%w: preview the migration again", ErrChangedSincePreview)
	case len(files) != 0 && !skip:
		return Unconfirmed(files)
	}
	return nil
}

// MissingFile is a file the source catalog lists that is not on disk.
type MissingFile struct {
	Title string `json:"title"`
	Path  string `json:"path"`
	Cause string `json:"cause"`
	// SourceParentID and SourceFileID are the source catalog's movie or
	// series and file row the file comes from.
	SourceParentID int64 `json:"-"`
	SourceFileID   int64 `json:"-"`
}

// Unconfirmed is the error for missing files the user has not confirmed.
func Unconfirmed(files []MissingFile) error {
	return fmt.Errorf("%w: %d file(s); preview the migration and confirm skipping them", ErrUnconfirmed, len(files))
}

// Cause returns why path cannot be imported as a library file, or "" when it
// is a regular file. roots are the source's root folders; a path under a
// root that is itself unreachable points at an unmounted library rather than
// at a path mapping that differs.
func Cause(path string, roots []string) string {
	if path == "" {
		return "the source catalog records no path for this file"
	}
	// Lstat, as the catalog invariant does: a symlink is not a library file
	// even when it points at one.
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode().IsRegular():
		return ""
	case err == nil && info.Mode()&fs.ModeSymlink != 0:
		return "the path is a symbolic link, not a regular file"
	case err == nil:
		return "the path is not a regular file"
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("the file cannot be read: %v", err)
	}
	if root := rootOf(path, roots); root != "" {
		if _, err := os.Stat(root); err != nil {
			return fmt.Sprintf("root folder %s is not reachable: the library may not be mounted", root)
		}
		return fmt.Sprintf("not found under root folder %s: the file was removed or the path mapping differs", root)
	}
	return "not found: the path mapping between the source and telecine may differ, or the library is not mounted"
}

func rootOf(path string, roots []string) string {
	best := ""
	for _, r := range roots {
		r = filepath.Clean(r)
		if r == "." || r == "" {
			continue
		}
		if (path == r || strings.HasPrefix(path, r+string(filepath.Separator))) && len(r) > len(best) {
			best = r
		}
	}
	return best
}

// FormatText renders files for a text report, or "" when there are none.
func FormatText(files []MissingFile) string {
	if len(files) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Files missing on disk (%d; skipped: their file rows are neither added nor updated, existing rows are kept):\n", len(files))
	for _, f := range files {
		// Quoted: titles and paths come from the source catalog.
		fmt.Fprintf(&b, "  - %q: %q (%q)\n", f.Title, f.Path, f.Cause)
	}
	return b.String()
}
