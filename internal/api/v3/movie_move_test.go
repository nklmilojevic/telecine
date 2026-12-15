package v3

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
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestMovieMoveLeavesPathUnchangedOnDestinationConflictAndEditorReturnsMovedFile(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	// Create root folders (old + new) and quality profile.
	newRoot := filepath.Join(h.tempDir, "movies2")
	if err := os.MkdirAll(newRoot, 0o750); err != nil {
		t.Fatalf("mkdir newRoot: %v", err)
	}
	for _, rf := range []string{h.rootDir, newRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "HD-1080p",
		MediaType:             string(domain.MediaTypeMovie),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	// Add movie via POST /api/v3/movie.
	addRec := h.doRaw(t, http.MethodPost, "/api/v3/movie", map[string]any{
		"tmdbId":           27205,
		"qualityProfileId": qp.ID,
		"rootFolderPath":   h.rootDir,
		"monitored":        true,
	}, true)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v3/movie status=%d body=%s", addRec.Code, addRec.Body.String())
	}
	var movie MovieResource
	if err := json.Unmarshal(addRec.Body.Bytes(), &movie); err != nil {
		t.Fatalf("decode movie: %v", err)
	}

	// Create source movie dir and video file on disk + movie_file row in DB.
	if err := os.MkdirAll(movie.Path, 0o750); err != nil {
		t.Fatalf("mkdir movie.Path: %v", err)
	}
	relFile := "Inception.2010.1080p.mkv"
	srcFile := filepath.Join(movie.Path, relFile)
	if err := os.WriteFile(srcFile, []byte("movie-bytes"), 0o640); err != nil {
		t.Fatalf("write srcFile: %v", err)
	}
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	mfRow, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movie.ID,
		RelativePath:  relFile,
		Path:          srcFile,
		Size:          11,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// 1) If destination directory already exists, PUT /api/v3/movie/{id}?moveFiles=true fails cleanly AND rolls back DB path.
	conflictPath := filepath.Join(newRoot, filepath.Base(movie.Path))
	if err := os.MkdirAll(conflictPath, 0o750); err != nil {
		t.Fatalf("mkdir conflictPath: %v", err)
	}
	conflictReq := movie
	conflictReq.Path = conflictPath
	conflictReq.RootFolderPath = newRoot
	failRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movie.ID), conflictReq, true)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on destination conflict, got %d (%s)", failRec.Code, failRec.Body.String())
	}
	afterFail, err := h.srv.library.GetMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("GetMovie after rollback: %v", err)
	}
	if filepath.Clean(afterFail.Path) != filepath.Clean(movie.Path) {
		t.Fatalf("DB movie path was not rolled back: got %q, want %q", afterFail.Path, movie.Path)
	}
	_ = os.RemoveAll(conflictPath)

	// 2) PUT /api/v3/movie/editor with moveFiles=true moves dir, updates movie_file in DB, AND returns updated MovieFile.Path in response.
	moveTrue := true
	edRec := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{movie.ID},
		RootFolderPath: &newRoot,
		MoveFiles:      &moveTrue,
	}, true)
	if edRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v3/movie/editor status=%d body=%s", edRec.Code, edRec.Body.String())
	}
	var edited []MovieResource
	if err := json.Unmarshal(edRec.Body.Bytes(), &edited); err != nil {
		t.Fatalf("decode edited: %v", err)
	}
	wantNewFilePath := filepath.Join(conflictPath, relFile)
	if len(edited) != 1 || edited[0].MovieFile == nil || filepath.Clean(edited[0].MovieFile.Path) != filepath.Clean(wantNewFilePath) {
		t.Fatalf("editor response did not reflect moved movie file path: got %+v, want %q", edited, wantNewFilePath)
	}
	dbMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	if filepath.Clean(dbMF.Path) != filepath.Clean(wantNewFilePath) {
		t.Fatalf("DB movie_file.path=%q, want %q", dbMF.Path, wantNewFilePath)
	}
	movedBytes, err := os.ReadFile(wantNewFilePath)
	if err != nil || string(movedBytes) != "movie-bytes" {
		t.Fatalf("moved movie file content mismatch at %q: bytes=%q err=%v", wantNewFilePath, string(movedBytes), err)
	}
	if _, err := os.Stat(srcFile); !os.IsNotExist(err) {
		t.Fatalf("expected original file %q removed after move, stat err=%v", srcFile, err)
	}

}

