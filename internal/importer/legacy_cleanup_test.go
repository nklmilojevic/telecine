package importer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type legacyEnv struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	dir     string
	movies  string
	tv      string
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
		movies: filepath.Join(dir, "movies"), tv: filepath.Join(dir, "tv"), dl: filepath.Join(dir, "downloads"),
		bin: filepath.Join(dir, "recycle"), dataDir: filepath.Join(dir, "data")}
	for _, d := range []string{e.movies, e.tv, e.dl, e.bin, e.dataDir} {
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
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}, RecycleBinPath: bin})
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

// catalog records path as a file of movie 1, creating the movie first.
func (e *legacyEnv) catalog(path string) {
	e.t.Helper()
	q := e.st.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := q.GetMovie(e.ctx, 1); errors.Is(err, sql.ErrNoRows) {
		qp, err := q.CreateQualityProfile(e.ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]"})
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := q.CreateMovie(e.ctx, sqlc.CreateMovieParams{
			TmdbID: 329865, Title: "Arrival", Year: 2016, Status: "released", MinimumAvailability: "released",
			Path: filepath.Join(e.movies, "Arrival (2016)"), RootFolderPath: e.movies, QualityProfileID: qp.ID,
			GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
		}); err != nil {
			e.t.Fatal(err)
		}
	} else if err != nil {
		e.t.Fatal(err)
	}
	rel, _ := filepath.Rel(filepath.Join(e.movies, "Arrival (2016)"), path)
	if _, err := q.CreateMovieFile(e.ctx, sqlc.CreateMovieFileParams{
		MovieID: 1, RelativePath: rel, Path: path, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	}); err != nil {
		e.t.Fatal(err)
	}
}

