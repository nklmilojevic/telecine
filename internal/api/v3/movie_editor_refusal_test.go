package v3

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A bulk move that a later movie's recovery refusal would stop is refused
// before any movie moves.
func TestMovieEditorRefusesABulkMoveBeforeMovingWhenAnyMovieIsRefused(t *testing.T) {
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
	rootA, rootB := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	q := srv.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, r := range []string{rootA, rootB} {
		if err := os.MkdirAll(r, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: r, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var folders []string
	for i, title := range []string{"Arrival", "Sicario"} {
		folder := filepath.Join(rootA, title)
		if err := os.MkdirAll(folder, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, title+".mkv"), []byte("video"), 0o640); err != nil {
			t.Fatal(err)
		}
		m, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: int64(1000 + i), Title: title, Year: 2016,
			Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
			Path: folder, RootFolderPath: rootA, QualityProfileID: qp.ID, OriginalLanguageID: 1,
			GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids, folders = append(ids, m.ID), append(folders, folder)
	}
	// The second movie has an interrupted pre-journal move recovery has not resolved.
	if _, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: fmt.Sprintf("pending_movie_move:%d", ids[1]), ValueJson: "{}"}); err != nil {
		t.Fatal(err)
	}

	moveFiles := true
	resp := doJSON(t, srv, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{MovieIDs: ids, RootFolderPath: &rootB, MoveFiles: &moveFiles})
	if resp.Code != http.StatusBadRequest || !bytes.Contains(resp.Body.Bytes(), []byte(fmt.Sprintf("an interrupted move of movie %d is not yet recovered", ids[1]))) {
		t.Fatalf("bulk move = %d %s; want a 400 naming the second movie's interrupted move", resp.Code, resp.Body)
	}
	for i, id := range ids {
		m, err := srv.store.ReadQueries().GetMovie(ctx, id)
		if err != nil || m.Path != folders[i] {
			t.Fatalf("movie %d path = %q, %v; want it unmoved at %q", id, m.Path, err, folders[i])
		}
		if _, err := os.Stat(folders[i]); err != nil {
			t.Fatalf("folder %q: %v", folders[i], err)
		}
	}
}

// A root given as an unregistered symlink to the movie's own root names
// the folder it is in already: the edit moves nothing, so a recovery
// record that would refuse a move does not refuse it.
func TestMovieEditorAcceptsAnAliasOfTheCurrentRootWithAPendingRecoveryRecord(t *testing.T) {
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
	root := filepath.Join(dir, "movies")
	folder := filepath.Join(root, "Arrival")
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "Arrival.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "movies-alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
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
	m, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 1000, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: folder, RootFolderPath: root, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: fmt.Sprintf("pending_movie_move:%d", m.ID), ValueJson: "{}"}); err != nil {
		t.Fatal(err)
	}

	moveFiles := true
	resp := doJSON(t, srv, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{MovieIDs: []int64{m.ID}, RootFolderPath: &alias, MoveFiles: &moveFiles})
	if resp.Code >= 300 {
		t.Fatalf("edit naming an alias of the current root = %d %s; want it accepted", resp.Code, resp.Body)
	}
	if _, err := os.Stat(filepath.Join(folder, "Arrival.mkv")); err != nil {
		t.Fatalf("video after the edit: %v", err)
	}
}

