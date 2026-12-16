package scheduler_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/importer"
)

// A rescan of every movie leaves one whose pre-journal cleanup is pending
// for the user, says so, and rescans the others.
func TestRescanMoviesSkipsALegacyCleanupAndContinues(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	goldenMovie.second(w)
	w.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '[]', 't')`, goldenMovie.legacyKey(w))

	n, err := w.svc.RescanMovies(w.ctx, nil)
	if n != 1 || !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("RescanMovies = %d, %v; want the other movie rescanned and the pending cleanup reported", n, err)
	}
	rows := w.rows(`SELECT relative_path FROM movie_files`)
	if len(rows) != 1 || rows[0]["relative_path"] != "Zodiac.2007.1080p.WEB-DL.x264-GRP.mkv" {
		t.Fatalf("movie files = %v, want the other movie's video catalogued", rows)
	}
}

// A rescan catalogues the episode files it finds on disk.
func TestRescanSeriesCataloguesTheVideosOnDisk(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	goldenTV.second(w)

	n, err := w.svc.RescanSeries(w.ctx, nil)
	if n != 2 || err != nil {
		t.Fatalf("RescanSeries = %d, %v; want both series rescanned", n, err)
	}
	rows := w.rows(`SELECT relative_path FROM episode_files`)
	if len(rows) != 1 || rows[0]["relative_path"] != "Season 1/Yellowjackets.S01E01.1080p.WEB-DL.x264-GRP.mkv" {
		t.Fatalf("episode files = %v, want the second series' video catalogued", rows)
	}
	linked := w.rows(`SELECT f.relative_path FROM episodes e JOIN series s ON s.id = e.series_id
		JOIN episode_files f ON f.id = e.episode_file_id
		WHERE s.tvdb_id = 399731 AND e.season_number = 1 AND e.episode_number = 1`)
	if len(linked) != 1 || linked[0]["relative_path"] != "Season 1/Yellowjackets.S01E01.1080p.WEB-DL.x264-GRP.mkv" {
		t.Fatalf("Yellowjackets S01E01's file = %v, want the rescanned video linked", linked)
	}
}

// A rescan of every series leaves one whose pre-journal cleanup is pending
// for the user, says so, and rescans the others.
func TestRescanSeriesSkipsALegacyCleanupAndContinues(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	goldenTV.second(w)
	// The skipped series has a video a rescan would catalogue.
	seedFakeVideoFile(t, filepath.Join(w.series.Path, "Season 1", "Fallout.S01E01.1080p.WEB-DL.x264-GRP.mkv"), "fallout", w.time().Add(-time.Minute))
	w.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '[]', 't')`, goldenTV.legacyKey(w))

	n, err := w.svc.RescanSeries(w.ctx, nil)
	if n != 1 || !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("RescanSeries = %d, %v; want the other series rescanned and the pending cleanup reported", n, err)
	}
	rows := w.rows(`SELECT relative_path FROM episode_files`)
	if len(rows) != 1 || rows[0]["relative_path"] != "Season 1/Yellowjackets.S01E01.1080p.WEB-DL.x264-GRP.mkv" {
		t.Fatalf("episode files = %v, want the other series' video catalogued", rows)
	}
}

// A rescan that stops on a series it cannot read still reports the series
// it left for the user before it.
func TestRescanSeriesKeepsTheSkippedSeriesWhenALaterOneFails(t *testing.T) {
	for name, tc := range map[string]struct {
		breakSecond string
		want        string
	}{
		"missing":    {`DELETE FROM series WHERE tvdb_id = 399731`, "not found"},
		"unreadable": {`UPDATE series SET year = 'nineteen' WHERE tvdb_id = 399731`, "get series"},
		"corrupt":    {`UPDATE series SET genres_json = '{' WHERE tvdb_id = 399731`, "genres"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newGoldenWorld(t, goldenTV)
			goldenTV.second(w)
			w.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '[]', 't')`, goldenTV.legacyKey(w))
			second, ok := w.rows(`SELECT id FROM series WHERE tvdb_id = 399731`)[0]["id"].(int64)
			if !ok {
				t.Fatal("no second series")
			}
			w.exec(`PRAGMA foreign_keys = OFF`)
			w.exec(tc.breakSecond)

			_, err := w.svc.RescanSeries(w.ctx, []int64{w.series.ID, second})
			if !errors.Is(err, importer.ErrLegacyCleanupPending) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RescanSeries error = %v; want the pending cleanup and %q", err, tc.want)
			}
		})
	}
}