// catalogEpisode records path as a file of series 1, in tv/Severance,
// creating the series first.
func (e *legacyEnv) catalogEpisode(path string) int64 {
	e.t.Helper()
	q := e.st.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seriesDir := filepath.Join(e.tv, "Severance")
	if _, err := q.GetSeries(e.ctx, 1); errors.Is(err, sql.ErrNoRows) {
		qp, err := q.CreateQualityProfile(e.ctx, sqlc.CreateQualityProfileParams{Name: "TV", ItemsJson: "[]"})
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := q.CreateSeries(e.ctx, sqlc.CreateSeriesParams{
			TvdbID: 371980, Title: "Severance", SortTitle: "severance", CleanTitle: "severance", TitleSlug: "severance",
			Status: "continuing", SeriesType: "standard", SeasonFolder: 1, Path: seriesDir, RootFolderPath: e.tv,
			QualityProfileID: qp.ID, GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
		}); err != nil {
			e.t.Fatal(err)
		}
	} else if err != nil {
		e.t.Fatal(err)
	}
	rel, _ := filepath.Rel(seriesDir, path)
	f, err := q.CreateEpisodeFile(e.ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: 1, SeasonNumber: 1, RelativePath: rel, Path: path, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return f.ID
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
	e.catalog(keeper)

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
	e.catalog(keeper)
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
	// The record of an entry startup could not prove stays: it keeps the
	// download from being removed by its client and the movie's files from
	// being changed until the user resolves it.
	if e.keyGone(moviePendingCleanupKey(1)) {
		t.Fatal("the list of an unproven entry was dropped")
	}
	if pending, err := MovieCleanupPending(e.ctx, e.st, 1); err != nil || !pending {
		t.Fatalf("a movie with an unproven entry is not pending: %v %v", pending, err)
	}
	if e.keyGone(moviePendingCleanupKey(2)) {
		t.Fatal("an unreadable list was dropped")
	}
	if pending, err := MovieCleanupPending(e.ctx, e.st, 2); err == nil && !pending {
		t.Fatal("a movie with an unreadable list is not reported as pending")
	}
	if again := e.startup(""); len(again.Problems) != 2 {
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

// keptUnchanged checks that startup kept key and reported it, and that
// every path is still there.
func (e *legacyEnv) keptUnchanged(r StartupRecovery, key string, paths ...string) {
	e.t.Helper()
	if e.keyGone(key) {
		e.t.Fatal("startup dropped a legacy record it could not prove")
	}
	if len(r.Problems) == 0 {
		e.t.Fatal("startup did not report the record it kept")
	}
	for _, p := range paths {
		if !exists(e.t, p) {
			e.t.Fatalf("startup removed %q", p)
		}
	}
}

func TestStartupKeepsALegacyBackupWhoseKeeperChanged(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	backup := e.write("movies/Arrival (2016)/Arrival (2016).mkv"+BackupFileSuffix, "old release")
	e.catalog(keeper)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, backup, keeper))
	if err := os.WriteFile(keeper, []byte("rewritten"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.keptUnchanged(e.startup(""), key, backup, keeper)
}

func TestStartupKeepsALegacyRetirementWithoutASourceDigest(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	a.Identity.ContentHash = ""
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.keptUnchanged(e.startup(""), key, old, keeper)
}

func TestStartupKeepsLegacyCleanupWhoseKeeperIsNotCatalogued(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	other := e.write("movies/Arrival (2016)/Other.mkv", "other")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	moved := e.write("downloads/A/movie.mkv", "new release")
	e.catalog(other)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper), e.action(pendingCleanupKindSource, moved, keeper))
	e.keptUnchanged(e.startup(""), key, old, moved, keeper)
}

func TestStartupKeepsLegacyCleanupWhileTheRecycleSettingIsUnreadable(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{
		Key: "mediamanagement", ValueJson: `{"recycleBin": 7}`, UpdatedAt: time.Now().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	e.keptUnchanged(r, key, old, keeper)
}

// finished checks that startup converted key without problems, removed
// gone and kept each of kept.
func (e *legacyEnv) finished(r StartupRecovery, key string, gone []string, kept ...string) {
	e.t.Helper()
	if len(r.Problems) != 0 {
		e.t.Fatalf("problems = %+v", r.Problems)
	}
	if !e.keyGone(key) {
		e.t.Fatal("converted cleanup left its key")
	}
	for _, p := range gone {
		if exists(e.t, p) {
			e.t.Fatalf("%q is still there", p)
		}
	}
	for _, p := range kept {
		if !exists(e.t, p) {
			e.t.Fatalf("%q was removed", p)
		}
	}
}

func recycledAs(t *testing.T, pattern, content string) {
	t.Helper()
	matches, _ := filepath.Glob(pattern)
	if len(matches) != 1 {
		t.Fatalf("recycled entries %q = %v, want one", pattern, matches)
	}
	if b, err := os.ReadFile(matches[0]); err != nil || string(b) != content {
		t.Fatalf("recycled %q = %q, %v", matches[0], b, err)
	}
}

func TestStartupMatchesLegacyPathsUnderASymlinkedLibraryRoot(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	link := filepath.Join(e.dir, "library")
	if err := os.Symlink(e.movies, link); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	imp := New(e.st, nil, nil, Config{RootFolders: []string{link}, RecycleBinPath: e.bin})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	e.finished(r, key, []string{old}, keeper)
	recycledAs(t, filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD.mkv"), "old release")
}

func TestStartupCreatesAMissingRecycleBinForLegacyCleanup(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	bin := filepath.Join(e.dir, "new-bin")
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(bin), key, []string{old}, keeper)
	recycledAs(t, filepath.Join(bin, "Arrival (2016)", "Arrival (2016) SD.mkv"), "old release")
}

func TestStartupRecyclesIntoARelativeRecycleBin(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	// The old code accepted a bin relative to the working directory.
	t.Chdir(e.dir)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup("relative-bin"), key, []string{old}, keeper)
	recycledAs(t, filepath.Join(e.dir, "relative-bin", "Arrival (2016)", "Arrival (2016) SD.mkv"), "old release")
}

func TestStartupFinishesALegacyCrossDeviceRecycleFromItsHold(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	// The old code copied the file into the bin, then parked the original
	// in the hold of a source action for that copy and stopped.
	copied := e.write("recycle/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	// Where v0.3.0 parked it, computed here as v0.3.0 did, independently of
	// the helpers startup uses: the source action's id is the first 8 bytes
	// of a SHA-256 over its fields, and the hold directory is named after
	// the first 8 bytes of a SHA-256 of that id.
	id := a.Identity
	actionSum := sha256.Sum256([]byte(strings.Join([]string{
		"source", "", "0", old, copied, id.SysID, id.ContentHash,
		strconv.FormatInt(id.Size, 10), strconv.FormatInt(id.ModTimeUnix, 10),
	}, "\x00")))
	holdSum := sha256.Sum256([]byte(hex.EncodeToString(actionSum[:8])))
	hold := filepath.Join(filepath.Dir(old), ".telecine-source-"+hex.EncodeToString(holdSum[:8]), filepath.Base(old))
	if err := os.MkdirAll(filepath.Dir(hold), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(old, hold); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(e.bin), key, []string{hold, filepath.Dir(hold), old}, keeper, copied)
	recycledAs(t, filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD*.mkv"), "old release")
}

func TestStartupRecyclesBesideABinEntryWithTheSameBytes(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	same := e.write("recycle/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(e.bin), key, []string{old}, keeper, same)
	recycledAs(t, filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD.*.mkv"), "old release")
}

func TestStartupRecyclesLegacyFilesFromTwoRootsWithTheSameBinPathUnderDistinctNames(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	movies4k := filepath.Join(e.dir, "movies4k")
	keeper4k := e.write("movies4k/Arrival (2016)/Arrival (2016).mkv", "new 4k release")
	old4k := e.write("movies4k/Arrival (2016)/Arrival (2016) SD.mkv", "old 4k release")
	q := e.st.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	m, err := q.CreateMovie(e.ctx, sqlc.CreateMovieParams{
		TmdbID: 1, Title: "Arrival", Year: 2016, Status: "released", MinimumAvailability: "released",
		Path: filepath.Dir(keeper4k), RootFolderPath: movies4k, QualityProfileID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateMovieFile(e.ctx, sqlc.CreateMovieFileParams{
		MovieID: m.ID, RelativePath: filepath.Base(keeper4k), Path: keeper4k, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	e.save(moviePendingCleanupKey(1), e.action(pendingCleanupKindReplaced, old, keeper))
	e.save(moviePendingCleanupKey(m.ID), e.action(pendingCleanupKindReplaced, old4k, keeper4k))
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, movies4k}, RecycleBinPath: e.bin})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil || len(r.Problems) != 0 {
		t.Fatalf("startup = %v, problems %+v", err, r.Problems)
	}
	for _, key := range []string{moviePendingCleanupKey(1), moviePendingCleanupKey(m.ID)} {
		if !e.keyGone(key) {
			t.Fatalf("converted cleanup left %s", key)
		}
	}
	var got []string
	for _, p := range []string{old, old4k} {
		if exists(t, p) {
			t.Fatalf("%q is still there", p)
		}
	}
	matches, _ := filepath.Glob(filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD*.mkv"))
	for _, p := range matches {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(b))
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"old 4k release", "old release"}) {
		t.Fatalf("recycled = %q, want both replaced files", got)
	}
}

func TestStartupRecyclesBesideABinEntryAnOpenGroupRecyclesInto(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	// A group an earlier run recorded, and never applied, recycles another
	// root's file of the same relative path into the same bin entry.
	other := filepath.Join(e.dir, "other")
	otherKeeper := e.write("other/Arrival (2016)/Arrival (2016).mkv", "other new")
	e.write("other/Arrival (2016)/Arrival (2016) SD.mkv", "other old")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(other, e.bin))
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(2))
	if err != nil {
		t.Fatal(err)
	}
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Retire(filepath.Join(other, "Arrival (2016)", "Arrival (2016) SD.mkv"), otherKeeper, fsjournal.RecycleTo(e.bin))
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(e.bin), key, []string{old}, keeper)
	recycledAs(t, filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD.*.mkv"), "old release")
}

func TestStartupRecyclesBesideABinEntryAnOpenGroupRecyclesIntoThroughASymlink(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	// A group an earlier run recorded, and never applied, recycles another
	// root's file of the same relative path into the same bin entry.
	other := filepath.Join(e.dir, "other")
	otherKeeper := e.write("other/Arrival (2016)/Arrival (2016).mkv", "other new")
	e.write("other/Arrival (2016)/Arrival (2016) SD.mkv", "other old")
	// That run named the bin through a symlink; this one names it directly.
	link := filepath.Join(e.dir, "bin-link")
	if err := os.Symlink(e.bin, link); err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(other, link))
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(2))
	if err != nil {
		t.Fatal(err)
	}
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Retire(filepath.Join(other, "Arrival (2016)", "Arrival (2016) SD.mkv"), otherKeeper, fsjournal.RecycleTo(link))
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(e.bin), key, []string{old}, keeper)
	recycledAs(t, filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD.*.mkv"), "old release")
}

func TestStartupRecyclesBesideABinEntryWithALongName(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	name := strings.Repeat("a", 251) + ".mkv"
	old := e.write("movies/Arrival (2016)/"+name, "old release")
	e.write("recycle/Arrival (2016)/"+name, "something else")
	e.catalog(keeper)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(e.bin), key, []string{old}, keeper)
	entries, err := os.ReadDir(filepath.Join(e.bin, "Arrival (2016)"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("bin entries = %v, %v; want the occupied entry and the recycled file", entries, err)
	}
}

func TestStartupLeavesLegacyCleanupUntouchedWhenTheRootFoldersCannotBeListed(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	moved := e.write("downloads/A/movie.mkv", "new release")
	e.catalog(keeper)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper), e.action(pendingCleanupKindSource, moved, keeper))
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `ALTER TABLE root_folders RENAME TO root_folders_unreadable`); err != nil {
		t.Fatal(err)
	}
	imp := New(e.st, nil, nil, Config{RecycleBinPath: e.bin})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	e.keptUnchanged(r, key, old, moved, keeper)
	if !strings.Contains(r.Problems[0].Reason, "list root folders") {
		t.Fatalf("problems = %+v, want the root folder error named", r.Problems)
	}
	if pending, err := MovieCleanupPending(e.ctx, e.st, 1); err != nil || !pending {
		t.Fatalf("pending = %v, %v; want the movie's downloads kept from removal", pending, err)
	}
}

