package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
	_ "modernc.org/sqlite"
)

const jobsNow = "2026-12-15T12:00:00Z"

// insertJob inserts a download job with raw SQL, so the schema's own
// constraints are what is tested.
func insertJob(ctx context.Context, db *sql.DB, downloadID, generation, state, removal string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO download_jobs
		(client_id, download_id, generation, origin, media_type, state, removal, added_at, created_at, updated_at)
		VALUES (1, ?, ?, 'grab', 'movie', ?, ?, ?, ?, ?)`,
		downloadID, generation, state, removal, jobsNow, jobsNow, jobsNow)
	return err
}

// A legacy import of unknown generation and a new grab of the same ID, whose
// generation the client has not reported yet, are separate jobs; two open
// jobs waiting for a generation are not, and neither are two jobs of the
// same known generation.
func TestDownloadJobKeysSeparateGenerationsAndKeepOneUnboundOpenJob(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	db := s.WriterDB()
	if err := insertJob(ctx, db, "ABC", "", "imported", ""); err != nil {
		t.Fatalf("legacy import: %v", err)
	}
	if err := insertJob(ctx, db, "ABC", "", "grabbed", ""); err != nil {
		t.Fatalf("new grab beside a legacy import: %v", err)
	}
	if err := insertJob(ctx, db, "ABC", "", "downloading", ""); err == nil {
		t.Fatal("a second open job without a generation was accepted")
	}
	if err := insertJob(ctx, db, "ABC", "2026-12-10T11:00:00Z", "imported", ""); err != nil {
		t.Fatalf("known generation: %v", err)
	}
	if err := insertJob(ctx, db, "ABC", "2026-12-10T11:00:00Z", "downloading", ""); err == nil {
		t.Fatal("a second job of the same generation was accepted")
	}
	if err := insertJob(ctx, db, "ABC", "2026-12-10T13:00:00Z", "downloading", ""); err != nil {
		t.Fatalf("a reused ID's new generation: %v", err)
	}
}

func TestDownloadJobRowsKeepTheRemovalInvariants(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	db := s.WriterDB()
	for _, tc := range []struct {
		name, id, generation, state, removal string
		ok                                   bool
	}{
		{"authorised on the proof of a known generation", "A", "g", "removal_authorised", "import", true},
		{"removed by the user, generation unknown", "B", "", "removed", "user", true},
		{"failed cleanup of a known generation", "C", "g", "removal_authorised", "failed", true},
		{"I6: the proof's removal of an unknown generation", "D", "", "removal_authorised", "import", false},
		{"I6: failed cleanup of an unknown generation", "E", "", "removed", "failed", false},
		{"authorised without an authority", "F", "g", "removal_authorised", "", false},
		{"an authority outside a removal state", "G", "g", "imported", "import", false},
		{"an unknown authority", "H", "g", "removal_authorised", "admin", false},
		{"an unknown state", "I", "g", "queued", "", false},
		{"a download ID that is not normalised", " j ", "g", "imported", "", false},
	} {
		err := insertJob(ctx, db, tc.id, tc.generation, tc.state, tc.removal)
		if (err == nil) != tc.ok {
			t.Errorf("%s: insert err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

// file_ops.job_id now references download_jobs, and a job deleted by hand
// leaves its ops unowned rather than gone.
func TestFileOpsReferenceTheirDownloadJob(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	db := s.WriterDB()
	insertOp := func(group string, jobID any) error {
		_, err := db.ExecContext(ctx, `INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, status, created_at)
			VALUES (?, 1, ?, 'movie', 1, 'place', 'intent', ?)`, group, jobID, jobsNow)
		return err
	}
	if err := insertOp("g1", 42); err == nil {
		t.Fatal("an op naming a job that does not exist was accepted")
	}
	if err := insertJob(ctx, db, "ABC", "g", "importing", ""); err != nil {
		t.Fatal(err)
	}
	if err := insertOp("g2", 1); err != nil {
		t.Fatalf("op of an existing job: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM download_jobs WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	var jobID sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT job_id FROM file_ops WHERE group_id = 'g2'`).Scan(&jobID); err != nil || jobID.Valid {
		t.Fatalf("op after its job was deleted: job_id %v, %v; want NULL", jobID, err)
	}
}

