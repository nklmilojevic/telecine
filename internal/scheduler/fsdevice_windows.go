//go:build windows

package scheduler

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
)

const (
	winVolumeNameDOS  uint32 = 0x0
	winVolumeNameGUID uint32 = 0x1
)

func defaultSameFilesystem(srcPath, dstPath string) (bool, error) {
	srcVol, err := windowsVolumeIdentity(srcPath)
	if err != nil {
		return false, err
	}
	dstVol, err := windowsVolumeIdentity(dstPath)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(srcVol, dstVol), nil
}

func defaultSameStorageDevice(srcPath, dstPath string) (bool, error) {
	return defaultSameFilesystem(srcPath, dstPath)
}

func windowsVolumeIdentity(targetPath string) (string, error) {
	existing, _, err := resolveExistingPath(targetPath)
	if err != nil {
		return "", err
	}
	pathPtr, err := windows.UTF16PtrFromString(existing)
	if err != nil {
		return "", fmt.Errorf("encode windows path %q: %w", existing, err)
	}

	h, err := windows.CreateFile(
		pathPtr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err == nil {
		defer func() { _ = windows.CloseHandle(h) }()

		if guidPath, gerr := getFinalPathNameByHandle(h, winVolumeNameGUID); gerr == nil {
			if vol := extractWindowsVolumeIdentity(guidPath); vol != "" {
				return vol, nil
			}
		}
		if dosPath, derr := getFinalPathNameByHandle(h, winVolumeNameDOS); derr == nil {
			if vol := extractWindowsVolumeIdentity(dosPath); vol != "" {
				return vol, nil
			}
			stripped := strings.TrimPrefix(dosPath, `\\?\`)
			if vol, verr := windowsVolumeGUIDForMountPoint(stripped); verr == nil && vol != "" {
				return vol, nil
			}
		}
	}

	if vol, verr := windowsVolumeGUIDForMountPoint(existing); verr == nil && vol != "" {
		return vol, nil
	}
	return "", fmt.Errorf("windows volume metadata unavailable for %q", existing)
}

func getFinalPathNameByHandle(h windows.Handle, flags uint32) (string, error) {
	buf := make([]uint16, 260)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), flags)
		if err != nil {
			return "", err
		}
		if n == 0 {
			return "", errors.New("empty final path name")
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

func windowsVolumeGUIDForMountPoint(p string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	volPathBuf := make([]uint16, max(len(p)+2, 260))
	if err := windows.GetVolumePathName(ptr, &volPathBuf[0], uint32(len(volPathBuf))); err != nil {
		return "", err
	}
	volPath := windows.UTF16ToString(volPathBuf)
	if volPath == "" {
		return "", errors.New("empty volume mount point")
	}
	if !strings.HasSuffix(volPath, `\`) {
		volPath += `\`
	}
	volMountPtr, err := windows.UTF16PtrFromString(volPath)
	if err != nil {
		return "", err
	}
	guidBuf := make([]uint16, 128)
	if err := windows.GetVolumeNameForVolumeMountPoint(volMountPtr, &guidBuf[0], uint32(len(guidBuf))); err != nil {
		if vol := extractWindowsUNCShare(volPath); vol != "" {
			return vol, nil
		}
		return "", err
	}
	return normalizeWindowsVolumeGUID(windows.UTF16ToString(guidBuf)), nil
}