func TestAnAdoptedSourceRemovalRecoveryRefusedKeepsTheCleanupPending(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	moved := e.write("downloads/A/movie.mkv", "new release")
	e.catalog(keeper)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindSource, moved, keeper))
	// Startup stops once the cleanup is adopted, and the library file is
	// gone when it runs again.
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies}, RecycleBinPath: e.bin})
	if _, err := imp.convertLegacyCleanup(e.ctx, []string{e.movies}, nil, recycleBins{movie: e.bin, series: e.bin}); err != nil {
		t.Fatal(err)
	}
	if !e.keyGone(key) {
		t.Fatal("adoption left the key")
	}
	if err := os.Remove(keeper); err != nil {
		t.Fatal(err)
	}
	r := e.startup(e.bin)
	if len(r.Problems) == 0 {
		t.Fatal("recovery removed a source whose keeper is gone")
	}
	if !exists(t, moved) {
		t.Fatal("the only copy left the download")
	}
	if pending, err := MovieCleanupPending(e.ctx, e.st, 1); err != nil || !pending {
		t.Fatalf("cleanup pending = %v, %v; want the kept source to block the download's removal", pending, err)
	}
	if err := os.Remove(moved); err != nil {
		t.Fatal(err)
	}
	if pending, err := MovieCleanupPending(e.ctx, e.st, 1); err != nil || pending {
		t.Fatalf("cleanup pending = %v, %v once the kept source is gone", pending, err)
	}
}

