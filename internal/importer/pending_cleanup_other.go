//go:build !unix

package importer

import "os"

func statSysID(_ os.FileInfo) string {
	return ""
}