// A bulk move whose later movie's destination is another folder already
// is refused before any movie moves.
func TestMovieEditorRefusesABulkMoveBeforeMovingWhenALaterDestinationIsTaken(t *testing.T) {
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
	rootA, rootB := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	q := srv.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, r := range []string{rootA, rootB} {
		if err := os.MkdirAll(r, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: r, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var folders []string
	for i, title := range []string{"Arrival", "Sicario"} {
		folder := filepath.Join(rootA, title)
		if err := os.MkdirAll(folder, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, title+".mkv"), []byte("video"), 0o640); err != nil {
			t.Fatal(err)
		}
		m, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: int64(1000 + i), Title: title, Year: 2016,
			Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
			Path: folder, RootFolderPath: rootA, QualityProfileID: qp.ID, OriginalLanguageID: 1,
			GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids, folders = append(ids, m.ID), append(folders, folder)
	}
	// Another folder is at the second movie's destination already.
	if err := os.MkdirAll(filepath.Join(rootB, "Sicario"), 0o750); err != nil {
		t.Fatal(err)
	}

	moveFiles := true
	resp := doJSON(t, srv, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{MovieIDs: ids, RootFolderPath: &rootB, MoveFiles: &moveFiles})
	if resp.Code != http.StatusBadRequest || !bytes.Contains(resp.Body.Bytes(), []byte("already exists")) {
		t.Fatalf("bulk move = %d %s; want a refusal naming the taken destination", resp.Code, resp.Body)
	}
	for i, id := range ids {
		m, err := srv.store.ReadQueries().GetMovie(ctx, id)
		if err != nil || m.Path != folders[i] {
			t.Fatalf("movie %d path = %q, %v; want it unmoved at %q", id, m.Path, err, folders[i])
		}
		if _, err := os.Stat(filepath.Join(folders[i], filepath.Base(folders[i])+".mkv")); err != nil {
			t.Fatalf("video of movie %d: %v", id, err)
		}
	}
}

// Two movies whose folders share a name in different roots move to the
// same folder of the new root: the batch is refused before either moves.
func TestMovieEditorRefusesABulkMoveOfTwoMoviesToOneFolder(t *testing.T) {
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
	rootA, rootB, rootC := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")
	q := srv.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, r := range []string{rootA, rootB, rootC} {
		if err := os.MkdirAll(r, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: r, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var folders []string
	for i, root := range []string{rootA, rootB} {
		folder := filepath.Join(root, "Dune")
		if err := os.MkdirAll(folder, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "Dune.mkv"), []byte(fmt.Sprintf("video %d", i)), 0o640); err != nil {
			t.Fatal(err)
		}
		m, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: int64(2000 + i), Title: "Dune", Year: int64(1984 + 37*i),
			Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
			Path: folder, RootFolderPath: root, QualityProfileID: qp.ID, OriginalLanguageID: 1,
			GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids, folders = append(ids, m.ID), append(folders, folder)
	}

	moveFiles := true
	resp := doJSON(t, srv, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{MovieIDs: ids, RootFolderPath: &rootC, MoveFiles: &moveFiles})
	if resp.Code != http.StatusBadRequest || !bytes.Contains(resp.Body.Bytes(), []byte("would both move to")) {
		t.Fatalf("bulk move = %d %s; want the shared destination refused", resp.Code, resp.Body)
	}
	for i, id := range ids {
		m, err := srv.store.ReadQueries().GetMovie(ctx, id)
		if err != nil || m.Path != folders[i] {
			t.Fatalf("movie %d path = %q, %v; want it unmoved at %q", id, m.Path, err, folders[i])
		}
		if got, err := os.ReadFile(filepath.Join(folders[i], "Dune.mkv")); err != nil || string(got) != fmt.Sprintf("video %d", i) {
			t.Fatalf("video of movie %d = %q, %v", id, got, err)
		}
	}
	if entries, err := os.ReadDir(rootC); err != nil || len(entries) != 0 {
		t.Fatalf("new root holds %v, %v; want nothing", entries, err)
	}
}

// Two folders whose names differ only by case move to one new root: they
// are one folder there only where its filesystem folds case. Where it
// does, the batch is refused before either moves; where it does not, both
// move. Each host runs the branch of its own filesystem (macOS folds,
// Linux CI does not); the rules themselves are tested apart from the host
// in the library.
func TestMovieEditorMovesCaseDistinctFoldersOnlyWhereTheRootTellsThemApart(t *testing.T) {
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
	rootA, rootB, rootC := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")
	q := srv.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, r := range []string{rootA, rootB, rootC} {
		if err := os.MkdirAll(r, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: r, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	upper, statErr := os.Stat(filepath.Join(dir, "C"))
	lower, _ := os.Stat(rootC)
	folds := statErr == nil && os.SameFile(upper, lower)
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var folders []string
	for i, name := range []string{"Dune", "dune"} {
		root := []string{rootA, rootB}[i]
		folder := filepath.Join(root, name)
		if err := os.MkdirAll(folder, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "Dune.mkv"), []byte(fmt.Sprintf("video %d", i)), 0o640); err != nil {
			t.Fatal(err)
		}
		m, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: int64(3000 + i), Title: "Dune", Year: int64(1984 + 37*i),
			Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
			Path: folder, RootFolderPath: root, QualityProfileID: qp.ID, OriginalLanguageID: 1,
			GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids, folders = append(ids, m.ID), append(folders, folder)
	}

	moveFiles := true
	resp := doJSON(t, srv, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{MovieIDs: ids, RootFolderPath: &rootC, MoveFiles: &moveFiles})
	if !folds {
		if resp.Code >= 300 {
			t.Fatalf("bulk move on a case-sensitive root = %d %s; want both moved", resp.Code, resp.Body)
		}
		for i, name := range []string{"Dune", "dune"} {
			if got, err := os.ReadFile(filepath.Join(rootC, name, "Dune.mkv")); err != nil || string(got) != fmt.Sprintf("video %d", i) {
				t.Fatalf("moved video of %s = %q, %v", name, got, err)
			}
		}
		return
	}
	if resp.Code != http.StatusBadRequest || !bytes.Contains(resp.Body.Bytes(), []byte("would both move to")) {
		t.Fatalf("bulk move on a case-folding root = %d %s; want the shared destination refused", resp.Code, resp.Body)
	}
	for i, id := range ids {
		m, err := srv.store.ReadQueries().GetMovie(ctx, id)
		if err != nil || m.Path != folders[i] {
			t.Fatalf("movie %d path = %q, %v; want it unmoved at %q", id, m.Path, err, folders[i])
		}
		if got, err := os.ReadFile(filepath.Join(folders[i], "Dune.mkv")); err != nil || string(got) != fmt.Sprintf("video %d", i) {
			t.Fatalf("video of movie %d = %q, %v; want it in place", id, got, err)
		}
	}
}

// Straße and STRASSE are one name under full case folding, which ext4
// casefolding uses. Where the new root folds case the batch moving both
// is refused before either moves; where it does not, both move.
func TestMovieEditorRefusesSharpSAndItsExpansionWhereTheRootFoldsCase(t *testing.T) {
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
	rootA, rootB, rootC := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")
	q := srv.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, r := range []string{rootA, rootB, rootC} {
		if err := os.MkdirAll(r, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: r, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	upper, statErr := os.Stat(filepath.Join(dir, "C"))
	lower, _ := os.Stat(rootC)
	folds := statErr == nil && os.SameFile(upper, lower)
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"Stra\u00dfe", "STRASSE"}
	var ids []int64
	var folders []string
	for i, name := range names {
		root := []string{rootA, rootB}[i]
		folder := filepath.Join(root, name)
		if err := os.MkdirAll(folder, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "Strasse.mkv"), []byte(fmt.Sprintf("video %d", i)), 0o640); err != nil {
			t.Fatal(err)
		}
		m, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
			TmdbID: int64(4000 + i), Title: "Strasse", Year: int64(1990 + i),
			Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
			Path: folder, RootFolderPath: root, QualityProfileID: qp.ID, OriginalLanguageID: 1,
			GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids, folders = append(ids, m.ID), append(folders, folder)
	}

	moveFiles := true
	resp := doJSON(t, srv, http.MethodPut, "/api/v3/movie/editor", MovieEditorResource{MovieIDs: ids, RootFolderPath: &rootC, MoveFiles: &moveFiles})
	if !folds {
		if resp.Code >= 300 {
			t.Fatalf("bulk move on a case-sensitive root = %d %s; want both moved", resp.Code, resp.Body)
		}
		for i, name := range names {
			if got, err := os.ReadFile(filepath.Join(rootC, name, "Strasse.mkv")); err != nil || string(got) != fmt.Sprintf("video %d", i) {
				t.Fatalf("moved video of %s = %q, %v", name, got, err)
			}
		}
		return
	}
	if resp.Code != http.StatusBadRequest || !bytes.Contains(resp.Body.Bytes(), []byte("would both move to")) {
		t.Fatalf("bulk move on a case-folding root = %d %s; want the shared destination refused", resp.Code, resp.Body)
	}
	for i, id := range ids {
		m, err := srv.store.ReadQueries().GetMovie(ctx, id)
		if err != nil || m.Path != folders[i] {
			t.Fatalf("movie %d path = %q, %v; want it unmoved at %q", id, m.Path, err, folders[i])
		}
		if got, err := os.ReadFile(filepath.Join(folders[i], "Strasse.mkv")); err != nil || string(got) != fmt.Sprintf("video %d", i) {
			t.Fatalf("video of movie %d = %q, %v; want it in place", id, got, err)
		}
	}
	if entries, err := os.ReadDir(rootC); err != nil || len(entries) != 0 {
		t.Fatalf("new root holds %v, %v; want nothing", entries, err)
	}
}
