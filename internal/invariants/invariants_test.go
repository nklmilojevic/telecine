package invariants_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type library struct {
	t       *testing.T
	st      *store.Store
	root    string
	movieID int64
	series  int64
}

func newLibrary(t *testing.T) *library {
	t.Helper()
	ctx := context.Background()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(base, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := filepath.Join(base, "library")
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: root, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "any", ItemsJson: "[]", FormatItemsJson: "[]"})
	if err != nil {
		t.Fatal(err)
	}
	l := &library{t: t, st: st, root: root}
	l.movieID = l.insert(`INSERT INTO movies (tmdb_id, title, quality_profile_id, added_at, path) VALUES (1, 'Arrival', ?, ?, ?)`,
		qp.ID, now, filepath.Join(root, "Arrival (2016)"))
	l.series = l.insert(`INSERT INTO series (tvdb_id, title, quality_profile_id, added_at, path) VALUES (1, 'Andor', ?, ?, ?)`,
		qp.ID, now, filepath.Join(root, "Andor"))
	return l
}

func (l *library) insert(q string, args ...any) int64 {
	l.t.Helper()
	res, err := l.st.WriterDB().ExecContext(context.Background(), q, args...)
	if err != nil {
		l.t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		l.t.Fatal(err)
	}
	return id
}

func (l *library) write(rel, content string) string {
	l.t.Helper()
	p := filepath.Join(l.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		l.t.Fatal(err)
	}
	return p
}

func (l *library) movieFile(path string, size int64) int64 {
	return l.insert(`INSERT INTO movie_files (movie_id, relative_path, path, size, date_added, quality_json) VALUES (?, ?, ?, ?, '', '{}')`,
		l.movieID, filepath.Base(path), path, size)
}

func (l *library) episodeFile(path string, size int64) int64 {
	return l.insert(`INSERT INTO episode_files (series_id, season_number, relative_path, path, size, date_added, quality_json) VALUES (?, 1, ?, ?, ?, '', '{}')`,
		l.series, filepath.Base(path), path, size)
}

