package prowlarrimport

import (
	"archive/zip"
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/sqliteuri"
)

func createCleanlyClosedWALProwlarrDB(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open wal prowlarr.db: %v", err)
	}
	if _, err := db.Exec(`
		PRAGMA journal_mode=WAL;
		CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL);
		INSERT INTO Tags (Id, Label) VALUES (1, 'wal-backup-tag');
	`); err != nil {
		_ = db.Close()
		t.Fatalf("seed wal prowlarr.db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close wal prowlarr.db: %v", err)
	}

	isWAL, err := sqlitesnap.IsSQLiteWALHeader(dbPath)
	if err != nil {
		t.Fatalf("IsSQLiteWALHeader: %v", err)
	}
	if !isWAL {
		t.Fatalf("expected cleanly closed WAL DB %q to retain WAL header bytes", dbPath)
	}
	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected no -wal sidecar after clean close, got err=%v", err)
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("expected no -shm sidecar after clean close, got err=%v", err)
	}
}

func TestReadBackupZipWALModeReadsImmutableWithoutDoubleStaging(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	srcDB := filepath.Join(dir, "prowlarr.db")
	createCleanlyClosedWALProwlarrDB(t, srcDB)

	dbBytes, err := os.ReadFile(srcDB)
	if err != nil {
		t.Fatalf("read srcDB: %v", err)
	}

	// Build a backup ZIP containing ONLY the WAL-mode prowlarr.db and config.xml (no sidecars).
	zipPath := filepath.Join(dir, "prowlarr-wal.backup")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("prowlarr.db")
	if err != nil {
		t.Fatalf("create zip entry prowlarr.db: %v", err)
	}
	if _, err := w.Write(dbBytes); err != nil {
		t.Fatalf("write zip entry prowlarr.db: %v", err)
	}
	cw, err := zw.Create("config.xml")
	if err != nil {
		t.Fatalf("create zip entry config.xml: %v", err)
	}
	if _, err := cw.Write([]byte(`<Config><ApiKey>wal-zip-key-1234</ApiKey></Config>`)); err != nil {
		t.Fatalf("write zip entry config.xml: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := zf.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}

	// Hook offline WAL staging dir creation so ReadBackupZip itself proves zero double-staging.
	var stageCalls atomic.Int32
	origMkStageDir := mkStageDirFunc
	mkStageDirFunc = func(dir, pattern string) (string, error) {
		stageCalls.Add(1)
		return origMkStageDir(dir, pattern)
	}
	t.Cleanup(func() { mkStageDirFunc = origMkStageDir })

	snap, err := ReadBackupZip(ctx, zipPath, "")
	if err != nil {
		t.Fatalf("ReadBackupZip on WAL-mode DB: %v", err)
	}
	if stageCalls.Load() != 0 {
		t.Fatalf("ReadBackupZip unexpectedly invoked offline WAL staging %d time(s)", stageCalls.Load())
	}
	if snap.Source != "backup_zip" {
		t.Fatalf("snap.Source = %q, want backup_zip", snap.Source)
	}
	if snap.ProwlarrAPIKey != "wal-zip-key-1234" {
		t.Fatalf("snap.ProwlarrAPIKey = %q, want wal-zip-key-1234", snap.ProwlarrAPIKey)
	}
	var labels []string
	for _, tag := range snap.Tags {
		labels = append(labels, tag.Label)
	}
	if !slices.Equal(labels, []string{"wal-backup-tag"}) {
		t.Fatalf("unexpected tags from WAL backup zip: %v", labels)
	}

	detected, err := ReadSQLiteDB(ctx, zipPath, "")
	if err != nil || detected.Source != "backup_zip" || !slices.Equal(detected.Tags, snap.Tags) || stageCalls.Load() != 0 {
		t.Fatalf("expected ZIP signature to select the backup reader without staging, source=%q err=%v", detected.Source, err)
	}

	// Also verify readImmutableSQLiteFile opens the private WAL-mode file in place without
	// creating any staging copy in temp storage or sidecars next to the DB.
	missingTmp := filepath.Join(dir, "nonexistent-tmp-dir")
	t.Setenv("TMPDIR", missingTmp)
	t.Setenv("TEMP", missingTmp)
	t.Setenv("TMP", missingTmp)

	immSnap, err := readImmutableSQLiteFile(ctx, srcDB)
	if err != nil {
		t.Fatalf("readImmutableSQLiteFile should not stage or use temp dir, got: %v", err)
	}
	if len(immSnap.Tags) != 1 || immSnap.Tags[0].Label != "wal-backup-tag" {
		t.Fatalf("unexpected tags from readImmutableSQLiteFile: %+v", immSnap.Tags)
	}
	if _, err := os.Stat(srcDB + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("readImmutableSQLiteFile created unexpected -wal sidecar")
	}
	if _, err := os.Stat(srcDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("readImmutableSQLiteFile created unexpected -shm sidecar")
	}
}

func TestReadSQLiteDBLiveWALSnapshotIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "prowlarr-live-wal.db")

	writerDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open writer DB: %v", err)
	}
	defer func() { _ = writerDB.Close() }()

	if _, err := writerDB.ExecContext(ctx, `
		PRAGMA journal_mode=WAL;
		CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL);
		CREATE TABLE Indexers (
			Id INTEGER PRIMARY KEY,
			Name TEXT NOT NULL,
			Implementation TEXT NOT NULL,
			Settings TEXT NOT NULL,
			ConfigContract TEXT NOT NULL,
			Enable INTEGER NOT NULL DEFAULT 1,
			Priority INTEGER NOT NULL DEFAULT 25,
			Tags TEXT NOT NULL DEFAULT '[]'
		);
		INSERT INTO Tags (Id, Label) VALUES (1, 'orig-tag');
		INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, Enable, Priority, Tags)
		VALUES (1, 'OrigIndexer', 'Torznab', '{"baseUrl":"https://orig.example/api","apiKey":"k1"}', 'TorznabSettings', 1, 25, '[1]');
	`); err != nil {
		t.Fatalf("seed live WAL prowlarr.db: %v", err)
	}

	var hookErr error
	var hookRan atomic.Bool
	origHook := afterTagsReadHook
	afterTagsReadHook = func() {
		hookRan.Store(true)
		_, hookErr = writerDB.ExecContext(ctx, `
			INSERT INTO Tags (Id, Label) VALUES (2, 'concurrent-tag');
			INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, Enable, Priority, Tags)
			VALUES (2, 'ConcurrentIndexer', 'Torznab', '{"baseUrl":"https://new.example/api","apiKey":"k2"}', 'TorznabSettings', 1, 25, '[2]');
		`)
	}
	t.Cleanup(func() { afterTagsReadHook = origHook })

	snap, err := ReadSQLiteDB(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("ReadSQLiteDB on live WAL: %v", err)
	}
	if !hookRan.Load() {
		t.Fatal("expected afterTagsReadHook to run during snapshot read")
	}
	if hookErr != nil {
		t.Fatalf("concurrent writer commit failed: %v", hookErr)
	}
	if len(snap.Tags) != 1 || snap.Tags[0].Label != "orig-tag" {
		t.Fatalf("expected 1 original tag in snapshot, got %+v", snap.Tags)
	}
	if len(snap.Indexers) != 1 || snap.Indexers[0].Name != "OrigIndexer" {
		t.Fatalf("expected consistent snapshot with only OrigIndexer (no torn read of ConcurrentIndexer), got %+v", snap.Indexers)
	}
}

