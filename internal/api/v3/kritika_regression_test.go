package v3

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestUpdateMovieAndEditorRejectInvalidMoveBeforePersisting(t *testing.T) {
	ctx := context.Background()
	h := newAPITestHarness(t)

	validRoot := filepath.Join(h.tempDir, "valid-movies")
	oldRoot := filepath.Join(h.tempDir, "old-movies")
	newRoot := filepath.Join(h.tempDir, "new-movies")
	validMovieDir := filepath.Join(validRoot, "Arrival (2016)")
	oldMovieDir := filepath.Join(oldRoot, "Inception (2010)")
	for _, d := range []string{validMovieDir, oldMovieDir, newRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	validMovieFile := filepath.Join(validMovieDir, "Arrival (2016).mkv")
	if err := os.WriteFile(validMovieFile, []byte("valid-movie-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	movieFile := filepath.Join(oldMovieDir, "Inception (2010).mkv")
	if err := os.WriteFile(movieFile, []byte("movie-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	nowStr := h.now.Format(time.RFC3339Nano)
	if _, err := h.store.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       validRoot,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatal(err)
	}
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
	validMovieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              329865,
		ImdbID:              "tt2543164",
		Title:               "Arrival",
		OriginalTitle:       "Arrival",
		SortTitle:           "arrival",
		CleanTitle:          "arrival",
		Year:                2016,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                validMovieDir,
		RootFolderPath:      validRoot,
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
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:                  movieRow.ID,
		TMDBID:              27205,
		QualityProfileID:    qp.ID,
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           true,
		RootFolderPath:      newRoot,
		Path:                newMovieDir,
	}, true)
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

	// 2. PUT /api/v3/movie/editor with moveFiles=true places a valid movie BEFORE the invalid one
	// in the batch and must reject before persisting or moving EITHER movie.
	moveTrue := true
	recEditor := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{validMovieRow.ID, movieRow.ID},
		RootFolderPath: &newRoot,
		MoveFiles:      &moveTrue,
	}, true)
	if recEditor.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/v3/movie/editor status = %d, want 400 (body=%s)", recEditor.Code, recEditor.Body.String())
	}
	afterEditorValid, err := h.store.ReadQueries().GetMovie(ctx, validMovieRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterEditorValid.Path != validMovieDir || afterEditorValid.RootFolderPath != validRoot {
		t.Fatalf("leading valid movie row mutated by rejected editor batch: path=%q root=%q, want %q / %q", afterEditorValid.Path, afterEditorValid.RootFolderPath, validMovieDir, validRoot)
	}
	if _, err := os.Stat(validMovieFile); err != nil {
		t.Fatalf("expected leading valid movie file untouched: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(newRoot, "Arrival (2016)")); !os.IsNotExist(err) {
		t.Fatalf("expected leading valid movie not moved into newRoot, lstat err=%v", err)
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
	requireTestSymlink(t, siblingDir, symlinkMovieDir)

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
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", aliasRow.ID), MovieResource{
		ID:                  aliasRow.ID,
		TMDBID:              27205,
		QualityProfileID:    qp.ID,
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           true,
		RootFolderPath:      secondRoot,
		Path:                destDir,
	}, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT symlink move status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// PUT /api/v3/movie/editor with moveFiles=true must also reject moving a symlink leaf.
	moveTrue := true
	recEditor := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{aliasRow.ID},
		RootFolderPath: &secondRoot,
		MoveFiles:      &moveTrue,
	}, true)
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
	requireTestSymlink(t, h.rootDir, parentAlias)
	aliasedSiblingPath := filepath.Join(parentAlias, "Interstellar (2014)")
	movedSiblingDest := filepath.Join(secondRoot, "Interstellar (2014)")
	if _, _, err := h.srv.library.ValidateMovieMove(ctx, aliasedSiblingPath, movedSiblingDest); err != nil {
		t.Fatalf("expected validated parent-directory alias move to succeed, got %v", err)
	}
}

func TestMovieEditorPreflightsPendingImportCleanup(t *testing.T) {
	h := newAPITestHarness(t)
	ctx := context.Background()
	if _, err := h.stRootFolder(t); err != nil {
		t.Fatal(err)
	}
	destinationRoot := t.TempDir()
	now := h.now.Format(time.RFC3339Nano)
	if _, err := h.store.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path: destinationRoot, Accessible: 1, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	profile, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD-1080p", Cutoff: 7, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	add := func(tmdbID int) *domain.Movie {
		t.Helper()
		movie, err := h.srv.library.AddMovie(ctx, library.AddMovieRequest{
			TMDBID: tmdbID, QualityProfileID: profile.ID, RootFolderPath: h.rootDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		return movie
	}
	first, pending := add(27205), add(157336)
	if _, err := h.store.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       fmt.Sprintf("importer:pending_cleanup:movie:%d", pending.ID),
		ValueJson: `[{"id":"pending-move-source","kind":"source"}]`,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	for _, moveFiles := range []bool{false, true} {
		t.Run(fmt.Sprintf("moveFiles=%t", moveFiles), func(t *testing.T) {
			rec := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
				MovieIDs:       []int64{first.ID, pending.ID},
				RootFolderPath: &destinationRoot,
				MoveFiles:      &moveFiles,
			}, true)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "retry pending import cleanup") {
				t.Fatalf("movie editor response = %d %s, want pending-cleanup validation error", rec.Code, rec.Body.String())
			}
			for _, want := range []*domain.Movie{first, pending} {
				got, err := h.srv.library.GetMovie(ctx, want.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Path != want.Path || got.RootFolderPath != want.RootFolderPath {
					t.Fatalf("editor changed movie %d to path %q, root %q", got.ID, got.Path, got.RootFolderPath)
				}
			}
		})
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
	rec1 := h.doRaw(t, http.MethodPost, "/api/v3/command", CommandPostRequest{
		Name:       scheduler.CommandDownloadedMoviesScan,
		Path:       scanPath,
		ImportMode: "move",
	}, true)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("initial POST /api/v3/command status = %d, want 201 (body=%s)", rec1.Code, rec1.Body.String())
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for first scan command to start")
	}

	rec2 := h.doRaw(t, http.MethodPost, "/api/v3/command", CommandPostRequest{
		Name:       scheduler.CommandDownloadedMoviesScan,
		Path:       scanPath,
		ImportMode: "copy",
	}, true)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("conflicting POST /api/v3/command status = %d, want 409 (body=%s)", rec2.Code, rec2.Body.String())
	}
}
