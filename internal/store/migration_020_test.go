package store_test

import (
	"context"
	"fmt"
	"os"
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
		`2 {"title":"Arrival.2016.1080p","guid":"","infoHash":"ABC","publishedDate":"","languages":[]} indexer=Tracker protocol=torrent quality=`,
		`3 {"title":"Own"} indexer=Own protocol= quality=`,
		`4 {} indexer= protocol= quality=`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after 020:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// migrate020 runs migration 020 over the rows seed inserts and returns
// each job's grab title and indexer.
func migrate020(t *testing.T, seed string) []string {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "020")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO series (id, tvdb_id, title, quality_profile_id, added_at) VALUES (20, 1, 'Severance', 1, 't');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES (10, 1, 'Arrival', '/m/A', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'sabnzbd', 'sab'), (2, 'qbittorrent', 'qbit');
	`+seed); err != nil {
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
	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT id, coalesce(json_extract(grab_json, '$.title'), ''), indexer FROM download_jobs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var id int64
		var title, indexer string
		if err := rows.Scan(&id, &title, &indexer); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %s", id, title, indexer))
	}
	return got
}

// Grabs are ordered by when they happened, not by their text: a grab on
// the whole second is older than one a fraction after it, though history
// writes it without the fraction and its text sorts after.
func TestMigration020TakesTheNewestGrabByTime(t *testing.T) {
	got := migrate020(t, `
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, origin, media_type, movie_id, state, grab_json, indexer, added_at, created_at, updated_at) VALUES
			(1, 2, 'HASH', 'hash', 'grab', 'movie', 10, 'import_blocked', '{}', '', 't', 't', 't');
		INSERT INTO history (movie_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Newer', '{}', '[]', 'grabbed', 'hash', '{"downloadClientId":"2","indexer":"Newer"}', '2026-12-02T00:00:00.1Z'),
			(10, 'Arrival.Older', '{}', '[]', 'grabbed', 'hash', '{"downloadClientId":"2","indexer":"Older"}', '2026-12-02T00:00:00Z');
	`)
	if want := []string{"1 Arrival.Newer Newer"}; !slices.Equal(got, want) {
		t.Fatalf("jobs after 020 = %v, want %v", got, want)
	}
}

// A grab that names its client only by name is that client's: a newer one
// of another client is not the job's, and the job's own is.
func TestMigration020ResolvesAGrabsClientByName(t *testing.T) {
	got := migrate020(t, `
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, origin, media_type, movie_id, state, grab_json, indexer, added_at, created_at, updated_at) VALUES
			(1, 2, 'HASH', 'hash', 'grab', 'movie', 10, 'import_blocked', '{}', '', 't', 't', 't');
		INSERT INTO history (movie_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Own', '{}', '[]', 'grabbed', 'hash', '{"downloadClient":"qbit","indexer":"Own"}', '2026-12-02T00:00:00Z'),
			(10, 'Arrival.Other', '{}', '[]', 'grabbed', 'hash', '{"downloadClient":"sab","indexer":"Other"}', '2026-12-03T00:00:00Z'),
			(10, 'Arrival.Nobody', '{}', '[]', 'grabbed', 'hash', '{"downloadClient":"gone","indexer":"Nobody"}', '2026-12-04T00:00:00Z');
	`)
	if want := []string{"1 Arrival.Own Own"}; !slices.Equal(got, want) {
		t.Fatalf("jobs after 020 = %v, want %v", got, want)
	}
}

// Two completed attempts of one client download ID each take the grab of
// their own generation: the earlier no grab after its import, the later
// none from before the earlier's import. One with no grab of its own is
// left without.
func TestMigration020KeepsEachGenerationsGrab(t *testing.T) {
	got := migrate020(t, `
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, generation, origin, media_type, series_id, state, grab_json, indexer, added_at, created_at, updated_at, imported_at) VALUES
			(1, 1, 'NZB1', 'nzb1', 'g1', 'grab', 'series', 20, 'imported', '{}', '', 't', 't', 't', '2026-12-02T00:00:00Z'),
			(2, 1, 'NZB1', 'nzb1', 'g2', 'grab', 'series', 20, 'imported', '{}', '', 't', 't', 't', '2026-12-04T00:00:00.5Z'),
			(3, 1, 'NZB1', 'nzb1', 'g3', 'grab', 'series', 20, 'imported', '{}', '', 't', 't', 't', '2026-12-06T00:00:00Z');
		INSERT INTO history (series_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(20, 'Severance.First', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"1","indexer":"First"}', '2026-12-01T00:00:00Z'),
			(20, 'Severance.Second', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"1","indexer":"Second"}', '2026-12-03T00:00:00Z'),
			(20, 'Severance.AfterAll', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"1","indexer":"AfterAll"}', '2026-12-07T00:00:00Z');
	`)
	if want := []string{"1 Severance.First First", "2 Severance.Second Second", "3  "}; !slices.Equal(got, want) {
		t.Fatalf("jobs after 020 = %v, want %v", got, want)
	}
}

// An import attempt interrupted before the upgrade converted with its
// start as the job's added time and no import: a grab of the same client
// download ID after that start is a later download's, not the job's.
func TestMigration020BoundsAnInterruptedAttemptByItsStart(t *testing.T) {
	got := migrate020(t, `
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, origin, media_type, series_id, state, grab_json, indexer, plan_json, added_at, created_at, updated_at) VALUES
			(1, 1, 'NZB1', 'nzb1', 'grab', 'series', 20, 'import_blocked', '{}', '', '{"clientTitle":"Severance.S01.Started"}', '2026-12-02T00:00:00.25Z', 't', 't');
		INSERT INTO history (series_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(20, 'Severance.S01.Started', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"1","indexer":"Started"}', '2026-12-01T00:00:00Z'),
			(20, 'Severance.S01.Later', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"1","indexer":"Later"}', '2026-12-03T00:00:00Z');
	`)
	if want := []string{"1 Severance.S01.Started Started"}; !slices.Equal(got, want) {
		t.Fatalf("jobs after 020 = %v, want %v", got, want)
	}
}

// A grab imported from Radarr names its protocol by Radarr's enum number
// and may carry no quality. The backfill takes the protocol the number
// names and leaves anything else, and a quality that names none, unknown:
// the job then reads them from the client and the release title.
func TestMigration020BackfillsOnlyKnownProtocolsAndQualities(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "020")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES (10, 1, 'Arrival', '/m/A', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'sabnzbd', 'sab'), (2, 'qbittorrent', 'qbit');
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, origin, media_type, movie_id, state, grab_json, indexer, added_at, created_at, updated_at, imported_at) VALUES
			(1, 2, 'HASH', 'hash', 'grab', 'movie', 10, 'imported', '{}', '', 't', 't', 't', '2026-12-05T00:00:00Z'),
			(2, 1, 'NZB1', 'nzb1', 'grab', 'movie', 10, 'imported', '{}', '', 't', 't', 't', '2026-12-05T00:00:00Z'),
			(3, 1, 'NZB2', 'nzb2', 'grab', 'movie', 10, 'imported', '{}', '', 't', 't', 't', '2026-12-05T00:00:00Z');
		INSERT INTO history (movie_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Radarr', '{"quality":{"id":0,"name":"Unknown"}}', '[]', 'grabbed', 'hash', '{"downloadClient":"qbit","protocol":"2"}', '2026-12-01T00:00:00Z'),
			(10, 'Arrival.Usenet', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"1","protocol":"Usenet"}', '2026-12-01T00:00:00Z'),
			(10, 'Arrival.Odd', '{"quality":{"id":7}}', '[]', 'grabbed', 'nzb2', '{"downloadClientId":"1","protocol":"carrier-pigeon"}', '2026-12-01T00:00:00Z');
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
	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT id, protocol, quality_json FROM download_jobs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var id int64
		var protocol, quality string
		if err := rows.Scan(&id, &protocol, &quality); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d protocol=%s quality=%s", id, protocol, quality))
	}
	want := []string{"1 protocol=torrent quality=", "2 protocol=usenet quality=", `3 protocol= quality={"quality":{"id":7}}`}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after 020 = %v, want %v", got, want)
	}
}

// History keeps an imported grab's download ID as Radarr spelled it, tab
// or newline included, and the job converted from it trimmed them: the
// grab is still the job's.
func TestMigration020MatchesAGrabWhoseIDCarriesATabOrNewline(t *testing.T) {
	got := migrate020(t, `
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, origin, media_type, movie_id, state, grab_json, indexer, added_at, created_at, updated_at) VALUES
			(1, 2, 'HASH', 'hash', 'grab', 'movie', 10, 'import_blocked', '{}', '', 't', 't', 't');
		INSERT INTO history (movie_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Padded', '{}', '[]', 'grabbed', char(9) || 'hash' || char(10), '{"downloadClientId":"2","indexer":"Padded"}', '2026-12-02T00:00:00Z');
	`)
	if want := []string{"1 Arrival.Padded Padded"}; !slices.Equal(got, want) {
		t.Fatalf("jobs after 020 = %v, want %v", got, want)
	}
}

// The backfill looks up the earlier imports of each job's client download
// ID once per job: the statement 020 runs for it, read from the migration
// with its temporary tables in place, seeks the jobs by client and ID
// through the index that exists before it runs, and each ID's spellings
// by client and key.
func TestMigration020RunsWithTheDownloadLookupIndex(t *testing.T) {
	ctx := context.Background()
	raw := openAt(ctx, t, filepath.Join(t.TempDir(), "upgrade.db"), "020")
	defer func() { _ = raw.Close() }()
	body, err := os.ReadFile(filepath.Join("migrations", "020_backfill_job_grabs.sql"))
	if err != nil {
		t.Fatal(err)
	}
	statement := func(start, end string) string {
		t.Helper()
		src := string(body)
		i := strings.Index(src, start)
		if i < 0 {
			t.Fatalf("020 has no %q", start)
		}
		j := strings.Index(src[i:], end)
		if j < 0 {
			t.Fatalf("020's %q has no end %q", start, end)
		}
		return src[i : i+j+len(end)]
	}
	// Temporary tables belong to one connection: the plan is read on it.
	conn, err := raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, ddl := range []string{
		statement("CREATE TEMP TABLE m020_jobs (", "\n);"),
		statement("CREATE TEMP TABLE m020_spellings (", "\n);"),
	} {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	rows, err := conn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+strings.TrimSuffix(statement("UPDATE m020_jobs SET after = (", "\n);"), ";"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan string
	for rows.Next() {
		var id, parent, unused int64
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"SEARCH d USING INDEX idx_download_jobs_download (client_id=? AND download_id=?)",
		"SEARCH s USING COVERING INDEX sqlite_autoindex_m020_spellings_1 (client_id=? AND download_key=?)",
	} {
		if !strings.Contains(plan, want) {
			t.Fatalf("020's earlier-import lookup plan:\n%s\nwant %q", plan, want)
		}
	}
}

// A database that created the lookup index as migration 024 upgrades: 019
// finds the index there and leaves it.
func TestADatabaseThatRanTheIndexAs024Upgrades(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriterDB().ExecContext(ctx, `UPDATE schema_migrations SET version = '024_download_jobs_first_index.sql'
		WHERE version = '019_download_jobs_download_index.sql'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer func() { _ = s.Close() }()
	var n int
	if err := s.ReaderDB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_download_jobs_download'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("lookup indexes after the upgrade = %d, want 1", n)
	}
}

