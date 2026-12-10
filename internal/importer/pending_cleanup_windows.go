//go:build windows

package importer

import (
	"fmt"
	"os"
	"syscall"
)

func statPathSysID(path string, info os.FileInfo) string {
	if path == "" || info == nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()
	var bhfi syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &bhfi); err != nil {
		return ""
	}
	if bhfi.VolumeSerialNumber == 0 && bhfi.FileIndexHigh == 0 && bhfi.FileIndexLow == 0 {
		return ""
	}
	return fmt.Sprintf("win:%x:%x:%x", bhfi.VolumeSerialNumber, bhfi.FileIndexHigh, bhfi.FileIndexLow)
}
