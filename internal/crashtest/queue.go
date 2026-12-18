package crashtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	"github.com/nklmilojevic/telecine/internal/api/sonarrqueue"
	v3 "github.com/nklmilojevic/telecine/internal/api/v3"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// QueueSnapshot is the download queue as serving shows it, without the
// fields only a live client poll can fill: what a restart must reproduce.
// Movies are the Radarr /api/v3/queue records, TV the Sonarr ones, both
// rendered by the serving handlers. A Sonarr record names one episode, so
// TVEpisodes holds, for each TV item, every episode the scheduler tracks.
type QueueSnapshot struct {
	Movies     []map[string]any
	TV         []map[string]any
	TVEpisodes []map[string]any
}

// liveQueueFields are filled from the client's progress report; the Radarr
// and Sonarr queues name them alike.
var liveQueueFields = []string{"sizeleft", "timeleft", "estimatedCompletionTime", "clientStatus", "clientStatusDetail"}

const snapshotAPIKey = "crashtest-queue-snapshot"

// QueueSnapshot reads the queue that svc, serving st, shows now, without
// the fields the client's progress fills. Taking it polls no client, so it
// changes nothing it measures.
func (w *World) QueueSnapshot(ctx context.Context, st *store.Store, svc *scheduler.Service) (QueueSnapshot, error) {
	return w.queueSnapshot(ctx, st, svc, liveQueueFields)
}

// LiveQueueSnapshot is QueueSnapshot with the progress fields.
func (w *World) LiveQueueSnapshot(ctx context.Context, st *store.Store, svc *scheduler.Service) (QueueSnapshot, error) {
	return w.queueSnapshot(ctx, st, svc, nil)
}

func (w *World) queueSnapshot(ctx context.Context, st *store.Store, svc *scheduler.Service, drop []string) (QueueSnapshot, error) {
	cfg := config.Default()
	cfg.APIKey = snapshotAPIKey
	radarr, err := v3.NewServer(v3.ServerConfig{Config: &cfg, Store: st, Service: svc, Now: w.clock})
	if err != nil {
		return QueueSnapshot{}, err
	}
	movies, err := radarr.QueueRecords(ctx)
	if err != nil {
		return QueueSnapshot{}, fmt.Errorf("movie queue: %w", err)
	}
	movieRecords, err := asRecords(movies)
	if err != nil {
		return QueueSnapshot{}, err
	}
	tv, err := sonarr.NewServer(sonarr.ServerConfig{
		Config: &cfg, APIKey: snapshotAPIKey, Store: st, Now: w.clock,
		CommandExecutor: tvQueueOnly{svc: svc, w: w},
	})
	if err != nil {
		return QueueSnapshot{}, err
	}
	// The Sonarr handler caps a page at 1,000 records; wholePage refuses a
	// larger queue rather than snapshot part of it.
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v3/queue?includeUnknownSeriesItems=true&page=1&pageSize=1000", nil)
	req.Header.Set("X-Api-Key", snapshotAPIKey)
	rec := httptest.NewRecorder()
	tv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return QueueSnapshot{}, fmt.Errorf("GET sonarr /api/v3/queue: status %d: %s", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	tvRecords, err := wholePage(rec.Body.Bytes())
	if err != nil {
		return QueueSnapshot{}, fmt.Errorf("sonarr queue: %w", err)
	}
	type tvEpisodes struct {
		QueueID    int64            `json:"id"`
		MediaType  domain.MediaType `json:"mediaType"`
		EpisodeIDs []int64          `json:"episodeIds"`
	}
	var items []tvEpisodes
	for _, item := range svc.ListTVQueue() {
		items = append(items, tvEpisodes{QueueID: item.QueueID, MediaType: item.MediaType, EpisodeIDs: item.EpisodeIDs})
	}
	episodes, err := asRecords(items)
	if err != nil {
		return QueueSnapshot{}, err
	}
	return QueueSnapshot{Movies: without(movieRecords, drop), TV: without(tvRecords, drop), TVEpisodes: without(episodes, nil)}, nil
}

// tvQueueOnly serves the Sonarr queue from svc through the serving mapping,
// with the world's clock and without polling the clients. Nothing else of
// the executor is used.
type tvQueueOnly struct {
	sonarr.TVCommandExecutor
	svc *scheduler.Service
	w   *World
}

func (q tvQueueOnly) ListQueue(context.Context) ([]sonarr.QueueEntry, error) {
	return sonarrqueue.Entries(q.svc.ListTVQueue(), q.w.clock()), nil
}

// asRecords is v as JSON objects.
func asRecords(v any) ([]map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// wholePage decodes a paged queue response, refusing one that does not hold
// every record: a snapshot of part of the queue is not the queue.
func wholePage(body []byte) ([]map[string]any, error) {
	var page struct {
		TotalRecords *int             `json:"totalRecords"`
		Records      []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if page.TotalRecords == nil {
		return nil, fmt.Errorf("response has no totalRecords")
	}
	if page.Records == nil {
		// The handler sends an array even for an empty queue.
		return nil, fmt.Errorf("response has no records array")
	}
	if *page.TotalRecords != len(page.Records) {
		return nil, fmt.Errorf("page holds %d of %d records", len(page.Records), *page.TotalRecords)
	}
	return page.Records, nil
}

// without drops the fields of each record and orders the records by id.
func without(records []map[string]any, fields []string) []map[string]any {
	for _, r := range records {
		for _, k := range fields {
			delete(r, k)
		}
	}
	slices.SortFunc(records, func(a, b map[string]any) int {
		return strings.Compare(fmt.Sprint(a["id"]), fmt.Sprint(b["id"]))
	})
	if records == nil {
		records = []map[string]any{}
	}
	return records
}
