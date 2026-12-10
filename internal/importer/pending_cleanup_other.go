//go:build !unix && !windows

package importer

import "os"

func statPathSysID(_ string, _ os.FileInfo) string {
	return ""
}
