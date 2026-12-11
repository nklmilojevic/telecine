package importer

import (
	"os"
)

// BackupPathForRow exposes backupPathForDestRow to package importer_test.
func BackupPathForRow(dst string, rowID int64) string {
	return backupPathForDestRow(dst, rowID)
}

// SetReadDirForBackupsHook replaces the directory reader used by recovery backup scanning
// and returns a restore function.
func SetReadDirForBackupsHook(fn func(string) ([]os.DirEntry, error)) func() {
	prev := readDirForBackups
	if fn != nil {
		readDirForBackups = fn
	} else {
		readDirForBackups = os.ReadDir
	}
	return func() {
		readDirForBackups = prev
	}
}
