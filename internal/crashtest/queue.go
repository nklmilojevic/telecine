package crashtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"

	v3 "github.com/nklmilojevic/telecine/internal/api/v3"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// QueueSnapshot is the download queue as serving shows it, without the
// fields only a live client poll can fill: what a restart must reproduce.
// Movies are the Radarr /api/v3/queue records; TV is the scheduler's TV
// queue, which the Sonarr adapter renders field for field.
type QueueSnapshot struct {
	Movies []map[string]any
	TV     []map[string]any
}

// liveQueueFields are filled from the client's progress report.
var liveQueueFields = []string{"sizeleft", "sizeLeft", "timeleft", "timeLeft", "estimatedCompletionTime", "clientStatus", "clientStatusDetail", "updatedAt"}

const snapshotAPIKey = "crashtest-queue-snapshot"

// QueueSnapshot reads the queue that svc, serving st, shows now.
func (w *World) QueueSnapshot(ctx context.Context, st *store.Store, svc *scheduler.Service) (QueueSnapshot, error) {
	cfg := config.Default()
	cfg.APIKey = snapshotAPIKey
	srv, err := v3.NewServer(v3.ServerConfig{Config: &cfg, Store: st, Service: svc, Now: w.clock})
	if err != nil {
		return QueueSnapshot{}, err
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v3/queue?includeUnknownMovieItems=true&page=1&pageSize=1000", nil)
	req.Header.Set("X-Api-Key", snapshotAPIKey)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return QueueSnapshot{}, fmt.Errorf("GET /api/v3/queue: status %d: %s", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	var page struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		return QueueSnapshot{}, fmt.Errorf("decode queue: %w", err)
	}
	tv, err := json.Marshal(svc.ListTVQueue())
	if err != nil {
		return QueueSnapshot{}, err
	}
	var tvRecords []map[string]any
	if err := json.Unmarshal(tv, &tvRecords); err != nil {
		return QueueSnapshot{}, err
	}
	return QueueSnapshot{Movies: withoutLiveFields(page.Records, "id"), TV: withoutLiveFields(tvRecords, "queueId")}, nil
}

// withoutLiveFields drops the live fields of each record and orders the
// records by idKey.
func withoutLiveFields(records []map[string]any, idKey string) []map[string]any {
	for _, r := range records {
		for _, k := range liveQueueFields {
			delete(r, k)
		}
	}
	slices.SortFunc(records, func(a, b map[string]any) int {
		return strings.Compare(fmt.Sprint(a[idKey]), fmt.Sprint(b[idKey]))
	})
	if records == nil {
		records = []map[string]any{}
	}
	return records
}
