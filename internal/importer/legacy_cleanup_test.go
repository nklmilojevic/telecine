package importer

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type legacyEnv struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	dir     string
	movies  string
	dl      string
	bin     string
	dataDir string
}

func newLegacyEnv(t *testing.T) *legacyEnv {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &legacyEnv{t: t, ctx: context.Background(), dir: dir,
		movies: filepath.Join(dir, "movies"), dl: filepath.Join(dir, "downloads"),
		bin: filepath.Join(dir, "recycle"), dataDir: filepath.Join(dir, "data")}
	for _, d := range []string{e.movies, e.dl, e.bin, e.dataDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	e.st, err = store.Open(e.ctx, filepath.Join(e.dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.st.Close() })
	return e
}

func (e *legacyEnv) write(rel, content string) string {
	e.t.Helper()
	p := filepath.Join(e.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *legacyEnv) identity(path string) *fileIdentity {
	e.t.Helper()
	id, err := captureFileIdentity(e.ctx, path)
	if err != nil {
		e.t.Fatal(err)
	}
	return &id
}

func (e *legacyEnv) action(kind pendingCleanupKind, path, keep string) pendingCleanupAction {
	a := newPendingCleanupAction(kind, "dl", 1, nil, path, keep, *e.identity(path))
	a.KeepIdentity = e.identity(keep)
	return a
}

func (e *legacyEnv) save(key string, actions ...pendingCleanupAction) {
	e.t.Helper()
	if err := savePendingCleanupTx(e.ctx, e.st.WriteQueries(), key, actions, time.Now()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *legacyEnv) startup(bin string) StartupRecovery {
	e.t.Helper()
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies}, RecycleBinPath: bin})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		e.t.Fatalf("startup: %v", err)
	}
	return r
}

func (e *legacyEnv) keyGone(key string) bool {
	_, err := e.st.ReadQueries().GetSetting(e.ctx, key)
	return errors.Is(err, sql.ErrNoRows)
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func TestStartupFinishesLegacyMovieCleanupOnTheJournal(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	moved := e.write("downloads/A/movie.mkv", "new release")
	held := e.write("downloads/B/movie.mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	occupied := e.write("recycle/Arrival (2016)/Arrival (2016) SD.mkv", "something else")

	heldAction := e.action(pendingCleanupKindSource, held, keeper)
	parked := heldAction.sourceHoldPath(held)
	if err := os.MkdirAll(filepath.Dir(parked), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(held, parked); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindSource, moved, keeper), heldAction, e.action(pendingCleanupKindReplaced, old, keeper))

	r := e.startup(e.bin)
	if len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	if !e.keyGone(key) {
		t.Fatal("converted cleanup left its key")
	}
	if exists(t, moved) || exists(t, parked) || exists(t, filepath.Dir(parked)) || exists(t, old) {
		t.Fatal("converted cleanup left a file it was to remove")
	}
	if !exists(t, keeper) || !exists(t, occupied) {
		t.Fatal("converted cleanup removed a file it was to keep")
	}
	matches, _ := filepath.Glob(filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD.*.mkv"))
	if len(matches) != 1 {
		t.Fatalf("replaced file not recycled beside the occupied bin entry: %v", matches)
	}
	if b, err := os.ReadFile(matches[0]); err != nil || string(b) != "old release" {
		t.Fatalf("recycled %q = %q, %v", matches[0], b, err)
	}
	if pending, err := MovieCleanupPending(e.ctx, e.st, 1); err != nil || pending {
		t.Fatalf("cleanup still pending after startup: %v %v", pending, err)
	}

	again := e.startup(e.bin)
	if len(again.Problems) != 0 || again.RolledBack+again.RolledForward != 0 {
		t.Fatalf("second startup did work: %+v", again)
	}
}

func TestStartupKeepsLegacySourcesItCannotProveAndListsItCannotRead(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "copy")
	source := e.write("downloads/A/movie.mkv", "different content")
	unproven := e.action(pendingCleanupKindSource, source, keeper)
	e.save(moviePendingCleanupKey(1), unproven)
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{
		Key: moviePendingCleanupKey(2), ValueJson: `{"not":"a list"}`, UpdatedAt: time.Now().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	r := e.startup("")
	if len(r.Problems) != 2 {
		t.Fatalf("problems = %+v, want the unproven source and the unreadable list", r.Problems)
	}
	if !exists(t, source) || !exists(t, keeper) {
		t.Fatal("startup removed a file it could not prove safe to remove")
	}
	if !e.keyGone(moviePendingCleanupKey(1)) {
		t.Fatal("the converted list was kept")
	}
	if e.keyGone(moviePendingCleanupKey(2)) {
		t.Fatal("an unreadable list was dropped")
	}
	if pending, err := MovieCleanupPending(e.ctx, e.st, 2); err == nil && !pending {
		t.Fatal("a movie with an unreadable list is not reported as pending")
	}
	if again := e.startup(""); len(again.Problems) != 1 || again.Problems[0].Path != moviePendingCleanupKey(2) {
		t.Fatalf("second startup problems = %+v", again.Problems)
	}
}

func TestStartupSweepsTheLibraryButNotTheRecycleBin(t *testing.T) {
	e := newLegacyEnv(t)
	stale := e.write("movies/Arrival (2016)/Arrival (2016).mkv"+".telecine.tmp", "partial")
	kept := e.write("recycle/Arrival (2016)/old.mkv.telecine.tmp", "a user's recycled file")
	e.startup(e.bin)
	if exists(t, stale) {
		t.Fatal("a stale library temp file survived startup")
	}
	if !exists(t, kept) {
		t.Fatal("startup swept a file in the recycle bin")
	}
}
