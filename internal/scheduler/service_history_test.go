package scheduler

import (
	"context"
	"strings"
	"testing"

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