func TestSQLiteFileURIWindowsDrivePath(t *testing.T) {
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(1)")

	cases := []struct {
		name     string
		input    string
		wantURI  string
		wantHost string
		wantPath string
	}{
		{
			name:     "windows slash drive path with spaces and hash",
			input:    "C:/My Data/dir#1/prowlarr.db",
			wantURI:  "file:///C:/My%20Data/dir%231/prowlarr.db?_pragma=query_only%281%29&mode=ro",
			wantHost: "",
			wantPath: "/C:/My Data/dir#1/prowlarr.db",
		},
		{
			name:     "windows lowercase drive path",
			input:    "d:/data/prowlarr.db",
			wantURI:  "file:///d:/data/prowlarr.db?_pragma=query_only%281%29&mode=ro",
			wantHost: "",
			wantPath: "/d:/data/prowlarr.db",
		},
		{
			name:     "windows unc path preserves empty uri authority",
			input:    "//nas/media/prowlarr.db",
			wantURI:  "file:////nas/media/prowlarr.db?_pragma=query_only%281%29&mode=ro",
			wantHost: "",
			wantPath: "//nas/media/prowlarr.db",
		},
		{
			name:     "windows localhost unc path preserves empty uri authority",
			input:    "//localhost/share/prowlarr.db",
			wantURI:  "file:////localhost/share/prowlarr.db?_pragma=query_only%281%29&mode=ro",
			wantHost: "",
			wantPath: "//localhost/share/prowlarr.db",
		},
		{
			name:     "posix path",
			input:    "/var/lib/prowlarr/prowlarr.db",
			wantURI:  "file:///var/lib/prowlarr/prowlarr.db?_pragma=query_only%281%29&mode=ro",
			wantHost: "",
			wantPath: "/var/lib/prowlarr/prowlarr.db",
		},
		{
			name:     "relative path omits authority",
			input:    "tmp/telecine/prowlarr.db",
			wantURI:  "file:tmp/telecine/prowlarr.db?_pragma=query_only%281%29&mode=ro",
			wantHost: "",
			wantPath: "tmp/telecine/prowlarr.db",
		},
	}

	if filepath.Separator == '/' {
		cases = append(cases, struct {
			name     string
			input    string
			wantURI  string
			wantHost string
			wantPath string
		}{
			name:     "posix path preserves literal backslash",
			input:    `/tmp/a\b/prowlarr.db`,
			wantURI:  "file:///tmp/a%5Cb/prowlarr.db?_pragma=query_only%281%29&mode=ro",
			wantHost: "",
			wantPath: `/tmp/a\b/prowlarr.db`,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sqliteuri.File(tc.input, q)
			if got != tc.wantURI {
				t.Fatalf("sqliteuri.File(%q) = %q, want %q", tc.input, got, tc.wantURI)
			}
			parsed, err := url.Parse(got)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", got, err)
			}
			parsedPath := parsed.Path
			if parsedPath == "" {
				parsedPath = parsed.Opaque
			}
			if parsed.Host != tc.wantHost || parsedPath != tc.wantPath {
				t.Fatalf("parsed host=%q path=%q (opaque=%q), want host=%q path=%q", parsed.Host, parsed.Path, parsed.Opaque, tc.wantHost, tc.wantPath)
			}
		})
	}

	// Verify SQLite opens a real database via sqliteFileURI when the path contains a literal backslash on Unix.
	if filepath.Separator == '/' {
		ctx := context.Background()
		backslashDir := filepath.Join(t.TempDir(), `a\b`)
		if err := os.MkdirAll(backslashDir, 0o755); err != nil {
			t.Fatalf("mkdir backslash dir: %v", err)
		}
		dbPath := filepath.Join(backslashDir, "prowlarr.db")
		createCleanlyClosedWALProwlarrDB(t, dbPath)
		snap, err := readImmutableSQLiteFile(ctx, dbPath)
		if err != nil {
			t.Fatalf("readImmutableSQLiteFile with literal backslash: %v", err)
		}
		if len(snap.Tags) != 1 || snap.Tags[0].Label != "wal-backup-tag" {
			t.Fatalf("unexpected tags from backslash path: %+v", snap.Tags)
		}
	}

	// Verify SQLite accepts a relative file: URI produced by sqliteFileURI (e.g. relative TMPDIR).
	{
		ctx := context.Background()
		tmpDir := t.TempDir()
		dbPath := filepath.Join(tmpDir, "rel-prowlarr.db")
		createCleanlyClosedWALProwlarrDB(t, dbPath)
		t.Chdir(tmpDir)
		rq := url.Values{}
		rq.Set("mode", "ro")
		rq.Set("immutable", "1")
		rq.Add("_pragma", "query_only(1)")
		db, err := sql.Open("sqlite", sqliteuri.File(filepath.Base(dbPath), rq))
		if err != nil {
			t.Fatalf("sql.Open relative URI: %v", err)
		}
		defer func() { _ = db.Close() }()
		snap, err := readSQLiteSnapshot(ctx, db)
		if err != nil {
			t.Fatalf("readSQLiteSnapshot relative URI: %v", err)
		}
		if len(snap.Tags) != 1 || snap.Tags[0].Label != "wal-backup-tag" {
			t.Fatalf("unexpected tags from relative URI: %+v", snap.Tags)
		}
	}
}
