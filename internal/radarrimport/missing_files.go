package radarrimport

import (
	"context"
	"path/filepath"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
)

// ReadSnapshot reads the Radarr source opts names: a backup, a database or
// a live instance.
func ReadSnapshot(ctx context.Context, opts Options) (Snapshot, error) {
	return readSnapshot(ctx, opts)
}

// MissingFiles lists the movie files snap catalogs that are not on disk
// below its root folders, as a migration of snap would skip them. It reads
// only the source and the filesystem; the migration checks them again as
// it applies.
func MissingFiles(snap Snapshot) []migrationfiles.MissingFile {
	roots := make([]string, 0, len(snap.RootFolders))
	for _, rf := range snap.RootFolders {
		roots = append(roots, rf.Path)
	}
	movies := make(map[int64]int, len(snap.Movies))
	for i, m := range snap.Movies {
		movies[m.ID] = i
	}
	missing := []migrationfiles.MissingFile{}
	for _, mf := range snap.MovieFiles {
		i, ok := movies[mf.MovieID]
		if !ok {
			continue
		}
		fullPath := cleanPath(mf.Path)
		if moviePath := cleanPath(snap.Movies[i].Path); fullPath == "" && mf.RelativePath != "" && moviePath != "" {
			fullPath = filepath.Join(moviePath, mf.RelativePath)
		}
		if cause := migrationfiles.Cause(fullPath, roots); cause != "" {
			missing = append(missing, migrationfiles.MissingFile{Title: snap.Movies[i].Title, Path: fullPath, Cause: cause})
		}
	}
	return missing
}