// Upgrading a database at 013 rebuilds file_ops with every row, column and
// index it had.
func TestUpgradeTo014KeepsEveryFileOp(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sql") || e.Name() >= "014" {
			continue
		}
		body, err := os.ReadFile(filepath.Join("migrations", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", e.Name(), err)
		}
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, ?)`, e.Name(), jobsNow); err != nil {
			t.Fatal(err)
		}
	}
	const row = `'grp', 2, NULL, 'series', 7, 'remove_source', 'link', '/dl/a.mkv', '/tv/a.mkv', '/dl/.hold/a.mkv',
		'/bin/a.mkv', '{"size":1}', '[{"path":"/dl","real":"/dl"}]', '{"size":2}', '{"size":3}', 'aborted', 't0', 't1'`
	cols := `group_id, seq, job_id, media_type, media_id, kind, place_mode, src, dst, hold_path,
		recycle_to, recycle_identity, roots, src_identity, dst_identity, status, created_at, finished_at`
	if _, err := raw.ExecContext(ctx, `INSERT INTO file_ops (`+cols+`) VALUES (`+row+`)`); err != nil {
		t.Fatal(err)
	}
	before := dumpFileOps(ctx, t, raw)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer func() { _ = s.Close() }()
	if after := dumpFileOps(ctx, t, s.ReaderDB()); after != before {
		t.Fatalf("file_ops changed by the upgrade:\nbefore %s\nafter  %s", before, after)
	}
	var indexes []string
	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'file_ops' AND name LIKE 'idx_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		indexes = append(indexes, name)
	}
	if want := []string{"idx_file_ops_committed", "idx_file_ops_job", "idx_file_ops_kept_dirs", "idx_file_ops_open", "idx_file_ops_refused_removals"}; !slices.Equal(indexes, want) {
		t.Fatalf("file_ops indexes %v, want %v", indexes, want)
	}
}

func dumpFileOps(ctx context.Context, t *testing.T, db *sql.DB) string {
	t.Helper()
	var out string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(json_array(id, group_id, seq, job_id, media_type, media_id, kind, place_mode,
		src, dst, hold_path, recycle_to, recycle_identity, roots, src_identity, dst_identity, status, created_at, finished_at), ';')
		FROM file_ops`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// openAt builds a database with every migration before stop applied, as an
// install at that version has it, and returns it raw.
func openAt(ctx context.Context, t *testing.T, dbPath, stop string) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sql") || e.Name() >= stop {
			continue
		}
		body, err := os.ReadFile(filepath.Join("migrations", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", e.Name(), err)
		}
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, ?)`, e.Name(), jobsNow); err != nil {
			t.Fatal(err)
		}
	}
	return raw
}

// Migration 015 turns what the movie stores knew into download jobs of
// unknown generation, which are never removed from the client: a completion
// marker an imported job, a pending one an import to finish, and an import
// only history knows of an imported job of the client the row names. A
// record it cannot read converts to nothing and stays.
func TestMigration015ConvertsTheMovieStoresToJobsOfUnknownGeneration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "015")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't'), (11, 2, 'Dune', '/m/Dune', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'qbittorrent', 'qbit'), (2, 'sabnzbd', 'sab');
		INSERT INTO metadata_cache (cache_key, payload_json, fetched_at, expires_at) VALUES
			('movie:download_import_complete:1:ABC', '{"clientId":1,"movieId":10,"downloadId":"abc","itemTimestamp":"2026-12-10T11:00:00Z","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_pending:1:ABC', '{"clientId":1,"movieId":10,"downloadId":"abc"}', 'f', '9999'),
			('movie:download_import_pending:1:PEND', '{"clientId":1,"movieId":11,"downloadId":"Pend"}', 'f', '9999'),
			('movie:download_import_complete:1:BAD', '{not json', 'f', '9999'),
			('movie:download_import_complete:1:EMPTY', '{}', 'f', '9999');
		INSERT INTO history (movie_id, source_title, quality_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Old', '{}', 'imported', 'abc', '{"downloadClientId":"1"}', '2026-12-01T00:00:00Z'),
			(10, 'Arrival.Hist', '{}', 'imported', ' SABnzbd_nzo_x ', '{"downloadClientId":"2"}', '2026-12-02T00:00:00Z'),
			(11, 'Dune.Hist', '{}', 'imported', 'SABnzbd_nzo_x', '{"downloadClient":"sab"}', '2026-12-03T00:00:00Z'),
			(11, 'Dune.Orphan', '{}', 'imported', 'nobody', '{"downloadClient":"gone"}', '2026-12-04T00:00:00Z'),
			(11, 'Dune.Grab', '{}', 'grabbed', 'grab-only', '{"downloadClientId":"1"}', '2026-12-05T00:00:00Z');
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

	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT client_id, download_id, client_download_id, generation, movie_id, state, removal
		FROM download_jobs ORDER BY client_id, download_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var client, movie int64
		var id, clientSpelling, gen, state, removal string
		if err := rows.Scan(&client, &id, &clientSpelling, &gen, &movie, &state, &removal); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %q gen=%q movie=%d %s removal=%q", client, id, clientSpelling, gen, movie, state, removal))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1 ABC "abc" gen="" movie=10 imported removal=""`,
		`1 PEND "Pend" gen="" movie=11 import_blocked removal=""`,
		`2 SABNZBD_NZO_X "SABnzbd_nzo_x" gen="" movie=11 imported removal=""`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after 015:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var left []string
	keys, err := s.ReaderDB().QueryContext(ctx, `SELECT cache_key FROM metadata_cache WHERE cache_key LIKE 'movie:download_%' ORDER BY cache_key`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = keys.Close() }()
	for keys.Next() {
		var k string
		if err := keys.Scan(&k); err != nil {
			t.Fatal(err)
		}
		left = append(left, k)
	}
	if err := keys.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"movie:download_import_complete:1:BAD", "movie:download_import_complete:1:EMPTY"}; !slices.Equal(left, want) {
		t.Fatalf("movie markers left %v, want only the unreadable %v", left, want)
	}
}