func TestStartupRemovesTheEmptyHoldAnInterruptedLegacyUnlinkLeft(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	moved := e.write("downloads/A/movie.mkv", "new release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindSource, moved, keeper)
	// The old code unlinked the held source and stopped before removing
	// its hold.
	hold := a.sourceHoldPath(moved)
	if err := os.MkdirAll(filepath.Dir(hold), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(moved); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(e.bin), key, []string{filepath.Dir(hold), moved}, keeper)
}

// parkLegacyRecycle makes the state a cross-device recycle of the old code
// left when it stopped: old copied to copied, then parked in the hold it
// derived from src and that copy. It returns the hold.
func (e *legacyEnv) parkLegacyRecycle(a pendingCleanupAction, src, old, copied string) string {
	e.t.Helper()
	hold := newPendingCleanupAction(pendingCleanupKindSource, "", 0, nil, src, copied, a.Identity).sourceHoldPath(src)
	if err := os.MkdirAll(filepath.Dir(hold), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(old, hold); err != nil {
		e.t.Fatal(err)
	}
	return hold
}

func TestStartupFindsALegacyRecycleCopyUnderTheFirstMatchingRoot(t *testing.T) {
	e := newLegacyEnv(t)
	lib := filepath.Join(e.dir, "lib")
	e.movies = filepath.Join(lib, "movies")
	keeper := e.write("lib/movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("lib/movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	// The old code took the first root folder that held the file, lib, and
	// mirrored the file below it.
	copied := e.write("recycle/movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	hold := e.parkLegacyRecycle(a, old, old, copied)
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	imp := New(e.st, nil, nil, Config{RootFolders: []string{lib, e.movies}, RecycleBinPath: e.bin})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	e.finished(r, key, []string{hold, filepath.Dir(hold), old}, keeper, copied)
}

func TestStartupKeepsALegacyRecycleWhoseOriginalIsParkedOnceTheBinIsDisabled(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	copied := e.write("recycle/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	hold := e.parkLegacyRecycle(a, old, old, copied)
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.keptUnchanged(e.startup(""), key, hold, copied, keeper)
}

func TestStartupKeepsALegacyRecycleWhoseOriginalIsParkedOnceTheBinMoved(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	copied := e.write("recycle/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	hold := e.parkLegacyRecycle(a, old, old, copied)
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.keptUnchanged(e.startup(filepath.Join(e.dir, "new-bin")), key, hold, copied, keeper)
}

func TestStartupFindsALegacyRecycleCopyThroughASymlinkedBin(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	link := filepath.Join(e.dir, "bin-link")
	if err := os.Symlink(e.bin, link); err != nil {
		t.Fatal(err)
	}
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	// The old code named the copy as the bin resolved.
	copied := e.write("recycle/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	hold := e.parkLegacyRecycle(a, old, old, copied)
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(link), key, []string{hold, filepath.Dir(hold), old}, keeper, copied)
}

func TestStartupRecyclesThroughASymlinkedDirectoryInsideTheBin(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	if err := os.MkdirAll(filepath.Join(e.bin, "elsewhere"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.bin, "elsewhere"), filepath.Join(e.bin, "Arrival (2016)")); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(e.bin), key, []string{old}, keeper)
	recycledAs(t, filepath.Join(e.bin, "elsewhere", "Arrival (2016) SD.mkv"), "old release")
}

// A rescan through a symlinked root, of a row whose file has a pre-journal
// backup beside it, leaves the file at the row's name alone: it may be an
// uncommitted replacement, so it is not cataloged as a new file.
func TestARescanThroughARootAliasDoesNotCatalogTheFileBesideALegacyBackup(t *testing.T) {
	e := newLegacyEnv(t)
	replacement := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "uncommitted replacement")
	alias := filepath.Join(e.dir, "alias")
	if err := os.Symlink(e.movies, alias); err != nil {
		t.Fatal(err)
	}
	e.movies = alias
	row := filepath.Join(alias, "Arrival (2016)", filepath.Base(replacement))
	e.catalog(row)
	backup := backupPathForDest(replacement)
	if err := os.WriteFile(backup, []byte("old release"), 0o644); err != nil {
		t.Fatal(err)
	}
	rescan := New(e.st, stubProber{}, nil, Config{RootFolders: []string{alias}})
	if _, err := rescan.RescanMovie(e.ctx, 1); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	rows, err := e.st.ReadQueries().ListMovieFilesByMovie(e.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != 1 {
		t.Fatalf("movie files = %+v; want only the row the backup belongs to", rows)
	}
	if !exists(t, backup) || !exists(t, replacement) {
		t.Fatal("the rescan touched the backup or the file at the row's name")
	}
}

type stubProber struct{}

func (stubProber) Probe(context.Context, string) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{}, nil
}

func TestStartupRemovesTheEmptyHoldAnInterruptedLegacyRecycleLeft(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	// The old code copied the file into the bin, parked the original,
	// unlinked it and stopped before removing its hold.
	copied := e.write("recycle/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	hold := e.parkLegacyRecycle(a, old, old, copied)
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(e.bin), key, []string{filepath.Dir(hold), old}, keeper, copied)
}

func TestStartupLeavesAnEmptyHoldNoLegacyRecycleCopyNames(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	stray := filepath.Join(filepath.Dir(old), ".telecine-source-0123456789abcdef")
	if err := os.Mkdir(stray, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(e.bin), key, []string{old}, keeper, stray)
}

func TestStartupLeavesLegacySeriesCleanupUntouchedWhenTheRootFoldersCannotBeListed(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "new episode")
	old := e.write("tv/Severance/Season 1/Severance - S01E01 SD.mkv", "old episode")
	e.catalogEpisode(keeper)
	key := seriesPendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `ALTER TABLE root_folders RENAME TO root_folders_unreadable`); err != nil {
		t.Fatal(err)
	}
	r, _ := RecoverAtStartup(e.ctx, New(e.st, nil, nil, Config{RecycleBinPath: e.bin}), e.dataDir)
	e.keptUnchanged(r, key, old, keeper)
	if pending, err := SeriesCleanupPending(e.ctx, e.st, 1); err != nil || !pending {
		t.Fatalf("pending = %v, %v; want the series' downloads kept from removal", pending, err)
	}
}

func TestStartupFinishesLegacySeriesCleanupIncludingSubtitles(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	keeper := e.write(season+"Severance - S01E01.mkv", "new episode")
	e.catalogEpisode(keeper)
	moved := e.write("downloads/S/episode.mkv", "new episode")
	old := e.write(season+"Severance - S01E01 SD.mkv", "old episode")
	subtitle := e.write(season+"Severance - S01E01.en.srt", "new subtitle")
	subtitleSource := e.write("downloads/S/episode.en.srt", "new subtitle")
	sub := e.action(pendingCleanupKindSource, subtitleSource, subtitle)
	sub.IsSidecar = true

	// A completed replacement: the new subtitle is installed, the old one
	// sits in its backup and a staged copy is left over.
	installed := e.write(season+"Severance - S01E01.fr.srt", "nouveau")
	backup := e.write(season+"Severance - S01E01.fr.srt"+BackupFileSuffix, "ancien")
	stage := e.write(season+"Severance - S01E01.fr.srt.telecine.sidecar-stage", "nouveau")
	promoted := e.action(pendingCleanupKindReplaced, backup, installed)
	promoted.IsSidecar, promoted.SidecarStagePath = true, stage

	key := seriesPendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindSource, moved, keeper), e.action(pendingCleanupKindReplaced, old, keeper), sub, promoted)

	r := e.startup("")
	if len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	if !e.keyGone(key) {
		t.Fatal("converted cleanup left its key")
	}
	for _, gone := range []string{moved, old, subtitleSource, backup, stage} {
		if exists(t, gone) {
			t.Fatalf("converted cleanup left %q", gone)
		}
	}
	for _, stays := range []string{keeper, subtitle, installed} {
		if !exists(t, stays) {
			t.Fatalf("startup removed %q", stays)
		}
	}
	if pending, err := SeriesCleanupPending(e.ctx, e.st, 1); err != nil || pending {
		t.Fatalf("cleanup still pending after startup: %v %v", pending, err)
	}
	if again := e.startup(""); len(again.Problems) != 0 || again.RolledBack+again.RolledForward != 0 {
		t.Fatalf("second startup did work: %+v", again)
	}
}

