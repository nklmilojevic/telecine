package store_test

import (
	"context"
	"database/sql"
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
	if want := []string{"idx_file_ops_job", "idx_file_ops_open", "idx_file_ops_refused_removals"}; !slices.Equal(indexes, want) {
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
