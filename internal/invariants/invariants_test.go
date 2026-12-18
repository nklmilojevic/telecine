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

	"github.com/nklmilojevic/telecine/internal/fsjournal"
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
		".telecine-sidecar-backups":                  false,
		".telecine-moving-Arrival (2016)-x":          false,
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
	genTime := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	gen := genTime.Format(time.RFC3339Nano)
	movie := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(movie, 5)
	// job records a movie download job of a client in state, with the
	// removal authority that state implies.
	job := func(clientID int64, downloadID, generation, state, removal string) {
		l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, movie_id, state, removal, added_at, created_at, updated_at)
			VALUES (?, ?, ?, 'grab', 'movie', ?, ?, ?, '', '', '')`, clientID, downloadID, generation, l.movieID, state, removal)
	}
	// The record's own RFC 3339 precision does not matter.
	job(7, "MOVIE", genTime.Format("2006-01-02T15:04:05.000Z07:00"), "removal_authorised", "import")
	job(8, "FORGED", gen, "removal_authorised", "import")
	job(7, "SOMETHING-ELSE", gen, "removal_authorised", "import")
	job(7, "STALE", gen, "imported", "")
	job(7, "USER", "", "removal_authorised", "user")
	job(7, "FAILED", gen, "removal_authorised", "failed")

	// episode catalogs a file for content and links it to the given episode
	// numbers; it returns the file id and the episode ids.
	episode := func(rel, content string, numbers ...int) (int64, []int64, string) {
		p := l.write(rel, content)
		fileID := l.episodeFile(p, int64(len(content)))
		var ids []int64
		for _, n := range numbers {
			ids = append(ids, l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, ?, 1, ?, '', '', ?)`,
				l.series, n, n, fileID))
		}
		return fileID, ids, p
	}
	// tvJob records an episode download job authorised for removal on its
	// import: its plan, the videos it placed (source to library path) and
	// the ones it recorded by receipt (source to episode file).
	// tvJobFor is tvJob for a grab that targets only some of the planned
	// videos' episodes.
	// receipt is an import's record of a video it installed: its episode
	// file, where, and the identity it had there.
	type receipt struct {
		fileID        int64
		dst, identity string
	}
	tvJobFor := func(downloadID string, targets []int64, plan map[string][]int64, placed map[string]string, receipts map[string]receipt) {
		byReceipt := make(map[string]any, len(receipts))
		for src, r := range receipts {
			byReceipt[src] = map[string]any{"episodeFileId": r.fileID, "episodeIds": plan[src], "destination": r.dst, "identity": json.RawMessage(r.identity)}
		}
		raw, err := json.Marshal(map[string]any{"episodeIds": targets, "videos": plan, "receipts": byReceipt})
		if err != nil {
			t.Fatal(err)
		}
		id := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
			VALUES (7, ?, ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, downloadID, gen, l.series, string(raw))
		for src, dst := range placed {
			l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, dst, dst_identity, status, created_at)
				VALUES (?, 1, ?, 'series', ?, 'place', ?, ?, ?, 'done', '')`, "g-"+downloadID, id, l.series, src, dst, l.identity(dst))
		}
	}
	tvJob := func(downloadID string, plan map[string][]int64, placed map[string]string, receipts map[string]receipt) {
		var targets []int64
		for _, eps := range plan {
			targets = append(targets, eps...)
		}
		tvJobFor(downloadID, targets, plan, placed, receipts)
	}
	_, packEps, packPath := episode("Andor/Season 01/E01.mkv", "episode", 1)
	tvJob("PACK", map[string][]int64{"/dl/pack/e1.mkv": packEps}, map[string]string{"/dl/pack/e1.mkv": packPath}, nil)
	// A grab of E01 whose download also held a matched video the import
	// never took: removing the download deleted it.
	tvJobFor("EXTRA", packEps, map[string][]int64{"/dl/extra/e1.mkv": packEps, "/dl/extra/e9.mkv": {99}},
		map[string]string{"/dl/extra/e1.mkv": packPath}, nil)
	goneFile, goneEps, gonePath := episode("Andor/Season 01/E02.mkv", "episode two", 2)
	// The receipt is whole: only the file is missing.
	goneReceipt := receipt{goneFile, gonePath, l.identity(gonePath)}
	if err := os.Remove(gonePath); err != nil {
		t.Fatal(err)
	}
	tvJob("GONE", map[string][]int64{"/dl/gone/e2.mkv": goneEps}, nil, map[string]receipt{"/dl/gone/e2.mkv": goneReceipt})
	tvJob("PARTIAL", map[string][]int64{"/dl/partial/a.mkv": packEps, "/dl/partial/b.mkv": goneEps}, nil, nil)
	cleaningFile, cleaningEps, cleaningPath := episode("Andor/Season 01/E03.mkv", "episode three", 3)
	tvJob("CLEANING", map[string][]int64{"/dl/cleaning/e3.mkv": cleaningEps}, nil, map[string]receipt{"/dl/cleaning/e3.mkv": {cleaningFile, cleaningPath, l.identity(cleaningPath)}})
	l.setting(fmt.Sprintf("importer:pending_cleanup:series:%d", l.series), `[{"id":"x","kind":"source","downloadId":"cleaning","path":"/dl/cleaning/e3.mkv"}]`)
	// A double episode whose file is linked to only one of its two episodes.
	halfFile, halfEps, halfPath := episode("Andor/Season 01/E04E05.mkv", "double episode", 4)
	_, otherEps, _ := episode("Andor/Season 01/E05.mkv", "episode five", 5)
	tvJob("HALF", map[string][]int64{"/dl/half/e4e5.mkv": append(halfEps, otherEps...)}, nil, map[string]receipt{"/dl/half/e4e5.mkv": {halfFile, halfPath, l.identity(halfPath)}})
	// A whole receipt of a catalogued, linked file proves its import: the
	// fixtures' receipts are valid, so each case above fails on its own
	// reason.
	receiptFile, receiptEps, receiptPath := episode("Andor/Season 01/E06.mkv", "episode six", 6)
	tvJob("RECEIPT", map[string][]int64{"/dl/receipt/e6.mkv": receiptEps}, nil, map[string]receipt{"/dl/receipt/e6.mkv": {receiptFile, receiptPath, l.identity(receiptPath)}})

	check := func(removals ...invariants.ClientRemoval) []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), removals)
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	requireViolations(t, l, check(invariants.ClientRemoval{ClientID: 7, DownloadID: "MOVIE", Generation: gen}))
	requireViolations(t, l, check(
		invariants.ClientRemoval{ClientID: 7, DownloadID: "movie", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "MOVIE", Generation: genTime.Add(time.Hour).Format(time.RFC3339Nano)},
		invariants.ClientRemoval{ClientID: 8, DownloadID: "MOVIE", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "PACK", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "EXTRA", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "GONE", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "PARTIAL", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "CLEANING", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "FORGED", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "OTHER", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "HALF", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "RECEIPT", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "UNKNOWN"},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "STALE", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "USER"},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "user", Generation: gen},
		invariants.ClientRemoval{ClientID: 7, DownloadID: "FAILED", Generation: gen},
	),
		"I3 client 7 download CLEANING",
		"I3 client 7 download EXTRA",
		"I3 client 7 download FORGED",
		"I3 client 7 download GONE",
		"I3 client 7 download HALF",
		"I3 client 7 download MOVIE",
		"I3 client 7 download OTHER",
		"I3 client 7 download PARTIAL",
		"I3 client 7 download STALE",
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

// A recovery that changes a download job is not idempotent either: job
// state is lifecycle state, like the catalog.
func TestSnapshotsCoverDownloadJobs(t *testing.T) {
	l := newLibrary(t)
	ctx := context.Background()
	id := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, state, added_at, created_at, updated_at)
		VALUES (7, 'MOVIE', 'g', 'grab', 'movie', 'importing', '', '', '')`)
	before, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	l.insert(`UPDATE download_jobs SET state = 'import_blocked' WHERE id = ?`, id)
	after, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	vs := invariants.Diff(before, after)
	if len(vs) != 1 || vs[0].Invariant != invariants.I5RecoveryIdempotent || !strings.HasPrefix(vs[0].Subject, "download_jobs ") {
		t.Fatalf("diff = %v, want the changed download job", vs)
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

func TestDownloadRootsConfiguredInTheDatabaseAreScanned(t *testing.T) {
	l := newLibrary(t)
	mapped, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	transmission, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Stored paths keep the whitespace a user typed; the scheduler trims it.
	l.insert(`INSERT INTO remote_path_mappings (host, remote_path, local_path) VALUES ('nas', '/remote', ?)`, " "+mapped+" ")
	l.insert(`INSERT INTO download_clients (kind, name, settings_json) VALUES ('transmission', 'tr', ?)`, fmt.Sprintf(`{"host":"tr","directory":%q}`, " "+transmission+"\t"))
	for _, dir := range []string{mapped, transmission} {
		if err := os.MkdirAll(filepath.Join(dir, ".telecine-source-0123456789abcdef"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	vs := l.check(invariants.Input{})
	if len(vs) != 2 ||
		!slices.ContainsFunc(vs, func(v invariants.Violation) bool { return strings.HasPrefix(v.Subject, mapped+"/") }) ||
		!slices.ContainsFunc(vs, func(v invariants.Violation) bool { return strings.HasPrefix(v.Subject, transmission+"/") }) {
		t.Fatalf("violations = %v, want the orphaned hold in each configured download root", vs)
	}
}

func TestAMissingRegisteredRootFolderIsReported(t *testing.T) {
	l := newLibrary(t)
	gone := filepath.Join(filepath.Dir(l.root), "removed-library")
	l.insert(`INSERT INTO root_folders (path, accessible, created_at, updated_at) VALUES (?, 1, '', '')`, gone)
	l.setting("mediamanagement", fmt.Sprintf(`{"recycleBinPath":%q}`, filepath.Join(filepath.Dir(l.root), "not-yet-created-bin")))
	vs := l.check(invariants.Input{})
	if len(vs) != 1 || vs[0].Invariant != invariants.I4RecoveryComplete || vs[0].Subject != gone {
		t.Fatalf("violations = %v, want only the missing registered root reported", vs)
	}
}

func TestARegisteredRootSymlinkWhoseTargetVanishedIsReported(t *testing.T) {
	l := newLibrary(t)
	target := filepath.Join(filepath.Dir(l.root), "nas-mount")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(l.root), "linked-library")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	l.insert(`INSERT INTO root_folders (path, accessible, created_at, updated_at) VALUES (?, 1, '', '')`, link)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	vs := l.check(invariants.Input{})
	if len(vs) != 1 || vs[0].Invariant != invariants.I4RecoveryComplete || vs[0].Subject != link {
		t.Fatalf("violations = %v, want the dangling registered root reported", vs)
	}
}

func TestTheLongSidecarBackupContainerCountsOnlyItsContents(t *testing.T) {
	l := newLibrary(t)
	if err := os.MkdirAll(filepath.Join(l.root, "Andor", "Season 01", ".telecine-sidecar-backups"), 0o750); err != nil {
		t.Fatal(err)
	}
	requireViolations(t, l, l.check(invariants.Input{}))
	l.write("Arrival (2016)/.telecine-sidecar-backups/Arrival.en.srt", "old subtitle")
	requireViolations(t, l, l.check(invariants.Input{}), "I4 Arrival (2016)/.telecine-sidecar-backups/Arrival.en.srt")
}

func TestOnlyGeneratedHoldAndStagingNamesCount(t *testing.T) {
	for name, want := range map[string]bool{
		".telecine-moving-0123456789abcdef": true,
		".telecine-dest-0123456789abcdef":   true,
		".telecine-sub-123456.tmp":          true,
		".telecine-notes":                   false,
		".telecine-source-notahexdigest!":   false,
		".telecine-moving-Arrival":          false,
		".telecine-sub-123456.srt":          false,
	} {
		if got := invariants.IsTransientName(name); got != want {
			t.Errorf("IsTransientName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestSnapshotDiagnosticsNeverCarryRowValues(t *testing.T) {
	l := newLibrary(t)
	ctx := context.Background()
	before, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	l.insert(`INSERT INTO history (event_type, source_title, download_id, data_json, date, quality_json) VALUES ('grabbed', 'x', 'D', '{"downloadUrl":"https://indexer/api?k=canary-91c"}', '', '{}')`)
	l.setting("importer:pending_cleanup:movie:1", `[{"path":"/canary-91c"}]`)
	after, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	vs := invariants.Diff(before, after)
	if len(vs) != 2 || strings.Contains(fmt.Sprint(vs), "canary-91c") {
		t.Fatalf("diff = %v, want two added rows identified without their values", vs)
	}
}

// A replace journals its backup before creating it. Until the old file moves,
// it is still at the keeper path: nothing was deleted.
func TestAReplaceJournaledBeforeItsBackupExistsIsNotADeletion(t *testing.T) {
	l := newLibrary(t)
	dest := l.write("Andor/Season 01/E01.en.srt", "old subtitle")
	oldID := l.identity(dest)
	newSub := filepath.Join(l.root, "staged-new.srt")
	l.write("staged-new.srt", "new subtitle")
	newID := l.identity(newSub)
	l.setting("importer:pending_cleanup:series:1", fmt.Sprintf(
		`[{"id":"r","kind":"replaced","path":%q,"keepPath":%q,"keepIdentity":%s,"identity":%s}]`,
		dest+".telecine.bak", dest, newID, oldID))
	requireViolations(t, l, l.check(invariants.Input{}), "I4 importer:pending_cleanup:series:1")

	// Once the old file is gone and the keeper is not the new file either,
	// the replace did lose data.
	l.write("Andor/Season 01/E01.en.srt", "something else")
	requireViolations(t, l, l.check(invariants.Input{}),
		"I2 importer:pending_cleanup:series:1 Andor/Season 01/E01.en.srt.telecine.bak",
		"I4 importer:pending_cleanup:series:1")
}

// fileOp journals one operation of group in status, with nothing else on
// disk or in the legacy stores.
func (l *library) fileOp(group string, seq int, kind, status string) int64 {
	l.t.Helper()
	return l.insert(`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at)
		VALUES (?, ?, 'movie', ?, ?, '', '', ?, '')`, group, seq, l.movieID, kind, status)
}

func TestAnUnfinishedJournalOperationBreaksRecoveryCompleteness(t *testing.T) {
	l := newLibrary(t)
	intent := l.fileOp("g1", 1, "place", "intent")
	applied := l.fileOp("g1", 2, "retire", "applied")
	l.fileOp("g2", 1, "place", "done")
	l.fileOp("g3", 1, "remove_source", "aborted")
	requireViolations(t, l, l.check(invariants.Input{}),
		fmt.Sprintf("I4 file_ops %d place", intent),
		fmt.Sprintf("I4 file_ops %d retire", applied))
}

func TestSnapshotsCoverTheJournal(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(l *library, op int64){
		"operation": func(l *library, op int64) { l.insert(`UPDATE file_ops SET finished_at = 'later' WHERE id = ?`, op) },
		"placement": func(l *library, op int64) {
			l.insert(`UPDATE file_ops SET dst_identity = '{"size":1}' WHERE id = ?`, op)
		},
		"leftover-first": func(l *library, _ int64) {
			l.insert(`UPDATE file_op_leftovers SET identity = '{"size":2}' WHERE group_id = 'g1' AND path = '/a'`)
		},
		"leftover-last": func(l *library, _ int64) {
			l.insert(`UPDATE file_op_leftovers SET identity = '{"size":2}' WHERE group_id = 'g1' AND path = '/b'`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLibrary(t)
			op := l.fileOp("g1", 1, "place", "done")
			l.insert(`INSERT INTO file_op_leftovers (group_id, path, identity) VALUES ('g1', '/a', '{}'), ('g1', '/b', '{}')`)
			before, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
			if err != nil {
				t.Fatal(err)
			}
			change(l, op)
			after, err := invariants.TakeSnapshot(ctx, l.st.ReaderDB(), nil)
			if err != nil {
				t.Fatal(err)
			}
			vs := invariants.Diff(before, after)
			if len(vs) != 1 || vs[0].Invariant != invariants.I5RecoveryIdempotent {
				t.Fatalf("diff = %v, want one I5 violation", vs)
			}
		})
	}
}

// journalLibrary is a library with a movie whose catalogued file is on disk
// and a download job authorised for removal on its import.
func journalLibrary(t *testing.T) (*library, string) {
	t.Helper()
	l := newLibrary(t)
	movie := l.write("Arrival (2016)/Arrival.mkv", "movie")
	l.movieFile(movie, 5)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, movie_id, state, removal, added_at, created_at, updated_at)
		VALUES (7, 'MOVIE', ?, 'grab', 'movie', ?, 'removal_authorised', 'import', '', '', '')`, gen, l.movieID)
	return l, gen
}

func TestAMovieRemovalWaitsForTheJournalsCleanup(t *testing.T) {
	removal := func(l *library, gen string) []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "MOVIE", Generation: gen}})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	l, gen := journalLibrary(t)
	requireViolations(t, l, removal(l, gen))

	for name, setup := range map[string]func(l *library){
		"unfinished operation": func(l *library) {
			l.insert(`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at)
				VALUES ('g', 1, 'movie', ?, 'remove_source', '/dl/a.mkv', '', 'applied', '')`, l.movieID)
		},
		"refused source still in the download": func(l *library) {
			src := l.write("downloads/a.mkv", "movie")
			l.insert(`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at)
				VALUES ('g', 1, 'movie', ?, 'remove_source', ?, '', 'aborted', '')`, l.movieID, src)
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, gen := journalLibrary(t)
			setup(l)
			requireViolations(t, l, removal(l, gen), "I3 client 7 download MOVIE")
		})
	}
	t.Run("refused source gone", func(t *testing.T) {
		l, gen := journalLibrary(t)
		l.insert(`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at)
			VALUES ('g', 1, 'movie', ?, 'remove_source', '/nowhere/a.mkv', '', 'aborted', '')`, l.movieID)
		requireViolations(t, l, removal(l, gen))
	})
}

func TestAnEpisodePlacementProvesNothingOnceItsPathHoldsAnotherFile(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	p := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(p, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	placed := l.identity(p)
	plan := fmt.Sprintf(`{"episodeIds":[%d],"videos":{"/dl/pack/e1.mkv":[%d]}}`, epID, epID)
	jobID := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, dst, dst_identity, status, created_at)
		VALUES ('g', 1, ?, 'series', ?, 'place', '/dl/pack/e1.mkv', ?, ?, 'done', '')`, jobID, l.series, p, placed)
	removal := func() []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	requireViolations(t, l, removal())
	open := l.insert(`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at)
		VALUES ('g2', 1, 'series', ?, 'remove_source', '/dl/pack/e1.mkv', '', 'intent', '')`, l.series)
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
	l.insert(`DELETE FROM file_ops WHERE id = ?`, open)
	requireViolations(t, l, removal())
	// The same inode is rewritten with other bytes of the same length and
	// its modification time put back: only the digest tells it changed.
	var recorded fsjournal.Identity
	if err := json.Unmarshal([]byte(placed), &recorded); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("EPISODE"), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(0, recorded.ModTimeUnix)
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(p); err != nil || !os.SameFile(before, after) || after.Size() != recorded.Size || !after.ModTime().Equal(mtime) {
		t.Fatalf("the rewrite changed more than the bytes: %v", err)
	}
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
	// Another file of the same size takes the path; the catalog row and
	// the episode link stay.
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	l.write("Andor/Season 01/E01.mkv", "EPISODE")
	requireViolations(t, l, removal(), "I3 client 7 download PACK")

	// A linked placement records no digest: its inode, size and mtime
	// are what must still be there.
	var linked fsjournal.Identity
	if err := json.Unmarshal([]byte(l.identity(p)), &linked); err != nil {
		t.Fatal(err)
	}
	linked.ContentHash = ""
	raw, err := json.Marshal(linked)
	if err != nil {
		t.Fatal(err)
	}
	l.insert(`UPDATE file_ops SET dst_identity = ? WHERE job_id = ?`, string(raw), jobID)
	requireViolations(t, l, removal())
	// Moved aside, not removed: the replacement cannot reuse its inode.
	if err := os.Rename(p, filepath.Join(t.TempDir(), "E01.mkv")); err != nil {
		t.Fatal(err)
	}
	l.write("Andor/Season 01/E01.mkv", "EPISODE")
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
}

// A series import's removal is not proven while recovery's refused source
// removal left its hold inside the download: the held file was not proven
// to be what the import took.
func TestASeriesRemovalWaitsForARefusedHoldInTheDownload(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	p := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(p, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	download := filepath.Dir(l.write("downloads/pack/e1.mkv", "episode"))
	src := filepath.Join(download, "e1.mkv")
	plan := fmt.Sprintf(`{"sourceRoot":%q,"episodeIds":[%d],"videos":{%q:[%d]}}`, download, epID, src, epID)
	jobID := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, src_identity, dst, dst_identity, status, created_at)
		VALUES ('g', 1, ?, 'series', ?, 'place', ?, ?, ?, ?, 'done', '')`, jobID, l.series, src, l.identity(src), p, l.identity(p))
	removal := func() []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	requireViolations(t, l, removal())
	hold := l.write("downloads/pack/.telecine-source-1/e1.mkv", "episode")
	l.insert(`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, hold_path, status, created_at)
		VALUES ('g', 2, 'series', ?, 'remove_source', ?, '', ?, 'aborted', '')`, l.series, src, hold)
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	requireViolations(t, l, removal())
}

// A source whose removal recovery refused, left in the download with no
// hold, blocks the series removal until it is proven to be what the import
// took, as ProveEpisodeDownload's keptInDownload requires.
func TestASeriesRemovalWaitsForARefusedSourceInTheDownload(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	p := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(p, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	src := l.write("downloads/pack/e1.mkv", "episode")
	download := filepath.Dir(src)
	plan := fmt.Sprintf(`{"sourceRoot":%q,"episodeIds":[%d],"videos":{%q:[%d]}}`, download, epID, src, epID)
	jobID := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, src_identity, dst, dst_identity, status, created_at)
		VALUES ('g', 1, ?, 'series', ?, 'place', ?, ?, ?, ?, 'done', '')`, jobID, l.series, src, l.identity(src), p, l.identity(p))
	l.insert(`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at)
		VALUES ('g', 2, 'series', ?, 'remove_source', ?, '', 'aborted', '')`, l.series, src)
	removal := func() []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	// Still the placed content: what the import took.
	requireViolations(t, l, removal())
	// Rewritten in place: no longer proven, and removing the download
	// would delete it.
	if err := os.WriteFile(src, []byte("not it!"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	requireViolations(t, l, removal())
}

// A retry that placed a source again is judged by its latest placement:
// an earlier destination the checker can no longer read does not matter.
func TestAnEpisodeRemovalChecksOnlyTheLatestPlacementOfASource(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	p := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(p, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	plan := fmt.Sprintf(`{"episodeIds":[%d],"videos":{"/dl/pack/e1.mkv":[%d]}}`, epID, epID)
	jobID := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	earlier := l.write("Old/E01.mkv", "episode")
	l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, dst, dst_identity, status, created_at)
		VALUES ('g1', 1, ?, 'series', ?, 'place', '/dl/pack/e1.mkv', ?, ?, 'done', '')`, jobID, l.series, earlier, l.identity(earlier))
	l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, dst, dst_identity, status, created_at)
		VALUES ('g2', 1, ?, 'series', ?, 'place', '/dl/pack/e1.mkv', ?, ?, 'done', '')`, jobID, l.series, p, l.identity(p))
	if err := os.Chmod(filepath.Dir(earlier), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(earlier), 0o750) })
	vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
	if err != nil {
		t.Fatalf("the obsolete placement was probed: %v", err)
	}
	requireViolations(t, l, vs)
}

