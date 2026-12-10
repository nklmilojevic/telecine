package importer

import (
	"context"
	"os"

	"github.com/nklmilojevic/telecine/internal/store"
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

// WaitForMovieLockContention blocks until at least one caller is queued waiting on movieID's lock.
func WaitForMovieLockContention(ctx context.Context, st *store.Store, movieID int64) error {
	return sharedMediaLocks.waitForContention(ctx, mediaLockKey{
		storeScope: storeLockScope(st),
		kind:       mediaLockKindMovie,
		id:         movieID,
	})
}

// WaitForSeriesLockContention blocks until at least one caller is queued waiting on seriesID's lock.
func WaitForSeriesLockContention(ctx context.Context, st *store.Store, seriesID int64) error {
	return sharedMediaLocks.waitForContention(ctx, mediaLockKey{
		storeScope: storeLockScope(st),
		kind:       mediaLockKindSeries,
		id:         seriesID,
	})
}

// StoreLockScopeForTest exposes storeLockScope to package importer_test.
func StoreLockScopeForTest(st *store.Store) string {
	return storeLockScope(st)
}
