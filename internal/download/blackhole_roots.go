package download

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// CheckRemovalOutsideRoots refuses a removal from a client whose own files
// could be library files: a blackhole whose watch folder is, holds or lies
// inside one of roots. Removing a blackhole item deletes it from the watch
// folder directly, not through the file journal. Other clients delete only
// their own data and pass.
func CheckRemovalOutsideRoots(cfg domain.DownloadClientConfig, roots []string) error {
	if cfg.Kind != domain.DownloadClientKindBlackhole {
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
	for _, w := range resolvedForms(watch) {
		for _, root := range roots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			for _, r := range resolvedForms(root) {
				if within(w, r) || within(r, w) {
					return fmt.Errorf("%w: blackhole watch folder %q overlaps library root %q; its items are not removed", ErrInvalidConfig, watch, root)
				}
			}
		}
	}
	return nil
}

// resolvedForms are p cleaned and, when it exists, with symlinks resolved.
func resolvedForms(p string) []string {
	out := []string{filepath.Clean(p)}
	if r, err := filepath.EvalSymlinks(p); err == nil && r != out[0] {
		out = append(out, r)
	}
	return out
}

// within reports whether path is dir or below it, by whole components.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}
