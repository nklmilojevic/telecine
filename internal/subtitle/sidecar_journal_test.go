package subtitle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const journalTestSRT = "1\n00:00:01,000 --> 00:00:02,000\nHello\n"

// subEnv is a movie and a series episode, each with a video in a root
// folder, and a subtitle provider whose download can be held.
type subEnv struct {
	t                *testing.T
	ctx              context.Context
	st               *store.Store
	svc              *Service
	root             string
	movieID          int64
	movieDir, video  string
	seriesID, epID   int64
	efID             int64
	epVideo          string
	mu               sync.Mutex
	entered, release chan struct{}
}

func newSubEnv(t *testing.T, opts ...Option) *subEnv {
	t.Helper()
	ctx := context.Background()
	dir := libraryDir(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &subEnv{t: t, ctx: ctx, st: st, root: filepath.Join(dir, "library")}
	addRootFolders(t, st, e.root)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/download":
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/sub.srt"})
		case "/sub.srt":
			e.mu.Lock()
			entered, release := e.entered, e.release
			e.entered, e.release = nil, nil
			e.mu.Unlock()
			if entered != nil {
				close(entered)
				<-release
			}
			_, _ = io.WriteString(w, journalTestSRT)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL
	e.svc = NewService(st, srv.Client(), nil, nil, opts...)
	if err := e.svc.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(OpenSubtitlesSettings{BaseURL: srv.URL, APIKey: "key", Username: "u", Password: "p"})
	if _, err := e.svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, cfg); err != nil {
		t.Fatal(err)
	}

	q := st.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	e.movieDir = filepath.Join(e.root, "Arrival (2016)")
	e.video = filepath.Join(e.movieDir, "Arrival (2016).mkv")
	e.write(e.video, "video")
	movie, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016, Status: "released", MinimumAvailability: "released",
		Path: e.movieDir, RootFolderPath: e.root, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.movieID = movie.ID
	if _, err := q.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: filepath.Base(e.video), Path: e.video, Size: 5,
		DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}

	seriesDir := filepath.Join(e.root, "Severance")
	series, err := q.CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID: 371980, Title: "Severance", CleanTitle: "severance", SortTitle: "severance", TitleSlug: "severance",
		Status: "continuing", SeriesType: "standard", Path: seriesDir, RootFolderPath: e.root,
		QualityProfileID: qp.ID, Monitored: 1, GenresJson: "[]", ImagesJson: "[]", RatingsJson: "{}", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.seriesID = series.ID
	e.epVideo = filepath.Join(seriesDir, "Season 1", "Severance.S01E01.mkv")
	e.write(e.epVideo, "episode")
	ef, err := q.CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: series.ID, SeasonNumber: 1, RelativePath: "Season 1/Severance.S01E01.mkv", Path: e.epVideo,
		Size: 7, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.efID = ef.ID
	ep, err := q.CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID: series.ID, TvdbID: 1, SeasonNumber: 1, EpisodeNumber: 1, Title: "Good News About Hell",
		AirDate: "2022-02-18", Monitored: 1, EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.epID = ep.ID
	return e
}

