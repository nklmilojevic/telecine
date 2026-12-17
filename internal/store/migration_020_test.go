package store_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
)

// Migration 020 gives a job converted from the old stores as a grab the
// record of its grab, from the newest grabbed history row of its download,
// media and client, so blocklisting it refuses that release again. A job
// that has its grab, or none in history, is left as it is.
func TestMigration020BackfillsConvertedJobsGrabs(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "020")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO series (id, tvdb_id, title, quality_profile_id, added_at) VALUES (20, 1, 'Severance', 1, 't');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES (10, 1, 'Arrival', '/m/A', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'sabnzbd', 'sab'), (2, 'qbittorrent', 'qbit');
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, origin, media_type, series_id, movie_id, state, grab_json, indexer, added_at, created_at, updated_at) VALUES
			(1, 1, 'NZB1', 'nzb1', 'grab', 'series', 20, NULL, 'imported', '{}', '', 't', 't', 't'),
			(2, 2, 'HASH', 'hash', 'grab', 'movie', NULL, 10, 'import_blocked', '{}', '', 't', 't', 't'),
			(3, 1, 'KEEP', 'keep', 'grab', 'series', 20, NULL, 'imported', '{"title":"Own"}', 'Own', 't', 't', 't'),
			(4, 1, 'NONE', 'none', 'grab', 'series', 20, NULL, 'imported', '{}', '', 't', 't', 't');
		INSERT INTO history (series_id, movie_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(20, NULL, 'Severance.S01.Old', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"1","indexer":"Old"}', '2026-12-01T00:00:00Z'),
			(20, NULL, 'Severance.S01.1080p', '{"quality":{"id":3}}', '[{"id":1,"name":"English"}]', 'grabbed', 'nzb1',
				'{"downloadClientId":"1","indexer":"NZBgeek","protocol":"usenet","publishedDate":"2026-12-02T10:00:00Z","guid":"g1"}', '2026-12-02T00:00:00Z'),
			(20, NULL, 'Severance.Other.Client', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"2","indexer":"X"}', '2026-12-03T00:00:00Z'),
			(NULL, 10, 'Arrival.2016.1080p', '{}', '[]', 'grabbed', ' hash ', '{"downloadClientId":"2","indexer":"Tracker","protocol":"torrent","torrentInfoHash":"abc"}', '2026-12-02T00:00:00Z'),
			(20, NULL, 'Severance.Keep', '{}', '[]', 'grabbed', 'keep', '{"downloadClientId":"1","indexer":"Hist"}', '2026-12-02T00:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer func() { _ = s.Close() }()
	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT id, grab_json, indexer, protocol, quality_json FROM download_jobs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var id int64
		var grab, indexer, protocol, quality string
		if err := rows.Scan(&id, &grab, &indexer, &protocol, &quality); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s indexer=%s protocol=%s quality=%s", id, grab, indexer, protocol, quality))
	}
	want := []string{
		`1 {"title":"Severance.S01.1080p","guid":"g1","infoHash":"","publishedDate":"2026-12-02T10:00:00Z","languages":[{"id":1,"name":"English"}]} indexer=NZBgeek protocol=usenet quality={"quality":{"id":3}}`,
		`2 {"title":"Arrival.2016.1080p","guid":"","infoHash":"ABC","publishedDate":"","languages":[]} indexer=Tracker protocol=torrent quality={}`,
		`3 {"title":"Own"} indexer=Own protocol= quality=`,
		`4 {} indexer= protocol= quality=`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after 020:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
