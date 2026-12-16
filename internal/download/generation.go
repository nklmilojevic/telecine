package download

import (
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// Generation names the client's item behind a download ID, so a reused ID
// is told apart from the item it named before. It is the item's time in the
// client as RFC 3339 in UTC, or "" when the client gives the item no stable
// identity: then nothing is ever removed on the proof of its import.
//
// Torrent clients time an item when it is added. Usenet clients time it only
// once it is in their history, which is when it completes or fails; their queue
// times are not of the item (NZBGet's is the articles' posting time). A
// blackhole folder's modification time changes with its content.
func Generation(kind domain.DownloadClientKind, item DownloadItem) string {
	if item.AddedAt == nil || item.AddedAt.IsZero() {
		return ""
	}
	switch kind {
	case domain.DownloadClientKindQBittorrent, domain.DownloadClientKindTransmission:
	case domain.DownloadClientKindSABnzbd, domain.DownloadClientKindNZBGet:
		if item.Status != ItemStatusCompleted && item.Status != ItemStatusFailed {
			return ""
		}
	default:
		return ""
	}
	return item.AddedAt.UTC().Format(time.RFC3339Nano)
}
