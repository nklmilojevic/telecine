package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestQueueItemIDDeterministicAndPositive(t *testing.T) {
	id1 := scheduler.QueueItemID(1, "abc123")
	id2 := scheduler.QueueItemID(1, "ABC123")
	id3 := scheduler.QueueItemID(2, "abc123")

	if id1 <= 0 || id1 > 0x7fffffff {
		t.Fatalf("QueueItemID out of positive 31-bit bounds: %d", id1)
	}
	if id1 != id2 {
		t.Fatalf("expected case-insensitive downloadID match: %d != %d", id1, id2)
	}
	if id1 == id3 {
		t.Fatalf("expected different client IDs to produce distinct queue IDs: %d", id1)
	}
}

func TestRemoveTrackedDownload(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st := openTestStore(t, tmp)
	rootDir := filepath.Join(tmp, "movies")
	_, movie := seedTestProfileAndMovie(t, st, rootDir, "Inception", 2010, 27205, "tt1375666")

	qbitSettings, err := json.Marshal(domain.QBittorrentSettings{
		Host: "localhost",
		Port: 8080,
	})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	dlRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qBittorrent",
		Enabled:      1,
		Priority:     1,
		SettingsJson: string(qbitSettings),
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:   dlRow.ID,
			Kind: domain.DownloadClientKindQBittorrent,
			Name: dlRow.Name,
		},
	}
	dlID := "DEADBEAFDEADBEAFDEADBEAFDEADBEAFDEADBEAF"
	dlClient.setItems(download.DownloadItem{
		DownloadID:   dlID,
		Title:        "Inception.2010.1080p.BluRay.x264-GROUP",
		Protocol:     domain.ProtocolTorrent,
		TotalSize:    4_000_000_000,
		Status:       download.ItemStatusDownloading,
		CanBeRemoved: true,
	})

	bus := scheduler.NewEventBus()
	defer bus.Close()
	eventsCh, unsub := bus.Subscribe(16)
	defer unsub()

	fixedNow := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:    st,
		EventBus: bus,
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		Clock: func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}

	tracked := svc.TrackedDownloads()
	if len(tracked) != 1 {
		t.Fatalf("expected 1 tracked download, got %d", len(tracked))
	}
	queueID := scheduler.QueueItemID(tracked[0].DownloadClientID, tracked[0].ID)

	found, ok := svc.TrackedDownloadByQueueID(queueID)
	if !ok || found.ID != dlID {
		t.Fatalf("TrackedDownloadByQueueID(%d) = (%+v, %v)", queueID, found, ok)
	}

	if err := svc.RemoveTrackedDownload(ctx, queueID+999, true, false, true); !errors.Is(err, scheduler.ErrTrackedDownloadNotFound) {
		t.Fatalf("expected ErrTrackedDownloadNotFound, got %v", err)
	}

	otherMovie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:           157336,
		Title:            "Interstellar",
		QualityProfileID: movie.QualityProfileID,
		AddedAt:          fixedNow.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}

	const ownRelease = "Inception.2010.1080p.BluRay.x264-OWN"
	for _, grab := range []struct {
		movieID    int64
		clientID   int64
		clientName string
		title      string
		date       time.Time
	}{
		{movie.ID, dlRow.ID, "previous-client-name", ownRelease, fixedNow},
		{movie.ID, dlRow.ID + 1, dlRow.Name, "Inception.2010.720p.WEB-DL-OTHER", fixedNow.Add(time.Second)},
		{otherMovie.ID, dlRow.ID, dlRow.Name, "Interstellar.2014.1080p.BluRay.x264-OTHER", fixedNow.Add(2 * time.Second)},
	} {
		if _, err := st.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			MovieID:       sql.NullInt64{Int64: grab.movieID, Valid: true},
			SourceTitle:   grab.title,
			QualityJson:   `{}`,
			LanguagesJson: `[]`,
			EventType:     string(domain.HistoryEventGrabbed),
			DownloadID:    " \t" + strings.ToLower(dlID) + "\r\n",
			DataJson:      fmt.Sprintf(`{"downloadClientId":%d,"downloadClient":%q}`, grab.clientID, grab.clientName),
			Date:          grab.date.Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Remove with removeFromClient=true, blocklist=true, skipRedownload=false.
	if err := svc.RemoveTrackedDownload(ctx, queueID, true, true, false); err != nil {
		t.Fatalf("RemoveTrackedDownload: %v", err)
	}

	if got := svc.TrackedDownloads(); len(got) != 0 {
		t.Fatalf("expected 0 tracked downloads after removal, got %d", len(got))
	}
	if _, ok := svc.TrackedDownloadByQueueID(queueID); ok {
		t.Fatal("expected removed queue ID to no longer resolve")
	}

	removed := dlClient.snapshotRemoved()
	if len(removed) != 1 || removed[0] != dlID {
		t.Fatalf("expected client RemoveItem(%q), got %v", dlID, removed)
	}

	blocklisted, err := st.ReadQueries().ListBlocklistByMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("ListBlocklistByMovie: %v", err)
	}
	if len(blocklisted) != 1 || blocklisted[0].TorrentInfohash != dlID || blocklisted[0].SourceTitle != ownRelease {
		t.Fatalf("expected blocklist item from own client grab %q with infohash %q, got %+v", ownRelease, dlID, blocklisted)
	}

	updatedMovie, err := st.ReadQueries().GetMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if !updatedMovie.LastSearchTime.Valid {
		t.Fatal("expected skipRedownload=false with blocklist=true to trigger replacement movie search")
	}

	sawDeleteEvent := false
	deadline := time.After(2 * time.Second)
	for !sawDeleteEvent {
		select {
		case ev := <-eventsCh:
			if ev.Type == scheduler.EventQueue && ev.Action == scheduler.EventActionDeleted {
				sawDeleteEvent = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventQueue deleted event")
		}
	}
}
