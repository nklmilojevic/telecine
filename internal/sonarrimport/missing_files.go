package sonarrimport

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
)

// ReadSnapshot reads the Sonarr source opts names: a backup, a database or
// a live instance. Its errors are redacted of opts.Redactor's secrets and
// the source's API key.
func ReadSnapshot(ctx context.Context, opts Options) (Snapshot, error) {
	opts.Redactor = opts.Redactor.Clone()
	opts.Redactor.AddSecrets(strings.TrimSpace(opts.FromAPIKey))
	snap, err := readSnapshot(ctx, opts)
	if err != nil {
		return Snapshot{}, redactErr(opts.Redactor, err)
	}
	return snap, nil
}

// MissingFiles lists the episode files snap catalogs that are not on disk
// below its root folders, as a migration of snap would skip them. It reads
// only the source and the filesystem; the migration checks them again as
// it applies.
func MissingFiles(snap Snapshot) []migrationfiles.MissingFile {
	roots := make([]string, 0, len(snap.RootFolders))
	for _, rf := range snap.RootFolders {
		roots = append(roots, rf.Path)
	}
	series := make(map[int64]int, len(snap.Series))
	for i, se := range snap.Series {
		series[se.ID] = i
	}
	missing := []migrationfiles.MissingFile{}
	for _, ef := range snap.EpisodeFiles {
		i, ok := series[ef.SeriesID]
		if !ok {
			continue
		}
		fullPath := cleanPath(ef.Path)
		if seriesPath := cleanPath(snap.Series[i].Path); fullPath == "" && ef.RelativePath != "" && seriesPath != "" {
			fullPath = filepath.Join(seriesPath, ef.RelativePath)
		}
		if cause := migrationfiles.Cause(fullPath, roots); cause != "" {
			missing = append(missing, migrationfiles.MissingFile{
				Title: fmt.Sprintf("%s season %d", snap.Series[i].Title, ef.SeasonNumber), Path: fullPath, Cause: cause,
			})
		}
	}
	return missing
}
