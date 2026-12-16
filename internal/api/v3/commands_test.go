package v3

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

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
