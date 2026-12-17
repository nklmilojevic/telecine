package v3

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A bulk removal carries on past an item a blackhole watching the library
// refuses: the other items are removed, and the conflict names each
// refused queue item.
func TestABulkQueueRemovalRemovesWhatItCanAndNamesWhatWasRefused(t *testing.T) {
	h := newAPITestHarness(t)
	ctx := context.Background()
	q := h.store.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "Bulk", ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := q.CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: h.rootDir + "/Arrival (2016)", RootFolderPath: h.rootDir, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	blackhole, err := json.Marshal(domain.BlackholeSettings{Folder: h.rootDir, WatchFolder: h.rootDir, Protocol: domain.ProtocolTorrent})
	if err != nil {
		t.Fatal(err)
	}
	clients := []struct {
		kind     domain.DownloadClientKind
		settings string
		ids      []string
	}{
		{domain.DownloadClientKindBlackhole, string(blackhole), []string{"ARRIVAL.A", "ARRIVAL.B"}},
		{domain.DownloadClientKindQBittorrent, "{}", []string{"ARRIVAL.C"}},
	}
	var queueIDs []int64
	stubs := map[int64]*stubDownloadClient{}
	for i, c := range clients {
		res, err := h.store.WriterDB().ExecContext(ctx, `INSERT INTO download_clients (kind, name, settings_json) VALUES (?, ?, ?)`, string(c.kind), fmt.Sprintf("client-%d", i), c.settings)
		if err != nil {
			t.Fatal(err)
		}
		clientID, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		stub := &stubDownloadClient{}
		for _, id := range c.ids {
			if _, err := h.store.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs (client_id, download_id, client_download_id, generation, origin, media_type, movie_id, state, added_at, created_at, updated_at)
				VALUES (?, ?, ?, '', 'grab', 'movie', ?, 'downloading', ?, ?, ?)`, clientID, id, id, movie.ID, now, now, now); err != nil {
				t.Fatal(err)
			}
			stub.items = append(stub.items, download.DownloadItem{DownloadID: id, Title: id, Status: download.ItemStatusDownloading})
			queueIDs = append(queueIDs, scheduler.QueueItemID(clientID, id))
		}
		h.mu.Lock()
		h.dlClients[clientID] = stub
		h.mu.Unlock()
		stubs[clientID] = stub
	}

	rec := h.doRaw(t, http.MethodDelete, "/api/v3/queue/bulk?removeFromClient=true", BulkDeleteRequest{IDs: queueIDs}, true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("bulk delete: %d %s, want a conflict", rec.Code, rec.Body.String())
	}
	for _, id := range queueIDs[:2] {
		if !strings.Contains(rec.Body.String(), fmt.Sprintf("queue item %d", id)) {
			t.Errorf("the conflict %s does not name refused queue item %d", rec.Body.String(), id)
		}
	}
	if strings.Contains(rec.Body.String(), fmt.Sprintf("queue item %d", queueIDs[2])) {
		t.Errorf("the conflict %s names the removed queue item %d", rec.Body.String(), queueIDs[2])
	}
	var removed [][]string
	for clientID, stub := range stubs {
		stub.mu.Lock()
		removed = append(removed, append([]string{fmt.Sprint(clientID)}, stub.removed...))
		stub.mu.Unlock()
	}
	slices.SortFunc(removed, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
	if len(removed) != 2 || len(removed[0]) != 1 || !slices.Equal(removed[1][1:], []string{"ARRIVAL.C"}) {
		t.Fatalf("removals by client %v: want none from the blackhole and ARRIVAL.C from qBittorrent", removed)
	}
}
