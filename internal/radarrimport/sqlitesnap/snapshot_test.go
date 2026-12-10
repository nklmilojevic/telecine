package sqlitesnap

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/sqliteuri"
)

func seedWALTestDB(t *testing.T, dbPath string, rows []string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if _, err := db.Exec(`
		PRAGMA journal_mode=WAL;
		PRAGMA wal_autocheckpoint=0;
		CREATE TABLE IF NOT EXISTS items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
	`); err != nil {
		_ = db.Close()
		t.Fatalf("init db: %v", err)
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO items (name) VALUES (?)`, r); err != nil {
			_ = db.Close()
			t.Fatalf("insert %q: %v", r, err)
		}
	}
	return db
}

func readItemNames(t *testing.T, dbPath string, mode string) []string {
	t.Helper()
	q := url.Values{}
	q.Set("mode", mode)
	db, err := sql.Open("sqlite", sqliteuri.File(dbPath, q))
	if err != nil {
		t.Fatalf("open %q (%s): %v", dbPath, mode, err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT name FROM items ORDER BY id`)
	if err != nil {
		t.Fatalf("query items: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan item: %v", err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}
	return out
}

func TestSnapshotConsistentLiveWALAndClosedTransitionNoSidecars(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "live.db")

	liveDB := seedWALTestDB(t, srcDB, []string{"from-live-wal"})
	t.Cleanup(func() { _ = liveDB.Close() })
	sidecars := []string{srcDB + "-wal", srcDB + "-shm"}
	before := make([]os.FileInfo, len(sidecars))
	for i, path := range sidecars {
		fi, err := os.Stat(path)
		if err != nil || fi.Size() == 0 {
			t.Fatalf("expected nonempty source sidecar %q, info=%v err=%v", path, fi, err)
		}
		before[i] = fi
	}

	// 1. Live WAL snapshot succeeds via live-ro VFS without creating/removing sidecars.
	liveDst := filepath.Join(t.TempDir(), "live-snap.db")
	if err := SnapshotConsistent(ctx, srcDB, liveDst); err != nil {
		t.Fatalf("SnapshotConsistent on live WAL: %v", err)
	}
	for i, path := range sidecars {
		fi, err := os.Stat(path)
		if err != nil || !os.SameFile(before[i], fi) {
			t.Fatalf("source sidecar %q did not survive the live snapshot: %v", path, err)
		}
	}
	got := readItemNames(t, liveDst, "ro")
	if len(got) != 1 || got[0] != "from-live-wal" {
		t.Fatalf("unexpected live snapshot rows: %v", got)
	}

	// 2. Simulate the last writer closing AFTER -shm was detected and BEFORE
	// live VACUUM INTO opens srcDB. Our VFS must refuse creating -wal/-shm,
	// fall back to locked offline staging, and leave ZERO sidecars next to srcDB.
	var closeOnce sync.Once
	hooksMu.Lock()
	beforeLiveOpenFn = func(absSrc string) {
		closeOnce.Do(func() {
			_ = liveDB.Close()
		})
	}
	hooksMu.Unlock()
	t.Cleanup(func() {
		hooksMu.Lock()
		beforeLiveOpenFn = nil
		hooksMu.Unlock()
	})

	raceDst := filepath.Join(t.TempDir(), "race-snap.db")
	if err := SnapshotConsistent(ctx, srcDB, raceDst); err != nil {
		t.Fatalf("SnapshotConsistent across writer shutdown race: %v", err)
	}
	if _, err := os.Stat(srcDB + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("writer-shutdown fallback left unexpected -wal sidecar: err=%v", err)
	}
	if _, err := os.Stat(srcDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("writer-shutdown fallback left unexpected -shm sidecar: err=%v", err)
	}
	gotRace := readItemNames(t, raceDst, "rw")
	if len(gotRace) != 1 || gotRace[0] != "from-live-wal" {
		t.Fatalf("unexpected race-fallback snapshot rows: %v", gotRace)
	}
}

