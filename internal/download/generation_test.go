package download_test

import (
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
)

// Each client kind's generation is the identity it gives the item behind a
// download ID, or "" where it gives none (decision 8 of the Phase 5 design).
func TestGenerationIsTheClientsItemIdentityPerKind(t *testing.T) {
	at := time.Date(2026, 12, 10, 11, 0, 0, 0, time.FixedZone("CET", 3600))
	const want = "2026-12-10T10:00:00Z"
	item := func(status download.ItemStatus, added *time.Time) download.DownloadItem {
		return download.DownloadItem{DownloadID: "ID", Status: status, AddedAt: added}
	}
	zero := time.Time{}
	for _, tc := range []struct {
		kind domain.DownloadClientKind
		item download.DownloadItem
		want string
	}{
		{domain.DownloadClientKindQBittorrent, item(download.ItemStatusDownloading, &at), want},
		{domain.DownloadClientKindQBittorrent, item(download.ItemStatusCompleted, &at), want},
		{domain.DownloadClientKindTransmission, item(download.ItemStatusQueued, &at), want},
		// Usenet clients time an item only once it is in their history:
		// completed or failed.
		{domain.DownloadClientKindSABnzbd, item(download.ItemStatusDownloading, &at), ""},
		{domain.DownloadClientKindSABnzbd, item(download.ItemStatusCompleted, &at), want},
		{domain.DownloadClientKindNZBGet, item(download.ItemStatusQueued, &at), ""},
		{domain.DownloadClientKindNZBGet, item(download.ItemStatusCompleted, &at), want},
		// A failed job is in the client's history too, timed the same way;
		// any other status is a queue entry, whose time is not the item's.
		{domain.DownloadClientKindSABnzbd, item(download.ItemStatusFailed, &at), want},
		{domain.DownloadClientKindNZBGet, item(download.ItemStatusFailed, &at), want},
		{domain.DownloadClientKindSABnzbd, item(download.ItemStatusFailed, nil), ""},
		{domain.DownloadClientKindNZBGet, item(download.ItemStatusFailed, &zero), ""},
		{domain.DownloadClientKindSABnzbd, item(download.ItemStatusQueued, &at), ""},
		{domain.DownloadClientKindNZBGet, item(download.ItemStatusWarning, &at), ""},
		// A blackhole folder's modification time is not an item identity.
		{domain.DownloadClientKindBlackhole, item(download.ItemStatusCompleted, &at), ""},
		{domain.DownloadClientKindQBittorrent, item(download.ItemStatusCompleted, nil), ""},
		{domain.DownloadClientKindQBittorrent, item(download.ItemStatusCompleted, &zero), ""},
		{"unknown", item(download.ItemStatusCompleted, &at), ""},
	} {
		if got := download.Generation(tc.kind, tc.item); got != tc.want {
			t.Errorf("%s %s added %v: generation %q, want %q", tc.kind, tc.item.Status, tc.item.AddedAt, got, tc.want)
		}
	}
}
