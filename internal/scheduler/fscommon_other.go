//go:build !unix && !windows

package scheduler

import "os"

func statSysID(_ os.FileInfo) string {
	return ""
}

func sidecarSourceSysID(_ string, info os.FileInfo) string {
	return statSysID(info)
}