func (e *subEnv) write(path, content string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// hold makes the next provider download wait until the returned release
// is called, and returns a channel closed once it is waiting.
func (e *subEnv) hold() (entered chan struct{}, release func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.entered, e.release = make(chan struct{}), make(chan struct{})
	r := e.release
	var once sync.Once
	release = func() { once.Do(func() { close(r) }) }
	e.t.Cleanup(release)
	return e.entered, release
}

func (e *subEnv) historyCount(action string) int {
	e.t.Helper()
	var n int
	if err := e.st.WriterDB().QueryRowContext(e.ctx, `SELECT COUNT(*) FROM subtitle_history WHERE action = ?`, action).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

var englishCandidate = Candidate{ID: "1", FileID: 1, Provider: string(ProviderKindOpenSubtitles), Language: "en"}

func TestASubtitleWriteRefusesAFolderThatDoesNotExist(t *testing.T) {
	dir := libraryDir(t)
	write := newSidecarWriter(t, dir)
	missing := filepath.Join(dir, "Missing")
	if err := write(filepath.Join(missing, "Film.en.srt"), []byte("payload")); err == nil {
		t.Fatal("wrote a subtitle into a folder that does not exist")
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing folder after the refused write: %v", err)
	}
}

func TestASubtitleReplacementSeesTheDestinationThroughTheJournalFilesystem(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: "/library", Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	ffs := faultfs.New()
	ffs.WriteFile("/library/Film/Film.en.srt", []byte("old"))
	svc := NewService(st, nil, nil, nil, WithFS(ffs))
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if err := svc.writeSidecar(ctx, lock, "/library/Film/Film.en.srt", []byte("new"), nil); err != nil {
		t.Fatalf("replace a subtitle only the journal filesystem holds: %v", err)
	}
	if got, err := ffs.ReadFile("/library/Film/Film.en.srt"); err != nil || string(got) != "new" {
		t.Fatalf("subtitle = %q, %v; want the replacement", got, err)
	}
}

func TestWithFSNilKeepsTheDefaultFilesystem(t *testing.T) {
	dir := libraryDir(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	addRootFolders(t, st, dir)
	svc := NewService(st, nil, nil, nil, WithFS(nil))
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if err := svc.writeSidecar(ctx, lock, filepath.Join(dir, "Film.en.srt"), []byte("payload"), nil); err != nil {
		t.Fatalf("write with WithFS(nil): %v", err)
	}
}

// noSafePublish is the real filesystem without a no-replace rename or hard
// links.
type noSafePublish struct{ fsjournal.FS }

func (f noSafePublish) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return noSafePublishDir{d}, nil
}

type noSafePublishDir struct{ fsjournal.Dir }

func bareDir(d fsjournal.Dir) fsjournal.Dir {
	if n, ok := d.(noSafePublishDir); ok {
		return n.Dir
	}
	return d
}

func (d noSafePublishDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return noSafePublishDir{next}, nil
}

func (d noSafePublishDir) RenameNoReplace(string, fsjournal.Dir, string) error {
	return errors.ErrUnsupported
}

func (d noSafePublishDir) Link(oldName string, _ fsjournal.Dir, newName string) error {
	return &os.LinkError{Op: "link", Old: oldName, New: newName, Err: syscall.EPERM}
}

func (d noSafePublishDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, bareDir(newDir), newName)
}

func TestASubtitleWriteNamesTheFilesystemFeatureItNeeds(t *testing.T) {
	e := newSubEnv(t, WithFS(noSafePublish{fsjournal.OS{}}))
	_, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate)
	if !errors.Is(err, errNoSafePublish) {
		t.Fatalf("download on a filesystem without a safe publish = %v; want errNoSafePublish", err)
	}
	if n := e.historyCount("downloaded"); n != 0 {
		t.Fatalf("%d downloads recorded; want none", n)
	}
}

func TestASubtitleDeleteWorksOnAFilesystemWithoutNoReplaceRenameOrLinks(t *testing.T) {
	e := newSubEnv(t, WithFS(noSafePublish{fsjournal.OS{}}))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, journalTestSRT)
	if err := e.svc.DeleteMovieSubtitle(e.ctx, e.movieID, sub); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sub); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subtitle after delete: %v", err)
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) != 0 {
		t.Fatalf("open ops = %d, %v", len(open), err)
	}
}

func TestASubtitleDeleteRefusesAnImmutableSubtitleBeforeRecordingIt(t *testing.T) {
	e := newSubEnv(t)
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, journalTestSRT)
	setImmutable(t, sub)
	if err := e.svc.DeleteMovieSubtitle(e.ctx, e.movieID, sub); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("delete of an immutable subtitle = %v; want a refusal", err)
	}
	if n := e.historyCount("deleted"); n != 0 {
		t.Fatalf("%d deletes recorded; want none", n)
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) != 0 {
		t.Fatalf("open ops = %d, %v", len(open), err)
	}
}

func TestASubtitleDeleteRetriedAfterTheFirstFinishedLateIsNotFound(t *testing.T) {
	var fail sync.Once
	failing := true
	var mu sync.Mutex
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) && failing {
			fail.Do(func() {})
			return errors.New("injected I/O error")
		}
		return nil
	})))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, journalTestSRT)
	if err := e.svc.DeleteMovieSubtitle(e.ctx, e.movieID, sub); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	if _, err := os.Lstat(sub); err != nil {
		t.Fatalf("the first delete's removal should still be pending: %v", err)
	}
	mu.Lock()
	failing = false
	mu.Unlock()
	if err := e.svc.DeleteMovieSubtitle(e.ctx, e.movieID, sub); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retried delete = %v; want ErrNotFound", err)
	}
	if _, err := os.Lstat(sub); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subtitle after the retry: %v", err)
	}
	if n := e.historyCount("deleted"); n != 1 {
		t.Fatalf("%d deletes recorded; want the first", n)
	}
}

