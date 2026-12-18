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
// every recovery the download happened or did not, on the side of its
// commit the crash left it: the subtitle holds the downloaded content and
// its one history row names it, or it still holds old ("" for none) and no
// download is recorded. A completed run must have downloaded.
func subtitleDownloaded(old string) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		dest, err := arrivalSubtitlePath(ctx, st)
		if err != nil {
			return nil, err
		}
		downloads, err := subtitleHistory(ctx, st, "downloaded")
		if err != nil {
			return nil, err
		}
		if crashedAt != nil {
			// Recovery neither records a download nor drops one recorded.
			if problems, err := historyKept(w, subtitleDownloadsFile, downloads); err != nil || len(problems) > 0 {
				return problems, err
			}
		}
		recorded := len(downloads)
		if recorded == 1 && downloads[0] != dest {
			return []Problem{{"subtitle", fmt.Sprintf("the download is recorded for %q, not the installed %q", downloads[0], dest)}}, nil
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
			BeforeRecovery: recordSubtitleDownloads,
			Verify:         subtitleDownloaded(""),
			Keepers:        arrival1080.keepers(),
		},
		{
			Name: "movie/subtitle-download-replacing", RequiredSteps: []string{
				"rename movies/Arrival (2016)/" + arrivalSubtitle + " -> movies/Arrival (2016)/.telecine-source-*/" + arrivalSubtitle + " (no replace)$",
				"rename movies/Arrival (2016)/" + arrivalSubtitle + ".*.telecine.tmp -> movies/Arrival (2016)/" + arrivalSubtitle + " (no replace)$",
				"remove movies/Arrival (2016)/.telecine-source-*/" + arrivalSubtitle + "$",
			},
			Seed:      func(ctx context.Context, w *World) error { _, err := addArrival(ctx, w); return err },
			Configure: hardlinks(true), Setup: importArrivalForSubtitles("old subtitle"), Run: downloadArrivalSubtitle,
			BeforeRecovery: recordSubtitleDownloads,
			Verify:         subtitleDownloaded("old subtitle"),
			Keepers:        arrival1080.keepers(),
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
			BeforeRecovery: recordSubtitleDeletes("old subtitle"),
			Verify:         subtitleDeleted("old subtitle"),
			Keepers:        arrival1080.keepers(),
		},
	}
}

// arrivalSubtitle is the name of Arrival's English subtitle.
const arrivalSubtitle = "Arrival.2016.1080p.WEB-DL.x264-GRP.en.srt"

// subtitleDeletesFile and subtitleDownloadsFile hold the subtitle deletes
// and downloads the crashed process had recorded, read before recovery.
const (
	subtitleDeletesFile   = "subtitle-deletes.json"
	subtitleDownloadsFile = "subtitle-downloads.json"
)

// subtitleDeletes are the subtitle paths of Arrival's recorded subtitle
// deletes, oldest first.
func subtitleDeletes(ctx context.Context, st *store.Store) ([]string, error) {
	return subtitleHistory(ctx, st, "deleted")
}

// subtitleHistory are the subtitle paths of Arrival's subtitle history
// rows with action, oldest first.
func subtitleHistory(ctx context.Context, st *store.Store, action string) ([]string, error) {
	rows, err := st.ReaderDB().QueryContext(ctx, `SELECT subtitle_path FROM subtitle_history WHERE action = ? AND movie_id = 1 ORDER BY id`, action)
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
// crashed process committed. While none is, the subtitle is still where
// it was, holding old: it never left before its delete was recorded.
func recordSubtitleDeletes(old string) func(context.Context, *World, *store.Store, *Step) ([]Problem, error) {
	return func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
		paths, err := recordSubtitleHistory(ctx, w, st, "deleted", subtitleDeletesFile)
		if err != nil || len(paths) > 0 {
			return nil, err
		}
		dest, err := arrivalSubtitlePath(ctx, st)
		if err != nil {
			return nil, err
		}
		if b, err := os.ReadFile(dest); err != nil || string(b) != old {
			return []Problem{{"subtitle", fmt.Sprintf("left before its delete was recorded: %q, %v", b, err)}}, nil
		}
		return nil, nil
	}
}

// recordSubtitleDownloads keeps, before recovery, the subtitle downloads
// the crashed process committed.
func recordSubtitleDownloads(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
	_, err := recordSubtitleHistory(ctx, w, st, "downloaded", subtitleDownloadsFile)
	return nil, err
}

// recordSubtitleHistory writes Arrival's subtitle history paths with
// action to name in the world's directory, and returns them.
func recordSubtitleHistory(ctx context.Context, w *World, st *store.Store, action, name string) ([]string, error) {
	paths, err := subtitleHistory(ctx, st, action)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(paths)
	if err != nil {
		return nil, err
	}
	return paths, os.WriteFile(filepath.Join(w.Dir, name), b, 0o600)
}

// historyKept reports, after a crash, whether recovery left the subtitle
// history paths now as the crashed process committed them, as
// recordSubtitleHistory kept them in name.
func historyKept(w *World, name string, now []string) ([]Problem, error) {
	b, err := os.ReadFile(filepath.Join(w.Dir, name))
	if err != nil {
		return nil, err
	}
	var before []string
	if err := json.Unmarshal(b, &before); err != nil {
		return nil, err
	}
	if !slices.Equal(before, now) {
		return []Problem{{"subtitle", fmt.Sprintf("the crashed process recorded %q, recovery left %q", before, now)}}, nil
	}
	return nil, nil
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
			if problems, err := historyKept(w, subtitleDeletesFile, deletes); err != nil || len(problems) > 0 {
				return problems, err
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
