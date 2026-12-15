package v3

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// refusedLegacyMove is a server whose startup refused the folder a
// committed legacy direct move's catalog names, which was replaced with
// someone else's folder holding a file at the movie file's name.
type refusedLegacyMove struct {
	srv                 *Server
	movies, dest, video string
	movieID, fileID     int64
}

func newRefusedLegacyMove(t *testing.T, withFile bool) refusedLegacyMove {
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
	orig, dest := filepath.Join(movies, "Arrival (2016)"), filepath.Join(movies, "Arrival")
	video := filepath.Join(dest, "Arrival.mkv")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(video, "video")
	info, err := os.Lstat(dest)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no device and inode")
	}
	if err := os.Rename(dest, filepath.Join(dir, "set-aside")); err != nil {
		t.Fatal(err)
	}
	write(video, "someone else's")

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
		Path: dest, RootFolderPath: movies, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	l := refusedLegacyMove{srv: srv, movies: movies, dest: dest, video: video, movieID: movie.ID}
	if withFile {
		file, err := q.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID: movie.ID, RelativePath: "Arrival.mkv", Path: video, Size: 5,
			DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
		})
		if err != nil {
			t.Fatal(err)
		}
		l.fileID = file.ID
	}
	rec, err := json.Marshal(map[string]any{"movieId": movie.ID, "mode": "direct_rename", "originalPath": orig, "destPath": dest,
		"destDev": uint64(st.Dev), "destIno": uint64(st.Ino), "hasDestIdentity": true}) //nolint:unconvert // Dev/Ino widths differ across darwin and linux
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: fmt.Sprintf("pending_movie_move:%d", movie.ID), ValueJson: string(rec)}); err != nil {
		t.Fatal(err)
	}
	imp := importer.New(srv.store, nil, nil, importer.Config{RootFolders: []string{movies}})
	if r, err := importer.RecoverAtStartup(ctx, imp, filepath.Join(dir, "data")); err != nil {
		t.Fatalf("startup: %v", err)
	} else if len(r.Problems) == 0 {
		t.Fatal("startup trusted a replaced destination without a problem")
	}
	return l
}

func (l refusedLegacyMove) do(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("X-Api-Key", l.srv.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	l.srv.ServeHTTP(resp, req)
	return resp
}

// keptAsItWas checks that the file in the refused folder is still there.
func (l refusedLegacyMove) keptAsItWas(t *testing.T) {
	t.Helper()
	if b, err := os.ReadFile(l.video); err != nil || string(b) != "someone else's" {
		t.Fatalf("%s = %q, %v; want it left as it was", l.video, b, err)
	}
}

// Startup refuses the folder the catalog names, so deleting the movie's
// file there, alone or in bulk, must not remove what is now at its path.
func TestDeletingAMovieFileRefusesAFolderLegacyMoveRecoveryKept(t *testing.T) {
	l := newRefusedLegacyMove(t, true)
	if resp := l.do(t, http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", l.fileID), nil); resp.Code == http.StatusOK {
		t.Fatal("deleted a movie file in a folder legacy move recovery kept")
	}
	if resp := l.do(t, http.MethodDelete, "/api/v3/moviefile/bulk", movieFileListRequest{MovieFileIDs: []int64{l.fileID}}); resp.Code == http.StatusOK {
		t.Fatal("bulk-deleted a movie file in a folder legacy move recovery kept")
	}
	l.keptAsItWas(t)
	if _, err := l.srv.store.ReadQueries().GetMovieFile(context.Background(), l.fileID); err != nil {
		t.Fatalf("the refused delete still forgot the movie file: %v", err)
	}
}

// Moving the movie's files would carry the folder startup refused away
// with them, file rows or not; editing the movie without moving them is
// still allowed.
func TestMovingAMovieRefusesAFolderLegacyMoveRecoveryKept(t *testing.T) {
	l := newRefusedLegacyMove(t, false)
	get := l.do(t, http.MethodGet, fmt.Sprintf("/api/v3/movie/%d", l.movieID), nil)
	if get.Code != http.StatusOK {
		t.Fatalf("get movie: %d %s", get.Code, get.Body.String())
	}
	var movie map[string]any
	if err := json.Unmarshal(get.Body.Bytes(), &movie); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(l.movies, "Arrival (2016) moved")
	movie["path"] = moved
	if resp := l.do(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", l.movieID), movie); resp.Code < 400 {
		t.Fatalf("moved a folder legacy move recovery kept: %d %s", resp.Code, resp.Body.String())
	}
	l.keptAsItWas(t)
	if _, err := os.Lstat(moved); err == nil {
		t.Fatalf("%s exists after a refused move", moved)
	}

	movie["path"] = l.dest
	movie["monitored"] = false
	if resp := l.do(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d", l.movieID), movie); resp.Code >= 400 {
		t.Fatalf("a metadata edit was refused: %d %s", resp.Code, resp.Body.String())
	}
	l.keptAsItWas(t)
}
