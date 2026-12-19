package subtitle

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// An episode renamed while its subtitle downloads takes the subtitle at
// its new name: the download reads the episode again under the series lock
// and names the subtitle after the video as it is then, as a movie's does.
func TestAnEpisodeSubtitleFollowsARenameDuringItsDownload(t *testing.T) {
	ctx := context.Background()
	dir := libraryDir(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := filepath.Join(dir, "tv")
	addRootFolders(t, st, root)

	const srt = "1\n00:00:01,000 --> 00:00:02,000\nEpisode subtitle\n"
	entered, release := make(chan struct{}), make(chan struct{})
	// unblock lets the provider answer; it runs before the server closes,
	// so a test that fails while the download waits does not hang.
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/download":
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/ep.srt"})
		case "/ep.srt":
			close(entered)
			<-release
			_, _ = io.WriteString(w, srt)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(unblock)
	srvURL = srv.URL
	svc := NewService(st, srv.Client(), nil, nil)
	if err := svc.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	osCfg, _ := json.Marshal(OpenSubtitlesSettings{BaseURL: srv.URL, APIKey: "key", Username: "u", Password: "p"})
	if _, err := svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfg); err != nil {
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
	video := filepath.Join(seriesDir, "Season 1", "Severance.S01E01.mkv")
	renamed := filepath.Join(seriesDir, "Season 1", "Severance - S01E01 - Good News About Hell.mkv")
	if err := os.MkdirAll(filepath.Dir(video), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(video, []byte("episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	ef, err := q.CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: series.ID, SeasonNumber: 1, RelativePath: "Season 1/Severance.S01E01.mkv", Path: video,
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

	type result struct {
		sub DiskSubtitle
		err error
	}
	done := make(chan result, 1)
	go func() {
		sub, err := svc.DownloadForEpisode(ctx, ep.ID, Candidate{ID: "1", FileID: 1, Provider: string(ProviderKindOpenSubtitles), Language: "en"})
		done <- result{sub, err}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the provider download")
	}
	// A rename moves the video and its catalog row while the subtitle is
	// on its way.
	if err := os.Rename(video, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episode_files SET path = ?, relative_path = ? WHERE id = ?`,
		renamed, "Season 1/"+filepath.Base(renamed), ef.ID); err != nil {
		t.Fatal(err)
	}
	unblock()
	res := <-done
	if res.err != nil {
		t.Fatalf("DownloadForEpisode: %v", res.err)
	}
	want := filepath.Join(seriesDir, "Season 1", "Severance - S01E01 - Good News About Hell.en.srt")
	if res.sub.Path != want {
		t.Fatalf("subtitle at %q, want %q beside the renamed video", res.sub.Path, want)
	}
	if got, err := os.ReadFile(want); err != nil || string(got) != srt {
		t.Fatalf("subtitle = %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(seriesDir, "Season 1", "Severance.S01E01.en.srt")); !os.IsNotExist(err) {
		t.Fatalf("a subtitle was left at the old name: %v", err)
	}
}
