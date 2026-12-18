package radarrimport

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
)

// ReadSnapshot reads the Radarr source opts names: a backup, a database or
// a live instance.
func ReadSnapshot(ctx context.Context, opts Options) (Snapshot, error) {
	return readSnapshot(ctx, opts)
}

// MissingFiles lists the movie files snap catalogs that are not on disk
// below its root folders, as a migration of snap would skip them. Like the
// migration, it counts only the files of movies it adds: those with a TMDB
// id and a quality profile, which comes from snap or, when snap names none,
// from the destination, which destHasProfile reports on and is asked only
// then. It writes nothing; the migration checks the files again as it
// applies.
func MissingFiles(snap Snapshot, destHasProfile func() (bool, error)) ([]migrationfiles.MissingFile, error) {
	profiled, err := hasProfile(snap.QualityProfiles, destHasProfile)
	if err != nil {
		return nil, err
	}
	roots := make([]string, 0, len(snap.RootFolders))
	for _, rf := range snap.RootFolders {
		roots = append(roots, rf.Path)
	}
	movies := make(map[int64]int, len(snap.Movies))
	for i, m := range snap.Movies {
		if profiled && m.TMDBID > 0 {
			movies[m.ID] = i
		}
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
			missing = append(missing, migrationfiles.MissingFile{
				Title: snap.Movies[i].Title, Path: fullPath, Cause: cause,
				SourceParentID: mf.MovieID, SourceFileID: mf.ID,
			})
		}
	}
	return missing, nil
}

// hasProfile reports whether a migration of profiles gives each movie a
// quality profile: any of them with a name, or else one the destination
// has. Without one it adds no movie.
func hasProfile(profiles []domain.QualityProfile, destHasProfile func() (bool, error)) (bool, error) {
	for _, qp := range profiles {
		if strings.TrimSpace(qp.Name) != "" {
			return true, nil
		}
	}
	if destHasProfile == nil {
		return false, nil
	}
	return destHasProfile()
}