// A subtitle replacement that stopped before its new subtitle was proven
// installed, with the destination still holding the old one or missing,
// keeps its whole list, which names both copies for the user.
func TestStartupKeepsASeriesListWithAnInterruptedSubtitleReplacement(t *testing.T) {
	for _, destination := range []string{"old subtitle", "missing"} {
		t.Run(destination, func(t *testing.T) {
			e := newLegacyEnv(t)
			season := "tv/Severance/Season 1/"
			keeper := e.write(season+"Severance - S01E01.mkv", "new episode")
			e.catalogEpisode(keeper)
			old := e.write(season+"Severance - S01E01 SD.mkv", "old episode")
			current := filepath.Join(e.dir, season+"Severance - S01E01.de.srt")
			aside := e.write(season+"Severance - S01E01.de.srt"+BackupFileSuffix, "alt")
			staged := e.write(season+"Severance - S01E01.de.srt.telecine.sidecar-stage", "neu")
			if destination != "missing" {
				e.write(season+"Severance - S01E01.de.srt", "alt")
			}
			unproven := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, aside, current, *e.identity(aside))
			unproven.KeepIdentity = e.identity(staged)
			unproven.IsSidecar, unproven.SidecarStagePath = true, staged
			key := seriesPendingCleanupKey(1)
			e.save(key, e.action(pendingCleanupKindReplaced, old, keeper), unproven)

			r := e.startup("")
			if len(r.Problems) != 1 || r.Problems[0].Path != key || !strings.Contains(r.Problems[0].Reason, aside) || !strings.Contains(r.Problems[0].Reason, staged) {
				t.Fatalf("problems = %+v, want the list kept naming both subtitles", r.Problems)
			}
			e.keptUnchanged(r, key, old, aside, staged, keeper)
			if pending, err := SeriesCleanupPending(e.ctx, e.st, 1); err != nil || !pending {
				t.Fatalf("a kept series list is not pending: %v %v", pending, err)
			}
			if destination == "missing" {
				if exists(t, current) {
					t.Fatal("startup published a subtitle at the missing destination")
				}
			} else if got, err := os.ReadFile(current); err != nil || string(got) != "alt" {
				t.Fatalf("subtitle = %q, %v; want the old one left", got, err)
			}
		})
	}
}

func TestStartupKeepsPlannedSubtitleTransfersUntilTheirSubtitlesAreSettled(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	doneSource := e.write("downloads/S/episode.en.srt", "english")
	done := e.write(season+"Severance - S01E01.en.srt", "english")
	missingSource := e.write("downloads/S/episode.fr.srt", "french")
	missing := filepath.Join(e.dir, season+"Severance - S01E01.fr.srt")
	sum := func(content string) string {
		h := sha256.Sum256([]byte(content))
		return hex.EncodeToString(h[:])
	}
	payload, err := json.Marshal([]map[string]string{
		{"sourcePath": doneSource, "destPath": done, "sourceSha256": sum("english")},
		{"sourcePath": missingSource, "destPath": missing, "sourceSha256": sum("french")},
	})
	if err != nil {
		t.Fatal(err)
	}
	key := "tv:pending_sidecars:1:1:SEV"
	if _, err := e.st.WriteQueries().UpsertMetadataCache(e.ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey: key, PayloadJson: string(payload), FetchedAt: time.Now().Format(time.RFC3339), ExpiresAt: "9999-12-31T23:59:59Z",
	}); err != nil {
		t.Fatal(err)
	}
	pending := func(clientID int64, downloadID string) bool {
		t.Helper()
		p, err := LegacySubtitleTransfersPending(e.ctx, e.st, clientID, downloadID)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	for range 2 {
		r := e.startup("")
		if len(r.Problems) != 1 || r.Problems[0].Path != missing || !strings.Contains(r.Problems[0].Reason, missingSource) {
			t.Fatalf("problems = %+v, want only the uninstalled subtitle", r.Problems)
		}
		if !pending(1, "sev") || pending(2, "SEV") || pending(1, "OTHER") {
			t.Fatal("the uninstalled subtitle must keep exactly its own download")
		}
	}
	for _, stays := range []string{doneSource, done, missingSource} {
		if !exists(t, stays) {
			t.Fatalf("startup removed %q", stays)
		}
	}

	// Removed from the download by the user: nothing is left to keep.
	if err := os.Remove(missingSource); err != nil {
		t.Fatal(err)
	}
	if r := e.startup(""); len(r.Problems) != 1 || !strings.Contains(r.Problems[0].Reason, "no longer in the download") {
		t.Fatalf("problems = %+v, want the subtitle reported gone", r.Problems)
	}
	if _, err := e.st.ReadQueries().GetMetadataCache(e.ctx, key); !errors.Is(err, sql.ErrNoRows) || pending(1, "SEV") {
		t.Fatalf("settled transfers kept: %v", err)
	}
	if again := e.startup(""); len(again.Problems) != 0 {
		t.Fatalf("second startup problems = %+v", again.Problems)
	}
}