// A series job the released 016 converted kept a tab or newline around its
// download ID, as history spelled it: its grab, padded the same way, is
// still its own.
func TestMigration020MatchesAGrabToAJobWhoseIDCarriesATabOrNewline(t *testing.T) {
	got := migrate020(t, `
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, origin, media_type, series_id, state, grab_json, indexer, added_at, created_at, updated_at) VALUES
			(1, 1, char(9) || 'NZB1' || char(10), char(9) || 'nzb1' || char(10), 'grab', 'series', 20, 'imported', '{}', '', 't', 't', 't');
		INSERT INTO history (series_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(20, 'Severance.Padded', '{}', '[]', 'grabbed', char(9) || 'nzb1' || char(10), '{"downloadClientId":"1","indexer":"Padded"}', '2026-12-02T00:00:00Z');
	`)
	if want := []string{"1 Severance.Padded Padded"}; !slices.Equal(got, want) {
		t.Fatalf("jobs after 020 = %v, want %v", got, want)
	}
}

// Two jobs of one client download ID, one spelled with a tab and a
// newline and one without, are generations of one download: whichever
// came later takes no grab from before the earlier one's import.
func TestMigration020BoundsAGenerationAcrossSpellingsOfItsID(t *testing.T) {
	for _, later := range []string{`char(9) || 'NZB1' || char(10)`, `'NZB1'`} {
		earlier := `'NZB1'`
		if later == earlier {
			earlier = `char(9) || 'NZB1' || char(10)`
		}
		got := migrate020(t, `
			INSERT INTO download_jobs (id, client_id, download_id, client_download_id, generation, origin, media_type, series_id, state, grab_json, indexer, added_at, created_at, updated_at, imported_at) VALUES
				(1, 1, `+earlier+`, 'nzb1', 'g1', 'grab', 'series', 20, 'imported', '{"title":"Own"}', 'Own', 't', 't', 't', '2026-12-01T01:00:00Z'),
				(2, 1, `+later+`, 'nzb1', 'g2', 'grab', 'series', 20, 'imported', '{}', '', 't', 't', 't', '2026-12-03T01:00:00Z');
			INSERT INTO history (series_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
				(20, 'Severance.First', '{}', '[]', 'grabbed', 'nzb1', '{"downloadClientId":"1","indexer":"First"}', '2026-12-01T00:00:00Z');
		`)
		if want := []string{"1 Own Own", "2  "}; !slices.Equal(got, want) {
			t.Fatalf("later job spelled %s: jobs after 020 = %v, want %v", later, got, want)
		}
	}
}

// A job the released 016 converted from an ID of only a tab or newline has
// no ID once trimmed: a grab recorded with no download ID is not its own.
func TestMigration020MatchesNoGrabToAJobWithoutAnID(t *testing.T) {
	got := migrate020(t, `
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, origin, media_type, series_id, state, grab_json, indexer, added_at, created_at, updated_at) VALUES
			(1, 1, char(9), char(9), 'grab', 'series', 20, 'imported', '{}', '', 't', 't', 't');
		INSERT INTO history (series_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(20, 'Severance.Unrelated', '{}', '[]', 'grabbed', '', '{"downloadClientId":"1","indexer":"Unrelated"}', '2026-12-02T00:00:00Z'),
			(20, 'Severance.Newline', '{}', '[]', 'grabbed', char(10), '{"downloadClientId":"1","indexer":"Newline"}', '2026-12-02T00:00:00Z');
	`)
	if want := []string{"1  "}; !slices.Equal(got, want) {
		t.Fatalf("jobs after 020 = %v, want %v", got, want)
	}
}
