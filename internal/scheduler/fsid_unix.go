//go:build unix

package scheduler

import (
	"fmt"
	"os"
	"syscall"
)

func scanTargetFileIdentity(targetPath string) string {
	if targetPath == "" {
		return ""
	}
	info, err := os.Stat(targetPath)
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ""
	}
	return fmt.Sprintf("unix:%d:%d", st.Dev, st.Ino)
}