func TestASubtitleDeleteAcceptsAPathWithAParentStepThatCleansToTheSidecar(t *testing.T) {
	e := newSubEnv(t)
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, journalTestSRT)
	spelled := filepath.Join(e.movieDir, "extras") + "/../" + filepath.Base(sub)
	if err := os.Mkdir(filepath.Join(e.movieDir, "extras"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteMovieSubtitle(e.ctx, e.movieID, spelled); err != nil {
		t.Fatalf("delete %q: %v", spelled, err)
	}
	if _, err := os.Lstat(sub); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subtitle after delete: %v", err)
	}
}

func TestSubtitlesAreChangedThroughASymlinkedFolderInsideTheRoot(t *testing.T) {
	e := newSubEnv(t)
	alias := filepath.Join(e.root, "alias")
	if err := os.Symlink(e.movieDir, alias); err != nil {
		t.Fatal(err)
	}
	aliased := filepath.Join(alias, filepath.Base(e.video))
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movie_files SET path = ? WHERE movie_id = ?`, aliased, e.movieID); err != nil {
		t.Fatal(err)
	}
	sub, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate)
	if err != nil {
		t.Fatalf("download beside a video reached through a symlinked folder: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(e.movieDir, "Arrival (2016).en.srt")); err != nil || string(got) != journalTestSRT {
		t.Fatalf("subtitle = %q, %v", got, err)
	}
	if err := e.svc.DeleteMovieSubtitle(e.ctx, e.movieID, sub.Path); err != nil {
		t.Fatalf("delete through the symlinked folder: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(e.movieDir, "Arrival (2016).en.srt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subtitle after delete: %v", err)
	}
}

func TestADownloadTheHistoryRefusesKeepsTheOldSubtitleAndRecordsNothing(t *testing.T) {
	e := newSubEnv(t)
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, "old subtitle")
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `CREATE TRIGGER refuse_history BEFORE INSERT ON subtitle_history
		BEGIN SELECT RAISE(ABORT, 'history refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil || !strings.Contains(err.Error(), "history refused") {
		t.Fatalf("download with a refused history insert = %v", err)
	}
	if got, err := os.ReadFile(sub); err != nil || string(got) != "old subtitle" {
		t.Fatalf("subtitle = %q, %v; want the old one", got, err)
	}
	if n := e.historyCount("downloaded"); n != 0 {
		t.Fatalf("%d downloads recorded", n)
	}
}

func TestAnEarlierGroupsRefusalDoesNotFailANewSubtitleDownload(t *testing.T) {
	e := newSubEnv(t)
	other := filepath.Join(e.movieDir, "notes.txt")
	e.write(other, "notes")
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(e.movieID))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(other)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	// The file changes, so recovering that group refuses to remove it.
	e.write(other, "changed notes")

	sub, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate)
	if err != nil {
		t.Fatalf("download after an earlier group was refused: %v", err)
	}
	if got, err := os.ReadFile(sub.Path); err != nil || string(got) != journalTestSRT {
		t.Fatalf("subtitle = %q, %v", got, err)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "changed notes" {
		t.Fatalf("refused file = %q, %v; want it kept", got, err)
	}
}

func TestAnEpisodeSubtitleDeleteUsesTheFileAsItIsOnceTheLockIsFree(t *testing.T) {
	e := newSubEnv(t)
	sub := filepath.Join(filepath.Dir(e.epVideo), "Severance.S01E01.en.srt")
	e.write(sub, journalTestSRT)
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Series(e.seriesID))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.svc.DeleteEpisodeSubtitle(e.ctx, e.epID, sub) }()
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	if err := fsjournal.WaitForContention(ctx, e.st, fsjournal.Series(e.seriesID)); err != nil {
		t.Fatal(err)
	}
	// The episode loses its file while the delete waits.
	if err := e.st.WriteQueries().ClearEpisodeFileID(e.ctx, sql.NullInt64{Int64: e.efID, Valid: true}); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNoMediaFile) {
			t.Fatalf("delete after the episode lost its file = %v; want ErrNoMediaFile", err)
		}
	case <-ctx.Done():
		t.Fatal("the delete did not finish")
	}
	if _, err := os.Lstat(sub); err != nil {
		t.Fatalf("subtitle: %v; want it kept", err)
	}
	if n := e.historyCount("deleted"); n != 0 {
		t.Fatalf("%d deletes recorded", n)
	}
}

