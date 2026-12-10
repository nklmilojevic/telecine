//go:build windows

package scheduler

import (
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsFileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

func scanTargetFileIdentity(targetPath string) string {
	return windowsFileIdentity(targetPath, false)
}

func windowsFileIdentity(targetPath string, nonReparseLeaf bool) string {
	if targetPath == "" {
		return ""
	}
	pathPtr, err := windows.UTF16PtrFromString(windowsExtendedPath(targetPath))
	if err != nil {
		return ""
	}
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if nonReparseLeaf {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(
		pathPtr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		flags,
		0,
	)
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(h) }()

	var info windows.ByHandleFileInformation
	if nonReparseLeaf {
		if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
			info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
			return ""
		}
	}

	var idInfo windowsFileIDInfo
	if err := windows.GetFileInformationByHandleEx(
		h,
		windows.FileIdInfo,
		(*byte)(unsafe.Pointer(&idInfo)),
		uint32(unsafe.Sizeof(idInfo)),
	); err == nil && (!nonReparseLeaf || idInfo.FileID != ([16]byte{})) {
		return fmt.Sprintf("win128:%016x:%x", idInfo.VolumeSerialNumber, idInfo.FileID)
	}

	if !nonReparseLeaf {
		if err := windows.GetFileInformationByHandle(h, &info); err != nil {
			return ""
		}
	}
	if nonReparseLeaf && info.FileIndexHigh == 0 && info.FileIndexLow == 0 {
		return ""
	}
	return fmt.Sprintf("win:%d:%d:%d", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
}

func windowsExtendedPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if strings.HasPrefix(abs, `\\?\`) || strings.HasPrefix(abs, `\\.\`) || strings.HasPrefix(abs, `\??\`) {
		return abs
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}