func (l *library) setting(key, value string) {
	l.insert(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, ?, '')`, key, value)
}

func (l *library) check(in invariants.Input) []invariants.Violation {
	l.t.Helper()
	vs, err := invariants.Check(context.Background(), l.st.ReaderDB(), in)
	if err != nil {
		l.t.Fatal(err)
	}
	return vs
}

func sum(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}

// summary renders violations as "I<n> <subject suffix>" so tests can compare them exactly.
func summary(vs []invariants.Violation, base string) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, fmt.Sprintf("%s %s", v.Invariant, strings.ReplaceAll(v.Subject, base+string(filepath.Separator), "")))
	}
	return out
}

func requireViolations(t *testing.T, l *library, got []invariants.Violation, want ...string) {
	t.Helper()
	if s := summary(got, l.root); !slices.Equal(s, want) {
		t.Fatalf("violations:\n%s\nwant:\n%s\nfull: %v", strings.Join(s, "\n"), strings.Join(want, "\n"), got)
	}
}

func TestConsistentLibraryHasNoViolations(t *testing.T) {
	l := newLibrary(t)
	movie := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(movie, 5)
	ep := l.write("Andor/Season 01/Andor.S01E01.mkv", "episode")
	l.episodeFile(ep, 7)
	l.setting("importer:pending_cleanup:movie:1", "[]")

	requireViolations(t, l, l.check(invariants.Input{Keepers: []invariants.Keeper{{Name: "movie", SHA256: sum("movie")}}}))
}

func TestCatalogRowsMustMatchFilesOnDisk(t *testing.T) {
	l := newLibrary(t)
	missing := filepath.Join(l.root, "Arrival (2016)", "gone.mkv")
	id1 := l.movieFile(missing, 5)
	wrongSize := l.write("Andor/Season 01/Andor.S01E01.mkv", "episode")
	id2 := l.episodeFile(wrongSize, 99)
	shared := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(shared, 5)
	id4 := l.movieFile(shared, 5)

	requireViolations(t, l, l.check(invariants.Input{}),
		fmt.Sprintf("I1 episode_files/%d Andor/Season 01/Andor.S01E01.mkv", id2),
		fmt.Sprintf("I1 movie_files/%d Arrival (2016)/gone.mkv", id1),
		fmt.Sprintf("I1 movie_files/%d Arrival (2016)/Arrival.mkv", id4),
	)
}

func TestOpenOperationsAndTransientFilesBreakRecoveryCompleteness(t *testing.T) {
	l := newLibrary(t)
	l.write("Arrival (2016)/Arrival.mkv.telecine.tmp", "partial")
	l.write("Arrival (2016)/Arrival.mkv.telecine.bak", "old")
	l.write("downloads/.telecine-source-0123456789abcdef/Arrival.mkv", "held")
	l.setting("importer:pending_cleanup:movie:1", `[{"id":"a","kind":"source","path":"/nowhere/x.mkv"}]`)
	l.setting("pending_movie_move:1", `{}`)

	requireViolations(t, l, l.check(invariants.Input{}),
		"I4 Arrival (2016)/Arrival.mkv.telecine.bak",
		"I4 Arrival (2016)/Arrival.mkv.telecine.tmp",
		"I4 downloads/.telecine-source-0123456789abcdef",
		"I4 importer:pending_cleanup:movie:1",
		"I4 pending_movie_move:1",
	)
}

func TestDownloadRootsPassedByTheCallerAreScanned(t *testing.T) {
	l := newLibrary(t)
	downloads, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(downloads, "x.mkv.telecine.tmp"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	vs := l.check(invariants.Input{Roots: []string{downloads}})
	if len(vs) != 1 || vs[0].Invariant != invariants.I4RecoveryComplete || vs[0].Subject != filepath.Join(downloads, "x.mkv.telecine.tmp") {
		t.Fatalf("violations = %v, want the temp file in the download root", vs)
	}
}

func (l *library) identity(path string) string {
	l.t.Helper()
	raw, err := importer.RecordedIdentity(context.Background(), path)
	if err != nil {
		l.t.Fatal(err)
	}
	return string(raw)
}

func TestRemovedFileNeedsAKeeperMatchingItsRecordedIdentity(t *testing.T) {
	l := newLibrary(t)
	keep := l.write("Arrival (2016)/Arrival.mkv", "movie")
	keepID := l.identity(keep)
	swapped := l.write("Arrival (2016)/Swapped.mkv", "first")
	swappedID := l.identity(swapped)
	l.write("Arrival (2016)/Swapped.mkv", "other")
	held := filepath.Join(l.root, "dl", "held.mkv")
	holdPath := importer.SourceHoldPath("held-action", held)
	l.write(strings.TrimPrefix(holdPath, l.root+"/"), "held source")
	l.setting("importer:pending_cleanup:movie:1", fmt.Sprintf(`[
		{"id":"a","kind":"source","path":%q,"keepPath":%q,"keepIdentity":%s},
		{"id":"b","kind":"replaced","path":%q,"keepPath":%q,"keepIdentity":%s},
		{"id":"c","kind":"source","path":%q,"keepPath":%q,"keepIdentity":%s},
		{"id":"d","kind":"source","path":%q,"keepPath":%q},
		{"id":"held-action","kind":"source","path":%q,"keepPath":%q}]`,
		filepath.Join(l.root, "dl", "kept.mkv"), keep, keepID,
		filepath.Join(l.root, "old.mkv"), filepath.Join(l.root, "never-placed.mkv"), keepID,
		filepath.Join(l.root, "dl", "swapped-source.mkv"), swapped, swappedID,
		filepath.Join(l.root, "dl", "unrecorded.mkv"), keep,
		held, filepath.Join(l.root, "never-placed.mkv")))

	requireViolations(t, l, l.check(invariants.Input{}),
		"I2 importer:pending_cleanup:movie:1 dl/swapped-source.mkv",
		"I2 importer:pending_cleanup:movie:1 dl/unrecorded.mkv",
		"I2 importer:pending_cleanup:movie:1 old.mkv",
		"I4 dl/"+filepath.Base(filepath.Dir(holdPath)),
		"I4 importer:pending_cleanup:movie:1",
	)
}

func TestKeeperContentMustSurviveUnlessItsSuccessorIsCatalogued(t *testing.T) {
	l := newLibrary(t)
	upgraded := l.write("Arrival (2016)/Arrival.2160p.mkv", "new")
	l.movieFile(upgraded, 3)

	vs := l.check(invariants.Input{Keepers: []invariants.Keeper{
		{Name: "replaced", SHA256: sum("old"), SupersededBy: sum("new")},
		{Name: "lost", SHA256: sum("lost")},
		{Name: "replaced-by-uncatalogued", SHA256: sum("old"), SupersededBy: sum("other")},
	}})
	requireViolations(t, l, vs, "I2 lost", "I2 replaced-by-uncatalogued")
}

func TestKeeperCheckDoesNotOpenNonRegularCatalogEntries(t *testing.T) {
	l := newLibrary(t)
	fifo := filepath.Join(l.root, "Arrival (2016)", "Arrival.mkv")
	if err := os.MkdirAll(filepath.Dir(fifo), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	id := l.movieFile(fifo, 0)
	done := make(chan []invariants.Violation, 1)
	go func() {
		vs, _ := invariants.Check(context.Background(), l.st.ReaderDB(), invariants.Input{Keepers: []invariants.Keeper{{Name: "movie", SHA256: sum("movie")}}})
		done <- vs
	}()
	select {
	case vs := <-done:
		requireViolations(t, l, vs, "I1 movie_files/"+strconv.FormatInt(id, 10)+" Arrival (2016)/Arrival.mkv", "I2 movie")
	case <-time.After(10 * time.Second):
		t.Fatal("checker blocked on a catalogued FIFO")
	}
}

func TestOnlyGeneratedTransientNamesCountAsLeftovers(t *testing.T) {
	for name, want := range map[string]bool{
		"Arrival.mkv.telecine.tmp":                   true,
		"Arrival.mkv.id42.telecine.bak":              true,
		"Arrival.en.srt.telecine.sidecar-stage":      true,
		".telecine-source-0123456789abcdef":          true,
		".telecine-sidecar-backups":                  true,
		".telecine-moving-Arrival (2016)-x":          true,
		".telecine-sub-123.tmp":                      true,
		"Show.telecine.cut.mkv":                      false,
		"The.Telecine.Story.2020.1080p.telecine.mkv": false,
		"Arrival.mkv":                                false,
	} {
		if got := invariants.IsTransientName(name); got != want {
			t.Errorf("IsTransientName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestARootThatIsADirectorySymlinkIsScanned(t *testing.T) {
	l := newLibrary(t)
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "downloads")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "x.mkv.telecine.tmp"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	vs := l.check(invariants.Input{Roots: []string{link}})
	if len(vs) != 1 || vs[0].Invariant != invariants.I4RecoveryComplete {
		t.Fatalf("violations = %v, want the temp file below the symlinked root", vs)
	}
	snap, err := invariants.TakeSnapshot(context.Background(), l.st.ReaderDB(), []string{link})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for p := range snap.Files {
		found = found || strings.HasSuffix(p, "x.mkv.telecine.tmp")
	}
	if !found {
		t.Fatalf("snapshot missed files below the symlinked root: %v", snap.Files)
	}
}

func TestClientRemovalNeedsALiveProvenImportOfTheSameGeneration(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	movie := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(movie, 5)
	l.insert(`INSERT INTO metadata_cache (cache_key, payload_json, fetched_at, expires_at) VALUES (?, ?, '', '')`,
		"movie:download_import_complete:7:MOVIE", fmt.Sprintf(`{"movieId":%d,"itemTimestamp":%q}`, l.movieID, gen.Format(time.RFC3339)))

	episode := func(rel, content string, number int) int64 {
		p := l.write(rel, content)
		fileID := l.episodeFile(p, int64(len(content)))
		l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, ?, 1, ?, '', '', ?)`,
			l.series, number, number, fileID)
		return fileID
	}
	attempt := func(downloadID string, videos map[string]int64, planned ...string) {
		plan := map[string][]int64{}
		for _, src := range planned {
			plan[src] = []int64{1}
		}
		raw, err := json.Marshal(map[string]any{"videos": plan})
		if err != nil {
			t.Fatal(err)
		}
		id := l.insert(`INSERT INTO episode_import_attempts (client_id, download_id, generation, series_id, plan_json, created_at, completed_at) VALUES (7, ?, ?, ?, ?, '', '')`,
			downloadID, gen.Format(time.RFC3339Nano), l.series, string(raw))
		for src, fileID := range videos {
			l.insert(`INSERT INTO episode_import_commits (attempt_id, source_path, episode_file_id, video_json) VALUES (?, ?, ?, '{}')`, id, src, fileID)
		}
	}
	attempt("PACK", map[string]int64{"/dl/pack/e1.mkv": episode("Andor/Season 01/E01.mkv", "episode", 1)}, "/dl/pack/e1.mkv")
	gone := episode("Andor/Season 01/E02.mkv", "episode two", 2)
	if err := os.Remove(filepath.Join(l.root, "Andor/Season 01/E02.mkv")); err != nil {
		t.Fatal(err)
	}
	attempt("GONE", map[string]int64{"/dl/gone/e2.mkv": gone}, "/dl/gone/e2.mkv")
	attempt("PARTIAL", nil, "/dl/partial/a.mkv", "/dl/partial/b.mkv")
	attempt("CLEANING", map[string]int64{"/dl/cleaning/e3.mkv": episode("Andor/Season 01/E03.mkv", "episode three", 3)}, "/dl/cleaning/e3.mkv")
	l.setting(fmt.Sprintf("importer:pending_cleanup:series:%d", l.series), `[{"id":"x","kind":"source","downloadId":"cleaning","path":"/dl/cleaning/e3.mkv"}]`)

	check := func(removals ...invariants.ClientRemoval) []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), removals)
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	requireViolations(t, l, check(
		invariants.ClientRemoval{ClientID: 7, DownloadID: "movie", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "MOVIE", Generation: gen.Add(time.Hour)},
		invariants.ClientRemoval{ClientID: 8, DownloadID: "MOVIE", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "PACK", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "GONE", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "PARTIAL", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "CLEANING", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "UNKNOWN"},
	),
		"I3 client 7 download CLEANING",
		"I3 client 7 download GONE",
		"I3 client 7 download MOVIE",
		"I3 client 7 download PARTIAL",
		"I3 client 8 download MOVIE",
		"I6 client 7 download UNKNOWN",
	)

	if err := os.Remove(movie); err != nil {
		t.Fatal(err)
	}
	requireViolations(t, l, check(invariants.ClientRemoval{ClientID: 7, DownloadID: "MOVIE", Generation: gen}), "I3 client 7 download MOVIE")
}

