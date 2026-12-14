package v3

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A committed legacy direct move whose destination was since replaced with
// someone else's folder: startup refuses the folder the catalog names, so
// deleting the movie's file there must not remove what is now at its path.
func TestDeletingAMovieFileRefusesAFolderLegacyMoveRecoveryKept(t *testing.T) {
	srv, _ := newTestServer(t)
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
	file, err := q.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: "Arrival.mkv", Path: video, Size: 5,
		DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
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

	req := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v3/moviefile/%d", file.ID), nil)
	req.Header.Set("X-Api-Key", srv.cfg.APIKey)
	resp := httptest.NewRecorder()
	srv.ServeHTTP(resp, req)
	if resp.Code == http.StatusOK {
		t.Fatal("deleted a movie file in a folder legacy move recovery kept")
	}
	if b, err := os.ReadFile(video); err != nil || string(b) != "someone else's" {
		t.Fatalf("%s = %q, %v; want it left as it was", video, b, err)
	}
	if _, err := srv.store.ReadQueries().GetMovieFile(ctx, file.ID); err != nil {
		t.Fatalf("the refused delete still forgot the movie file: %v", err)
	}
}
