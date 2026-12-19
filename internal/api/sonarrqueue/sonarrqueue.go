// Package sonarrqueue renders the scheduler's TV queue as the Sonarr API's
// queue entries. Serving and the crash harness share it, so what the
// harness compares across a restart is what Sonarr clients see.
package sonarrqueue

import (
	"time"

	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// Entries maps items to Sonarr queue entries, estimating each completion
// from now and the item's time left.
func Entries(items []scheduler.TrackedTVDownload, now time.Time) []sonarr.QueueEntry {
	out := make([]sonarr.QueueEntry, 0, len(items))
	for _, item := range items {
		var added *time.Time
		if !item.AddedAt.IsZero() {
			t := item.AddedAt.UTC()
			added = &t
		}
		var serPtr *int64
		if item.SeriesID > 0 {
			sid := item.SeriesID
			serPtr = &sid
		}
		var epPtr *int64
		if len(item.EpisodeIDs) > 0 {
			eid := item.EpisodeIDs[0]
			epPtr = &eid
		}
		var timeLeft *time.Duration
		var estCompletion *time.Time
		if item.TimeLeft != nil && *item.TimeLeft > 0 {
			tl := *item.TimeLeft
			timeLeft = &tl
			est := now.Add(tl).UTC()
			estCompletion = &est
		}
		out = append(out, sonarr.QueueEntry{
			ID:                  item.QueueID,
			DownloadClientID:    item.DownloadClientID,
			Title:               item.Title,
			Protocol:            item.Protocol,
			Indexer:             item.Indexer,
			OutputPath:          item.OutputPath,
			Size:                item.Size,
			SizeLeft:            item.SizeLeft,
			TimeLeft:            timeLeft,
			EstimatedCompletion: estCompletion,
			Added:               added,
			State:               item.State,
			Status:              item.Status,
			ClientStatus:        item.ClientStatus,
			ClientStatusDetail:  item.ClientStatusDetail,
			StatusMessages:      item.StatusMessages,
			DownloadID:          item.ID,
			SeriesID:            serPtr,
			EpisodeID:           epPtr,
			SeasonNumber:        item.SeasonNumber,
			Quality:             item.Quality,
		})
	}
	return out
}