func TestStartupReportsTheBackupOfAnInterruptedScheduledSubtitleReplacement(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	source := e.write("downloads/S/episode.en.srt", "new english")
	dest := filepath.Join(e.dir, season+"Severance - S01E01.en.srt")
	backup := e.write(season+"Severance - S01E01.en.srt"+BackupFileSuffix, "old english")
	payload, err := json.Marshal([]map[string]string{{"sourcePath": source, "destPath": dest, "moveSourceSha256": "abc"}})
	if err != nil {
		t.Fatal(err)
	}
	key := "tv:pending_sidecars:1:1:SEV"
	if _, err := e.st.WriteQueries().UpsertMetadataCache(e.ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey: key, PayloadJson: string(payload), FetchedAt: time.Now().Format(time.RFC3339), ExpiresAt: "9999-12-31T23:59:59Z",
	}); err != nil {
		t.Fatal(err)
	}
	// Gone from the download, the plan is still kept for the backup.
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}

	r := e.startup("")
	if len(r.Problems) != 1 || !strings.Contains(r.Problems[0].Reason, backup) {
		t.Fatalf("problems = %+v, want the backup named", r.Problems)
	}
	// The source is gone already, so the report must not offer removing it
	// as what releases the download.
	if !strings.Contains(r.Problems[0].Reason, "until the backup is resolved") {
		t.Fatalf("reason %q; want it to say the backup must be resolved to release the download", r.Problems[0].Reason)
	}
	if _, err := e.st.ReadQueries().GetMetadataCache(e.ctx, key); err != nil {
		t.Fatalf("plan with a stranded backup dropped: %v", err)
	}
	if !exists(t, backup) || exists(t, dest) {
		t.Fatal("startup touched the stranded backup")
	}
	if pending, err := LegacySubtitleTransfersPending(e.ctx, e.st, 1, "SEV"); err != nil || !pending {
		t.Fatalf("pending = %v, %v; want the stranded backup to keep the download", pending, err)
	}
}

func TestStartupDropsASeriesCleanupListOnceItsVideosAreConverted(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "new episode")
	e.catalogEpisode(keeper)
	old := e.write("tv/Severance/Season 1/Severance - S01E01 SD.mkv", "old episode")
	key := seriesPendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))

	if r := e.startup(e.bin); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	if !e.keyGone(key) {
		t.Fatal("converted cleanup left its key")
	}
	if exists(t, old) || !exists(t, filepath.Join(e.bin, "Severance", "Season 1", "Severance - S01E01 SD.mkv")) {
		t.Fatal("replaced episode was not moved to the recycle bin")
	}
	if pending, err := SeriesCleanupPending(e.ctx, e.st, 1); err != nil || pending {
		t.Fatalf("cleanup still pending after startup: %v %v", pending, err)
	}
}

// Series lists follow the movie rules: a list with an entry startup cannot
// prove is kept whole, and so is every list while the roots are unreadable.
func TestStartupKeepsASeriesCleanupListItCannotProve(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "new episode")
	e.catalogEpisode(keeper)
	old := e.write("tv/Severance/Season 1/Severance - S01E01 SD.mkv", "old episode")
	other := e.write("tv/Severance/Season 1/Severance - S01E02.mkv", "not catalogued")
	stray := e.write("tv/Severance/Season 1/Severance - S01E02 SD.mkv", "old two")
	key := seriesPendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper), e.action(pendingCleanupKindReplaced, stray, other))

	r := e.startup("")
	if len(r.Problems) != 1 || r.Problems[0].Path != key || !strings.Contains(r.Problems[0].Reason, "not a catalogued file") {
		t.Fatalf("problems = %+v, want the list kept", r.Problems)
	}
	if e.keyGone(key) || !exists(t, old) || !exists(t, stray) {
		t.Fatal("startup changed a list it could not prove")
	}
	if pending, err := SeriesCleanupPending(e.ctx, e.st, 1); err != nil || !pending {
		t.Fatalf("a kept series list is not pending: %v %v", pending, err)
	}
}

// savePendingCleanupTx writes a cleanup list the way imports did before
// they ran on the file journal.
func savePendingCleanupTx(ctx context.Context, q *sqlc.Queries, key string, actions []pendingCleanupAction, now time.Time) error {
	if len(actions) == 0 {
		if err := q.DeleteSetting(ctx, key); err != nil {
			return fmt.Errorf("delete pending cleanup %q: %w", key, err)
		}
		return nil
	}
	raw, err := json.Marshal(actions)
	if err != nil {
		return fmt.Errorf("marshal pending cleanup %q: %w", key, err)
	}
	if _, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       key,
		ValueJson: string(raw),
		UpdatedAt: now.UTC().Format(time.RFC3339Nano),
	}); err != nil {
		return fmt.Errorf("save pending cleanup %q: %w", key, err)
	}
	return nil
}

func (e *legacyEnv) setting(key, value string) {
	e.t.Helper()
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{Key: key, ValueJson: value, UpdatedAt: time.Now().Format(time.RFC3339)}); err != nil {
		e.t.Fatal(err)
	}
}

