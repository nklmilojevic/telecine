//go:build unix

package scheduler

import (
	"fmt"
	"os"
	"syscall"
)

func statSysID(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}

func sidecarSourceSysID(_ string, info os.FileInfo) string {
	return statSysID(info)
}