func TestMoveMovieRollsBackDirectoryAndFilePathsOnFileUpdateError(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	newRoot := filepath.Join(h.tempDir, "movies-rollback")
	if err := os.MkdirAll(newRoot, 0o750); err != nil {
		t.Fatalf("mkdir newRoot: %v", err)
	}
	for _, rf := range []string{h.rootDir, newRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Rollback",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Rollback Movie (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "Rollback.Movie.2024.mkv")
	if err := os.WriteFile(oldFile, []byte("video"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991001,
		Title:               "Rollback Movie",
		SortTitle:           "rollback movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                oldDir,
		RootFolderPath:      h.rootDir,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	mfRow, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  "Rollback.Movie.2024.mkv",
		Path:          oldFile,
		Size:          5,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Legacy imports can contain invalid relative paths on older file rows.
	newDir := filepath.Join(newRoot, "Rollback Movie (2024)")
	reqPath := fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID)
	moveReq := MovieResource{
		ID: movieRow.ID, TMDBID: 991001, Title: "Rollback Movie", Year: 2024,
		QualityProfileID: qp.ID, Monitored: true, RootFolderPath: newRoot, Path: newDir,
	}
	legacyFile, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movieRow.ID, RelativePath: "legacy.mkv", Path: filepath.Join(oldDir, "legacy.mkv"),
		DateAdded: formatTimeUTC(h.now.Add(-time.Hour)), QualityJson: string(qJSON), LanguagesJson: `[]`,
	})
	if err != nil {
		t.Fatalf("create legacy movie file: %v", err)
	}
	for _, relative := range []string{"", ".", "../legacy.mkv", legacyFile.Path} {
		if _, err := h.store.WriterDB().ExecContext(ctx, `UPDATE movie_files SET relative_path = ? WHERE id = ?`, relative, legacyFile.ID); err != nil {
			t.Fatalf("set legacy relative path: %v", err)
		}
		if rec := h.doRaw(t, http.MethodPut, reqPath, moveReq, true); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "invalid relative path") {
			t.Fatalf("move with relative path %q: status=%d body=%s", relative, rec.Code, rec.Body.String())
		}
		if got, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID); err != nil || got.Path != oldDir {
			t.Fatalf("movie path changed after invalid relative path %q: path=%q err=%v", relative, got.Path, err)
		}
		for _, mf := range []sqlc.MovieFile{legacyFile, mfRow} {
			if got, err := h.store.ReadQueries().GetMovieFile(ctx, mf.ID); err != nil || got.Path != mf.Path {
				t.Fatalf("file %d path changed after invalid relative path %q: path=%q err=%v", mf.ID, relative, got.Path, err)
			}
		}
		if data, err := os.ReadFile(oldFile); err != nil || string(data) != "video" {
			t.Fatalf("source not restored after invalid relative path %q: data=%q err=%v", relative, data, err)
		}
		if _, err := os.Lstat(newDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination was left after invalid relative path %q: %v", relative, err)
		}
	}
	if err := h.store.WriteQueries().DeleteMovieFile(ctx, legacyFile.ID); err != nil {
		t.Fatalf("delete legacy file fixture: %v", err)
	}

	// Inject a DB trigger that aborts UPDATE on movie_files after the filesystem rename runs.
	if _, err := h.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_movie_file_update
		BEFORE UPDATE ON movie_files
		BEGIN
			SELECT RAISE(ABORT, 'simulated movie_files update failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	rec := h.doRaw(t, http.MethodPut, reqPath, moveReq, true)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on movie_files update failure, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "simulated movie_files update failure") {
		t.Fatalf("expected injected trigger failure in response body, got %s", rec.Body.String())
	}

	// Filesystem move must be compensated back to oldDir.
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected old movie file restored on disk: %v", err)
	}
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Fatalf("expected newDir removed by compensation, stat err=%v", err)
	}

	// Movie row and movie_file row must both still point to oldDir.
	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != oldDir {
		t.Fatalf("movie path = %q, want %q", gotMovie.Path, oldDir)
	}
	gotMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	if gotMF.Path != oldFile {
		t.Fatalf("movie file path = %q, want %q", gotMF.Path, oldFile)
	}

	// Drop failure trigger and inject a trigger that corrupts quality_json ONLY after movie_files.path
	// is updated during the move, so initial hydration succeeds and the post-move reload/decode path fails loudly.
	if _, err := h.store.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_movie_file_update`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, err := h.store.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER corrupt_movie_file_after_path_move
		AFTER UPDATE OF path ON movie_files
		WHEN NEW.path != OLD.path
		BEGIN
			UPDATE movie_files SET quality_json = '{bad-json' WHERE id = NEW.id;
		END;
	`); err != nil {
		t.Fatalf("create post-move corruption trigger: %v", err)
	}
	moveTrue := true
	edRec := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{movieRow.ID},
		RootFolderPath: &newRoot,
		MoveFiles:      &moveTrue,
	}, true)
	if edRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when post-move file decode fails in editor, got %d (%s)", edRec.Code, edRec.Body.String())
	}
	if !strings.Contains(edRec.Body.String(), "decode movie file") {
		t.Fatalf("expected post-move decode movie file error, got %s", edRec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(newDir, "Rollback.Movie.2024.mkv")); err != nil {
		t.Fatalf("expected movie file moved to newDir before post-move reload decode error: %v", err)
	}
}