func TestSnapshotConsistentRechecksSHMAfterBusyProbe(t *testing.T) {
	ctx := context.Background()
	srcDB := filepath.Join(t.TempDir(), "transition.db")
	if err := seedWALTestDB(t, srcDB, []string{"initial"}).Close(); err != nil {
		t.Fatalf("close initial db: %v", err)
	}
	if _, err := os.Stat(srcDB + "-shm"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want no SHM before snapshot, got %v", err)
	}
	hooksMu.Lock()
	beforeLockProbeFn = func(path string) {
		writer := seedWALTestDB(t, path, []string{"committed before probe"})
		t.Cleanup(func() { _ = writer.Close() })
	}
	hooksMu.Unlock()
	t.Cleanup(func() {
		hooksMu.Lock()
		beforeLockProbeFn = nil
		hooksMu.Unlock()
	})

	dstDB := filepath.Join(t.TempDir(), "snapshot.db")
	if err := SnapshotConsistent(ctx, srcDB, dstDB); err != nil {
		t.Fatalf("snapshot after WAL writer opens: %v", err)
	}
	if got := readItemNames(t, dstDB, "ro"); len(got) != 2 || got[0] != "initial" || got[1] != "committed before probe" {
		t.Fatalf("unexpected snapshot rows: %v", got)
	}
}

func TestSnapshotConsistentRejectsJournalModeChangeBeforeStaging(t *testing.T) {
	srcDB := filepath.Join(t.TempDir(), "transition.db")
	if err := seedWALTestDB(t, srcDB, []string{"initial"}).Close(); err != nil {
		t.Fatalf("close initial db: %v", err)
	}
	hooksMu.Lock()
	beforeStageLockFn = func(path string) {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatalf("open source: %v", err)
		}
		defer func() { _ = db.Close() }()
		var mode string
		if err := db.QueryRow(`PRAGMA journal_mode=DELETE`).Scan(&mode); err != nil || mode != "delete" {
			t.Fatalf("switch to rollback journaling: mode=%q err=%v", mode, err)
		}
	}
	hooksMu.Unlock()
	t.Cleanup(func() {
		hooksMu.Lock()
		beforeStageLockFn = nil
		hooksMu.Unlock()
	})

	dstDB := filepath.Join(t.TempDir(), "snapshot.db")
	if err := SnapshotConsistent(context.Background(), srcDB, dstDB); err == nil || !strings.Contains(err.Error(), "no longer in WAL mode") {
		t.Fatalf("want journal-mode rejection, got %v", err)
	}
	if _, err := os.Stat(dstDB); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want no staged DB after journal-mode rejection, got %v", err)
	}
}

func TestStageOfflineWALRechecksSHMOnLockContention(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "transition.db")

	// Start with a cleanly closed WAL DB (no -shm).
	db := seedWALTestDB(t, srcDB, []string{"initial"})
	if err := db.Close(); err != nil {
		t.Fatalf("close initial db: %v", err)
	}
	if _, err := os.Stat(srcDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("expected no -shm after clean close, err=%v", err)
	}

	// Subtest 1: Lock contention while -shm is still absent MUST preserve the lock error.
	hooksMu.Lock()
	openAndLockSourceFn = func(path string) (*sourceFile, error) {
		return nil, ErrLockContended
	}
	hooksMu.Unlock()
	t.Cleanup(func() {
		hooksMu.Lock()
		openAndLockSourceFn = OpenAndLockSource
		beforeStageLockFn = nil
		hooksMu.Unlock()
	})

	errNoSHM := SnapshotConsistent(ctx, srcDB, filepath.Join(t.TempDir(), "no-shm.db"))
	if !errors.Is(errNoSHM, ErrLockContended) {
		t.Fatalf("expected ErrLockContended when -shm is absent, got %v", errNoSHM)
	}

	// Subtest 2: Active WAL writer opens the DB (creating -shm) and causes lock
	// contention before offline lock acquisition. StageOfflineWALFiles must recheck
	// -shm, return ErrLiveSHMAppeared, and SnapshotConsistent must fall back to live snapshot.
	var (
		openOnce sync.Once
		writerDB *sql.DB
		setupErr error
	)
	hooksMu.Lock()
	beforeStageLockFn = func(absSrc string) {
		openOnce.Do(func() {
			writerDB, setupErr = sql.Open("sqlite", absSrc)
			if setupErr != nil {
				return
			}
			_, setupErr = writerDB.Exec(`INSERT INTO items (name) VALUES ('concurrent-writer')`)
		})
	}
	hooksMu.Unlock()
	t.Cleanup(func() {
		if writerDB != nil {
			_ = writerDB.Close()
		}
	})

	dstDB := filepath.Join(t.TempDir(), "transition-snap.db")
	if err := SnapshotConsistent(ctx, srcDB, dstDB); err != nil {
		t.Fatalf("SnapshotConsistent across offline->live contention transition: %v (setupErr=%v)", err, setupErr)
	}
	if setupErr != nil {
		t.Fatalf("hook setup failed: %v", setupErr)
	}

	got := readItemNames(t, dstDB, "ro")
	if len(got) != 2 || got[0] != "initial" || got[1] != "concurrent-writer" {
		t.Fatalf("expected live fallback to capture both committed rows, got %v", got)
	}
}