// Migration 016 turns what the TV stores knew into download jobs. A
// completed import attempt is an imported job of its generation, its
// commits the plan's receipts; the newest attempt of a download, when
// incomplete, an import to finish; a completion marker or an import only
// history knows of an imported job of unknown generation. The attempt
// tables go; a record it cannot read converts to nothing and stays.
func TestMigration016ConvertsTheTVStoresToJobs(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "016")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO series (id, tvdb_id, title, quality_profile_id, added_at) VALUES
			(20, 1, 'Severance', 1, 't'), (21, 2, 'Andor', 1, 't');
		INSERT INTO episodes (id, series_id, season_number, episode_number) VALUES
			(1, 20, 1, 1), (2, 20, 1, 2), (5, 21, 1, 5), (6, 21, 1, 6);
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'qbittorrent', 'qbit'), (2, 'sabnzbd', 'sab');
		INSERT INTO episode_import_attempts (id, client_id, download_id, generation, series_id, plan_json, created_at, completed_at) VALUES
			(1, 1, 'PACK', 'g0', 20, '{"sourceRoot":"/d/Pack","episodeIds":[1],"videos":{"/d/Pack/e1.mkv":[1]}}', '2026-12-01T00:00:00Z', NULL),
			(2, 1, 'PACK', 'g1', 20, '{"sourceRoot":"/d/Pack","clientTitle":"Pack","episodeIds":[1,2],"videos":{"/d/Pack/e1.mkv":[1],"/d/Pack/e2.mkv":[2]}}', '2026-12-02T00:00:00Z', '2026-12-02T01:00:00Z'),
			(3, 2, 'NZB', 'h1', 21, '{"sourceRoot":"/d/Nzb","episodeIds":[5,6],"videos":{"/d/Nzb/e5.mkv":[5],"/d/Nzb/e6.mkv":[6]}}', '2026-12-03T00:00:00Z', NULL),
			(4, 2, 'BAD', 'b1', 21, '{not json', '2026-12-04T00:00:00Z', '2026-12-04T01:00:00Z');
		INSERT INTO episode_import_commits (attempt_id, source_path, episode_file_id, video_json) VALUES
			(2, '/d/Pack/e1.mkv', 7, '{"episodeIds":[1],"destination":"/tv/S/e1.mkv","identity":{"size":1}}'),
			(2, '/d/Pack/e2.mkv', 8, '{"episodeIds":[2],"destination":"/tv/S/e2.mkv","identity":{"size":2}}'),
			(2, '/d/Pack/junk.mkv', 9, '{junk'),
			(3, '/d/Nzb/e5.mkv', 11, '{"episodeIds":[5],"destination":"/tv/A/e5.mkv","identity":{"size":5}}');
		INSERT INTO metadata_cache (cache_key, payload_json, fetched_at, expires_at) VALUES
			('tv:download_import_complete:1:MARK', '{"clientId":1,"seriesId":20,"downloadId":"Mark","completedAt":"2026-12-05T00:00:00Z"}', 'f', '9999'),
			('tv:download_import_complete:1:PACK', '{"clientId":1,"seriesId":20,"downloadId":"pack","completedAt":"2026-12-02T01:00:00Z"}', 'f', '9999'),
			('tv:download_import_complete:1:BADM', '{not json', 'f', '9999'),
			('tv:download_import_complete:1:EMPTY', '{}', 'f', '9999');
		INSERT INTO history (series_id, episode_id, source_title, quality_json, event_type, download_id, data_json, date) VALUES
			(20, 1, 'Sev.Hist', '{}', 'imported', ' HistDL ', '{"downloadClientId":"1"}', '2026-12-06T00:00:00Z'),
			(20, 2, 'Sev.Hist', '{}', 'imported', 'histdl', '{"downloadClient":"qbit"}', '2026-12-06T00:00:01Z'),
			(20, 1, 'Sev.Pack', '{}', 'imported', 'pack', '{"downloadClientId":"1"}', '2026-12-02T00:00:00Z'),
			(21, 5, 'Andor.Orphan', '{}', 'imported', 'nobody', '{"downloadClient":"gone"}', '2026-12-07T00:00:00Z'),
			(21, 5, 'Andor.Grab', '{}', 'grabbed', 'grab-only', '{"downloadClientId":"2"}', '2026-12-07T00:00:00Z');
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

	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT client_id, download_id, client_download_id, generation, series_id, episode_ids, state,
			coalesce(imported_at, ''), coalesce(json_extract(plan_json, '$.receipts'), '')
		FROM download_jobs ORDER BY client_id, download_id, generation`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var client, series int64
		var id, clientSpelling, gen, episodes, state, importedAt, receipts string
		if err := rows.Scan(&client, &id, &clientSpelling, &gen, &series, &episodes, &state, &importedAt, &receipts); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %q gen=%q series=%d eps=%s %s at=%q receipts=%s", client, id, clientSpelling, gen, series, episodes, state, importedAt, receipts))
	}
	want := []string{
		`1 HISTDL "histdl" gen="" series=20 eps=[1,2] imported at="2026-12-06T00:00:01Z" receipts=`,
		`1 MARK "Mark" gen="" series=20 eps=[] imported at="2026-12-05T00:00:00Z" receipts=`,
		`1 PACK "pack" gen="g1" series=20 eps=[1,2] imported at="2026-12-02T01:00:00Z" receipts={"/d/Pack/e1.mkv":{"episodeIds":[1],"destination":"/tv/S/e1.mkv","identity":{"size":1},"episodeFileId":7},"/d/Pack/e2.mkv":{"episodeIds":[2],"destination":"/tv/S/e2.mkv","identity":{"size":2},"episodeFileId":8}}`,
		`2 BAD "" gen="b1" series=21 eps=[] imported at="2026-12-04T01:00:00Z" receipts=`,
		`2 NZB "" gen="" series=21 eps=[5,6] import_blocked at="" receipts={"/d/Nzb/e5.mkv":{"episodeIds":[5],"destination":"/tv/A/e5.mkv","identity":{"size":5},"episodeFileId":11}}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after 016:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	var left []string
	keys, err := s.ReaderDB().QueryContext(ctx, `SELECT cache_key FROM metadata_cache WHERE cache_key LIKE 'tv:download_%' ORDER BY cache_key`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = keys.Close() }()
	for keys.Next() {
		var k string
		if err := keys.Scan(&k); err != nil {
			t.Fatal(err)
		}
		left = append(left, k)
	}
	if want := []string{"tv:download_import_complete:1:BADM", "tv:download_import_complete:1:EMPTY"}; !slices.Equal(left, want) {
		t.Fatalf("TV markers left %v, want only the unreadable %v", left, want)
	}

	var gone int
	if err := s.ReaderDB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
		WHERE name IN ('episode_import_attempts', 'episode_import_commits',
			'episode_import_attempts_series_deleted', 'episode_import_attempts_client_deleted')`).Scan(&gone); err != nil {
		t.Fatal(err)
	}
	if gone != 0 {
		t.Fatalf("%d attempt tables or triggers left after 016", gone)
	}
	if _, err := s.WriterDB().ExecContext(ctx, `DELETE FROM series WHERE id = 21`); err != nil {
		t.Fatalf("delete a series after 016: %v", err)
	}
}

// Migration 015 keeps a pending marker written after the completion of the
// same ID, orders history by time across fractional seconds, trims IDs as
// runtime lookup does, and takes the client's spelling from history, never
// from a marker the old writer upper-cased.
func TestMigration015KeepsLaterPendingAndTheClientsSpelling(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "015")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't'), (11, 2, 'Dune', '/m/Dune', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'qbittorrent', 'qbit'), (2, 'sabnzbd', 'sab');
		INSERT INTO metadata_cache (cache_key, payload_json, fetched_at, expires_at) VALUES
			('movie:download_import_complete:1:REUSE', '{"clientId":1,"movieId":10,"downloadId":"REUSE","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_pending:1:REUSE', '{"clientId":1,"movieId":11,"downloadId":"REUSE","completedAt":"2026-12-11T09:00:00Z"}', 'f', '9999'),
			('movie:download_import_complete:2:SABNZBD_NZO_Y', '{"clientId":2,"movieId":11,"downloadId":"SABNZBD_NZO_Y","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_complete:2:SABNZBD_NZO_W', '{"clientId":2,"movieId":11,"downloadId":"SABNZBD_NZO_W","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999');
		INSERT INTO history (movie_id, source_title, quality_json, event_type, download_id, data_json, date) VALUES
			(11, 'Dune.Y', '{}', 'imported', 'SABnzbd_nzo_y', '{"downloadClientId":"2"}', '2026-12-10T11:00:00Z'),
			(11, 'Dune.Later', '{}', 'imported', 'same', '{"downloadClientId":"1"}', '2026-12-05T10:00:00.5Z'),
			(10, 'Arrival.Earlier', '{}', 'imported', 'same', '{"downloadClientId":"1"}', '2026-12-05T10:00:00Z'),
			(10, 'Arrival.Tabbed', '{}', 'imported', char(9) || 'SABnzbd_nzo_z' || char(13) || char(10), '{"downloadClientId":"2"}', '2026-12-06T00:00:00Z');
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
	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT client_id, download_id, client_download_id, movie_id, state
		FROM download_jobs ORDER BY client_id, download_id, state`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var client, movie int64
		var id, spelling, state string
		if err := rows.Scan(&client, &id, &spelling, &movie, &state); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %q movie=%d %s", client, id, spelling, movie, state))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1 REUSE "" movie=11 import_blocked`,
		`1 REUSE "" movie=10 imported`,
		`1 SAME "same" movie=11 imported`,
		`2 SABNZBD_NZO_W "" movie=11 imported`,
		`2 SABNZBD_NZO_Y "SABnzbd_nzo_y" movie=11 imported`,
		`2 SABNZBD_NZO_Z "SABnzbd_nzo_z" movie=10 imported`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after 015:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Migration 015 takes a download's spelling only from its own client's
