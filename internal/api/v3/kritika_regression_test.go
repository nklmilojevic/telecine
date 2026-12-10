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
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func doV3JSONRequest(t *testing.T, h *apiTestHarness, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("X-Api-Key", "test-super-secret-api-key-123456")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestUpdateMovieAndEditorRejectInvalidMoveBeforePersisting(t *testing.T) {
	ctx := context.Background()
	h := newAPITestHarness(t)

	oldRoot := filepath.Join(h.tempDir, "old-movies")
	newRoot := filepath.Join(h.tempDir, "new-movies")
	oldMovieDir := filepath.Join(oldRoot, "Inception (2010)")
	for _, d := range []string{oldMovieDir, newRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	movieFile := filepath.Join(oldMovieDir, "Inception (2010).mkv")
	if err := os.WriteFile(movieFile, []byte("movie-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	nowStr := h.now.Format(time.RFC3339Nano)
	oldRootRow, err := h.store.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       oldRoot,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       newRoot,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              27205,
		ImdbID:              "tt1375666",
		Title:               "Inception",
		OriginalTitle:       "Inception",
		SortTitle:           "inception",
		CleanTitle:          "inception",
		Year:                2010,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                oldMovieDir,
		RootFolderPath:      oldRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Remove oldRoot from configured root folders so oldMovieDir is no longer under any configured root.
	if err := h.store.WriteQueries().DeleteRootFolder(ctx, oldRootRow.ID); err != nil {
		t.Fatal(err)
	}

	newMovieDir := filepath.Join(newRoot, "Inception (2010)")

	// 1. PUT /api/v3/movie/{id}?moveFiles=true must reject before saving the new path.
	rec := doV3JSONRequest(t, h, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:                  movieRow.ID,
		TMDBID:              27205,
		QualityProfileID:    qp.ID,
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           true,
		RootFolderPath:      newRoot,
		Path:                newMovieDir,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/v3/movie/{id}?moveFiles=true status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	afterPut, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterPut.Path != oldMovieDir || afterPut.RootFolderPath != oldRoot {
		t.Fatalf("movie row mutated despite rejected move: path=%q root=%q, want %q / %q", afterPut.Path, afterPut.RootFolderPath, oldMovieDir, oldRoot)
	}
	if _, err := os.Stat(movieFile); err != nil {
		t.Fatalf("expected original file untouched: %v", err)
	}

	// 2. PUT /api/v3/movie/editor with moveFiles=true must also reject before persisting.
	moveTrue := true
	recEditor := doV3JSONRequest(t, h, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{movieRow.ID},
		RootFolderPath: &newRoot,
		MoveFiles:      &moveTrue,
	})
	if recEditor.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/v3/movie/editor status = %d, want 400 (body=%s)", recEditor.Code, recEditor.Body.String())
	}
	afterEditor, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterEditor.Path != oldMovieDir || afterEditor.RootFolderPath != oldRoot {
		t.Fatalf("movie row mutated by editor despite rejected move: path=%q root=%q, want %q / %q", afterEditor.Path, afterEditor.RootFolderPath, oldMovieDir, oldRoot)
	}
}

func TestUpdateMovieAndEditorRejectSymlinkLeafMove(t *testing.T) {
	ctx := context.Background()
	h := newAPITestHarness(t)

	secondRoot := filepath.Join(h.tempDir, "movies-2")
	siblingDir := filepath.Join(h.rootDir, "Interstellar (2014)")
	for _, d := range []string{secondRoot, siblingDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	siblingSentinel := filepath.Join(siblingDir, "Interstellar (2014).mkv")
	if err := os.WriteFile(siblingSentinel, []byte("sibling-media"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Movie directory itself is a symlink pointing to the in-root sibling movie directory.
	symlinkMovieDir := filepath.Join(h.rootDir, "Inception (2010)")
	if err := os.Symlink(siblingDir, symlinkMovieDir); err != nil {
		t.Fatal(err)
	}

	nowStr := h.now.Format(time.RFC3339Nano)
	for _, rf := range []string{h.rootDir, secondRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
			Path:       rf,
			Accessible: 1,
			CreatedAt:  nowStr,
			UpdatedAt:  nowStr,
		}); err != nil {
			t.Fatal(err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	siblingRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              157336,
		ImdbID:              "tt0816692",
		Title:               "Interstellar",
		OriginalTitle:       "Interstellar",
		SortTitle:           "interstellar",
		CleanTitle:          "interstellar",
		Year:                2014,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                siblingDir,
		RootFolderPath:      h.rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatal(err)
	}
	aliasRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              27205,
		ImdbID:              "tt1375666",
		Title:               "Inception",
		OriginalTitle:       "Inception",
		SortTitle:           "inception",
		CleanTitle:          "inception",
		Year:                2010,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                symlinkMovieDir,
		RootFolderPath:      h.rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(secondRoot, "Inception (2010)")

	// PUT /api/v3/movie/{id}?moveFiles=true must reject moving a symlink leaf.
	rec := doV3JSONRequest(t, h, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", aliasRow.ID), MovieResource{
		ID:                  aliasRow.ID,
		TMDBID:              27205,
		QualityProfileID:    qp.ID,
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           true,
		RootFolderPath:      secondRoot,
		Path:                destDir,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT symlink move status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// PUT /api/v3/movie/editor with moveFiles=true must also reject moving a symlink leaf.
	moveTrue := true
	recEditor := doV3JSONRequest(t, h, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{aliasRow.ID},
		RootFolderPath: &secondRoot,
		MoveFiles:      &moveTrue,
	})
	if recEditor.Code != http.StatusBadRequest {
		t.Fatalf("editor symlink move status = %d, want 400 (body=%s)", recEditor.Code, recEditor.Body.String())
	}

	// Sibling directory + sentinel must remain intact, destDir must not exist, and DB paths must be unchanged.
	if _, err := os.Stat(siblingSentinel); err != nil {
		t.Fatalf("sibling sentinel moved or removed: %v", err)
	}
	if _, err := os.Lstat(destDir); !os.IsNotExist(err) {
		t.Fatalf("expected destDir %q not created, lstat err=%v", destDir, err)
	}
	gotAlias, err := h.store.ReadQueries().GetMovie(ctx, aliasRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAlias.Path != symlinkMovieDir {
		t.Fatalf("alias movie path mutated to %q, want %q", gotAlias.Path, symlinkMovieDir)
	}
	gotSibling, err := h.store.ReadQueries().GetMovie(ctx, siblingRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotSibling.Path != siblingDir {
		t.Fatalf("sibling movie path mutated to %q, want %q", gotSibling.Path, siblingDir)
	}

	// Validated parent-directory alias (real movie directory inside a symlinked parent dir) must still be allowed.
	parentAlias := filepath.Join(h.tempDir, "movies-alias")
	if err := os.Symlink(h.rootDir, parentAlias); err != nil {
		t.Fatal(err)
	}
	aliasedSiblingPath := filepath.Join(parentAlias, "Interstellar (2014)")
	movedSiblingDest := filepath.Join(secondRoot, "Interstellar (2014)")
	if _, _, err := h.srv.library.ValidateMovieMove(ctx, aliasedSiblingPath, movedSiblingDest); err != nil {
		t.Fatalf("expected validated parent-directory alias move to succeed, got %v", err)
	}
}

func TestPostCommandReturnsConflictOnConflictingScanImportMode(t *testing.T) {
	h := newAPITestHarness(t)

	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	h.runner.RegisterHandler(scheduler.CommandDownloadedMoviesScan, func(ctx context.Context, _ domain.Command) (string, error) {
		close(started)
		select {
		case <-release:
			return "ok", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	if err := h.runner.Start(context.Background()); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	t.Cleanup(h.runner.Stop)

	scanPath := filepath.Join(h.downloadsDir, "conflict-movie")
	rec1 := doV3JSONRequest(t, h, http.MethodPost, "/api/v3/command", CommandPostRequest{
		Name:       scheduler.CommandDownloadedMoviesScan,
		Path:       scanPath,
		ImportMode: "move",
	})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("initial POST /api/v3/command status = %d, want 201 (body=%s)", rec1.Code, rec1.Body.String())
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for first scan command to start")
	}

	rec2 := doV3JSONRequest(t, h, http.MethodPost, "/api/v3/command", CommandPostRequest{
		Name:       scheduler.CommandDownloadedMoviesScan,
		Path:       scanPath,
		ImportMode: "copy",
	})
	if rec2.Code != http.StatusConflict {
		t.Fatalf("conflicting POST /api/v3/command status = %d, want 409 (body=%s)", rec2.Code, rec2.Body.String())
	}
}
