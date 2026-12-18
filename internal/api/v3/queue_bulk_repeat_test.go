package v3

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A bulk removal that names a queue item more than once tries it once:
// a refused item is reported once however often the batch repeats it.
func TestABulkQueueRemovalTriesARepeatedItemOnce(t *testing.T) {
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
	res, err := h.store.WriterDB().ExecContext(ctx, `INSERT INTO download_clients (kind, name, settings_json) VALUES (?, 'blackhole', ?)`, string(domain.DownloadClientKindBlackhole), string(blackhole))
	if err != nil {
		t.Fatal(err)
	}
	clientID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs (client_id, download_id, client_download_id, generation, origin, media_type, movie_id, state, added_at, created_at, updated_at)
		VALUES (?, 'ARRIVAL.A', 'ARRIVAL.A', '', 'grab', 'movie', ?, 'downloading', ?, ?, ?)`, clientID, movie.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	stub := &stubDownloadClient{items: []download.DownloadItem{{DownloadID: "ARRIVAL.A", Title: "ARRIVAL.A", Status: download.ItemStatusDownloading}}}
	h.mu.Lock()
	h.dlClients[clientID] = stub
	h.mu.Unlock()
	id := scheduler.QueueItemID(clientID, "ARRIVAL.A")

	stub.mu.Lock()
	before := stub.listings
	stub.mu.Unlock()
	rec := h.doRaw(t, http.MethodDelete, "/api/v3/queue/bulk?removeFromClient=true", BulkDeleteRequest{IDs: []int64{id, id, id}}, true)
	stub.mu.Lock()
	listed := stub.listings - before
	stub.mu.Unlock()
	if listed != 1 {
		t.Fatalf("the bulk removal listed the client %d times, want one attempt", listed)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("bulk delete: %d %s, want a conflict", rec.Code, rec.Body.String())
	}
	if n := strings.Count(rec.Body.String(), fmt.Sprintf("queue item %d", id)); n != 1 {
		t.Fatalf("the conflict %s names queue item %d %d times, want once", rec.Body.String(), id, n)
	}
}
