package importer

import (
	"context"

	"github.com/nklmilojevic/telecine/internal/store"
)

// BackupPathForRow exposes backupPathForDestRow to package importer_test.
func BackupPathForRow(dst string, rowID int64) string {
	return backupPathForDestRow(dst, rowID)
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
