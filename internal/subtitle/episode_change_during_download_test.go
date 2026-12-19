package subtitle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const pausedEpisodeSRT = "1\n00:00:01,000 --> 00:00:02,000\nEpisode subtitle\n"

// pausedEpisodeDownload is a library with one episode of Severance, whose
// subtitle download waits at the provider until the test has changed the
// library.
type pausedEpisodeDownload struct {
	st        *store.Store
	svc       *Service
	seriesID  int64
	episodeID int64
	video     string
	entered   chan struct{}
	unblock   func()
}

func newPausedEpisodeDownload(t *testing.T) *pausedEpisodeDownload {
	t.Helper()
	ctx := context.Background()
	dir := libraryDir(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := filepath.Join(dir, "tv")
	addRootFolders(t, st, root)
	f := &pausedEpisodeDownload{st: st, entered: make(chan struct{})}
	release := make(chan struct{})
	var once sync.Once
	f.unblock = func() { once.Do(func() { close(release) }) }
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/download":
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/ep.srt"})
		case "/ep.srt":
			close(f.entered)
			<-release
			_, _ = io.WriteString(w, pausedEpisodeSRT)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(f.unblock)
	srvURL = srv.URL
	f.svc = NewService(st, srv.Client(), nil, nil)
	if err := f.svc.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	osCfg, _ := json.Marshal(OpenSubtitlesSettings{BaseURL: srv.URL, APIKey: "key", Username: "u", Password: "p"})
	if _, err := f.svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfg); err != nil {
		t.Fatal(err)
	}
	q := st.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	seriesDir := filepath.Join(root, "Severance")
	series, err := q.CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID: 371980, Title: "Severance", CleanTitle: "severance", SortTitle: "severance", TitleSlug: "severance",
		Status: "continuing", SeriesType: "standard", Path: seriesDir, RootFolderPath: root,
		QualityProfileID: qp.ID, Monitored: 1, GenresJson: "[]", ImagesJson: "[]", RatingsJson: "{}", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.seriesID = series.ID
	f.video = filepath.Join(seriesDir, "Season 1", "Severance.S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(f.video), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.video, []byte("episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	ef, err := q.CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: series.ID, SeasonNumber: 1, RelativePath: "Season 1/Severance.S01E01.mkv", Path: f.video,
		Size: 7, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := q.CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID: series.ID, TvdbID: 1, SeasonNumber: 1, EpisodeNumber: 1, Title: "Good News About Hell",
		AirDate: "2022-02-18", Monitored: 1, EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.episodeID = ep.ID
	return f
}

// download starts the subtitle download, runs change while it waits at
// the provider, lets it finish and returns its result.
func (f *pausedEpisodeDownload) download(t *testing.T, change func()) (DiskSubtitle, error) {
	t.Helper()
	type result struct {
		sub DiskSubtitle
		err error
	}
	done := make(chan result, 1)
	go func() {
		sub, err := f.svc.DownloadForEpisode(context.Background(), f.episodeID, Candidate{ID: "1", FileID: 1, Provider: string(ProviderKindOpenSubtitles), Language: "en"})
		done <- result{sub, err}
	}()
	select {
	case <-f.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the provider download")
	}
	change()
	f.unblock()
	select {
	case res := <-done:
		return res.sub, res.err
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the subtitle download")
	}
	return DiskSubtitle{}, nil
}

// An upgrade that links the episode to another file of the same size
// while the subtitle downloads is not a rename: the subtitle, for the old
// release, is refused, and the new video's own subtitle is left as it is.
func TestAnEpisodeSubtitleIsRefusedForASameSizeReplacement(t *testing.T) {
	ctx := context.Background()
	f := newPausedEpisodeDownload(t)
	replacement := filepath.Join(filepath.Dir(f.video), "Severance.S01E01.REPACK.mkv")
	ownSub := filepath.Join(filepath.Dir(f.video), "Severance.S01E01.REPACK.en.srt")
	_, err := f.download(t, func() {
		if err := os.WriteFile(replacement, []byte("repack!"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ownSub, []byte("the repack's own"), 0o644); err != nil {
			t.Fatal(err)
		}
		ef, err := f.st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
			SeriesID: f.seriesID, SeasonNumber: 1, RelativePath: "Season 1/" + filepath.Base(replacement), Path: replacement,
			Size: 7, DateAdded: time.Now().UTC().Format(time.RFC3339), QualityJson: "{}", LanguagesJson: "[]",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = ? WHERE id = ?`, ef.ID, f.episodeID); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, ErrStaleMediaFile) {
		t.Fatalf("DownloadForEpisode = %v, want ErrStaleMediaFile", err)
	}
	if got, err := os.ReadFile(ownSub); err != nil || string(got) != "the repack's own" {
		t.Fatalf("the replacement's subtitle = %q, %v; want it untouched", got, err)
	}
}

// A video replaced in place while the subtitle downloads, with no rescan
// to tell the catalog, is another release: the subtitle, for the old one,
// is refused, and the sidecar already at the path is left as it is.
func TestAnEpisodeSubtitleIsRefusedForAVideoReplacedInPlace(t *testing.T) {
	f := newPausedEpisodeDownload(t)
	existing := filepath.Join(filepath.Dir(f.video), "Severance.S01E01.en.srt")
	if err := os.WriteFile(existing, []byte("the current release's"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.download(t, func() {
		if err := os.WriteFile(f.video, []byte("another release"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, ErrStaleMediaFile) {
		t.Fatalf("DownloadForEpisode = %v, want ErrStaleMediaFile", err)
	}
	if got, err := os.ReadFile(existing); err != nil || string(got) != "the current release's" {
		t.Fatalf("the sidecar = %q, %v; want it untouched", got, err)
	}
}

// A rename that moved the video but never committed, cut short while the
// subtitle downloads, is rolled back before the episode is read again: the
// subtitle goes beside the video where the rollback put it back.
func TestAnEpisodeSubtitleWaitsForAnUnfinishedRenameToSettle(t *testing.T) {
	ctx := context.Background()
	f := newPausedEpisodeDownload(t)
	moved := filepath.Join(filepath.Dir(f.video), "Severance - S01E01 - Good News About Hell.mkv")
	sub, err := f.download(t, func() {
		lock, err := fsjournal.LockMedia(ctx, f.st, fsjournal.Series(f.seriesID))
		if err != nil {
			t.Fatal(err)
		}
		j, err := f.svc.sidecarJournal(ctx)
		if err != nil {
			t.Fatal(err)
		}
		g, err := j.Begin(ctx, lock, 0)
		if err != nil {
			t.Fatal(err)
		}
		g.Rename(f.video, moved)
		if err := g.Intend(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.Apply(ctx); err != nil {
			t.Fatal(err)
		}
		// The process stops here: the catalog never learns of the move.
		lock.Unlock()
		if _, err := os.Lstat(f.video); !os.IsNotExist(err) {
			t.Fatalf("the rename left the video in place: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("DownloadForEpisode: %v", err)
	}
	want := filepath.Join(filepath.Dir(f.video), "Severance.S01E01.en.srt")
	if sub.Path != want {
		t.Fatalf("subtitle at %q, want %q beside the restored video", sub.Path, want)
	}
	if got, err := os.ReadFile(want); err != nil || string(got) != pausedEpisodeSRT {
		t.Fatalf("subtitle = %q, %v", got, err)
	}
	if _, err := os.Stat(f.video); err != nil {
		t.Fatalf("video after the rollback: %v", err)
	}
}

// A rename cut short before the download started leaves no video at the
// catalogued path. The rename is settled before the provider is asked, and
// the restored video itself is the baseline: a catalog size that was never
// the file's own, as a migration may record, does not refuse it.
func TestAnEpisodeSubtitleStartedAfterAnUnfinishedRenameUsesTheRestoredVideo(t *testing.T) {
	ctx := context.Background()
	f := newPausedEpisodeDownload(t)
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE episode_files SET size = 999`); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(filepath.Dir(f.video), "Severance - S01E01 - Good News About Hell.mkv")
	lock, err := fsjournal.LockMedia(ctx, f.st, fsjournal.Series(f.seriesID))
	if err != nil {
		t.Fatal(err)
	}
	j, err := f.svc.sidecarJournal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Rename(f.video, moved)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	// The process stops here: the catalog never learns of the move.
	lock.Unlock()

	sub, err := f.download(t, func() {})
	if err != nil {
		t.Fatalf("DownloadForEpisode: %v", err)
	}
	want := filepath.Join(filepath.Dir(f.video), "Severance.S01E01.en.srt")
	if sub.Path != want {
		t.Fatalf("subtitle at %q, want %q beside the restored video", sub.Path, want)
	}
	if got, err := os.ReadFile(want); err != nil || string(got) != pausedEpisodeSRT {
		t.Fatalf("subtitle = %q, %v", got, err)
	}
}

// Another file of the same length renamed over the video while the
// subtitle downloads is another release, though no size differs: the
// subtitle is refused and the sidecar at the path is left as it is.
func TestAnEpisodeSubtitleIsRefusedForAnEqualSizeReplacementRenamedOverTheVideo(t *testing.T) {
	f := newPausedEpisodeDownload(t)
	existing := filepath.Join(filepath.Dir(f.video), "Severance.S01E01.en.srt")
	if err := os.WriteFile(existing, []byte("the current release's"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.download(t, func() {
		staged := f.video + ".incoming"
		if err := os.WriteFile(staged, []byte("EPISODE"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, f.video); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, ErrStaleMediaFile) {
		t.Fatalf("DownloadForEpisode = %v, want ErrStaleMediaFile", err)
	}
	if got, err := os.ReadFile(existing); err != nil || string(got) != "the current release's" {
		t.Fatalf("the sidecar = %q, %v; want it untouched", got, err)
	}
}

// A rename cut short whose rollback cannot put a subtitle back, because
// another file has taken its old name, keeps the subtitle at its new
// name. The download whose settle rolled it back is refused and names
// where the subtitle was kept, so the one report of the kept file reaches
// the user rather than being dropped.
func TestAnEpisodeSubtitleIsRefusedWhileARolledBackRenameKeptAFile(t *testing.T) {
	ctx := context.Background()
	f := newPausedEpisodeDownload(t)
	old := filepath.Join(filepath.Dir(f.video), "Severance.S01E01.de.srt")
	moved := filepath.Join(filepath.Dir(f.video), "Severance - S01E01.de.srt")
	if err := os.WriteFile(old, []byte("german"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.download(t, func() {
		lock, err := fsjournal.LockMedia(ctx, f.st, fsjournal.Series(f.seriesID))
		if err != nil {
			t.Fatal(err)
		}
		j, err := f.svc.sidecarJournal(ctx)
		if err != nil {
			t.Fatal(err)
		}
		g, err := j.Begin(ctx, lock, 0)
		if err != nil {
			t.Fatal(err)
		}
		g.Rename(old, moved, fsjournal.Ancillary())
		if err := g.Intend(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.Apply(ctx); err != nil {
			t.Fatal(err)
		}
		// The process stops here, and another file takes the old name.
		lock.Unlock()
		if err := os.WriteFile(old, []byte("another"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if err == nil || !strings.Contains(err.Error(), moved) {
		t.Fatalf("DownloadForEpisode = %v; want an error naming the subtitle kept at %q", err, moved)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(f.video), "Severance.S01E01.en.srt")); !os.IsNotExist(err) {
		t.Fatalf("the refused download wrote its subtitle: %v", err)
	}
}
