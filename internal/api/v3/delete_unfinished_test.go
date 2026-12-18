package v3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// unfinishedDeletes is a server with a movie and two catalogued files
// whose journal cannot make a hold folder while fail is set, so every
// delete commits its catalog change and leaves the file on disk for
// recovery. The movie's folder name holds a configured secret.
type unfinishedDeletes struct {
	srv    *Server
	ids    []int64
	paths  []string
	movies string
	fail   *atomic.Bool
	// failUnder, when set, limits the fault to hold folders below it.
	failUnder *atomic.Pointer[string]
}

func newUnfinishedDeleteServer(t *testing.T) unfinishedDeletes {
	t.Helper()
	u := unfinishedDeletes{fail: &atomic.Bool{}, failUnder: &atomic.Pointer[string]{}}
	u.fail.Store(true)
	srv, _ := newTestServer(t, func(sc *ServerConfig, _ *bytes.Buffer) {
		lib, err := library.NewService(library.ServiceConfig{
			Store: sc.Store, Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
			FS: hookfs.New(func(op, from, _ string) error {
				if op == "mkdir" && strings.Contains(from, fsjournal.HoldDirPrefix) && u.fail.Load() {
					if under := u.failUnder.Load(); under != nil && !strings.HasPrefix(from, *under+string(filepath.Separator)) {
						return nil
					}
					return errors.New("injected I/O error")
				}
				return nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		sc.Library = lib
	})
	u.srv = srv
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u.movies = filepath.Join(dir, "movies")
	folder := filepath.Join(u.movies, "Arrival tmdb-secret-value (2016)")
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	q := srv.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: u.movies, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: folder, RootFolderPath: u.movies, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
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
		u.ids = append(u.ids, f.ID)
		u.paths = append(u.paths, path)
	}
	return u
}

// recover clears the fault and runs startup recovery.
func (u unfinishedDeletes) recover(t *testing.T) {
	t.Helper()
	u.fail.Store(false)
	if report, err := fsjournal.Recover(context.Background(), u.srv.store, []string{u.movies}); err != nil || len(report.Problems) != 0 {
		t.Fatalf("recover = %+v, %v", report.Problems, err)
	}
}

func assertOnDisk(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if want && err != nil || !want && !os.IsNotExist(err) {
		t.Fatalf("%q on disk: %v; want present=%v", path, err, want)
	}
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
	if strings.Contains(body.Message, "tmdb-secret-value") {
		t.Fatalf("202 message %q names a configured secret", body.Message)
	}
}

func TestDeleteMovieFileAcceptsADeleteWhoseRemovalWaitsForRecovery(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	assertUnfinishedDelete(t, doJSON(t, u.srv, http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", u.ids[0]), nil))
	assertOnDisk(t, u.paths[0], true)
	if resp := doJSON(t, u.srv, http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", u.ids[0]), nil); resp.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d; want 404, the record is gone", resp.Code)
	}
	u.recover(t)
	assertOnDisk(t, u.paths[0], false)
}

func TestBulkDeleteMovieFilesAcceptsDeletesWhoseRemovalWaitsForRecovery(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	assertUnfinishedDelete(t, doJSON(t, u.srv, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: u.ids[:1]}))
	assertOnDisk(t, u.paths[0], true)
	u.recover(t)
	assertOnDisk(t, u.paths[0], false)
}

// A batch that stops at a later file still names the earlier file it
// already removed from the catalog.
func TestBulkDeleteMovieFilesThatStopsNamesTheFilesItAlreadyForgot(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	resp := doJSON(t, u.srv, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: u.ids})
	var body ErrorResource
	if resp.Code != http.StatusInternalServerError || json.Unmarshal(resp.Body.Bytes(), &body) != nil {
		t.Fatalf("bulk delete = %d %s; want 500", resp.Code, resp.Body)
	}
	for _, want := range []string{fmt.Sprintf("movie file %d:", u.ids[1]), fmt.Sprintf("movie file %d:", u.ids[0]), "not yet from disk"} {
		if !strings.Contains(body.Message, want) {
			t.Fatalf("bulk delete message %q; want it to name %q", body.Message, want)
		}
	}
	if strings.Contains(body.Message, "tmdb-secret-value") {
		t.Fatalf("message %q names a configured secret", body.Message)
	}
}

func TestDeleteMovieAcceptsADeleteWhoseFolderRemovalWaitsForRecovery(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	assertUnfinishedDelete(t, doJSON(t, u.srv, http.MethodDelete, "/api/v3/movie/1?deleteFiles=true", nil))
	if resp := doJSON(t, u.srv, http.MethodGet, "/api/v3/movie/1", nil); resp.Code != http.StatusNotFound {
		t.Fatalf("movie after delete = %d; want 404", resp.Code)
	}
	assertOnDisk(t, u.paths[0], true)
	u.recover(t)
	assertOnDisk(t, filepath.Dir(u.paths[0]), false)
}

func TestASubtitleChangeOutsideEveryRootFolderIsAConflict(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := httptest.NewRecorder()
	srv.writeSubtitleErr(resp, fmt.Errorf("write subtitle: %w", fsjournal.ErrOutsideRoots))
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "root folder") {
		t.Fatalf("subtitle error outside the roots = %d %s; want 409 naming the root folder", resp.Code, resp.Body)
	}
}

// The 202 of a bulk delete means the records are already gone, so a
// client refreshing at once sees them gone before recovery runs.
func TestBulkDeleteMovieFilesForgetsTheRecordsBeforeRecovery(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	assertUnfinishedDelete(t, doJSON(t, u.srv, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: u.ids[:1]}))
	assertOnDisk(t, u.paths[0], true)
	if resp := doJSON(t, u.srv, http.MethodGet, fmt.Sprintf("/api/v3/moviefile/%d", u.ids[0]), nil); resp.Code != http.StatusNotFound {
		t.Fatalf("movie file after bulk delete = %d; want 404, the record is gone before recovery", resp.Code)
	}
	u.recover(t)
	assertOnDisk(t, u.paths[0], false)
}

