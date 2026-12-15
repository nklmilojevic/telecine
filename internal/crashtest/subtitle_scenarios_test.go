package crashtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"

	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// downloadedSubtitle is what the stub provider serves for Arrival.
const downloadedSubtitle = "1\n00:00:01,000 --> 00:00:02,000\nDownloaded subtitle\n"

var (
	subtitleProviderOnce sync.Once
	subtitleProviderURL  string
)

// subtitleProvider serves an OpenSubtitles stand-in for the whole test
// binary: any login succeeds and every file is downloadedSubtitle.
func subtitleProvider() string {
	subtitleProviderOnce.Do(func() {
		var url string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login":
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
			case "/download":
				_ = json.NewEncoder(w).Encode(map[string]any{"link": url + "/file.srt"})
			case "/file.srt":
				_, _ = io.WriteString(w, downloadedSubtitle)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		url = srv.URL
		subtitleProviderURL = url
	})
	return subtitleProviderURL
}

// subtitles returns the subtitle service the run downloads with.
func subtitles(w *World) *subtitle.Service {
	return subtitle.NewService(w.Store, http.DefaultClient, nil, nil, subtitle.WithFS(w.FS))
}

// importArrivalForSubtitles imports Arrival, points the subtitle service at
// the stub provider and, when old is set, leaves a subtitle with that
// content where the download goes.
func importArrivalForSubtitles(old string) func(context.Context, *World, *scheduler.Service) error {
	return func(ctx context.Context, w *World, svc *scheduler.Service) error {
		if err := importArrival(ctx, w, svc); err != nil {
			return err
		}
		subs := subtitles(w)
		if err := subs.SeedDefaults(ctx); err != nil {
			return err
		}
		cfg, err := json.Marshal(subtitle.OpenSubtitlesSettings{BaseURL: subtitleProvider(), APIKey: "key", Username: "u", Password: "p"})
		if err != nil {
			return err
		}
		if _, err := subs.UpdateProvider(ctx, subtitle.ProviderKindOpenSubtitles, true, 1, cfg); err != nil {
			return err
		}
		if old == "" {
			return nil
		}
		dest, err := arrivalSubtitlePath(ctx, w.Store)
		if err != nil {
			return err
		}
		return w.WriteFile(dest, old)
	}
}

// downloadArrivalSubtitle downloads an English subtitle for Arrival, as
// the subtitle download endpoint does.
func downloadArrivalSubtitle(ctx context.Context, w *World, _ *scheduler.Service) error {
	_, err := subtitles(w).DownloadForMovie(ctx, 1, subtitle.Candidate{
		ID: "1", FileID: 1, Provider: string(subtitle.ProviderKindOpenSubtitles), Language: "en",
	})
	return err
}

// arrivalSubtitlePath is where Arrival's English subtitle goes: beside
// its catalogued video.
func arrivalSubtitlePath(ctx context.Context, st *store.Store) (string, error) {
	var video string
	if err := st.ReaderDB().QueryRowContext(ctx, `SELECT path FROM movie_files WHERE movie_id = 1`).Scan(&video); err != nil {
		return "", err
	}
	return subtitle.BuildSidecarPath(video, "en", false, false, false)
}

// subtitleDownloaded is the postcondition of the subtitle downloads. After
// every recovery the download happened or did not: the subtitle holds the
// downloaded content and its history row is recorded, or it still holds
// old ("" for none) and no download is recorded. A completed run must have
// downloaded.
func subtitleDownloaded(old string) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		dest, err := arrivalSubtitlePath(ctx, st)
		if err != nil {
			return nil, err
		}
		var recorded int
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM subtitle_history WHERE action = 'downloaded' AND movie_id = 1`).Scan(&recorded); err != nil {
			return nil, err
		}
		b, err := os.ReadFile(dest)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		got, present := string(b), err == nil
		switch {
		case recorded > 0 && got == downloadedSubtitle:
			return nil, nil
		case recorded > 0:
			return []Problem{{"subtitle", fmt.Sprintf("the download is recorded but the subtitle holds %q", got)}}, nil
		case crashedAt == nil:
			return []Problem{{"subtitle", "the completed download is not recorded"}}, nil
		case old == "" && present:
			return []Problem{{"subtitle", fmt.Sprintf("an unrecorded subtitle holding %q was left", got)}}, nil
		case old != "" && got != old:
			return []Problem{{"subtitle", fmt.Sprintf("the old subtitle was lost before the download was recorded: %q", got)}}, nil
		}
		return nil, nil
	}
}

func subtitleScenarios() []Scenario {
	return []Scenario{
		{
			Name: "movie/subtitle-download", RequiredSteps: []string{".en.srt"},
			Seed:      func(ctx context.Context, w *World) error { _, err := addArrival(ctx, w); return err },
			Configure: hardlinks(true), Setup: importArrivalForSubtitles(""), Run: downloadArrivalSubtitle,
			Verify:  subtitleDownloaded(""),
			Keepers: arrival1080.keepers(),
		},
		{
			Name: "movie/subtitle-download-replacing", RequiredSteps: []string{".en.srt"},
			Seed:      func(ctx context.Context, w *World) error { _, err := addArrival(ctx, w); return err },
			Configure: hardlinks(true), Setup: importArrivalForSubtitles("old subtitle"), Run: downloadArrivalSubtitle,
			Verify:  subtitleDownloaded("old subtitle"),
			Keepers: arrival1080.keepers(),
		},
	}
}
