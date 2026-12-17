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
	if resp.Code < 400 {
		t.Fatalf("bulk move = %d %s; want it refused", resp.Code, resp.Body)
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
