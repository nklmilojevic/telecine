package crashtest

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// The backup lists two movies with files under the movie root: Present's
// file is on disk, Gone's is not.
const (
	presentFile = "Present (2001)/Present (2001).mkv"
	goneFile    = "Gone (2002)/Gone (2002).mkv"
)

func backupWithMissingFile(w *World) radarrimport.Snapshot {
	movie := func(id int64, tmdbID int, title string, year int) domain.Movie {
		return domain.Movie{
			ID: id, TMDBID: tmdbID, Title: title, Year: year, Monitored: true, QualityProfileID: 1,
			Path: filepath.Join(w.Movies, fmt.Sprintf("%s (%d)", title, year)), RootFolderPath: w.Movies,
		}
	}
	file := func(id, movieID int64, rel string) domain.MovieFile {
		return domain.MovieFile{
			ID: id, MovieID: movieID, RelativePath: filepath.Base(rel), Path: filepath.Join(w.Movies, rel), Size: 7,
			Quality:   domain.QualityModel{Quality: domain.QualityWEBDL1080p},
			Languages: []domain.Language{domain.LanguageEnglish},
		}
	}
	return radarrimport.Snapshot{
		Source:      "backup_zip",
		RootFolders: []domain.RootFolder{{ID: 1, Path: w.Movies}},
		Movies:      []domain.Movie{movie(1, 101, "Present", 2001), movie(2, 102, "Gone", 2002)},
		MovieFiles:  []domain.MovieFile{file(1, 1, presentFile), file(2, 2, goneFile)},
	}
}

// migrateBackupWithMissingFile applies the backup as a confirmed migration,
// the user having seen the missing file in the preview.
func migrateBackupWithMissingFile(ctx context.Context, w *World, _ *scheduler.Service) error {
	_, err := radarrimport.ApplySnapshot(ctx, w.Store, backupWithMissingFile(w), radarrimport.Options{SkipMissingFiles: true})
	return err
}

// migratedWithoutMissingFile checks the migration is atomic: stopped at its
// commit nothing of it is in the store, and completed both movies were
// migrated with only Present's file row, so Gone stays missing.
func migratedWithoutMissingFile(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
	var problems []Problem
	for _, tc := range []struct {
		title    string
		wantFile bool
	}{{"Present", true}, {"Gone", false}} {
		var movies, files int
		if err := st.ReaderDB().QueryRowContext(ctx,
			`SELECT COUNT(DISTINCT m.id), COUNT(f.id) FROM movies m LEFT JOIN movie_files f ON f.movie_id = m.id WHERE m.title = ?`,
			tc.title).Scan(&movies, &files); err != nil {
			return nil, err
		}
		if crashedAt != nil {
			if movies != 0 || files != 0 {
				problems = append(problems, Problem{Subject: tc.title, Detail: fmt.Sprintf("stopped before commit, yet %d movies and %d file rows are in the store", movies, files)})
			}
			continue
		}
		if movies != 1 {
			problems = append(problems, Problem{Subject: tc.title, Detail: fmt.Sprintf("%d movies migrated, want 1", movies)})
			continue
		}
		if got := files > 0; got != tc.wantFile {
			problems = append(problems, Problem{Subject: tc.title, Detail: fmt.Sprintf("has a file row: %t, want %t", got, tc.wantFile)})
		}
	}
	return problems, nil
}

func migrationScenarios() []Scenario {
	return []Scenario{{
		Name: "movie/migrate-backup-with-missing-file", Short: true,
		RequiredSteps: []string{"commit radarrimport.ApplySnapshot"},
		Seed: func(_ context.Context, w *World) error {
			return w.WriteFile(filepath.Join(w.Movies, presentFile), "present")
		},
		Run:    migrateBackupWithMissingFile,
		Verify: migratedWithoutMissingFile,
	}}
}
