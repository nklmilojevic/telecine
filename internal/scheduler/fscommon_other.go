//go:build !unix

package scheduler

import "os"

func statSysID(_ os.FileInfo) string {
	return ""
}
