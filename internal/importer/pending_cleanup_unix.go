//go:build unix

package importer

import (
	"fmt"
	"os"
	"syscall"
)

func statPathSysID(_ string, info os.FileInfo) string {
	if info == nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}
