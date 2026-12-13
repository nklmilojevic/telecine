package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestHistoryRecordsByDownloadIDUsesNormalizedIndex(t *testing.T) {
	st := openInternalTestStore(t)
	rows, err := st.ReaderDB().Query(`EXPLAIN QUERY PLAN `+historyRecordsByDownloadIDSQL, "NZB42")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(plan) != 1 || !strings.Contains(plan[0], "SEARCH history USING INDEX idx_history_normalized_download_id") {
		t.Fatalf("normalized, ordered lookup should use the dedicated index: %v", plan)
	}
}

func TestScopeHistoryRecordsForClientRequiresFailureOwnership(t *testing.T) {
	svc, err := NewService(ServiceConfig{Store: openInternalTestStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	anonymousFailure := historyRecord{HistoryEvent: domain.HistoryEvent{EventType: domain.HistoryEventFailed}}
	ownGrab := historyRecord{HistoryEvent: domain.HistoryEvent{EventType: domain.HistoryEventGrabbed, Data: map[string]string{"downloadClientId": "1"}}}
	otherGrab := historyRecord{HistoryEvent: domain.HistoryEvent{EventType: domain.HistoryEventGrabbed, Data: map[string]string{"downloadClientId": "2"}}}
	for _, tc := range []struct {
		name   string
		grabs  []historyRecord
		failed bool
	}{
		{name: "no ownership"},
		{name: "one owner", grabs: []historyRecord{ownGrab}, failed: true},
		{name: "ambiguous ownership", grabs: []historyRecord{ownGrab, otherGrab}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := append([]historyRecord{anonymousFailure}, tc.grabs...)
			got, err := svc.scopeHistoryRecordsForClient(context.Background(), 1, "first", "42", records)
			if err != nil {
				t.Fatal(err)
			}
			if gotFailed := len(got) > 0 && got[0].EventType == domain.HistoryEventFailed; gotFailed != tc.failed {
				t.Fatalf("scoped failures = %v, want %v, records: %+v", gotFailed, tc.failed, got)
			}
		})
	}
}

func TestMovieCompletionAndPendingRemovalCommitTogether(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	const clientID, movieID, downloadID = 1, 2, "download"
	now := time.Now()
	key := downloadCompletionKey{clientID: clientID, downloadID: downloadID, mediaType: domain.MediaTypeMovie, mediaID: movieID, itemTimestamp: now.Add(-time.Minute)}
	if err := svc.markMovieDownloadImportPending(ctx, key, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `CREATE TRIGGER block_pending_delete BEFORE DELETE ON metadata_cache
WHEN OLD.cache_key LIKE 'movie:download_import_pending:%'
BEGIN SELECT RAISE(ABORT, 'injected pending deletion failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.persistDownloadCompletion(ctx, key, now); err == nil || !strings.Contains(err.Error(), "injected pending deletion failure") {
		t.Fatalf("mark complete = %v, want injected delete error", err)
	}
	assertMarkerState := func(completed bool) {
		t.Helper()
		for key, want := range map[string]bool{
			downloadCompletionCacheKey(movieDownloadPendingCachePrefix, clientID, downloadID):  !completed,
			downloadCompletionCacheKey(movieDownloadCompleteCachePrefix, clientID, downloadID): completed,
		} {
			if exists, err := svc.hasMetadataCacheKey(ctx, key); err != nil || exists != want {
				t.Fatalf("marker %q exists = %v, %v; want %v", key, exists, err, want)
			}
		}
	}
	assertMarkerState(false)
	if _, err := st.WriterDB().ExecContext(ctx, `DROP TRIGGER block_pending_delete`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.persistDownloadCompletion(ctx, key, now); err != nil {
		t.Fatal(err)
	}
	assertMarkerState(true)
}

func TestAPendingMovieImportBindsOnlyTheSameClientJob(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	key := downloadCompletionKey{clientID: 1, downloadID: "download", mediaType: domain.MediaTypeMovie, mediaID: 2, itemTimestamp: now.Add(-time.Minute)}
	if err := svc.markMovieDownloadImportPending(ctx, key, now); err != nil {
		t.Fatal(err)
	}
	reused := key
	reused.itemTimestamp = now
	otherMovie := key
	otherMovie.mediaID = 3
	for name, tc := range map[string]struct {
		key  downloadCompletionKey
		want bool
	}{
		"same job":           {key, true},
		"reused download id": {reused, false},
		"another movie":      {otherMovie, false},
		"no item timestamp":  {downloadCompletionKey{clientID: 1, downloadID: "download", mediaType: domain.MediaTypeMovie, mediaID: 2}, false},
	} {
		if got := svc.movieJobImportPending(ctx, tc.key); got != tc.want {
			t.Errorf("%s: pending = %v, want %v", name, got, tc.want)
		}
	}
}
