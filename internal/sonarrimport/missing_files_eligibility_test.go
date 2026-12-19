package sonarrimport_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
)

// The early check counts the missing files of the series a migration adds
// and no others: a series needs a TVDB id and a quality profile, from the
// source or, only when the source has none with a name, the destination.
func TestMissingFilesCountOnlyTheSeriesAMigrationAdds(t *testing.T) {
	root := t.TempDir()
	snap := sonarrimport.Snapshot{
		RootFolders:     []domain.RootFolder{{Path: root}},
		QualityProfiles: []domain.QualityProfile{{ID: 1, Name: "HD"}},
		Series: []domain.Series{
			{ID: 1, TVDBID: 81189, Title: "Breaking Bad", Path: filepath.Join(root, "Breaking Bad")},
			{ID: 2, Title: "No TVDB id", Path: filepath.Join(root, "No TVDB id")},
		},
		EpisodeFiles: []domain.EpisodeFile{
			{SeriesID: 1, SeasonNumber: 1, RelativePath: "Season 01/S01E01.mkv"},
			{SeriesID: 2, SeasonNumber: 1, RelativePath: "Season 01/S01E01.mkv"},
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
	const want = "Breaking Bad season 1"

	got, err := sonarrimport.MissingFiles(snap, dest(false, nil))
	if err != nil || len(got) != 1 || got[0].Title != want || asked != 0 {
		t.Fatalf("source with a profile: %q, %v, destination asked %d times; want %q only, unasked", titles(got), err, asked, want)
	}

	snap.QualityProfiles = []domain.QualityProfile{{ID: 1, Name: " "}}
	if got, err = sonarrimport.MissingFiles(snap, dest(false, nil)); err != nil || len(got) != 0 {
		t.Fatalf("no profile anywhere: %q, %v; want none", titles(got), err)
	}
	if got, err = sonarrimport.MissingFiles(snap, dest(true, nil)); err != nil || len(got) != 1 || got[0].Title != want {
		t.Fatalf("destination profile: %q, %v; want %q only", titles(got), err, want)
	}
	cause := errors.New("destination unreadable")
	if _, err = sonarrimport.MissingFiles(snap, dest(false, cause)); !errors.Is(err, cause) {
		t.Fatalf("unreadable destination: %v; want its error", err)
	}
}
