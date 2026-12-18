package sonarr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// The 202 of an unfinished delete names paths, which may hold a
// configured secret; it is redacted as error responses are.
func TestAnUnfinishedDeleteMessageIsRedacted(t *testing.T) {
	s := &Server{redactor: config.NewRedactor("tvdb-secret-value")}
	rec := httptest.NewRecorder()
	s.writeDeleteUnfinished(rec, errors.New(`removing "/tv/Show tvdb-secret-value/S01E01.mkv" waits for recovery`))
	var body struct {
		Message string `json:"message"`
	}
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Message == "" {
		t.Fatalf("response = %d %s; want 202 with a message", rec.Code, rec.Body)
	}
	if strings.Contains(body.Message, "tvdb-secret-value") {
		t.Fatalf("message %q names a configured secret", body.Message)
	}
}

// unfinishedTVDelete is a server with a series and one catalogued episode
// file whose journal cannot make a hold folder while fail is set, so a
// delete commits its catalog change and leaves the file for recovery.
type unfinishedTVDelete struct {
	srv     *Server
	st      *store.Store
	series  sqlc.Series
	fileID  int64
	episode string
	root    string
	fail    *atomic.Bool
}

func newUnfinishedTVDeleteServer(t *testing.T) unfinishedTVDelete {
	t.Helper()
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u := unfinishedTVDelete{fail: &atomic.Bool{}, root: filepath.Join(dir, "tv")}
	u.fail.Store(true)
	if u.st, err = store.Open(ctx, filepath.Join(dir, "telecine.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = u.st.Close() })
	now := time.Now().UTC().Format(time.RFC3339)
	q := u.st.WriteQueries()
	if _, err := q.CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: u.root, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	u.series, err = q.CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID: 371980, Title: "Severance", CleanTitle: "severance", SortTitle: "severance", TitleSlug: "severance",
		Status: "continuing", SeriesType: "standard", Path: filepath.Join(u.root, "Severance tvdb-secret-value"), RootFolderPath: u.root,
		QualityProfileID: qp.ID, Monitored: 1, GenresJson: "[]", ImagesJson: "[]", RatingsJson: "{}", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	u.episode = filepath.Join(u.series.Path, "Season 1", "Severance.S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(u.episode), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(u.episode, []byte("episode"), 0o640); err != nil {
		t.Fatal(err)
	}
	ef, err := q.CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: u.series.ID, SeasonNumber: 1, RelativePath: "Season 1/Severance.S01E01.mkv", Path: u.episode,
		Size: 7, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	u.fileID = ef.ID
	series := library.NewSeriesService(u.st, nil, library.WithSeriesFS(hookfs.New(func(op, from, _ string) error {
		if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) && u.fail.Load() {
			return errors.New("injected I/O error")
		}
		return nil
	})))
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.APIKey = strings.Repeat("d7", 16)
	u.srv, err = NewServer(ServerConfig{
		Config: &cfg, APIKeyFunc: func() string { return cfg.APIKey }, Store: u.st, Series: series,
		Redactor: config.NewRedactor("tvdb-secret-value"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (u unfinishedTVDelete) do(t *testing.T, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("X-Api-Key", u.srv.apiKeyFunc())
	rec := httptest.NewRecorder()
	u.srv.ServeHTTP(rec, req)
	return rec
}

func (u unfinishedTVDelete) recover(t *testing.T) {
	t.Helper()
	u.fail.Store(false)
	if report, err := fsjournal.Recover(context.Background(), u.st, []string{u.root}); err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover = %+v, %v", report.Problems, err)
	}
}

func assertUnfinishedTVDelete(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var body struct {
		Message string `json:"message"`
	}
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Message == "" {
		t.Fatalf("delete = %d %s; want 202 with a message", rec.Code, rec.Body)
	}
	if strings.Contains(body.Message, "tvdb-secret-value") {
		t.Fatalf("202 message %q names a configured secret", body.Message)
	}
}

func TestDeleteSeriesAcceptsADeleteWhoseFolderRemovalWaitsForRecovery(t *testing.T) {
	u := newUnfinishedTVDeleteServer(t)
	assertUnfinishedTVDelete(t, u.do(t, http.MethodDelete, fmt.Sprintf("/api/v3/series/%d?deleteFiles=true&addImportListExclusion=true", u.series.ID)))
	if rec := u.do(t, http.MethodGet, fmt.Sprintf("/api/v3/series/%d", u.series.ID)); rec.Code != http.StatusNotFound {
		t.Fatalf("series after delete = %d; want 404 before recovery", rec.Code)
	}
	if _, err := u.st.ReadQueries().GetSeriesImportExclusionByTVDBID(context.Background(), u.series.TvdbID); err != nil {
		t.Fatalf("import exclusion after an unfinished delete: %v", err)
	}
	if _, err := os.Lstat(u.episode); err != nil {
		t.Fatalf("episode before recovery: %v; want it still on disk", err)
	}
	u.recover(t)
	if _, err := os.Lstat(u.series.Path); !os.IsNotExist(err) {
		t.Fatalf("series folder after recovery: %v; want it gone", err)
	}
}

func TestDeleteEpisodeFileAcceptsADeleteWhoseRemovalWaitsForRecovery(t *testing.T) {
	u := newUnfinishedTVDeleteServer(t)
	assertUnfinishedTVDelete(t, u.do(t, http.MethodDelete, fmt.Sprintf("/api/v3/episodefile/%d", u.fileID)))
	if rec := u.do(t, http.MethodGet, fmt.Sprintf("/api/v3/episodefile/%d", u.fileID)); rec.Code != http.StatusNotFound {
		t.Fatalf("episode file after delete = %d; want 404 before recovery", rec.Code)
	}
	if _, err := os.Lstat(u.episode); err != nil {
		t.Fatalf("episode before recovery: %v; want it still on disk", err)
	}
	u.recover(t)
	if _, err := os.Lstat(u.episode); !os.IsNotExist(err) {
		t.Fatalf("episode after recovery: %v; want it gone", err)
	}
}

// The 202 of an unfinished TV delete tells the client the record left the
// catalog and its disk removal waits for recovery, not that all is done.
func TestAnUnfinishedTVDeleteSaysTheDiskRemovalWaitsForRecovery(t *testing.T) {
	for name, target := range map[string]func(u unfinishedTVDelete) string{
		"series": func(u unfinishedTVDelete) string {
			return fmt.Sprintf("/api/v3/series/%d?deleteFiles=true", u.series.ID)
		},
		"episode file": func(u unfinishedTVDelete) string { return fmt.Sprintf("/api/v3/episodefile/%d", u.fileID) },
	} {
		t.Run(name, func(t *testing.T) {
			u := newUnfinishedTVDeleteServer(t)
			rec := u.do(t, http.MethodDelete, target(u))
			assertUnfinishedTVDelete(t, rec)
			var body struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"deleted from the catalog", "waits for recovery"} {
				if !strings.Contains(body.Message, want) {
					t.Fatalf("202 message %q; want it to say %q", body.Message, want)
				}
			}
		})
	}
}
