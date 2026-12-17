package v3

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// newUnfinishedDeleteServer is a server with a movie and two catalogued
// files whose journal cannot record a finished op, so every delete commits
// its catalog change and leaves its file removal to recovery.
func newUnfinishedDeleteServer(t *testing.T) (*Server, []int64) {
	t.Helper()
	srv, _ := newTestServer(t, func(sc *ServerConfig, _ *bytes.Buffer) {
		lib, err := library.NewService(library.ServiceConfig{Store: sc.Store, Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig())})
		if err != nil {
			t.Fatal(err)
		}
		sc.Library = lib
	})
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	movies := filepath.Join(dir, "movies")
	folder := filepath.Join(movies, "Arrival (2016)")
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	q := srv.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: movies, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: folder, RootFolderPath: movies, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, name := range []string{"Arrival.mkv", "Arrival.2.mkv"} {
		path := filepath.Join(folder, name)
		if err := os.WriteFile(path, []byte("video"), 0o640); err != nil {
			t.Fatal(err)
		}
		f, err := q.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID: movie.ID, RelativePath: name, Path: path, Size: 5, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, f.ID)
	}
	if _, err := srv.store.WriterDB().ExecContext(ctx, `CREATE TRIGGER refuse_done BEFORE UPDATE OF status ON file_ops
		WHEN NEW.status = 'done' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	return srv, ids
}

func doJSON(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-Api-Key", srv.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.ServeHTTP(resp, req)
	return resp
}

func assertUnfinishedDelete(t *testing.T, resp *httptest.ResponseRecorder) {
	t.Helper()
	var body struct {
		Message string `json:"message"`
	}
	if resp.Code != http.StatusAccepted || json.Unmarshal(resp.Body.Bytes(), &body) != nil || body.Message == "" {
		t.Fatalf("delete = %d %s; want 202 with a message", resp.Code, resp.Body)
	}
}

func TestDeleteMovieFileAcceptsADeleteWhoseRemovalWaitsForRecovery(t *testing.T) {
	srv, ids := newUnfinishedDeleteServer(t)
	assertUnfinishedDelete(t, doJSON(t, srv, http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", ids[0]), nil))
	if resp := doJSON(t, srv, http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", ids[0]), nil); resp.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d; want 404, the record is gone", resp.Code)
	}
}

func TestBulkDeleteMovieFilesAcceptsDeletesWhoseRemovalWaitsForRecovery(t *testing.T) {
	srv, ids := newUnfinishedDeleteServer(t)
	assertUnfinishedDelete(t, doJSON(t, srv, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: ids[:1]}))
}

func TestDeleteMovieAcceptsADeleteWhoseFolderRemovalWaitsForRecovery(t *testing.T) {
	srv, _ := newUnfinishedDeleteServer(t)
	assertUnfinishedDelete(t, doJSON(t, srv, http.MethodDelete, "/api/v3/movie/1?deleteFiles=true", nil))
	if resp := doJSON(t, srv, http.MethodGet, "/api/v3/movie/1", nil); resp.Code != http.StatusNotFound {
		t.Fatalf("movie after delete = %d; want 404", resp.Code)
	}
}

func TestASubtitleChangeOutsideEveryRootFolderIsAConflict(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := httptest.NewRecorder()
	srv.writeSubtitleErr(resp, fmt.Errorf("write subtitle: %w", fsjournal.ErrOutsideRoots))
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "root folder") {
		t.Fatalf("subtitle error outside the roots = %d %s; want 409 naming the root folder", resp.Code, resp.Body)
	}
}