// Series cleanup goes where serving sends replaced TV files: the TV bin when
// the TV settings name one, even an empty one, and the shared bin otherwise.
func TestStartupRecyclesLegacySeriesCleanupIntoTheTVBin(t *testing.T) {
	for _, tc := range []struct {
		name, tvSetting string
		want            string // directory below e.dir the old episode ends in, or "" when deleted
	}{
		{name: "tv bin", tvSetting: `{"recycleBinPath":BIN}`, want: "tv-recycle"},
		{name: "tv bin, old field", tvSetting: `{"recycleBin":BIN}`, want: "tv-recycle"},
		{name: "explicitly no tv bin", tvSetting: `{"recycleBinPath":""}`},
		{name: "shared bin", tvSetting: `{}`, want: "recycle"},
		// The old code accepted a bin relative to the working directory.
		{name: "relative tv bin", tvSetting: `{"recycleBinPath":"tv-recycle"}`, want: "tv-recycle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLegacyEnv(t)
			t.Chdir(e.dir)
			e.setting("mediamanagement", fmt.Sprintf(`{"recycleBinPath":%q}`, e.bin))
			if strings.Contains(tc.tvSetting, "BIN") {
				// Encoded as JSON, the path holds whatever the temp
				// directory's name does.
				bin, err := json.Marshal(filepath.Join(e.dir, "tv-recycle"))
				if err != nil {
					t.Fatal(err)
				}
				tc.tvSetting = strings.Replace(tc.tvSetting, "BIN", string(bin), 1)
			}
			e.setting("tv_mediamanagement", tc.tvSetting)
			keeper := e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "new episode")
			e.catalogEpisode(keeper)
			old := e.write("tv/Severance/Season 1/Severance - S01E01 SD.mkv", "old episode")
			e.save(seriesPendingCleanupKey(1), e.action(pendingCleanupKindReplaced, old, keeper))

			if r := e.startup(""); len(r.Problems) != 0 {
				t.Fatalf("problems = %+v", r.Problems)
			}
			if exists(t, old) {
				t.Fatal("the replaced episode was kept")
			}
			for _, bin := range []string{"recycle", "tv-recycle"} {
				recycled := exists(t, filepath.Join(e.dir, bin, "Severance", "Season 1", "Severance - S01E01 SD.mkv"))
				if recycled != (bin == tc.want) {
					t.Fatalf("recycled into %s = %v, want the episode in %q", bin, recycled, tc.want)
				}
			}
		})
	}
}

// seedBoundEpisode catalogues video as series 1's first episode and returns
// the binding a pre-journal import recorded for it.
func (e *legacyEnv) seedBoundEpisode(video string) *episodeVideoBinding {
	e.t.Helper()
	fileID := e.catalogEpisode(video)
	q := e.st.WriteQueries()
	ep, err := q.CreateEpisode(e.ctx, sqlc.CreateEpisodeParams{SeriesID: 1, TvdbID: 1, SeasonNumber: 1, EpisodeNumber: 1, Title: "Good News About Hell"})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := q.SetEpisodeFileID(e.ctx, sqlc.SetEpisodeFileIDParams{EpisodeFileID: sql.NullInt64{Int64: fileID, Valid: true}, ID: ep.ID}); err != nil {
		e.t.Fatal(err)
	}
	return &episodeVideoBinding{SeriesID: 1, FileID: fileID, EpisodeIDs: []int64{ep.ID}, Destination: video, Identity: *e.identity(video)}
}

// A subtitle cleanup recorded for an episode video acts only while that
// video is still installed as recorded; otherwise its list is kept.
func TestStartupKeepsLegacySubtitleCleanupWhoseVideoChanged(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("video changed %v", changed), func(t *testing.T) {
			e := newLegacyEnv(t)
			video := e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "episode")
			bound := e.seedBoundEpisode(video)
			subtitle := e.write("tv/Severance/Season 1/Severance - S01E01.en.srt", "new subtitle")
			backup := e.write("tv/Severance/Season 1/Severance - S01E01.en.srt"+BackupFileSuffix, "old subtitle")
			a := e.action(pendingCleanupKindReplaced, backup, subtitle)
			a.IsSidecar, a.BoundVideo = true, bound
			e.save(seriesPendingCleanupKey(1), a)
			if changed {
				e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "another episode")
			}

			r := e.startup("")
			if exists(t, backup) != changed {
				t.Fatalf("old subtitle kept = %v with the video changed = %v", exists(t, backup), changed)
			}
			if changed && (len(r.Problems) != 1 || r.Problems[0].Path != seriesPendingCleanupKey(1) || !strings.Contains(r.Problems[0].Reason, "no longer verifies")) {
				t.Fatalf("problems = %+v, want the list kept for the changed video", r.Problems)
			}
			if pending, err := SeriesCleanupPending(e.ctx, e.st, 1); changed && (err != nil || !pending) {
				t.Fatalf("pending = %v, %v; want the list kept for the changed video", pending, err)
			}
			if !changed && len(r.Problems) != 0 {
				t.Fatalf("problems = %+v", r.Problems)
			}
			if !exists(t, subtitle) {
				t.Fatal("startup removed the installed subtitle")
			}
		})
	}
}