// A missing id ahead of an existing one does not end the batch.
func TestBulkDeleteMovieFilesDeletesAnExistingFileAfterAMissingOne(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	u.fail.Store(false)
	if resp := doJSON(t, u.srv, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: []int64{99999, u.ids[0]}}); resp.Code != http.StatusOK {
		t.Fatalf("bulk delete = %d %s; want 200", resp.Code, resp.Body)
	}
	if resp := doJSON(t, u.srv, http.MethodGet, fmt.Sprintf("/api/v3/moviefile/%d", u.ids[0]), nil); resp.Code != http.StatusNotFound {
		t.Fatalf("movie file after bulk delete = %d; want 404", resp.Code)
	}
	assertOnDisk(t, u.paths[0], false)
	assertOnDisk(t, u.paths[1], true)
}

func TestMovieEditorDeleteAcceptsADeleteWhoseFolderRemovalWaitsForRecovery(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	deleteFiles := true
	assertUnfinishedDelete(t, doJSON(t, u.srv, http.MethodDelete, "/api/v3/movie/editor", MovieEditorResource{MovieIDs: []int64{1}, DeleteFiles: &deleteFiles}))
	if resp := doJSON(t, u.srv, http.MethodGet, "/api/v3/movie/1", nil); resp.Code != http.StatusNotFound {
		t.Fatalf("movie after editor delete = %d; want 404 before recovery", resp.Code)
	}
	assertOnDisk(t, u.paths[0], true)
	u.recover(t)
	assertOnDisk(t, filepath.Dir(u.paths[0]), false)
}

// A subtitle delete for a movie whose folder is below no root folder is
// refused as a conflict through the route, and the sidecar stays.
func TestDeletingAMovieSubtitleOutsideEveryRootFolderIsAConflict(t *testing.T) {
	srv, _ := newTestServer(t, func(sc *ServerConfig, _ *bytes.Buffer) {
		sc.Subtitles = subtitle.NewService(sc.Store, nil, nil, nil)
	})
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "movies")
	elsewhere := filepath.Join(dir, "elsewhere")
	folder := filepath.Join(elsewhere, "Arrival (2016)")
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(folder, "Arrival.mkv")
	sidecar := filepath.Join(folder, "Arrival.en.srt")
	for _, p := range []string{video, sidecar} {
		if err := os.WriteFile(p, []byte("data"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	q := srv.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: root, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: folder, RootFolderPath: elsewhere, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: "Arrival.mkv", Path: video, Size: 4, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}

	resp := doJSON(t, srv, http.MethodDelete, fmt.Sprintf("/api/v3/subtitles/movie/%d?path=%s", movie.ID, url.QueryEscape(sidecar)), nil)
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "root folder") {
		t.Fatalf("subtitle delete outside the roots = %d %s; want 409 naming the root folder", resp.Code, resp.Body)
	}
	assertOnDisk(t, sidecar, true)
}

