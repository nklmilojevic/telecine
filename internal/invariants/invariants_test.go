package invariants_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	base := t.TempDir()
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
	downloads := t.TempDir()
	if err := os.WriteFile(filepath.Join(downloads, "x.mkv.telecine.tmp"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	vs := l.check(invariants.Input{Roots: []string{downloads}})
	if len(vs) != 1 || vs[0].Invariant != invariants.I4RecoveryComplete || vs[0].Subject != filepath.Join(downloads, "x.mkv.telecine.tmp") {
		t.Fatalf("violations = %v, want the temp file in the download root", vs)
	}
}

func TestRemovedFileNeedsItsKeeper(t *testing.T) {
	l := newLibrary(t)
	keep := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.setting("importer:pending_cleanup:movie:1", fmt.Sprintf(
		`[{"kind":"source","path":%q,"keepPath":%q,"keepIdentity":{"size":5}},
		  {"kind":"replaced","path":%q,"keepPath":%q,"keepIdentity":{"size":5}},
		  {"kind":"source","path":%q,"keepPath":%q,"keepIdentity":{"size":5}}]`,
		filepath.Join(l.root, "dl", "kept.mkv"), keep,
		filepath.Join(l.root, "old.mkv"), filepath.Join(l.root, "never-placed.mkv"),
		keep, filepath.Join(l.root, "never-placed.mkv")))

	vs := l.check(invariants.Input{})
	requireViolations(t, l, vs,
		"I2 importer:pending_cleanup:movie:1 old.mkv",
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

func TestClientRemovalNeedsAProvenImportOfTheSameGeneration(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	movie := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(movie, 5)
	l.insert(`INSERT INTO metadata_cache (cache_key, payload_json, fetched_at, expires_at) VALUES (?, ?, '', '')`,
		"movie:download_import_complete:7:MOVIE", fmt.Sprintf(`{"movieId":%d,"itemTimestamp":%q}`, l.movieID, gen.Format(time.RFC3339)))

	ep := l.write("Andor/Season 01/Andor.S01E01.mkv", "episode")
	epFile := l.episodeFile(ep, 7)
	src := "/downloads/pack/Andor.S01E01.mkv"
	attempt := l.insert(`INSERT INTO episode_import_attempts (client_id, download_id, generation, series_id, plan_json, created_at, completed_at) VALUES (7, 'PACK', ?, ?, ?, '', '')`,
		gen.Format(time.RFC3339Nano), l.series, fmt.Sprintf(`{"videos":{%q:[1]}}`, src))
	l.insert(`INSERT INTO episode_import_commits (attempt_id, source_path, episode_file_id, video_json) VALUES (?, ?, ?, '{}')`, attempt, src, epFile)
	replaced := l.insert(`INSERT INTO episode_import_attempts (client_id, download_id, generation, series_id, plan_json, created_at, completed_at) VALUES (7, 'REPLACED', ?, ?, ?, '', '')`,
		gen.Format(time.RFC3339Nano), l.series, `{"videos":{"/downloads/old/a.mkv":[1]}}`)
	l.insert(`INSERT INTO episode_import_commits (attempt_id, source_path, episode_file_id, video_json) VALUES (?, '/downloads/old/a.mkv', 999, '{}')`, replaced)
	l.insert(`INSERT INTO episode_import_attempts (client_id, download_id, generation, series_id, plan_json, created_at, completed_at) VALUES (7, 'PARTIAL', ?, ?, ?, '', '')`,
		gen.Format(time.RFC3339Nano), l.series, `{"videos":{"/downloads/partial/a.mkv":[1],"/downloads/partial/b.mkv":[2]}}`)

	vs := l.check(invariants.Input{Removals: []invariants.ClientRemoval{
		{ClientID: 7, DownloadID: "movie", Generation: gen},
		{ClientID: 7, DownloadID: "MOVIE", Generation: gen.Add(time.Hour)},
		{ClientID: 8, DownloadID: "MOVIE", Generation: gen},
		{ClientID: 7, DownloadID: "PACK", Generation: gen},
		{ClientID: 7, DownloadID: "REPLACED", Generation: gen},
		{ClientID: 7, DownloadID: "PARTIAL", Generation: gen},
		{ClientID: 7, DownloadID: "UNKNOWN"},
	}})
	requireViolations(t, l, vs,
		"I3 client 7 download MOVIE",
		"I3 client 7 download PARTIAL",
		"I3 client 8 download MOVIE",
		"I6 client 7 download UNKNOWN",
	)
}

func TestSnapshotDiffReportsAnyChangeAsNonIdempotentRecovery(t *testing.T) {
	l := newLibrary(t)
	ctx := context.Background()
	movie := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(movie, 5)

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
	l.setting("importer:pending_cleanup:movie:1", "[]")
	vs := invariants.Diff(before, take())
	requireViolations(t, l, vs,
		"I5 Arrival (2016)/Arrival.mkv",
		"I5 settings key=importer:pending_cleanup:movie:1 value_json=[] updated_at=",
	)
}

func TestReadOnlyOpenSeesTheStoreWithoutWriting(t *testing.T) {
	l := newLibrary(t)
	movie := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(movie, 999)

	db, err := store.OpenReadOnly(context.Background(), l.st.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	vs, err := invariants.Check(context.Background(), db, invariants.Input{})
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 1 || vs[0].Invariant != invariants.I1CatalogMatchesDisk {
		t.Fatalf("violations = %v, want the size mismatch", vs)
	}
	if _, err := db.ExecContext(context.Background(), `DELETE FROM movie_files`); err == nil {
		t.Fatal("read-only pool accepted a write")
	}
}