// A planned subtitle transfer is settled only by what can be checked: the
// recorded bytes installed and no different subtitle left in the download,
// or the subtitle verifiably gone from a download folder that is there.
func TestStartupKeepsAPlannedSubtitleTransferItCannotVerify(t *testing.T) {
	sum := func(content string) string {
		h := sha256.Sum256([]byte(content))
		return hex.EncodeToString(h[:])
	}
	for _, tc := range []struct {
		name    string
		arrange func(e *legacyEnv, source, dest string)
		resolve func(e *legacyEnv, source, dest string)
		reason  string
	}{
		{
			name: "subtitle in the download changed after the recorded one was installed",
			arrange: func(e *legacyEnv, source, dest string) {
				e.write(strings.TrimPrefix(dest, e.dir+"/"), "english")
				e.write(strings.TrimPrefix(source, e.dir+"/"), "another english")
			},
			resolve: func(e *legacyEnv, source, _ string) {
				e.write(strings.TrimPrefix(source, e.dir+"/"), "english")
			},
			reason: "differs",
		},
		{
			name: "download folder unavailable",
			arrange: func(e *legacyEnv, source, _ string) {
				if err := os.RemoveAll(filepath.Dir(source)); err != nil {
					t.Fatal(err)
				}
			},
			resolve: func(e *legacyEnv, source, _ string) {
				if err := os.MkdirAll(filepath.Dir(source), 0o750); err != nil {
					t.Fatal(err)
				}
			},
			reason: "not available",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLegacyEnv(t)
			source := e.write("downloads/S/episode.en.srt", "english")
			dest := filepath.Join(e.dir, "tv/Severance/Season 1/Severance - S01E01.en.srt")
			tc.arrange(e, source, dest)
			payload, err := json.Marshal([]map[string]string{{"sourcePath": source, "destPath": dest, "sourceSha256": sum("english")}})
			if err != nil {
				t.Fatal(err)
			}
			key := "tv:pending_sidecars:1:1:SEV"
			if _, err := e.st.WriteQueries().UpsertMetadataCache(e.ctx, sqlc.UpsertMetadataCacheParams{
				CacheKey: key, PayloadJson: string(payload), FetchedAt: time.Now().Format(time.RFC3339), ExpiresAt: "9999-12-31T23:59:59Z",
			}); err != nil {
				t.Fatal(err)
			}
			pending := func() bool {
				t.Helper()
				p, err := LegacySubtitleTransfersPending(e.ctx, e.st, 1, "SEV")
				if err != nil {
					t.Fatal(err)
				}
				return p
			}

			r := e.startup("")
			if len(r.Problems) != 1 || !strings.Contains(r.Problems[0].Reason, tc.reason) {
				t.Fatalf("problems = %+v, want the transfer reported as %q", r.Problems, tc.reason)
			}
			if !pending() {
				t.Fatal("the download was released while its subtitle transfer is unverified")
			}

			tc.resolve(e, source, dest)
			if pending() {
				t.Fatal("the download is still kept once its subtitle transfer is settled")
			}
		})
	}
}

// An unreadable TV recycle bin setting keeps the series cleanup it decides,
// not a movie cleanup whose bin is known.
func TestStartupConvertsMovieCleanupDespiteAnUnreadableTVRecycleSetting(t *testing.T) {
	e := newLegacyEnv(t)
	e.setting("tv_mediamanagement", "{not json")
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	movieKey := moviePendingCleanupKey(1)
	e.save(movieKey, e.action(pendingCleanupKindReplaced, old, keeper))
	episode := e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "new episode")
	e.catalogEpisode(episode)
	oldEpisode := e.write("tv/Severance/Season 1/Severance - S01E01 SD.mkv", "old episode")
	seriesKey := seriesPendingCleanupKey(1)
	e.save(seriesKey, e.action(pendingCleanupKindReplaced, oldEpisode, episode))

	r := e.startup(e.bin)
	if !e.keyGone(movieKey) || exists(t, old) {
		t.Fatalf("movie cleanup was not converted: problems = %+v", r.Problems)
	}
	recycledAs(t, filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD.mkv"), "old release")
	e.keptUnchanged(r, seriesKey, oldEpisode)
}

// A replacement that stopped after moving the old subtitle aside but before
// installing its verified stage is finished: the stage is published where
// nothing is, then the list converts, when the video it was recorded for
// still verifies.
func TestStartupPublishesTheVerifiedStageOfAnInterruptedSubtitleReplacement(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	current := filepath.Join(e.dir, season+"Severance - S01E01.de.srt")
	aside := e.write(season+"Severance - S01E01.de.srt"+BackupFileSuffix, "alt")
	staged := e.write(season+"Severance - S01E01.de.srt.telecine.sidecar-stage", "neu")
	a := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, aside, current, *e.identity(aside))
	a.KeepIdentity = e.identity(staged)
	a.IsSidecar, a.SidecarStagePath, a.BoundVideo = true, staged, bound
	key := seriesPendingCleanupKey(1)
	e.save(key, a)

	e.finished(e.startup(""), key, []string{aside, staged}, video)
	if got, err := os.ReadFile(current); err != nil || string(got) != "neu" {
		t.Fatalf("subtitle = %q, %v; want the staged one installed", got, err)
	}
}

// A move that stopped after parking its source is finished from the hold
// even when the download wrote a different file at the source's name since;
// that file is left alone.
func TestStartupFinishesAHeldLegacyMoveWhoseSourceNameWasReused(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "episode")
	e.catalogEpisode(keeper)
	source := e.write("downloads/S/episode.mkv", "episode")
	a := e.action(pendingCleanupKindSource, source, keeper)
	hold := a.sourceHoldPath(source)
	if err := os.MkdirAll(filepath.Dir(hold), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, hold); err != nil {
		t.Fatal(err)
	}
	e.write("downloads/S/episode.mkv", "a later download")
	key := seriesPendingCleanupKey(1)
	e.save(key, a)

	e.finished(e.startup(""), key, []string{hold}, keeper)
	if got, err := os.ReadFile(source); err != nil || string(got) != "a later download" {
		t.Fatalf("file at the reused name = %q, %v", got, err)
	}
}

// A stage publication that stopped after renaming the new subtitle into place
// but before its journal commit is settled before startup reads the files, so
// the rename's rollback cannot undo an installation the cleanup counted on.
func TestStartupSettlesAnInterruptedStagePublicationBeforeConvertingItsCleanup(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	current := filepath.Join(e.dir, season+"Severance - S01E01.de.srt")
	aside := e.write(season+"Severance - S01E01.de.srt"+BackupFileSuffix, "alt")
	staged := e.write(season+"Severance - S01E01.de.srt.telecine.sidecar-stage", "neu")
	a := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, aside, current, *e.identity(aside))
	a.KeepIdentity = e.identity(staged)
	a.IsSidecar, a.SidecarStagePath, a.BoundVideo = true, staged, bound
	key := seriesPendingCleanupKey(1)
	e.save(key, a)

	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Media{Type: fsjournal.MediaSeries, ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.tv)).Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Rename(staged, current)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()

	e.finished(e.startup(""), key, []string{aside, staged}, video)
	if got, err := os.ReadFile(current); err != nil || string(got) != "neu" {
		t.Fatalf("subtitle = %q, %v; want the staged one installed", got, err)
	}
}