// A source the job placed is proven by its latest placement only, as
// ProveEpisodeDownload reads it: an earlier receipt for the same source,
// still catalogued and linked, does not stand in for a placement whose
// destination no longer holds what it placed.
func TestAnEpisodeReceiptDoesNotOverrideAFailedLaterPlacement(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	received := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(received, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	const src = "/dl/pack/e1.mkv"
	plan := fmt.Sprintf(`{"episodeIds":[%d],"videos":{%q:[%d]},"receipts":{%q:{"episodeFileId":%d,"episodeIds":[%d],"destination":%q,"identity":%s}}}`,
		epID, src, epID, src, fileID, epID, received, l.identity(received))
	jobID := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	removal := func() []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	// The receipt alone proves the import.
	requireViolations(t, l, removal())
	// A later placement of the same source whose destination now holds
	// other bytes.
	placed := l.write("Andor/Season 01/E01.retry.mkv", "episode")
	placedID := l.identity(placed)
	l.write("Andor/Season 01/E01.retry.mkv", "EPISODE")
	l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, dst, dst_identity, status, created_at)
		VALUES ('g', 1, ?, 'series', ?, 'place', ?, ?, ?, 'done', '')`, jobID, l.series, src, placed, placedID)
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
}

// A later placement of a receipt's source that is catalogued and linked
// is what proves the import: intact, it stands for the receipt, and its
// bytes rewritten, nothing proves the source and the removal is refused.
func TestAnEpisodeRetryCataloguedInPlaceOfItsReceiptIsJudgedByItsBytes(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	received := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(received, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	const src = "/dl/pack/e1.mkv"
	plan := fmt.Sprintf(`{"episodeIds":[%d],"videos":{%q:[%d]},"receipts":{%q:{"episodeFileId":%d,"episodeIds":[%d],"destination":%q,"identity":%s}}}`,
		epID, src, epID, src, fileID, epID, received, l.identity(received))
	jobID := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	removal := func() []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	// The retry placed the source again, catalogued and linked in place of
	// the received file.
	placed := l.write("Andor/Season 01/E01.retry.mkv", "episode")
	placedFileID := l.episodeFile(placed, int64(len("episode")))
	l.insert(`UPDATE episodes SET episode_file_id = ? WHERE id = ?`, placedFileID, epID)
	l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, dst, dst_identity, status, created_at)
		VALUES ('g', 1, ?, 'series', ?, 'place', ?, ?, ?, 'done', '')`, jobID, l.series, src, placed, l.identity(placed))
	requireViolations(t, l, removal())
	// Its bytes rewritten: the retry no longer stands.
	l.write("Andor/Season 01/E01.retry.mkv", "EPISODE")
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
}

