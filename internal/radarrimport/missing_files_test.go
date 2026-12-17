package radarrimport_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
)

// The early check counts the missing files of the movies a migration adds
// and no others: a movie needs a TMDB id and a quality profile, from the
// source or, only when the source has none with a name, the destination.
func TestMissingFilesCountOnlyTheMoviesAMigrationAdds(t *testing.T) {
	root := t.TempDir()
	snap := radarrimport.Snapshot{
		RootFolders:     []domain.RootFolder{{Path: root}},
		QualityProfiles: []domain.QualityProfile{{ID: 1, Name: "HD"}},
		Movies: []domain.Movie{
			{ID: 1, TMDBID: 27205, Title: "Inception", Path: filepath.Join(root, "Inception")},
			{ID: 2, Title: "No TMDB id", Path: filepath.Join(root, "No TMDB id")},
		},
		MovieFiles: []domain.MovieFile{
			{MovieID: 1, RelativePath: "Inception.mkv"},
			{MovieID: 2, RelativePath: "Unknown.mkv"},
		},
	}
	asked := 0
	dest := func(has bool, err error) func() (bool, error) {
		return func() (bool, error) { asked++; return has, err }
	}
	titles := func(missing []migrationfiles.MissingFile) []string {
		out := []string{}
		for _, m := range missing {
			out = append(out, m.Title)
		}
		return out
	}

	got, err := radarrimport.MissingFiles(snap, dest(false, nil))
	if err != nil || len(got) != 1 || got[0].Title != "Inception" || asked != 0 {
		t.Fatalf("source with a profile: %q, %v, destination asked %d times; want Inception only, unasked", titles(got), err, asked)
	}

	snap.QualityProfiles = []domain.QualityProfile{{ID: 1, Name: " "}}
	if got, err = radarrimport.MissingFiles(snap, dest(false, nil)); err != nil || len(got) != 0 {
		t.Fatalf("no profile anywhere: %q, %v; want none", titles(got), err)
	}
	if got, err = radarrimport.MissingFiles(snap, dest(true, nil)); err != nil || len(got) != 1 || got[0].Title != "Inception" {
		t.Fatalf("destination profile: %q, %v; want Inception only", titles(got), err)
	}
	cause := errors.New("destination unreadable")
	if _, err = radarrimport.MissingFiles(snap, dest(false, cause)); !errors.Is(err, cause) {
		t.Fatalf("unreadable destination: %v; want its error", err)
	}
}