func TestSnapshotDiffReportsAnyChangeAsNonIdempotentRecovery(t *testing.T) {
	l := newLibrary(t)
	ctx := context.Background()
	movie := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(movie, 5)
	same := l.write("Arrival (2016)/same-size.mkv", "aaaa")

	take := func() invariants.Snapshot {
		t.Helper()
		s, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := take()
	if vs := invariants.Diff(before, take()); len(vs) != 0 {
		t.Fatalf("unchanged state diff = %v", vs)
	}

	if err := os.Remove(movie); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(same)
	if err != nil {
		t.Fatal(err)
	}
	l.write("Arrival (2016)/same-size.mkv", "bbbb")
	if err := os.Chtimes(same, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	l.setting("importer:pending_cleanup:movie:1", "[]")
	var got []string
	for _, v := range invariants.Diff(before, take()) {
		got = append(got, string(v.Invariant)+" "+strings.TrimPrefix(v.Subject, l.root+"/"))
	}
	if len(got) != 3 || got[0] != "I5 Arrival (2016)/Arrival.mkv" || got[1] != "I5 Arrival (2016)/same-size.mkv" || !strings.HasPrefix(got[2], "I5 settings ") {
		t.Fatalf("diff = %v, want the removed file, the same-size rewrite and the new setting", got)
	}
}

func TestSnapshotsLeaveHostSettingsOut(t *testing.T) {
	l := newLibrary(t)
	ctx := context.Background()
	before, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	l.setting("host", `{"listenCanary":"canary-7f3"}`)
	after, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if vs := invariants.Diff(before, after); len(vs) != 0 || strings.Contains(fmt.Sprint(after), "canary-7f3") {
		t.Fatalf("snapshot carried host settings: %v", vs)
	}
}