func TestStageOfflineWALWritesDirectlyWithoutExtraVacuumAndCleansPartial(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	srcDB := filepath.Join(srcDir, "live-for-offline-copy.db")

	liveDB := seedWALTestDB(t, srcDB, []string{"in-main"})
	if _, err := liveDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		_ = liveDB.Close()
		t.Fatalf("checkpoint: %v", err)
	}
	if _, err := liveDB.Exec(`INSERT INTO items (name) VALUES ('only-in-wal')`); err != nil {
		_ = liveDB.Close()
		t.Fatalf("insert wal-only row: %v", err)
	}

	// Capture an offline DB + nonempty WAL fixture WITHOUT -shm.
	offDir := t.TempDir()
	offDB := filepath.Join(offDir, "offline.db")
	dbBytes, err := os.ReadFile(srcDB)
	if err != nil {
		_ = liveDB.Close()
		t.Fatalf("read srcDB: %v", err)
	}
	walBytes, err := os.ReadFile(srcDB + "-wal")
	if err != nil || len(walBytes) == 0 {
		_ = liveDB.Close()
		t.Fatalf("read srcDB-wal: len=%d err=%v", len(walBytes), err)
	}
	_ = liveDB.Close()

	if err := os.WriteFile(offDB, dbBytes, 0o600); err != nil {
		t.Fatalf("write offDB: %v", err)
	}
	if err := os.WriteFile(offDB+"-wal", walBytes, 0o600); err != nil {
		t.Fatalf("write offDB-wal: %v", err)
	}

	// Stage offline WAL directly into dstDir without touching TMPDIR.
	dstDir := t.TempDir()
	dstDB := filepath.Join(dstDir, "preview.db")
	missingTmp := filepath.Join(dstDir, "missing-tmp")
	t.Setenv("TMPDIR", missingTmp)
	t.Setenv("TEMP", missingTmp)
	t.Setenv("TMP", missingTmp)

	if err := SnapshotConsistent(ctx, offDB, dstDB); err != nil {
		t.Fatalf("SnapshotConsistent on offline DB+WAL without TMPDIR: %v", err)
	}
	if _, err := os.Stat(dstDB + "-wal"); err != nil {
		t.Fatalf("expected direct staged -wal file at %q: %v", dstDB+"-wal", err)
	}
	if _, err := os.Stat(offDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("offline snapshot created unexpected -shm next to source")
	}

	// Opening dstDB rw recovers the copied WAL and sees both rows.
	got := readItemNames(t, dstDB, "rw")
	if len(got) != 2 || got[0] != "in-main" || got[1] != "only-in-wal" {
		t.Fatalf("unexpected recovered rows from direct offline staging: %v", got)
	}

	t.Run("existing empty SHM", func(t *testing.T) {
		if err := os.WriteFile(offDB+"-shm", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dstDir, "preview-empty-shm.db")
		if err := SnapshotConsistent(ctx, offDB, dst); err != nil {
			t.Fatal(err)
		}
		if got := readItemNames(t, dst, "rw"); len(got) != 2 || got[0] != "in-main" || got[1] != "only-in-wal" {
			t.Fatalf("did not recover committed WAL row: %v", got)
		}
		for _, src := range []struct {
			path string
			want []byte
		}{{offDB, dbBytes}, {offDB + "-wal", walBytes}, {offDB + "-shm", nil}} {
			if data, err := os.ReadFile(src.path); err != nil || !bytes.Equal(data, src.want) {
				t.Fatalf("source changed at %s, err=%v", src.path, err)
			}
		}
	})

	blockedDst := filepath.Join(dstDir, "blocked.db")
	if err := os.Mkdir(blockedDst+"-wal", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blockedDst+"-wal", "sentinel"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StageOfflineWALFiles(ctx, offDB, blockedDst); !errors.Is(err, os.ErrExist) {
		t.Fatalf("want staging to reject an occupied destination sidecar, got %v", err)
	}
	if _, err := os.Stat(blockedDst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("occupied destination sidecar must not leave a staged database, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(blockedDst+"-wal", "sentinel")); err != nil {
		t.Fatalf("existing sidecar contents changed: %v", err)
	}
}

func TestSnapshotConsistentRejectsOccupiedOrAliasedDestination(t *testing.T) {
	for _, live := range []bool{true, false} {
		name := "live WAL"
		if !live {
			name = "offline WAL"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			src := filepath.Join(dir, "source.db")
			writer := seedWALTestDB(t, src, []string{"original"})
			defer func() { _ = writer.Close() }()
			if !live {
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Stat(src)
			if err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(dir, "occupied.db")
			if err := os.WriteFile(dst, []byte("sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{dst, src} {
				if err := SnapshotConsistent(ctx, src, path); !errors.Is(err, os.ErrExist) {
					t.Fatalf("wanted occupied destination error for %q, got %v", path, err)
				}
			}
			if got, err := os.ReadFile(dst); err != nil || string(got) != "sentinel" {
				t.Fatalf("existing destination changed, err=%v", err)
			}
			if after, err := os.Stat(src); err != nil || !sameFileSnapshot(before, after) {
				t.Fatalf("source file changed, err=%v", err)
			}
			if got := readItemNames(t, src, "rw"); len(got) != 1 || got[0] != "original" {
				t.Fatalf("source contents changed: %v", got)
			}
		})
	}
}

type cancelAfterNReadsReader struct {
	cancel     context.CancelFunc
	maxReads   int
	reads      int
	chunkValue byte
}

func (r *cancelAfterNReadsReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads > r.maxReads+1 {
		return 0, errors.New("read budget exceeded after cancellation")
	}
	if r.reads >= r.maxReads {
		r.cancel()
	}
	for i := range p {
		p[i] = r.chunkValue
	}
	return len(p), nil
}

func TestCopyReaderToFileContextAbortsPromptlyOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dstPath := filepath.Join(t.TempDir(), "staged.db")
	reader := &cancelAfterNReadsReader{
		cancel:     cancel,
		maxReads:   2,
		chunkValue: 'x',
	}

	err := CopyReaderToFileContext(ctx, reader, dstPath)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if reader.reads > 3 {
		t.Fatalf("expected bounded stop after cancellation, got %d reads", reader.reads)
	}
	if _, statErr := os.Stat(dstPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected partial staged file removed on cancellation, statErr=%v", statErr)
	}
}

func TestCopyReaderToFileContextPreCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	dstPath := filepath.Join(t.TempDir(), "never-created.db")
	err := CopyReaderToFileContext(ctx, strings.NewReader("payload"), dstPath)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, statErr := os.Stat(dstPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no file created when context already canceled, statErr=%v", statErr)
	}
}