// A refused source in the download is cleared only by a library file the
// import is proven to have installed: a receipt's destination replaced by
// a hard link to that source, the same size, is not the received file.
func TestARefusedSourceIsNotClearedByAReplacedReceiptDestination(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	dst := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(dst, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	src := l.write("downloads/pack/e1.mkv", "EPISODE")
	download := filepath.Dir(src)
	plan := fmt.Sprintf(`{"sourceRoot":%q,"episodeIds":[%d],"videos":{%q:[%d]},"receipts":{%q:{"episodeFileId":%d,"episodeIds":[%d],"destination":%q,"identity":%s}}}`,
		download, epID, src, epID, src, fileID, epID, dst, l.identity(dst))
	l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	l.insert(`INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, src, dst, status, created_at)
		VALUES ('g', 2, 'series', ?, 'remove_source', ?, '', 'aborted', '')`, l.series, src)
	removal := func() []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	// The received file is not the refused source: it is kept.
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
	// The destination replaced by a hard link to the refused source.
	if err := os.Rename(dst, filepath.Join(t.TempDir(), "E01.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, dst); err != nil {
		t.Fatal(err)
	}
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
	// A receipt that recorded that link is what the import took: the
	// refused source is the installed file, and the removal is proven.
	l.insert(`UPDATE download_jobs SET plan_json = ? WHERE download_id = 'PACK'`, fmt.Sprintf(`{"sourceRoot":%q,"episodeIds":[%d],"videos":{%q:[%d]},"receipts":{%q:{"episodeFileId":%d,"episodeIds":[%d],"destination":%q,"identity":%s}}}`,
		download, epID, src, epID, src, fileID, epID, dst, l.identity(dst)))
	requireViolations(t, l, removal())
}

// A video the library already held proves nothing about removing the
// download, as ProveEpisodeDownload reads the plan: a grabbed episode
// covered only by one is not imported from it.
func TestAnEpisodeCoveredOnlyByAPresentVideoIsNotProven(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	p := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(p, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	plan := fmt.Sprintf(`{"episodeIds":[%d],"videos":{"/dl/pack/e1.mkv":[%d]},"present":{"/dl/pack/e1.mkv":%d}}`, epID, epID, fileID)
	l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
	if err != nil {
		t.Fatal(err)
	}
	requireViolations(t, l, vs, "I3 client 7 download PACK")
}

// Every video the job placed must still stand, as ProveEpisodeDownload
// verifies each latest placement: one the first attempt left unmatched,
// which a retry matched and placed, is no exception once its library file
// is replaced.
func TestAFailedPlacementOfAnOnceUnmatchedVideoIsNotProven(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	pa := l.write("Andor/Season 01/E01.mkv", "episode")
	fa := l.episodeFile(pa, int64(len("episode")))
	e1 := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fa)
	pb := l.write("Andor/Season 01/E02.mkv", "episode two")
	fb := l.episodeFile(pb, int64(len("episode two")))
	e2 := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 2, 1, 2, '', '', ?)`, l.series, fb)
	plan := fmt.Sprintf(`{"episodeIds":[%d],"videos":{"/dl/pack/a.mkv":[%d],"/dl/pack/b.mkv":[%d]},"unmatched":["/dl/pack/b.mkv"]}`, e1, e1, e2)
	jobID := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	for src, dst := range map[string]string{"/dl/pack/a.mkv": pa, "/dl/pack/b.mkv": pb} {
		l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, dst, dst_identity, status, created_at)
			VALUES (?, 1, ?, 'series', ?, 'place', ?, ?, ?, 'done', '')`, "g"+src, jobID, l.series, src, dst, l.identity(dst))
	}
	removal := func() []invariants.Violation {
		t.Helper()
		vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	requireViolations(t, l, removal())
	l.write("Andor/Season 01/E02.mkv", "EPISODE TWO")
	requireViolations(t, l, removal(), "I3 client 7 download PACK")
}

