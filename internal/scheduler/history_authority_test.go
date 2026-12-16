package scheduler_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// History is not a download's authority (Phase 5): an item no job tracks
// is placed by its client's category and title. A history row that names a
// movie under the same download ID does not make a TV-category item a movie.
func TestHistoryDoesNotDecideAnUntrackedDownloadsMediaType(t *testing.T) {
	f := newMovieGuardFixture(t, domain.DownloadClientKindQBittorrent)
	ctx := context.Background()
	if _, err := f.st.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
		MovieID: sql.NullInt64{Int64: f.movie.ID, Valid: true}, SourceTitle: "Dune.2021.1080p.BluRay.x264-GRP",
		QualityJson: "{}", EventType: string(domain.HistoryEventGrabbed), DownloadID: guardID,
		DataJson: fmt.Sprintf(`{"downloadClientId":"%d"}`, f.cfgID), Date: "2026-12-15T09:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	item := guardItem(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), download.ItemStatusDownloading)
	item.Category = "tv"
	f.client.setItems(item)
	if _, err := f.svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	var mediaType string
	if err := f.st.ReaderDB().QueryRowContext(ctx, `SELECT media_type FROM download_jobs`).Scan(&mediaType); err != nil {
		t.Fatal(err)
	}
	if mediaType != string(domain.MediaTypeSeries) {
		t.Fatalf("the TV-category download is tracked as %s, from history", mediaType)
	}
}