func TestCopyReaderToFileContextPropagatesReadError(t *testing.T) {
	sentinel := errors.New("boom-read")
	pr, pw := io.Pipe()
	_ = pw.CloseWithError(sentinel)

	dstPath := filepath.Join(t.TempDir(), "err.db")
	err := CopyReaderToFileContext(context.Background(), pr, dstPath)
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel read error, got %v", err)
	}
	if _, statErr := os.Stat(dstPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected partial file removed on read error, statErr=%v", statErr)
	}
}

func TestOpenLiveReadOnlyLiveWALDoesNotFlagSidecarBlocked(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "active-wal.db")

	liveDB := seedWALTestDB(t, srcDB, []string{"from-live-wal"})
	defer func() { _ = liveDB.Close() }()

	if _, err := os.Stat(srcDB + "-shm"); err != nil {
		t.Fatalf("expected -shm while live writer open: %v", err)
	}

	roDB, guard, cleanup, err := OpenLiveReadOnly(srcDB)
	if err != nil {
		t.Fatalf("OpenLiveReadOnly: %v", err)
	}
	var got string
	queryErr := roDB.QueryRowContext(ctx, `SELECT name FROM items LIMIT 1`).Scan(&got)
	_ = roDB.Close()
	cleanup()
	if queryErr != nil {
		t.Fatalf("query active WAL via OpenLiveReadOnly: %v", queryErr)
	}
	if got != "from-live-wal" {
		t.Fatalf("unexpected row from OpenLiveReadOnly: %q", got)
	}
	if guard.WasSidecarBlocked() {
		t.Fatalf("expected !guard.WasSidecarBlocked() after normal OpenLiveReadOnly query on active WAL")
	}

	// Closing the live writer removes -wal/-shm; a subsequent live-ro query must
	// refuse sidecar creation, set WasSidecarBlocked(), and leave zero sidecars.
	if err := liveDB.Close(); err != nil {
		t.Fatalf("close liveDB: %v", err)
	}
	roDB2, guard2, cleanup2, err := OpenLiveReadOnly(srcDB)
	if err != nil {
		t.Fatalf("OpenLiveReadOnly on closed WAL: %v", err)
	}
	var dummy string
	closedErr := roDB2.QueryRowContext(ctx, `SELECT name FROM items LIMIT 1`).Scan(&dummy)
	_ = roDB2.Close()
	cleanup2()
	if closedErr == nil {
		t.Fatalf("expected error querying closed WAL via live-ro VFS without -shm")
	}
	if !guard2.WasSidecarBlocked() {
		t.Fatalf("expected guard.WasSidecarBlocked() after querying closed WAL without -shm (err=%v)", closedErr)
	}
	if _, err := os.Stat(srcDB + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected no -wal created by live-ro VFS, stat err=%v", err)
	}
	if _, err := os.Stat(srcDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("expected no -shm created by live-ro VFS, stat err=%v", err)
	}
}

