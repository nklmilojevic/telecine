package v3

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
)

// The command list holds every queued or running command, however many
// newer ones finished, so a caller polling it can tell when nothing is
// left to run.
func TestCommandListHoldsAnOldActiveCommandBehindNewerFinishedOnes(t *testing.T) {
	h := newAPITestHarness(t)
	db := h.store.WriterDB()
	res, err := db.Exec(`INSERT INTO commands (name, status, queued_at) VALUES ('RefreshMovie', 'started', '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	activeID, _ := res.LastInsertId()
	for i := range 100 {
		if _, err := db.Exec(`INSERT INTO commands (name, status, queued_at, ended_at) VALUES ('RssSync', 'completed', ?, ?)`,
			fmt.Sprintf("2026-01-02T00:%02d:00Z", i%60), "2026-01-02T01:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	rec := h.doRaw(t, http.MethodGet, "/api/v3/command", nil, true)
	var cmds []struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &cmds) != nil {
		t.Fatalf("GET /api/v3/command = %d %s", rec.Code, rec.Body)
	}
	for _, c := range cmds {
		if c.ID == activeID {
			return
		}
	}
	t.Fatalf("command list of %d holds no command %d, which is still running", len(cmds), activeID)
}

// A poller reads the status of each command, so old queued and started
// commands come back with their status, not just their ids.
func TestCommandListKeepsTheStatusOfOldQueuedAndStartedCommands(t *testing.T) {
	h := newAPITestHarness(t)
	db := h.store.WriterDB()
	want := map[int64]string{}
	for _, status := range []string{"queued", "started"} {
		res, err := db.Exec(`INSERT INTO commands (name, status, queued_at) VALUES ('RefreshMovie', ?, '2026-01-01T00:00:00Z')`, status)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		want[id] = status
	}
	for i := range 100 {
		if _, err := db.Exec(`INSERT INTO commands (name, status, queued_at, ended_at) VALUES ('RssSync', 'completed', ?, ?)`,
			fmt.Sprintf("2026-01-02T00:%02d:00Z", i%60), "2026-01-02T01:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	rec := h.doRaw(t, http.MethodGet, "/api/v3/command", nil, true)
	var cmds []struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &cmds) != nil {
		t.Fatalf("GET /api/v3/command = %d %s", rec.Code, rec.Body)
	}
	got := map[int64]string{}
	for _, c := range cmds {
		if _, ok := want[c.ID]; ok {
			got[c.ID] = c.Status
		}
	}
	for id, status := range want {
		if got[id] != status {
			t.Fatalf("command %d in the list has status %q; want %q", id, got[id], status)
		}
	}
}

// The active commands supplement the recent page and do not replace it:
// the list holds the newest 100 commands, a recent active one among them,
// and the old active ones below that page, each once, newest first, with
// its status.
func TestCommandListHoldsTheRecentPageAndEachOldActiveCommandOnce(t *testing.T) {
	h := newAPITestHarness(t)
	db := h.store.WriterDB()
	insert := func(status, queuedAt string) int64 {
		t.Helper()
		res, err := db.Exec(`INSERT INTO commands (name, status, queued_at) VALUES ('RefreshMovie', ?, ?)`, status, queuedAt)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	status := map[int64]string{}
	var ids []int64
	for _, s := range []string{"queued", "started"} {
		id := insert(s, "2026-01-01T00:00:00Z")
		status[id] = s
		ids = append(ids, id)
	}
	for i := range 100 {
		id := insert("completed", fmt.Sprintf("2026-01-02T00:%02d:00Z", i%60))
		status[id] = "completed"
		ids = append(ids, id)
	}
	recent := insert("queued", "2026-01-03T00:00:00Z")
	status[recent] = "queued"
	ids = append(ids, recent)

	want := slices.Clone(ids[len(ids)-100:])
	slices.Reverse(want)
	want = append(want, ids[1], ids[0])

	rec := h.doRaw(t, http.MethodGet, "/api/v3/command", nil, true)
	var cmds []struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &cmds) != nil {
		t.Fatalf("GET /api/v3/command = %d %s", rec.Code, rec.Body)
	}
	got := make([]int64, 0, len(cmds))
	for _, c := range cmds {
		got = append(got, c.ID)
		if c.Status != status[c.ID] {
			t.Fatalf("command %d in the list has status %q; want %q", c.ID, c.Status, status[c.ID])
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("command list ids = %v; want %v", got, want)
	}
}
