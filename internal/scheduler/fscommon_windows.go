package scheduler

import "os"

func statSysID(_ os.FileInfo) string { return "" }

func sidecarSourceSysID(path string, _ os.FileInfo) string {
	return windowsFileIdentity(path, true)
}