// history, settles a pending marker only by a completion that converted,
// and imports a pending marker of a reused ID as a download Telecine did
// not grab, so it replaces a file only as an upgrade.
func TestMigration015BindsSpellingAndReuseToTheMarkersClient(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "015")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't'), (11, 2, 'Dune', '/m/Dune', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'sabnzbd', 'sab1'), (2, 'sabnzbd', 'sab2');
		INSERT INTO metadata_cache (cache_key, payload_json, fetched_at, expires_at) VALUES
			('movie:download_import_complete:1:SABNZBD_NZO_A', '{"clientId":1,"movieId":10,"downloadId":"SABNZBD_NZO_A","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_complete:1:NOMOVIE', '{"clientId":1,"movieId":0,"downloadId":"NOMOVIE","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_pending:1:NOMOVIE', '{"clientId":1,"movieId":11,"downloadId":"NOMOVIE","completedAt":"2026-12-09T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_complete:1:REUSE', '{"clientId":1,"movieId":10,"downloadId":"REUSE","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_pending:1:REUSE', '{"clientId":1,"movieId":11,"downloadId":"REUSE","completedAt":"2026-12-11T09:00:00Z"}', 'f', '9999'),
			('movie:download_import_pending:1:FRESH', '{"clientId":1,"movieId":11,"downloadId":"FRESH","completedAt":"2026-12-11T09:00:00Z"}', 'f', '9999');
		INSERT INTO history (movie_id, source_title, quality_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Mine', '{}', 'imported', 'SABnzbd_nzo_a', '{"downloadClientId":"1"}', '2026-12-10T11:00:00Z'),
			(10, 'Arrival.Other', '{}', 'imported', 'sabnzbd_NZO_A', '{"downloadClient":"sab2"}', '2026-12-10T11:30:00Z');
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
	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT client_id, download_id, client_download_id, origin, movie_id, state
		FROM download_jobs ORDER BY client_id, download_id, state`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var client, movie int64
		var id, spelling, origin, state string
		if err := rows.Scan(&client, &id, &spelling, &origin, &movie, &state); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %q %s movie=%d %s", client, id, spelling, origin, movie, state))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1 FRESH "" grab movie=11 import_blocked`,
		`1 NOMOVIE "" grab movie=11 import_blocked`,
		`1 REUSE "" external movie=11 import_blocked`,
		`1 REUSE "" grab movie=10 imported`,
		`1 SABNZBD_NZO_A "SABnzbd_nzo_a" grab movie=10 imported`,
		`2 SABNZBD_NZO_A "sabnzbd_NZO_A" grab movie=10 imported`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after 015:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A pending movie marker and the newest, incomplete TV import attempt of
// one client download cannot both be open jobs. 016 opens the TV attempt
// with its plan and receipts; 015 leaves the movie marker unconverted, in
// place for inspection, rather than open a job the upgrade then cannot
// add the TV one beside. The upgrade opens.
func TestMigration015LeavesAPendingMarkerWhoseIDAnIncompleteTVAttemptTakes(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "015")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't'), (11, 2, 'Dune', '/m/Dune', '/m', 1, 't');
		INSERT INTO series (id, tvdb_id, title, quality_profile_id, added_at) VALUES (20, 1, 'Severance', 1, 't');
		INSERT INTO episodes (id, series_id, season_number, episode_number) VALUES (1, 20, 1, 1);
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'qbittorrent', 'qbit');
		INSERT INTO metadata_cache (cache_key, payload_json, fetched_at, expires_at) VALUES
			('movie:download_import_complete:1:REUSE', '{"clientId":1,"movieId":10,"downloadId":"REUSE","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_pending:1:REUSE', '{"clientId":1,"movieId":11,"downloadId":"REUSE","completedAt":"2026-12-11T09:00:00Z"}', 'f', '9999'),
			('movie:download_import_pending:1:LONE', '{"clientId":1,"movieId":11,"downloadId":"LONE"}', 'f', '9999');
		INSERT INTO episode_import_attempts (id, client_id, download_id, generation, series_id, plan_json, created_at, completed_at) VALUES
			(1, 1, 'REUSE', 'g0', 20, '{"sourceRoot":"/d/Pack","episodeIds":[1],"videos":{"/d/Pack/e1.mkv":[1]}}', '2026-12-12T00:00:00Z', NULL),
			(2, 1, 'LONE', 'g0', 20, '{"sourceRoot":"/d/Lone","episodeIds":[1],"videos":{"/d/Lone/e1.mkv":[1]}}', '2026-12-12T00:00:00Z', NULL);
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
	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT client_id, download_id, media_type, coalesce(movie_id, 0), coalesce(series_id, 0), state
		FROM download_jobs ORDER BY client_id, download_id, media_type, state`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var client, movie, series int64
		var id, media, state string
		if err := rows.Scan(&client, &id, &media, &movie, &series, &state); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %s movie=%d series=%d %s", client, id, media, movie, series, state))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1 LONE series movie=0 series=20 import_blocked`,
		`1 REUSE movie movie=10 series=0 imported`,
		`1 REUSE series movie=0 series=20 import_blocked`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after the upgrade:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var left []string
	keys, err := s.ReaderDB().QueryContext(ctx, `SELECT cache_key FROM metadata_cache WHERE cache_key LIKE 'movie:download_%' ORDER BY cache_key`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = keys.Close() }()
	for keys.Next() {
		var k string
		if err := keys.Scan(&k); err != nil {
			t.Fatal(err)
		}
		left = append(left, k)
	}
	if err := keys.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"movie:download_import_pending:1:LONE", "movie:download_import_pending:1:REUSE"}; !slices.Equal(left, want) {
		t.Fatalf("movie markers left %v, want the two the TV attempts took the IDs of %v", left, want)
	}
}

