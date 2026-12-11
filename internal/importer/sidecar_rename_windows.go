package importer

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func renameSidecarNoReplace(from, dest string) error {
	fromPtr, err := sidecarWindowsPathPtr(from)
	if err != nil {
		return err
	}
	destPtr, err := sidecarWindowsPathPtr(dest)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(fromPtr, destPtr, 0)
}

func sidecarWindowsPathPtr(path string) (*uint16, error) {
	path = filepath.Clean(path)
	switch {
	case strings.HasPrefix(path, `\\?\`), strings.HasPrefix(path, `\\.\`):
	case strings.HasPrefix(path, `\\`):
		path = `\\?\UNC\` + path[2:]
	case filepath.IsAbs(path):
		path = `\\?\` + path
	}
	return windows.UTF16PtrFromString(path)
}