// addMovieWithFile catalogues a second movie in u's root folder with one
// file on disk, and returns the file's id and path.
func (u unfinishedDeletes) addMovieWithFile(t *testing.T, title string, tmdbID int64) (int64, string) {
	t.Helper()
	ctx := context.Background()
	q := u.srv.store.WriteQueries()
	first, err := q.GetMovie(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(u.movies, title)
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	movie, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: tmdbID, Title: title, Year: 1997,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: folder, RootFolderPath: u.movies, QualityProfileID: first.QualityProfileID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, title+".mkv")
	if err := os.WriteFile(path, []byte("video"), 0o640); err != nil {
		t.Fatal(err)
	}
	f, err := q.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: title + ".mkv", Path: path, Size: 5, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	return f.ID, path
}

// A batch that deletes one file cleanly, leaves the next for recovery and
// stops at a third names both earlier files, so the client learns of
// every record already gone, and not a missing id it never had.
func TestBulkDeleteMovieFilesThatStopsNamesTheFilesItDeletedCleanly(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	arrival := filepath.Dir(u.paths[0])
	u.failUnder.Store(&arrival)
	contactID, contactPath := u.addMovieWithFile(t, "Contact", 686)
	resp := doJSON(t, u.srv, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: []int64{99999, contactID, u.ids[0], u.ids[1]}})
	var body ErrorResource
	if resp.Code != http.StatusInternalServerError || json.Unmarshal(resp.Body.Bytes(), &body) != nil {
		t.Fatalf("bulk delete = %d %s; want 500", resp.Code, resp.Body)
	}
	for _, want := range []string{fmt.Sprintf("movie file %d", contactID), fmt.Sprintf("movie file %d:", u.ids[0]), fmt.Sprintf("movie file %d:", u.ids[1])} {
		if !strings.Contains(body.Message, want) {
			t.Fatalf("bulk delete message %q; want it to name %q", body.Message, want)
		}
	}
	if strings.Contains(body.Message, "99999") {
		t.Fatalf("bulk delete message %q names an id that was never catalogued", body.Message)
	}
	for _, id := range []int64{contactID, u.ids[0]} {
		if resp := doJSON(t, u.srv, http.MethodGet, fmt.Sprintf("/api/v3/moviefile/%d", id), nil); resp.Code != http.StatusNotFound {
			t.Fatalf("movie file %d after bulk delete = %d; want 404", id, resp.Code)
		}
	}
	if resp := doJSON(t, u.srv, http.MethodGet, fmt.Sprintf("/api/v3/moviefile/%d", u.ids[1]), nil); resp.Code != http.StatusOK {
		t.Fatalf("movie file %d the batch stopped at = %d; want 200", u.ids[1], resp.Code)
	}
	assertOnDisk(t, contactPath, false)
	assertOnDisk(t, u.paths[0], true)
}

// An unfinished delete does not end the batch: a later file of another
// movie is still deleted, from the catalog and from disk.
func TestBulkDeleteMovieFilesGoesOnPastAnUnfinishedDelete(t *testing.T) {
	u := newUnfinishedDeleteServer(t)
	arrival := filepath.Dir(u.paths[0])
	u.failUnder.Store(&arrival)
	contactID, contactPath := u.addMovieWithFile(t, "Contact", 686)
	assertUnfinishedDelete(t, doJSON(t, u.srv, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: []int64{u.ids[0], contactID}}))
	for _, id := range []int64{u.ids[0], contactID} {
		if resp := doJSON(t, u.srv, http.MethodGet, fmt.Sprintf("/api/v3/moviefile/%d", id), nil); resp.Code != http.StatusNotFound {
			t.Fatalf("movie file %d after bulk delete = %d; want 404 before recovery", id, resp.Code)
		}
	}
	assertOnDisk(t, u.paths[0], true)
	assertOnDisk(t, contactPath, false)
	u.recover(t)
	assertOnDisk(t, u.paths[0], false)
}
