package v3

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Imported downloads Telecine never removes because their client gives no
// generation are counted in a health warning, on clients that otherwise
// remove completed downloads (decision 8 of the Phase 5 design).
func TestHealthCountsDownloadsKeptForAnUnknownGeneration(t *testing.T) {
	srv, _ := newTestServer(t)
	ctx := context.Background()
	health := func() []HealthResource {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v3/health", nil)
		req.Header.Set("X-Api-Key", srv.cfg.APIKey)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("health: %d %s", rec.Code, rec.Body)
		}
		var out []HealthResource
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	kept := func(checks []HealthResource) *HealthResource {
		for i := range checks {
			if checks[i].Source == "DownloadClientRemovalCheck" {
				return &checks[i]
			}
		}
		return nil
	}
	if c := kept(health()); c != nil {
		t.Fatalf("a warning with nothing kept: %+v", c)
	}
	if _, err := srv.store.WriterDB().ExecContext(ctx, `
		INSERT INTO download_clients (id, kind, name, remove_completed_downloads) VALUES (1, 'blackhole', 'drop', 1);
		INSERT INTO download_jobs (client_id, download_id, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (1, 'A', 'external', 'movie', 7, 'imported', '', '', ''), (1, 'B', 'grab', 'movie', 7, 'imported', '', '', '')`); err != nil {
		t.Fatal(err)
	}
	c := kept(health())
	if c == nil || c.Type != "warning" || !strings.HasPrefix(c.Message, "2 imported downloads") {
		t.Fatalf("health check %+v, want a warning counting 2 downloads", c)
	}
}

// A disabled client is never listed, so its stored imported jobs are not
// downloads known to be in it and are not counted.
func TestHealthDoesNotCountKeptDownloadsOfADisabledClient(t *testing.T) {
	srv, _ := newTestServer(t)
	if _, err := srv.store.WriterDB().ExecContext(context.Background(), `
		INSERT INTO download_clients (id, kind, name, enabled, remove_completed_downloads) VALUES (1, 'blackhole', 'drop', 0, 1);
		INSERT INTO download_jobs (client_id, download_id, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (1, 'A', 'external', 'movie', 7, 'imported', '', '', '')`); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v3/health", nil)
	req.Header.Set("X-Api-Key", srv.cfg.APIKey)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var checks []HealthResource
	if err := json.Unmarshal(rec.Body.Bytes(), &checks); err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		if c.Source == "DownloadClientRemovalCheck" {
			t.Fatalf("a disabled client's stored jobs were counted: %+v", c)
		}
	}
}