func TestOpenLiveReadOnlyAttributesMissingSidecarToOneOpen(t *testing.T) {
	src := filepath.Join(t.TempDir(), "closed-wal.db")
	if err := seedWALTestDB(t, src, []string{"committed"}).Close(); err != nil {
		t.Fatal(err)
	}
	first, firstGuard, closeFirst, err := OpenLiveReadOnly(src)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFirst()
	defer func() { _ = first.Close() }()
	second, secondGuard, closeSecond, err := OpenLiveReadOnly(src)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSecond()
	defer func() { _ = second.Close() }()

	var name string
	if err := first.QueryRow(`SELECT name FROM items`).Scan(&name); err == nil || !firstGuard.WasSidecarBlocked() {
		t.Fatalf("first reader should report a blocked sidecar, got %v", err)
	}
	if secondGuard.WasSidecarBlocked() {
		t.Fatal("the first reader marked the second reader's guard")
	}
	if err := second.QueryRow(`SELECT name FROM items`).Scan(&name); err == nil || !secondGuard.WasSidecarBlocked() {
		t.Fatalf("second reader should report its own blocked sidecar, got %v", err)
	}
}

func TestOpenLiveReadOnlyDoesNotClassifyUnreadableWALAsMissing(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires POSIX file permissions and an unprivileged user")
	}
	src := filepath.Join(t.TempDir(), "live.db")
	writer := seedWALTestDB(t, src, []string{"committed"})
	defer func() { _ = writer.Close() }()
	walPath := src + "-wal"
	if err := os.Chmod(walPath, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(walPath, 0o600) }()

	db, guard, cleanup, err := OpenLiveReadOnly(src)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer func() { _ = db.Close() }()
	var name string
	if err := db.QueryRow(`SELECT name FROM items`).Scan(&name); err == nil {
		t.Fatal("expected query to fail on an unreadable WAL")
	}
	if guard.WasSidecarBlocked() {
		t.Fatal("unreadable WAL was classified as a missing sidecar")
	}
}

