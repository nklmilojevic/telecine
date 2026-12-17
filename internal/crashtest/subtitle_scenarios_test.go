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
	"path/filepath"
	"slices"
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
		case recorded > 1:
			return []Problem{{"subtitle", fmt.Sprintf("one download is recorded %d times", recorded)}}, nil
		case recorded == 1 && got == downloadedSubtitle:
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
			Name: "movie/subtitle-download-replacing", RequiredSteps: []string{
				"rename movies/Arrival (2016)/" + arrivalSubtitle + " -> movies/Arrival (2016)/.telecine-source-*/" + arrivalSubtitle + " (no replace)$",
				"rename movies/Arrival (2016)/" + arrivalSubtitle + ".*.telecine.tmp -> movies/Arrival (2016)/" + arrivalSubtitle + " (no replace)$",
				"remove movies/Arrival (2016)/.telecine-source-*/" + arrivalSubtitle + "$",
			},
			Seed:      func(ctx context.Context, w *World) error { _, err := addArrival(ctx, w); return err },
			Configure: hardlinks(true), Setup: importArrivalForSubtitles("old subtitle"), Run: downloadArrivalSubtitle,
			Verify:  subtitleDownloaded("old subtitle"),
			Keepers: arrival1080.keepers(),
		},
		{
			// Deleting a sidecar commits its history first and then removes
			// the file: after any crash both happened or neither did.
			Name: "movie/subtitle-delete", RequiredSteps: []string{"remove movies/Arrival (2016)/.telecine-source-*/" + arrivalSubtitle + "$"},
			Seed:      func(ctx context.Context, w *World) error { _, err := addArrival(ctx, w); return err },
			Configure: hardlinks(true), Setup: importArrivalForSubtitles("old subtitle"),
			Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
				dest, err := arrivalSubtitlePath(ctx, w.Store)
				if err != nil {
					return err
				}
				return subtitles(w).DeleteMovieSubtitle(ctx, 1, dest)
			},
			BeforeRecovery: recordSubtitleDeletes,
			Verify:         subtitleDeleted("old subtitle"),
			Keepers:        arrival1080.keepers(),
		},
	}
}

// arrivalSubtitle is the name of Arrival's English subtitle.
const arrivalSubtitle = "Arrival.2016.1080p.WEB-DL.x264-GRP.en.srt"

// subtitleDeletesFile holds the subtitle deletes the crashed process had
// recorded, read before recovery.
const subtitleDeletesFile = "subtitle-deletes.json"

// subtitleDeletes are the subtitle paths of Arrival's recorded subtitle
// deletes, oldest first.
func subtitleDeletes(ctx context.Context, st *store.Store) ([]string, error) {
	rows, err := st.ReaderDB().QueryContext(ctx, `SELECT subtitle_path FROM subtitle_history WHERE action = 'deleted' AND movie_id = 1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	paths := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// recordSubtitleDeletes keeps, before recovery, the subtitle deletes the
// crashed process committed.
func recordSubtitleDeletes(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
	paths, err := subtitleDeletes(ctx, st)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(paths)
	if err != nil {
		return nil, err
	}
	return nil, os.WriteFile(filepath.Join(w.Dir, subtitleDeletesFile), b, 0o600)
}

// subtitleDeleted is the postcondition of the sidecar delete: after every
// recovery the subtitle still holds old and no delete is recorded, or it
// is gone and exactly one delete is recorded. A completed run must have
// deleted.
func subtitleDeleted(old string) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		dest, err := arrivalSubtitlePath(ctx, st)
		if err != nil {
			return nil, err
		}
		deletes, err := subtitleDeletes(ctx, st)
		if err != nil {
			return nil, err
		}
		recorded := len(deletes)
		if crashedAt != nil {
			// Recovery neither records a delete nor undoes or changes one
			// recorded.
			b, err := os.ReadFile(filepath.Join(w.Dir, subtitleDeletesFile))
			if err != nil {
				return nil, err
			}
			var before []string
			if err := json.Unmarshal(b, &before); err != nil {
				return nil, err
			}
			if !slices.Equal(before, deletes) {
				return []Problem{{"subtitle", fmt.Sprintf("the crashed process recorded deletes of %q, recovery left %q", before, deletes)}}, nil
			}
		}
		if recorded == 1 && deletes[0] != dest {
			return []Problem{{"subtitle", fmt.Sprintf("the delete is recorded for %q, not the deleted %q", deletes[0], dest)}}, nil
		}
		b, err := os.ReadFile(dest)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		got, present := string(b), err == nil
		switch {
		case recorded > 1:
			return []Problem{{"subtitle", fmt.Sprintf("one delete is recorded %d times", recorded)}}, nil
		case recorded == 1 && present:
			return []Problem{{"subtitle", fmt.Sprintf("the delete is recorded but the subtitle is still there holding %q", got)}}, nil
		case recorded == 1:
			return nil, nil
		case crashedAt == nil:
			return []Problem{{"subtitle", "the completed delete is not recorded"}}, nil
		case got != old:
			return []Problem{{"subtitle", fmt.Sprintf("the subtitle changed before its delete was recorded: present %t, %q", present, got)}}, nil
		}
		return nil, nil
	}
}
