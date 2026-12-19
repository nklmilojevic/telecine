package store_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
)

// The folder of a catalogued file stored as a bare file name is the
// working directory the name is relative to, not nothing: a blackhole
// watching that directory must see the file as the library's.
func TestCatalogFileFoldersNameTheFolderOfABareFileName(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.WriterDB().ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't');
		INSERT INTO series (id, tvdb_id, title, quality_profile_id, added_at) VALUES (20, 1, 'Severance', 1, 't');
		INSERT INTO movie_files (movie_id, relative_path, path, date_added, quality_json) VALUES
			(10, 'Arrival.mkv', 'Arrival.mkv', 't', '{}'),
			(10, 'Arrival.srt', '/m/Arrival/Arrival.mkv', 't', '{}'),
			(10, 'x', '/top.mkv', 't', '{}');
		INSERT INTO episode_files (series_id, season_number, relative_path, path, date_added, quality_json) VALUES
			(20, 1, 'e1.mkv', 'tv/e1.mkv', 't', '{}');
	`); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadQueries().ListCatalogFileFolders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".", "/", "/m/Arrival/", "tv/"}; !slices.Equal(got, want) {
		t.Fatalf("catalogued file folders %q, want %q", got, want)
	}
}