func TestProbeNotExclusivelyLockedWALScenarios(t *testing.T) {
	ctx := context.Background()

	t.Run("closed_wal_creates_no_sidecars", func(t *testing.T) {
		srcDB := filepath.Join(t.TempDir(), "closed-wal.db")
		db := seedWALTestDB(t, srcDB, []string{"row1"})
		if err := db.Close(); err != nil {
			t.Fatalf("close seed db: %v", err)
		}
		if _, err := os.Stat(srcDB + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("expected no -wal after clean close, err=%v", err)
		}
		if _, err := os.Stat(srcDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("expected no -shm after clean close, err=%v", err)
		}

		if err := ProbeNotExclusivelyLocked(ctx, srcDB); err != nil {
			t.Fatalf("ProbeNotExclusivelyLocked on closed WAL: %v", err)
		}
		if _, err := os.Stat(srcDB + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("ProbeNotExclusivelyLocked created unexpected -wal: err=%v", err)
		}
		if _, err := os.Stat(srcDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("ProbeNotExclusivelyLocked created unexpected -shm: err=%v", err)
		}
	})

	t.Run("offline_nonempty_wal_no_shm", func(t *testing.T) {
		liveDir := t.TempDir()
		livePath := filepath.Join(liveDir, "src.db")
		liveDB := seedWALTestDB(t, livePath, []string{"in-wal"})
		dbBytes, err := os.ReadFile(livePath)
		if err != nil {
			_ = liveDB.Close()
			t.Fatalf("read src db: %v", err)
		}
		walBytes, err := os.ReadFile(livePath + "-wal")
		if err != nil || len(walBytes) == 0 {
			_ = liveDB.Close()
			t.Fatalf("read src -wal: len=%d err=%v", len(walBytes), err)
		}
		_ = liveDB.Close()

		offDB := filepath.Join(t.TempDir(), "offline-wal.db")
		if err := os.WriteFile(offDB, dbBytes, 0o600); err != nil {
			t.Fatalf("write offDB: %v", err)
		}
		if err := os.WriteFile(offDB+"-wal", walBytes, 0o600); err != nil {
			t.Fatalf("write offDB-wal: %v", err)
		}

		if err := ProbeNotExclusivelyLocked(ctx, offDB); err != nil {
			t.Fatalf("ProbeNotExclusivelyLocked on offline nonempty WAL without -shm: %v", err)
		}
		if _, err := os.Stat(offDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("ProbeNotExclusivelyLocked created unexpected -shm: err=%v", err)
		}
	})

	t.Run("readonly_dir_closed_wal", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("skipping POSIX chmod read-only dir test on Windows or as root")
		}
		roDir := filepath.Join(t.TempDir(), "rodir")
		if err := os.Mkdir(roDir, 0o700); err != nil {
			t.Fatalf("mkdir rodir: %v", err)
		}
		srcDB := filepath.Join(roDir, "ro-wal.db")
		db := seedWALTestDB(t, srcDB, []string{"row1"})
		if err := db.Close(); err != nil {
			t.Fatalf("close seed db: %v", err)
		}
		if err := os.Chmod(srcDB, 0o400); err != nil {
			t.Fatalf("chmod db 0400: %v", err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatalf("chmod dir 0500: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(roDir, 0o700)
			_ = os.Chmod(srcDB, 0o600)
		})

		if err := ProbeNotExclusivelyLocked(ctx, srcDB); err != nil {
			t.Fatalf("ProbeNotExclusivelyLocked in read-only dir: %v", err)
		}
	})

	t.Run("live_wal_reports_active_writer_without_removing_sidecars", func(t *testing.T) {
		srcDB := filepath.Join(t.TempDir(), "live-wal.db")
		liveDB := seedWALTestDB(t, srcDB, []string{"live"})
		defer func() { _ = liveDB.Close() }()

		err := ProbeNotExclusivelyLocked(ctx, srcDB)
		if err == nil || !IsSQLiteBusyOrLocked(err) {
			t.Fatalf("expected busy/locked error probing live WAL with active writer, got %v", err)
		}
		if _, statErr := os.Stat(srcDB + "-wal"); statErr != nil {
			t.Fatalf("expected live -wal preserved after probe: %v", statErr)
		}
		if _, statErr := os.Stat(srcDB + "-shm"); statErr != nil {
			t.Fatalf("expected live -shm preserved after probe: %v", statErr)
		}
	})

	t.Run("exclusively_locked_wal", func(t *testing.T) {
		srcDB := filepath.Join(t.TempDir(), "exclusive-wal.db")
		seed := seedWALTestDB(t, srcDB, []string{"initial"})
		if err := seed.Close(); err != nil {
			t.Fatalf("close seed db: %v", err)
		}

		q := url.Values{}
		q.Add("_pragma", "locking_mode(EXCLUSIVE)")
		q.Add("_pragma", "busy_timeout(0)")
		exclDB, err := sql.Open("sqlite", sqliteuri.File(srcDB, q))
		if err != nil {
			t.Fatalf("open exclusive writer: %v", err)
		}
		exclDB.SetMaxOpenConns(1)
		defer func() { _ = exclDB.Close() }()

		if _, err := exclDB.Exec(`INSERT INTO items (name) VALUES ('held-exclusive')`); err != nil {
			t.Fatalf("exclusive insert: %v", err)
		}

		err = ProbeNotExclusivelyLocked(ctx, srcDB)
		if err == nil {
			t.Fatalf("expected lock error for exclusively locked WAL DB, got nil")
		}
		if !IsSQLiteBusyOrLocked(err) {
			t.Fatalf("expected IsSQLiteBusyOrLocked(err) == true, got %v", err)
		}
	})
}