func TestMoveMovieRejectsNestedDestinationBeforeCreatingParents(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       h.rootDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeMovie),
		CreatedAt:  formatTimeUTC(h.now),
		UpdatedAt:  formatTimeUTC(h.now),
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Nested",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Nested Movie (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	oldFile := filepath.Join(oldDir, "Nested.Movie.2024.mkv")
	if err := os.WriteFile(oldFile, []byte("nested-bytes"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              992001,
		Title:               "Nested Movie",
		SortTitle:           "nested movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                oldDir,
		RootFolderPath:      h.rootDir,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	nestedParent := filepath.Join(oldDir, "sub")
	nestedDest := filepath.Join(nestedParent, "Moved")
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           992001,
		Title:            "Nested Movie",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   h.rootDir,
		Path:             nestedDest,
	}, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for nested move destination, got %d (%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(nestedParent); !os.IsNotExist(err) {
		t.Fatalf("expected nested parent %q NOT to be created, stat err=%v", nestedParent, err)
	}
	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != oldDir {
		t.Fatalf("movie path mutated on rejected nested move: got %q, want %q", gotMovie.Path, oldDir)
	}
}

func TestConcurrentMovieMovesSerializeAndRejectStaleSourcePath(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	rootA := filepath.Join(h.tempDir, "movies-dest-a")
	rootB := filepath.Join(h.tempDir, "movies-dest-b")
	for _, rf := range []string{h.rootDir, rootA, rootB} {
		if err := os.MkdirAll(rf, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rf, err)
		}
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Concurrent",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	oldDir := filepath.Join(h.rootDir, "Race Movie (2024)")
	if err := os.MkdirAll(oldDir, 0o750); err != nil {
		t.Fatalf("mkdir oldDir: %v", err)
	}
	relFile := "Race.Movie.2024.mkv"
	oldFile := filepath.Join(oldDir, relFile)
	if err := os.WriteFile(oldFile, []byte("race-video"), 0o640); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              994001,
		Title:               "Race Movie",
		SortTitle:           "race movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                oldDir,
		RootFolderPath:      h.rootDir,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	mfRow, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  relFile,
		Path:          oldFile,
		Size:          10,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	destA := filepath.Join(rootA, "Race Movie (2024)")
	destB := filepath.Join(rootB, "Race Movie (2024)")
	type moveOutcome struct {
		dest string
		err  error
	}
	baseMovie, err := h.srv.library.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie initial: %v", err)
	}
	start := make(chan struct{})
	outcomes := make(chan moveOutcome, 2)
	launch := func(root, dest string) {
		<-start
		updated := *baseMovie
		updated.RootFolderPath = root
		updated.Path = dest
		_, merr := h.srv.updateMovieWithOptionalMove(ctx, oldDir, updated, true)
		outcomes <- moveOutcome{dest: dest, err: merr}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); launch(rootA, destA) }()
	go func() { defer wg.Done(); launch(rootB, destB) }()
	close(start)
	wg.Wait()
	close(outcomes)

	var winnerDest, loserDest string
	var okCount, conflictCount int
	for out := range outcomes {
		if out.err == nil {
			okCount++
			winnerDest = out.dest
		} else {
			rec := httptest.NewRecorder()
			h.srv.writeMovieMutationError(rec, out.err, MovieResource{ID: movieRow.ID, Path: out.dest})
			if rec.Code != http.StatusConflict {
				t.Fatalf("expected 409 Conflict for losing move to %q, got %d (err=%v body=%s)", out.dest, rec.Code, out.err, rec.Body.String())
			}
			conflictCount++
			loserDest = out.dest
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected 1 success and 1 conflict, got ok=%d conflict=%d", okCount, conflictCount)
	}

	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != winnerDest {
		t.Fatalf("DB movie.path = %q, want winning dest %q", gotMovie.Path, winnerDest)
	}
	gotMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	wantWinFile := filepath.Join(winnerDest, relFile)
	if gotMF.Path != wantWinFile {
		t.Fatalf("DB movie_file.path = %q, want %q", gotMF.Path, wantWinFile)
	}
	if data, err := os.ReadFile(wantWinFile); err != nil || string(data) != "race-video" {
		t.Fatalf("winning file at %q mismatch: data=%q err=%v", wantWinFile, string(data), err)
	}
	if _, err := os.Stat(loserDest); !os.IsNotExist(err) {
		t.Fatalf("losing destination %q should not exist, stat err=%v", loserDest, err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("original source %q should no longer exist, stat err=%v", oldDir, err)
	}
}

func TestMovieEditorMoveDeduplicatesRepeatedMovieIDs(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	destRoot := filepath.Join(h.tempDir, "movies-dedup-dest")
	if err := os.MkdirAll(destRoot, 0o750); err != nil {
		t.Fatalf("mkdir destRoot: %v", err)
	}
	for _, rf := range []string{h.rootDir, destRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Dedup",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	makeMovie := func(tmdbID int64, title string) (int64, string) {
		dir := filepath.Join(h.rootDir, fmt.Sprintf("%s (2024)", title))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		fileName := title + ".mkv"
		filePath := filepath.Join(dir, fileName)
		if err := os.WriteFile(filePath, []byte(title), 0o640); err != nil {
			t.Fatalf("write %s: %v", filePath, err)
		}
		row, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID:              tmdbID,
			Title:               title,
			SortTitle:           strings.ToLower(title),
			Year:                2024,
			Status:              "released",
			MinimumAvailability: "released",
			Monitored:           1,
			QualityProfileID:    qp.ID,
			Path:                dir,
			RootFolderPath:      h.rootDir,
			OriginalLanguageID:  1,
			GenresJson:          "[]",
			RatingsJson:         "{}",
			ImagesJson:          "[]",
			AddedAt:             formatTimeUTC(h.now),
		})
		if err != nil {
			t.Fatalf("CreateMovie %s: %v", title, err)
		}
		qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
		if _, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
			MovieID:       row.ID,
			RelativePath:  fileName,
			Path:          filePath,
			Size:          int64(len(title)),
			DateAdded:     formatTimeUTC(h.now),
			QualityJson:   string(qJSON),
			LanguagesJson: `[{"id":1,"name":"English"}]`,
		}); err != nil {
			t.Fatalf("CreateMovieFile %s: %v", title, err)
		}
		return row.ID, filepath.Join(destRoot, fmt.Sprintf("%s (2024)", title))
	}

	id1, wantDir1 := makeMovie(995001, "Alpha")
	id2, wantDir2 := makeMovie(995002, "Beta")
	if id2 <= id1 {
		t.Fatalf("expected id2 (%d) > id1 (%d) to distinguish first-seen order from sorted ID order", id2, id1)
	}

	moveTrue := true
	rec := h.doRaw(t, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{
		MovieIDs:       []int64{id2, id1, id2, id1},
		RootFolderPath: &destRoot,
		MoveFiles:      &moveTrue,
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v3/movie/editor with duplicate IDs status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	var resp []MovieResource
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode editor response: %v", err)
	}
	if len(resp) != 2 {
		t.Fatalf("expected 2 deduplicated results, got %d", len(resp))
	}
	if resp[0].ID != id2 || resp[1].ID != id1 {
		t.Fatalf("expected first-seen deduplicated IDs [%d %d], got [%d %d]", id2, id1, resp[0].ID, resp[1].ID)
	}
	if resp[0].Path != wantDir2 || resp[1].Path != wantDir1 {
		t.Fatalf("unexpected moved paths: got [%q %q], want [%q %q]", resp[0].Path, resp[1].Path, wantDir2, wantDir1)
	}
	for _, f := range []string{filepath.Join(wantDir1, "Alpha.mkv"), filepath.Join(wantDir2, "Beta.mkv")} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("expected moved file %q: %v", f, err)
		}
	}
}

