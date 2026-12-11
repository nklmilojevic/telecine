package scheduler

import "os"

func sidecarSourceSysID(path string, _ os.FileInfo) string {
	return windowsFileIdentity(path, true)
}