// Migration 023 repairs, on a database an earlier release's 015 already
// converted, what history still tells: the client's spelling of each
// download ID, from that client's own import record, and an ID 015 left
// with a tab or newline. A job 015 did not write keeps its spelling.
func TestMigration023RepairsWhatTheReleased015Converted(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "023")
	const imported = `[{"title":"Imported before the upgrade","messages":["x"]}]`
	const interrupted = `[{"title":"Import interrupted before the upgrade","messages":["x"]}]`
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't'), (11, 2, 'Dune', '/m/Dune', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'sabnzbd', 'sab1'), (2, 'nzbget', 'nzb');
		INSERT INTO history (movie_id, source_title, quality_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Mine', '{}', 'imported', 'SABnzbd_nzo_a', '{"downloadClientId":"1"}', '2026-12-10T11:00:00Z'),
			(10, 'Arrival.Other', '{}', 'imported', 'sabnzbd_NZO_B', '{"downloadClient":"nzb"}', '2026-12-10T11:30:00Z');
	`); err != nil {
		t.Fatal(err)
	}
	for _, j := range []struct {
		client          int64
		id, spelling    string
		movie           int64
		state, messages string
	}{
		// What the released 015 wrote from the markers: the upper-cased ID.
		{1, "SABNZBD_NZO_A", "SABNZBD_NZO_A", 10, "imported", imported},
		{1, "SABNZBD_NZO_B", "SABNZBD_NZO_B", 10, "imported", imported},
		{1, "PEND", "PEND", 11, "import_blocked", interrupted},
		{2, "XYZ\t", "xyz\t", 11, "imported", imported},
		// Nothing but a tab: no ID once trimmed, so it stays as it is.
		{2, "\t", "\t", 10, "imported", imported},
		// A trimmed ID another job has already: it stays as it is.
		{2, "TAKEN", "TAKEN", 10, "imported", imported},
		{2, "TAKEN\t", "TAKEN\t", 10, "imported", imported},
		// Two spellings of one ID, both open: neither takes the trimmed
		// one from the other.
		{2, "PAIR\t", "PAIR\t", 10, "import_blocked", interrupted},
		{2, "PAIR\n", "PAIR\n", 11, "import_blocked", interrupted},
		// A job Telecine grabbed itself.
		{2, "4521", "4521", 11, "downloading", `[]`},
	} {
		if _, err := raw.ExecContext(ctx, `INSERT INTO download_jobs (client_id, download_id, client_download_id, generation, origin, media_type, movie_id, state, status_messages, added_at, created_at, updated_at)
			VALUES (?, ?, ?, '', 'grab', 'movie', ?, ?, ?, 't', 't', 't')`, j.client, j.id, j.spelling, j.movie, j.state, j.messages); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer func() { _ = s.Close() }()
	rows, err := s.ReaderDB().QueryContext(ctx, `SELECT client_id, download_id, client_download_id, state FROM download_jobs ORDER BY client_id, download_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var client int64
		var id, spelling, state string
		if err := rows.Scan(&client, &id, &spelling, &state); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %q %q %s", client, id, spelling, state))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1 "PEND" "" import_blocked`,
		`1 "SABNZBD_NZO_A" "SABnzbd_nzo_a" imported`,
		// Only another client's record spells it.
		`1 "SABNZBD_NZO_B" "" imported`,
		`2 "\t" "" imported`,
		`2 "4521" "4521" downloading`,
		`2 "PAIR\t" "" import_blocked`,
		`2 "PAIR\n" "" import_blocked`,
		`2 "TAKEN" "" imported`,
		`2 "TAKEN\t" "" imported`,
		`2 "XYZ" "xyz" imported`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("jobs after 023:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A database v0.4.0 upgraded, with the 015 it shipped, ends where one
// upgraded now does: 023 repairs, from history, what that 015 converted
// from the markers it then deleted. Both are built from the same legacy
// records through every migration, the shipped 015 read from its release.
// One thing stays: an ID that 015 kept with a tab, beside the job history
// gave the trimmed ID, cannot take that ID; it matches no client item and
// stays imported, as it was.
func TestADatabaseTheReleased015UpgradedEndsAsOneUpgradedNow(t *testing.T) {
	ctx := context.Background()
	const legacy = `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't'), (11, 2, 'Dune', '/m/Dune', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'qbittorrent', 'qbit'), (2, 'sabnzbd', 'sab');
		INSERT INTO metadata_cache (cache_key, payload_json, fetched_at, expires_at) VALUES
			('movie:download_import_complete:2:SABNZBD_NZO_A', '{"clientId":2,"movieId":10,"downloadId":"SABNZBD_NZO_A","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_complete:1:UPPER', '{"clientId":1,"movieId":10,"downloadId":"UPPER","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_complete:1:TABBED', '{"clientId":1,"movieId":11,"downloadId":"Tabbed` + "\\t" + `","completedAt":"2026-12-10T12:00:00Z"}', 'f', '9999'),
			('movie:download_import_pending:1:PEND', '{"clientId":1,"movieId":11,"downloadId":"Pend"}', 'f', '9999'),
			('movie:download_import_complete:1:BAD', '{not json', 'f', '9999');
		INSERT INTO history (movie_id, source_title, quality_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Sab', '{}', 'imported', 'SABnzbd_nzo_a', '{"downloadClientId":"2"}', '2026-12-10T11:00:00Z'),
			(11, 'Dune.Tabbed', '{}', 'imported', 'Tabbed', '{"downloadClientId":"1"}', '2026-12-10T11:00:00Z'),
			(11, 'Dune.Hist', '{}', 'imported', ' SABnzbd_nzo_x ', '{"downloadClient":"sab"}', '2026-12-03T00:00:00Z'),
			(10, 'Arrival.Same', '{}', 'imported', 'SameSec', '{"downloadClientId":"1"}', '2026-12-05T10:00:00Z'),
			(11, 'Dune.Same', '{}', 'imported', 'SameSec', '{"downloadClientId":"1"}', '2026-12-05T10:00:00.5Z'),
			(10, 'Arrival.Same', '{"quality":{"id":3}}', 'grabbed', 'SameSec', '{"downloadClientId":"1","indexer":"ArrivalIdx","protocol":"2"}', '2026-12-05T09:00:00Z'),
			(11, 'Dune.Same', '{"quality":{"id":7}}', 'grabbed', 'SameSec', '{"downloadClientId":"1","indexer":"DuneIdx","protocol":"1"}', '2026-12-05T09:30:00Z'),
			(10, 'Arrival.Only', '{}', 'imported', 'OnlyOld', '{"downloadClientId":"1"}', '2026-12-06T10:00:00Z'),
			(11, 'Dune.Only', '{}', 'imported', 'OnlyOld', '{"downloadClientId":"1"}', '2026-12-06T10:00:00.5Z'),
			(10, 'Arrival.Only', '{"quality":{"id":3}}', 'grabbed', 'OnlyOld', '{"downloadClientId":"1","indexer":"ArrivalIdx","protocol":"2"}', '2026-12-06T09:00:00Z');
	`
	upgrade := func(released bool) []string {
		dbPath := filepath.Join(t.TempDir(), "upgrade.db")
		raw := openAt(ctx, t, dbPath, "015")
		if _, err := raw.ExecContext(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		if released {
			// v0.4.0 ran its own 015 and 016, the last it shipped.
			body, err := os.ReadFile(filepath.Join("testdata", "v0.4.0-015_movie_jobs.sql"))
			if err != nil {
				t.Fatal(err)
			}
			tv, err := os.ReadFile(filepath.Join("migrations", "016_tv_jobs.sql"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, string(body)); err != nil {
				t.Fatalf("apply the released 015: %v", err)
			}
			if _, err := raw.ExecContext(ctx, string(tv)); err != nil {
				t.Fatalf("apply 016: %v", err)
			}
			if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations VALUES ('015_movie_jobs.sql', ?), ('016_tv_jobs.sql', ?)`, jobsNow, jobsNow); err != nil {
				t.Fatal(err)
			}
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := store.Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("upgrade (released 015: %v): %v", released, err)
		}
		defer func() { _ = s.Close() }()
		rows, err := s.ReaderDB().QueryContext(ctx, `SELECT client_id, download_id, client_download_id, origin, movie_id, state,
			release_title, added_at, coalesce(imported_at, ''), indexer, protocol, quality_json, coalesce(json_extract(grab_json, '$.title'), '')
			FROM download_jobs ORDER BY client_id, download_id, state`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var client, movie int64
			var id, spelling, origin, state, title, added, imported, indexer, protocol, quality, grabbed string
			if err := rows.Scan(&client, &id, &spelling, &origin, &movie, &state, &title, &added, &imported, &indexer, &protocol, &quality, &grabbed); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%d %q %q %s movie=%d %s %q %s %s", client, id, spelling, origin, movie, state, title, added, imported))
			if indexer+protocol+quality+grabbed != "" {
				got = append(got, fmt.Sprintf("  grab %q %q %s %q", indexer, protocol, quality, grabbed))
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Two imports under one ID in the same second, the later with a
	// fraction: the job is the later one's, Dune's, with Dune's grab,
	// though the released 015 sorted the whole second after its fractions
	// and took Arrival's, and 020 then gave it Arrival's grab.
	want := []string{
		// Only the older movie was grabbed under that ID: the job's grab
		// stays unknown.
		`1 "ONLYOLD" "OnlyOld" grab movie=11 imported "Dune.Only" 2026-12-06T10:00:00.5Z 2026-12-06T10:00:00.5Z`,
		`1 "PEND" "Pend" grab movie=11 import_blocked "" f `,
		`1 "SAMESEC" "SameSec" grab movie=11 imported "Dune.Same" 2026-12-05T10:00:00.5Z 2026-12-05T10:00:00.5Z`,
		`  grab "DuneIdx" "usenet" {"quality":{"id":7}} "Dune.Same"`,
		`1 "TABBED" "Tabbed" grab movie=11 imported "" 2026-12-10T12:00:00Z 2026-12-10T12:00:00Z`,
		`1 "UPPER" "" grab movie=10 imported "" 2026-12-10T12:00:00Z 2026-12-10T12:00:00Z`,
		`2 "SABNZBD_NZO_A" "SABnzbd_nzo_a" grab movie=10 imported "" 2026-12-10T12:00:00Z 2026-12-10T12:00:00Z`,
		`2 "SABNZBD_NZO_X" "SABnzbd_nzo_x" grab movie=11 imported "Dune.Hist" 2026-12-03T00:00:00Z 2026-12-03T00:00:00Z`,
	}
	if got := upgrade(false); !slices.Equal(got, want) {
		t.Errorf("jobs after upgrading now:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The released 015 kept the marker's ID with its tab, so history's
	// import of the trimmed ID converted to a job of its own.
	want[4] = `1 "TABBED" "Tabbed" grab movie=11 imported "Dune.Tabbed" 2026-12-10T11:00:00Z 2026-12-10T11:00:00Z`
	want = slices.Insert(want, 5, `1 "TABBED\t" "Tabbed\t" grab movie=11 imported "" 2026-12-10T12:00:00Z 2026-12-10T12:00:00Z`)
	if got := upgrade(true); !slices.Equal(got, want) {
		t.Errorf("jobs after upgrading through the released 015:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A job 023 moves to the movie history says it imported finds that movie's
// grab again though history keeps its download ID with a tab or newline:
// the job's ID is the trimmed one.
func TestMigration023FindsARepairedJobsGrabWhoseIDCarriesATabOrNewline(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "023")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't'), (11, 2, 'Dune', '/m/Dune', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'qbittorrent', 'qbit');
		INSERT INTO history (movie_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Same', '{}', '[]', 'imported', 'SameSec', '{"downloadClientId":"1"}', '2026-12-05T10:00:00Z'),
			(11, 'Dune.Same', '{}', '[]', 'imported', 'SameSec', '{"downloadClientId":"1"}', '2026-12-05T10:00:00.5Z'),
			(11, 'Dune.Same', '{"quality":{"id":7}}', '[]', 'grabbed', char(9) || 'SameSec' || char(10), '{"downloadClientId":"1","indexer":"DuneIdx","protocol":"1"}', '2026-12-05T09:30:00Z');
		INSERT INTO download_jobs (client_id, download_id, client_download_id, generation, origin, media_type, movie_id, state, status_messages,
			release_title, added_at, imported_at, grab_json, created_at, updated_at) VALUES
			(1, 'SAMESEC', 'SameSec', '', 'grab', 'movie', 10, 'imported', '[{"title":"Imported before the upgrade","messages":["x"]}]',
			 'Arrival.Same', '2026-12-05T10:00:00Z', '2026-12-05T10:00:00Z', '{}', 't', 't');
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
	var movie int64
	var indexer, protocol, grabbed string
	if err := s.ReaderDB().QueryRowContext(ctx, `SELECT movie_id, indexer, protocol, coalesce(json_extract(grab_json, '$.title'), '') FROM download_jobs`).
		Scan(&movie, &indexer, &protocol, &grabbed); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("movie=%d %q %q %q", movie, indexer, protocol, grabbed); got != `movie=11 "DuneIdx" "usenet" "Dune.Same"` {
		t.Fatalf("repaired job = %s, want movie=11 with Dune's grab", got)
	}
}

// A job 023 repairs is bounded by the import of an earlier job of its
// client download ID spelled with a tab and a newline: the corrected
// movie's grab from before that import is the earlier download's, and
// the repaired job keeps no grab.
func TestMigration023BoundsARepairedJobByAnEarlierSpellingsImport(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	raw := openAt(ctx, t, dbPath, "023")
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, upgrade_allowed, cutoff, items_json) VALUES (1, 'HD', 1, 7, '[]');
		INSERT INTO movies (id, tmdb_id, title, path, root_folder_path, quality_profile_id, added_at) VALUES
			(10, 1, 'Arrival', '/m/Arrival', '/m', 1, 't'), (11, 2, 'Dune', '/m/Dune', '/m', 1, 't');
		INSERT INTO download_clients (id, kind, name) VALUES (1, 'qbittorrent', 'qbit');
		INSERT INTO history (movie_id, source_title, quality_json, languages_json, event_type, download_id, data_json, date) VALUES
			(10, 'Arrival.Same', '{}', '[]', 'imported', 'SameSec', '{"downloadClientId":"1"}', '2026-12-05T10:00:00Z'),
			(11, 'Dune.Same', '{}', '[]', 'imported', 'SameSec', '{"downloadClientId":"1"}', '2026-12-05T10:00:00.5Z'),
			(11, 'Dune.Earlier', '{"quality":{"id":7}}', '[]', 'grabbed', 'SameSec', '{"downloadClientId":"1","indexer":"EarlierIdx","protocol":"1"}', '2026-12-03T00:00:00Z');
		INSERT INTO download_jobs (id, client_id, download_id, client_download_id, generation, origin, media_type, movie_id, state, status_messages,
			release_title, added_at, imported_at, grab_json, created_at, updated_at) VALUES
			(1, 1, char(9) || 'SAMESEC' || char(10), 'SameSec', 'g0', 'grab', 'movie', 11, 'imported', '[]',
			 'Dune.Earlier', '2026-12-04T00:00:00Z', '2026-12-04T00:00:00Z', '{}', 't', 't'),
			(2, 1, 'SAMESEC', 'SameSec', '', 'grab', 'movie', 10, 'imported', '[{"title":"Imported before the upgrade","messages":["x"]}]',
			 'Arrival.Same', '2026-12-05T10:00:00Z', '2026-12-05T10:00:00Z', '{}', 't', 't');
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
	var movie int64
	var indexer, grabbed string
	if err := s.ReaderDB().QueryRowContext(ctx, `SELECT movie_id, indexer, coalesce(json_extract(grab_json, '$.title'), '') FROM download_jobs WHERE id = 2`).
		Scan(&movie, &indexer, &grabbed); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("movie=%d %q %q", movie, indexer, grabbed); got != `movie=11 "" ""` {
		t.Fatalf("repaired job = %s, want movie=11 with no grab", got)
	}
}