func TestMoveMovieAllowsAliasPathEditOfSameDirectory(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	aliasRoot := filepath.Join(h.tempDir, "movies-alias")
	if err := os.Symlink(h.rootDir, aliasRoot); err != nil {
		t.Fatalf("symlink aliasRoot: %v", err)
	}
	for _, rf := range []string{h.rootDir, aliasRoot} {
		if _, err := h.store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path:       rf,
			Accessible: 1,
			MediaType:  string(domain.MediaTypeMovie),
			CreatedAt:  formatTimeUTC(h.now),
			UpdatedAt:  formatTimeUTC(h.now),
		}); err != nil {
			t.Fatalf("CreateRootFolder %s: %v", rf, err)
		}
	}
	qp, err := h.store.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-Alias",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      `[{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	realDir := filepath.Join(h.rootDir, "Alias Movie (2024)")
	aliasDir := filepath.Join(aliasRoot, "Alias Movie (2024)")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatalf("mkdir realDir: %v", err)
	}
	relFile := "Alias.Movie.2024.mkv"
	if err := os.WriteFile(filepath.Join(realDir, relFile), []byte("alias-video"), 0o640); err != nil {
		t.Fatalf("write movie file: %v", err)
	}

	movieRow, err := h.store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              997001,
		Title:               "Alias Movie",
		SortTitle:           "alias movie",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                aliasDir,
		RootFolderPath:      aliasRoot,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	qJSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityBluray1080p})
	mfRow, err := h.store.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  relFile,
		Path:          filepath.Join(aliasDir, relFile),
		Size:          11,
		DateAdded:     formatTimeUTC(h.now),
		QualityJson:   string(qJSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Edit movie path from symlinked aliasRoot to canonical h.rootDir with moveFiles=true.
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/movie/%d?moveFiles=true", movieRow.ID), MovieResource{
		ID:               movieRow.ID,
		TMDBID:           997001,
		Title:            "Alias Movie",
		Year:             2024,
		QualityProfileID: qp.ID,
		Monitored:        true,
		RootFolderPath:   h.rootDir,
		Path:             realDir,
	}, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT alias->canonical with moveFiles=true status=%d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}

	gotMovie, err := h.store.ReadQueries().GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if gotMovie.Path != realDir || gotMovie.RootFolderPath != h.rootDir {
		t.Fatalf("movie path/root = %q / %q, want %q / %q", gotMovie.Path, gotMovie.RootFolderPath, realDir, h.rootDir)
	}
	gotMF, err := h.store.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	wantFilePath := filepath.Join(realDir, relFile)
	if gotMF.Path != wantFilePath {
		t.Fatalf("movie_file path = %q, want %q", gotMF.Path, wantFilePath)
	}
	if data, err := os.ReadFile(wantFilePath); err != nil || string(data) != "alias-video" {
		t.Fatalf("movie file damaged after alias edit: data=%q err=%v", string(data), err)
	}
}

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