func TestAnEpisodeSubtitleDownloadFollowsARenameAndRefusesAReplacement(t *testing.T) {
	e := newSubEnv(t)
	type result struct {
		sub DiskSubtitle
		err error
	}
	download := func() chan result {
		out := make(chan result, 1)
		go func() {
			sub, err := e.svc.DownloadForEpisode(e.ctx, e.epID, englishCandidate)
			out <- result{sub, err}
		}()
		return out
	}
	wait := func(entered chan struct{}) {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the provider download never started")
		}
	}

	// A rename of the same file while the subtitle downloads.
	entered, release := e.hold()
	done := download()
	wait(entered)
	renamed := filepath.Join(filepath.Dir(e.epVideo), "Severance - S01E01 - Good News About Hell.mkv")
	if err := os.Rename(e.epVideo, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE episode_files SET path = ?, relative_path = ? WHERE id = ?`,
		renamed, "Season 1/"+filepath.Base(renamed), e.efID); err != nil {
		t.Fatal(err)
	}
	release()
	res := <-done
	want := filepath.Join(filepath.Dir(e.epVideo), "Severance - S01E01 - Good News About Hell.en.srt")
	if res.err != nil || res.sub.Path != want {
		t.Fatalf("download after a rename = %q, %v; want it beside the renamed file at %q", res.sub.Path, res.err, want)
	}
	var recorded string
	if err := e.st.WriterDB().QueryRowContext(e.ctx, `SELECT subtitle_path FROM subtitle_history WHERE action = 'downloaded'`).Scan(&recorded); err != nil || recorded != want {
		t.Fatalf("recorded path = %q, %v; want %q", recorded, err, want)
	}

	// A replacement file while it downloads.
	entered, release = e.hold()
	done = download()
	wait(entered)
	now := time.Now().UTC().Format(time.RFC3339)
	ef, err := e.st.WriteQueries().CreateEpisodeFile(e.ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: e.seriesID, SeasonNumber: 1, RelativePath: "Season 1/" + filepath.Base(renamed), Path: renamed,
		Size: 7, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.WriteQueries().SetEpisodeFileID(e.ctx, sqlc.SetEpisodeFileIDParams{EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true}, ID: e.epID}); err != nil {
		t.Fatal(err)
	}
	release()
	if res := <-done; !errors.Is(res.err, ErrStaleMediaFile) {
		t.Fatalf("download after a replacement = %v; want ErrStaleMediaFile", res.err)
	}
}

func TestSubtitleScansWaitForTheMediaLock(t *testing.T) {
	e := newSubEnv(t)
	for _, tc := range []struct {
		media fsjournal.Media
		scan  func(ctx context.Context) error
	}{
		{fsjournal.Movie(e.movieID), func(ctx context.Context) error { _, err := e.svc.GetMovieSubtitles(ctx, e.movieID); return err }},
		{fsjournal.Series(e.seriesID), func(ctx context.Context) error { _, err := e.svc.GetEpisodeSubtitles(ctx, e.epID); return err }},
	} {
		lock, err := fsjournal.LockMedia(e.ctx, e.st, tc.media)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(e.ctx, 50*time.Millisecond)
		err = tc.scan(ctx)
		cancel()
		lock.Unlock()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("scan of %s while it is locked = %v; want it to wait", tc.media, err)
		}
		if err := tc.scan(e.ctx); err != nil {
			t.Fatalf("scan of %s: %v", tc.media, err)
		}
	}
}

func TestSidecarSuffixLowercasesOnlyAtDotBoundaries(t *testing.T) {
	name := strings.Repeat("Ab", 2000) + ".EN"
	if rest, ok := SidecarSuffix(strings.Repeat("aB", 2000), name); !ok || rest != ".EN" {
		t.Fatalf("SidecarSuffix = %q, %v; want .EN", rest, ok)
	}
	var ok bool
	allocs := testing.AllocsPerRun(10, func() { _, ok = SidecarSuffix("other", name) })
	if ok {
		t.Fatal("matched another stem")
	}
	if allocs > 4 {
		t.Fatalf("SidecarSuffix allocated %v times for one dot; want a lowercase per boundary only", allocs)
	}
}

// A write that rolls back cleanly removes its temp file even when Begin
// recovered an earlier group of the media that kept a file.
func TestAFailedWriteAfterAnEarlierRefusalRemovesItsTempFile(t *testing.T) {
	e := newSubEnv(t)
	other := filepath.Join(e.movieDir, "notes.txt")
	e.write(other, "notes")
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(e.movieID))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(other)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	// The file changes, so recovering that group refuses to remove it.
	e.write(other, "changed notes")
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `CREATE TRIGGER refuse_history BEFORE INSERT ON subtitle_history
		BEGIN SELECT RAISE(ABORT, 'history refused'); END`); err != nil {
		t.Fatal(err)
	}

	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil || !strings.Contains(err.Error(), "history refused") {
		t.Fatalf("download with a refused history insert = %v", err)
	}
	entries, err := os.ReadDir(e.movieDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), fsjournal.TempFileSuffix) {
			t.Fatalf("temp file %q left after the write rolled back", entry.Name())
		}
	}
}

// A replacement whose rollback could not put the old subtitle back leaves
// its group open; a scan settles that group before it reads the folder, so
// it sees the old subtitle rather than the half-done change.
func TestASubtitleScanSettlesAnUnfinishedReplacementFirst(t *testing.T) {
	var publishFails, restoreFails atomic.Bool
	publishFails.Store(true)
	restoreFails.Store(true)
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, to string) error {
		if op != "rename" && op != "link" {
			return nil
		}
		if strings.HasSuffix(from, fsjournal.TempFileSuffix) && publishFails.Load() {
			return errors.New("injected publish failure")
		}
		if strings.Contains(from, fsjournal.HoldDirPrefix) && restoreFails.Swap(false) {
			return errors.New("injected restore failure")
		}
		return nil
	})))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, "old subtitle")
	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil {
		t.Fatal("the replacement succeeded")
	}
	if _, err := os.Lstat(sub); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("subtitle after the failed rollback: %v; want it still held", err)
	}

	got, err := e.svc.GetMovieSubtitles(e.ctx, e.movieID)
	if err != nil {
		t.Fatalf("GetMovieSubtitles: %v", err)
	}
	found := false
	for _, s := range got.Existing {
		if s.Path == sub {
			found = true
		}
	}
	if !found {
		t.Fatalf("scan = %+v; want the old subtitle back", got.Existing)
	}
	if b, err := os.ReadFile(sub); err != nil || string(b) != "old subtitle" {
		t.Fatalf("subtitle = %q, %v; want the old one", b, err)
	}
	entries, err := os.ReadDir(e.movieDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), fsjournal.TempFileSuffix) {
			t.Fatalf("the unpublished subtitle temp %q was left after the rollback finished", entry.Name())
		}
	}
}

// A replacement whose rollback could not put the old subtitle back, and
// whose path then holds another file, is refused when the next write
// settles it: that write fails and names the kept file. The refusal is
// reported once, so the write after it goes ahead.
func TestAKeptSubtitleFailsOnlyTheWriteThatSettlesIt(t *testing.T) {
	var publishFails, restoreFails atomic.Bool
	publishFails.Store(true)
	restoreFails.Store(true)
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, to string) error {
		if op != "rename" && op != "link" {
			return nil
		}
		if strings.HasSuffix(from, fsjournal.TempFileSuffix) && publishFails.Load() {
			return errors.New("injected publish failure")
		}
		if strings.Contains(from, fsjournal.HoldDirPrefix) && restoreFails.Swap(false) {
			return errors.New("injected restore failure")
		}
		return nil
	})))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, "old subtitle")
	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil {
		t.Fatal("the replacement succeeded")
	}
	e.write(sub, "user subtitle")
	publishFails.Store(false)

	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil || !strings.Contains(err.Error(), "kept at") {
		t.Fatalf("download settling the kept subtitle = %v; want it refused naming the kept file", err)
	}
	if b, err := os.ReadFile(sub); err != nil || string(b) != "user subtitle" {
		t.Fatalf("subtitle = %q, %v; want the file that took its path", b, err)
	}

	got, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate)
	if err != nil {
		t.Fatalf("download after the refusal was reported: %v", err)
	}
	if b, err := os.ReadFile(got.Path); err != nil || string(b) != journalTestSRT {
		t.Fatalf("subtitle = %q, %v", b, err)
	}
}

// A movie whose delete committed but whose files could not be removed yet
// is gone from the catalog: its subtitle scan reports it not found rather
// than the recovery that still fails.
func TestAScanOfADeletedMovieWithAnUnsettledRemovalIsNotFound(t *testing.T) {
	var removeFails atomic.Bool
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, _ string) error {
		if op == "remove" && strings.Contains(from, fsjournal.HoldDirPrefix) && removeFails.Load() {
			return errors.New("injected remove failure")
		}
		return nil
	})))
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(e.movieID))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(e.video)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(q *sqlc.Queries) error { return q.DeleteMovie(e.ctx, e.movieID) }); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	removeFails.Store(true)

	if _, err := e.svc.GetMovieSubtitles(e.ctx, e.movieID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetMovieSubtitles of a deleted movie = %v; want ErrNotFound", err)
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) == 0 {
		t.Fatalf("open ops = %d, %v; want the removal still pending", len(open), err)
	}
}

// An episode scan that waited for the series lock while the series' delete
// committed, but whose files could not be removed yet, reports the episode
// not found rather than the recovery that still fails.
func TestAnEpisodeScanThatWaitedOutASeriesDeleteIsNotFound(t *testing.T) {
	var removeFails atomic.Bool
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, _ string) error {
		if op == "remove" && strings.Contains(from, fsjournal.HoldDirPrefix) && removeFails.Load() {
			return errors.New("injected remove failure")
		}
		return nil
	})))
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Series(e.seriesID))
	if err != nil {
		t.Fatal(err)
	}
	scanned := make(chan error, 1)
	go func() {
		_, err := e.svc.GetEpisodeSubtitles(e.ctx, e.epID)
		scanned <- err
	}()
	// The scan reads the episode, then waits for the lock.
	time.Sleep(100 * time.Millisecond)
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(e.epVideo)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(q *sqlc.Queries) error { return q.DeleteSeries(e.ctx, e.seriesID) }); err != nil {
		t.Fatal(err)
	}
	removeFails.Store(true)
	lock.Unlock()

	if err := <-scanned; !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetEpisodeSubtitles after its series was deleted = %v; want ErrNotFound", err)
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) == 0 {
		t.Fatalf("open ops = %d, %v; want the removal still pending", len(open), err)
	}
}

// A hard link refused with EPERM may be the filesystem or the file's owner
// and permissions (Linux protected_hardlinks); replacing an existing
// subtitle that way names both, keeps the link error and its path, and
// leaves the old subtitle.
func TestASubtitleReplacementRefusedAHardLinkNamesPermissionsToo(t *testing.T) {
	e := newSubEnv(t, WithFS(noSafePublish{fsjournal.OS{}}))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, "old subtitle")
	_, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate)
	if !errors.Is(err, errNoSafePublish) || !errors.Is(err, syscall.EPERM) {
		t.Fatalf("replacement with a refused hard link = %v; want errNoSafePublish wrapping EPERM", err)
	}
	var le *os.LinkError
	if !errors.As(err, &le) || le.Old == "" {
		t.Fatalf("replacement error %v does not keep the link error and its path", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "permissions") || strings.Contains(msg, "supports neither") {
		t.Fatalf("replacement error %q; want it to name permissions, not assert the filesystem lacks hard links", msg)
	}
	if b, rerr := os.ReadFile(sub); rerr != nil || string(b) != "old subtitle" {
		t.Fatalf("subtitle = %q, %v; want the old one", b, rerr)
	}
}

// A write that rolls back cleanly removes its temp file when Begin, not an
// earlier settle, recovered an earlier group of the media that kept a
// file, so that refusal is in the rollback's report.
func TestAFailedWriteWhoseBeginMetAnEarlierRefusalRemovesItsTempFile(t *testing.T) {
	e := newSubEnv(t)
	other := filepath.Join(e.movieDir, "notes.txt")
	e.write(other, "notes")
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(e.movieID))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(other)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(*sqlc.Queries) error { return nil }); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	// The file changes, so recovering that group refuses to remove it.
	e.write(other, "changed notes")
	lock, err = fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(e.movieID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()

	injected := errors.New("injected commit failure")
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	err = e.svc.writeSidecar(e.ctx, lock, sub, []byte(journalTestSRT), func(*sqlc.Queries) error { return injected })
	if !errors.Is(err, injected) {
		t.Fatalf("write with a failing commit = %v; want the injected error", err)
	}
	if b, rerr := os.ReadFile(other); rerr != nil || string(b) != "changed notes" {
		t.Fatalf("earlier group's file = %q, %v; want it kept", b, rerr)
	}
	entries, err := os.ReadDir(e.movieDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), fsjournal.TempFileSuffix) {
			t.Fatalf("temp file %q left after the write rolled back", entry.Name())
		}
	}
}

// A subtitle scan that settles a replacement whose rollback kept the old
// subtitle reports that kept file, once, as a download would: the journal
// closes the kept op, so the user would otherwise never hear of it. The
// next scan reads the folder as it is.
func TestAScanReportsAKeptSubtitleItSettlesOnce(t *testing.T) {
	var publishFails, restoreFails atomic.Bool
	publishFails.Store(true)
	restoreFails.Store(true)
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, to string) error {
		if op != "rename" && op != "link" {
			return nil
		}
		if strings.HasSuffix(from, fsjournal.TempFileSuffix) && publishFails.Load() {
			return errors.New("injected publish failure")
		}
		if strings.Contains(from, fsjournal.HoldDirPrefix) && restoreFails.Swap(false) {
			return errors.New("injected restore failure")
		}
		return nil
	})))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, "old subtitle")
	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil {
		t.Fatal("the replacement succeeded")
	}
	e.write(sub, "user subtitle")
	publishFails.Store(false)

	if _, err := e.svc.GetMovieSubtitles(e.ctx, e.movieID); err == nil || !strings.Contains(err.Error(), "kept at") {
		t.Fatalf("scan settling the kept subtitle = %v; want it reported naming the kept file", err)
	}
	if _, err := e.svc.GetMovieSubtitles(e.ctx, e.movieID); err != nil {
		t.Fatalf("scan after the kept file was reported: %v", err)
	}
	if b, err := os.ReadFile(sub); err != nil || string(b) != "user subtitle" {
		t.Fatalf("subtitle = %q, %v; want the file that took its path", b, err)
	}
}

// A subtitle delete that settles an earlier replacement whose rollback
// kept the old subtitle reports that kept file rather than only logging
// it, and deletes nothing.
func TestADeleteReportsAKeptSubtitleItSettles(t *testing.T) {
	var publishFails, restoreFails atomic.Bool
	publishFails.Store(true)
	restoreFails.Store(true)
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, to string) error {
		if op != "rename" && op != "link" {
			return nil
		}
		if strings.HasSuffix(from, fsjournal.TempFileSuffix) && publishFails.Load() {
			return errors.New("injected publish failure")
		}
		if strings.Contains(from, fsjournal.HoldDirPrefix) && restoreFails.Swap(false) {
			return errors.New("injected restore failure")
		}
		return nil
	})))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, "old subtitle")
	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil {
		t.Fatal("the replacement succeeded")
	}
	e.write(sub, "user subtitle")
	publishFails.Store(false)

	if err := e.svc.DeleteMovieSubtitle(e.ctx, e.movieID, sub); err == nil || !strings.Contains(err.Error(), "kept at") {
		t.Fatalf("delete settling the kept subtitle = %v; want it reported naming the kept file", err)
	}
	if b, err := os.ReadFile(sub); err != nil || string(b) != "user subtitle" {
		t.Fatalf("subtitle = %q, %v; want it left until the user deletes it again", b, err)
	}
}

// A rename the delete settles may put back a sibling video with a longer
// stem, which owns the subtitle; the delete checks ownership on the folder
// as the settle left it, and refuses.
func TestASubtitleDeleteChecksOwnershipAfterSettlingAnEarlierRename(t *testing.T) {
	e := newSubEnv(t)
	season := filepath.Dir(e.epVideo)
	sibling := filepath.Join(season, "Severance.S01E01.part2.mkv")
	e.write(sibling, "sibling")
	sub := filepath.Join(season, "Severance.S01E01.part2.en.srt")
	e.write(sub, journalTestSRT)
	moved := filepath.Join(filepath.Dir(season), "Severance.S01E01.part2.mkv")

	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Series(e.seriesID))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Rename(sibling, moved)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	// The rename is cut short before it commits.
	lock.Unlock()
	if _, err := os.Lstat(sibling); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("sibling before the delete: %v; want it moved away", err)
	}

	if err := e.svc.DeleteEpisodeSubtitle(e.ctx, e.epID, sub); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("delete of a subtitle the restored sibling owns = %v; want ErrInvalidSubtitlePath", err)
	}
	if _, err := os.Lstat(sibling); err != nil {
		t.Fatalf("sibling after the delete: %v; want it restored", err)
	}
	if _, err := os.Lstat(sub); err != nil {
		t.Fatalf("subtitle: %v; want it kept", err)
	}
	if n := e.historyCount("deleted"); n != 0 {
		t.Fatalf("%d deletes recorded", n)
	}
}

// A scan seen waiting on the series lock read its episode before the
// series was deleted; once the lock is free it reports the episode gone.
func TestAnEpisodeScanSeenWaitingOnTheSeriesLockIsNotFoundOnceTheSeriesIsDeleted(t *testing.T) {
	var removeFails atomic.Bool
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, _ string) error {
		if op == "remove" && strings.Contains(from, fsjournal.HoldDirPrefix) && removeFails.Load() {
			return errors.New("injected remove failure")
		}
		return nil
	})))
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Series(e.seriesID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Unlock)
	scanned := make(chan error, 1)
	go func() {
		_, err := e.svc.GetEpisodeSubtitles(e.ctx, e.epID)
		scanned <- err
	}()
	waitCtx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	if err := fsjournal.WaitForContention(waitCtx, e.st, fsjournal.Series(e.seriesID)); err != nil {
		t.Fatalf("the scan did not wait for the series lock: %v", err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(e.epVideo)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(q *sqlc.Queries) error { return q.DeleteSeries(e.ctx, e.seriesID) }); err != nil {
		t.Fatal(err)
	}
	removeFails.Store(true)
	lock.Unlock()

	select {
	case err := <-scanned:
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetEpisodeSubtitles after its series was deleted = %v; want ErrNotFound", err)
		}
	case <-waitCtx.Done():
		t.Fatal("the scan did not finish")
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) == 0 {
		t.Fatalf("open ops = %d, %v; want the removal still pending", len(open), err)
	}
}

// reusedInodeFS reports the inode of one file as another's, as ext4 does
// when a file made just after another was unlinked takes its freed number.
type reusedInodeFS struct {
	fsjournal.FS
	mu       sync.Mutex
	from, to string
}

func (r *reusedInodeFS) reuse(from, to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.from, r.to = from, to
}

func (r *reusedInodeFS) SysID(info fs.FileInfo) string {
	id := r.FS.SysID(info)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.from != "" && id == r.from {
		return r.to
	}
	return id
}

// A file the user puts at the subtitle's path after a replacement's
// rollback removed its unpublished temp may take the temp's freed inode
// number, as on ext4. The settle that finishes the rollback still finds
// the user's file is not the temp: it is neither renamed to the temp's
// name nor replaced, and the old subtitle is reported kept.
func TestAKeptSubtitleIsReportedWhenTheUsersFileReusedTheTempsInode(t *testing.T) {
	keptSubtitleWithReusedInode(t, false)
}

// The user's file may even match the temp's size and modification time:
// only its bytes tell it from the temp, and they keep it in place.
func TestAKeptSubtitleIsReportedWhenTheUsersFileMatchesTheTempsInodeSizeAndTime(t *testing.T) {
	keptSubtitleWithReusedInode(t, true)
}

func keptSubtitleWithReusedInode(t *testing.T, sameStat bool) {
	t.Helper()
	var publishFails, restoreFails atomic.Bool
	publishFails.Store(true)
	restoreFails.Store(true)
	var tempMu sync.Mutex
	var tempInfo fs.FileInfo
	fsys := &reusedInodeFS{FS: hookfs.New(func(op, from, to string) error {
		if op != "rename" && op != "link" {
			return nil
		}
		if strings.HasSuffix(from, fsjournal.TempFileSuffix) && publishFails.Load() {
			if info, err := os.Lstat(from); err == nil {
				tempMu.Lock()
				tempInfo = info
				tempMu.Unlock()
			}
			return errors.New("injected publish failure")
		}
		if strings.Contains(from, fsjournal.HoldDirPrefix) && restoreFails.Swap(false) {
			return errors.New("injected restore failure")
		}
		return nil
	})}
	e := newSubEnv(t, WithFS(fsys))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, "old subtitle")
	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil {
		t.Fatal("the replacement succeeded")
	}
	tempMu.Lock()
	temp := tempInfo
	tempMu.Unlock()
	if temp == nil {
		t.Fatal("the publish of the temp was never attempted")
	}
	user := "user subtitle"
	if sameStat {
		user = strings.Repeat("u", int(temp.Size()))
	}
	e.write(sub, user)
	if sameStat {
		if err := os.Chtimes(sub, temp.ModTime(), temp.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Lstat(sub)
	if err != nil {
		t.Fatal(err)
	}
	if sameStat && (info.Size() != temp.Size() || !info.ModTime().Equal(temp.ModTime())) {
		t.Fatalf("the user's file is %d bytes at %v; want the temp's %d at %v", info.Size(), info.ModTime(), temp.Size(), temp.ModTime())
	}
	fsys.reuse(fsjournal.OS{}.SysID(info), fsjournal.OS{}.SysID(temp))
	publishFails.Store(false)

	if _, err := e.svc.DownloadForMovie(e.ctx, e.movieID, englishCandidate); err == nil || !strings.Contains(err.Error(), "kept at") {
		t.Fatalf("download settling the kept subtitle = %v; want it refused naming the kept file", err)
	}
	if b, err := os.ReadFile(sub); err != nil || string(b) != user {
		t.Fatalf("subtitle = %q, %v; want the user's file", b, err)
	}
	entries, err := os.ReadDir(e.movieDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), fsjournal.TempFileSuffix) {
			t.Fatalf("temp file %q left; the user's file may have been renamed to it", entry.Name())
		}
	}
}