// A latest placement whose destination is no longer catalogued proves
// nothing, whether or not the file can be looked at: the checker reports
// the removal as I3, as the importer refuses it before reading the file,
// rather than fail on the unreadable folder.
func TestAnUncataloguedPlacementInAnUnreadableFolderIsUnproven(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	dst := l.write("Andor/Old/E01.mkv", "episode")
	identity := l.identity(dst)
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date) VALUES (?, 1, 1, 1, '', '')`, l.series)
	raw, err := json.Marshal(map[string]any{"episodeIds": []int64{epID}, "videos": map[string][]int64{"/dl/old/e1.mkv": {epID}}})
	if err != nil {
		t.Fatal(err)
	}
	id := l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'OLD', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, string(raw))
	l.insert(`INSERT INTO file_ops (group_id, seq, job_id, media_type, media_id, kind, src, dst, dst_identity, status, created_at)
		VALUES ('g-old', 1, ?, 'series', ?, 'place', '/dl/old/e1.mkv', ?, ?, 'done', '')`, id, l.series, dst, identity)
	folder := filepath.Dir(dst)
	if err := os.Chmod(folder, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
	vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "OLD", Generation: gen}})
	if err != nil {
		t.Fatalf("checker failed on an uncatalogued placement: %v", err)
	}
	requireViolations(t, l, vs, "I3 client 7 download OLD")
}

// A receipt proves its video only by a full content digest, as
// ProveEpisodeDownload verifies receipts: one that pins the catalogued,
// linked file by its size, time and inode alone leaves the removal
// unproven. Only a journal placement is proven by those.
func TestAnEpisodeReceiptWithoutADigestProvesNothing(t *testing.T) {
	l := newLibrary(t)
	gen := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	received := l.write("Andor/Season 01/E01.mkv", "episode")
	fileID := l.episodeFile(received, int64(len("episode")))
	epID := l.insert(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, episode_file_id) VALUES (?, 1, 1, 1, '', '', ?)`, l.series, fileID)
	var id fsjournal.Identity
	if err := json.Unmarshal([]byte(l.identity(received)), &id); err != nil {
		t.Fatal(err)
	}
	if id.ContentHash == "" || id.SysID == "" {
		t.Fatalf("recorded identity %+v, want a digest and an inode to strip", id)
	}
	id.ContentHash = ""
	statOnly, err := json.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	const src = "/dl/pack/e1.mkv"
	plan := fmt.Sprintf(`{"episodeIds":[%d],"videos":{%q:[%d]},"receipts":{%q:{"episodeFileId":%d,"episodeIds":[%d],"destination":%q,"identity":%s}}}`,
		epID, src, epID, src, fileID, epID, received, statOnly)
	l.insert(`INSERT INTO download_jobs (client_id, download_id, generation, origin, media_type, series_id, state, removal, plan_json, added_at, created_at, updated_at)
		VALUES (7, 'PACK', ?, 'grab', 'series', ?, 'removal_authorised', 'import', ?, '', '', '')`, gen, l.series, plan)
	vs, err := invariants.CheckRemovals(context.Background(), l.st.ReaderDB(), []invariants.ClientRemoval{{ClientID: 7, DownloadID: "PACK", Generation: gen}})
	if err != nil {
		t.Fatal(err)
	}
	requireViolations(t, l, vs, "I3 client 7 download PACK")
}