func TestOfflineSQLiteLockExcludesSecondStagingHandle(t *testing.T) {
	src := filepath.Join(t.TempDir(), "closed-wal.db")
	if err := seedWALTestDB(t, src, []string{"committed"}).Close(); err != nil {
		t.Fatal(err)
	}
	first, err := OpenAndLockSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := OpenAndLockSource(src); !errors.Is(err, ErrLockContended) {
		if second != nil {
			_ = second.Close()
		}
		_ = first.Close()
		t.Fatalf("expected lock contention for second staging handle, got %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := StageOfflineWALFiles(context.Background(), src, filepath.Join(t.TempDir(), "staged.db")); err != nil {
		t.Fatalf("staging after lock release: %v", err)
	}
}

func TestOfflineSQLiteLockExcludesExternalWriter(t *testing.T) {
	const sourceEnv = "TELECINE_TEST_OFFLINE_SQLITE_WRITER_DB"
	const blockedEnv = "TELECINE_TEST_OFFLINE_SQLITE_WRITER_BLOCKED"
	if src := os.Getenv(sourceEnv); src != "" {
		q := url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(0)"}}
		db, err := sql.Open("sqlite", sqliteuri.File(src, q))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		_, err = db.Exec(`INSERT INTO items (name) VALUES ('external write')`)
		if os.Getenv(blockedEnv) == "1" {
			if !IsSQLiteBusyOrLocked(err) {
				t.Fatalf("expected BUSY or LOCKED, got %v", err)
			}
		} else if err != nil {
			t.Fatalf("insert after lock release: %v", err)
		}
		return
	}

	src := filepath.Join(t.TempDir(), "closed-wal.db")
	if err := seedWALTestDB(t, src, []string{"committed"}).Close(); err != nil {
		t.Fatal(err)
	}
	runWriter := func(blocked string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOfflineSQLiteLockExcludesExternalWriter$")
		cmd.Env = append(os.Environ(), sourceEnv+"="+src, blockedEnv+"="+blocked)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("external writer (blocked=%s): %v\n%s", blocked, err, out)
		}
	}
	locked, err := OpenAndLockSource(src)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if locked != nil {
			_ = locked.Close()
		}
	})
	runWriter("1")
	err = locked.Close()
	locked = nil
	if err != nil {
		t.Fatal(err)
	}
	runWriter("0")
	if got := readItemNames(t, src, "rw"); len(got) != 2 || got[0] != "committed" || got[1] != "external write" {
		t.Fatalf("unexpected rows after external write: %v", got)
	}
}
