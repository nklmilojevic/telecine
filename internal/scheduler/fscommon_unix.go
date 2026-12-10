//go:build unix

package scheduler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// resolveExistingPath walks up from targetPath until it finds the nearest existing
// path and returns both that path and its os.FileInfo from the successful Stat call.
func resolveExistingPath(targetPath string) (string, os.FileInfo, error) {
	cleaned := filepath.Clean(strings.TrimSpace(targetPath))
	if cleaned == "" || cleaned == "." {
		return "", nil, errors.New("empty path for filesystem probe")
	}

	cur := cleaned
	for {
		info, err := os.Stat(cur)
		if err == nil {
			return cur, info, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("stat %q: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", nil, fmt.Errorf("no existing ancestor for %q", cleaned)
		}
		cur = parent
	}
}

func statSysID(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}
