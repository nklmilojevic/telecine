package scheduler

import (
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// Downloads live in download_jobs (internal/jobs): the job is the only
// record of where a download is, and the queue is read from it. What only
// the client knows about the item now, its progress, is this overlay in
// memory, keyed by job: shown, never decided on, and lost on a restart.

// liveProgress is what the client last reported about a job's item.
type liveProgress struct {
	sizeLeft           int64
	timeLeft           *time.Duration
	clientStatus       string
	clientStatusDetail string
	// warnings are the client's own, such as a stalled torrent.
	warnings []domain.TrackedDownloadStatusMessage
}

// progressOverlay holds liveProgress by job id, and how many listings in a
// row have missed each job's item.
type progressOverlay struct {
	mu      sync.RWMutex
	byJob   map[int64]liveProgress
	missing map[int64]int
}

func newProgressOverlay() *progressOverlay {
	return &progressOverlay{byJob: make(map[int64]liveProgress), missing: make(map[int64]int)}
}

// missed counts a listing of its client that did not show the job's item,
// and returns how many in a row have.
func (o *progressOverlay) missed(jobID int64) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.missing[jobID]++
	return o.missing[jobID]
}

func (o *progressOverlay) set(jobID int64, p liveProgress) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.byJob[jobID] = p
	delete(o.missing, jobID)
}

func (o *progressOverlay) get(jobID int64) (liveProgress, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	p, ok := o.byJob[jobID]
	return p, ok
}

func (o *progressOverlay) drop(jobID int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.byJob, jobID)
	delete(o.missing, jobID)
}

func progressOf(item download.DownloadItem, size int64) liveProgress {
	p := liveProgress{clientStatus: strings.TrimSpace(item.ClientStatus)}
	if p.clientStatus == "" {
		p.clientStatus = string(item.Status)
	}
	if item.Status == download.ItemStatusCompleted {
		return p
	}
	p.clientStatusDetail = strings.TrimSpace(item.ClientStatusDetail)
	switch {
	case item.RemainingSize > 0:
		p.sizeLeft = item.RemainingSize
		if size > 0 && p.sizeLeft > size {
			p.sizeLeft = size
		}
	case item.Status == download.ItemStatusQueued && size > 0 && item.RemainingSize == 0:
		p.sizeLeft = size
	case item.RemainingSize >= 0:
		p.sizeLeft = item.RemainingSize
	}
	if item.RemainingTime != nil && *item.RemainingTime >= 0 {
		tl := *item.RemainingTime
		p.timeLeft = &tl
	}
	if item.Status == download.ItemStatusWarning {
		msg := strings.TrimSpace(item.Message)
		if msg == "" {
			msg = "The download client reports a problem with this download"
		}
		p.warnings = []domain.TrackedDownloadStatusMessage{{Title: "Download client warning", Messages: []string{msg}}}
	}
	return p
}

// TrackedTVDownload represents a tracked TV series/episode download in the active queue.
type TrackedTVDownload struct {
	domain.TrackedDownload
	QueueID      int64            `json:"queueId"`
	MediaType    domain.MediaType `json:"mediaType"`
	SeriesID     int64            `json:"seriesId"`
	EpisodeIDs   []int64          `json:"episodeIds,omitempty"`
	SeasonNumber *int             `json:"seasonNumber,omitempty"`
}

func trackedKey(clientID int64, downloadID string) string {
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	return fmt.Sprintf("%d:%s", clientID, norm)
}

// QueueItemID returns a deterministic positive 31-bit integer ID for a tracked download
// suitable for Radarr/Sonarr QueueResource.id (int32).
func QueueItemID(clientID int64, downloadID string) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(trackedKey(clientID, downloadID)))
	id := int64(h.Sum32() & 0x7fffffff)
	if id == 0 {
		return 1
	}
	return id
}

// queuedMovieReleases are the movie queue's downloads still on their way,
// as the decision engine sees releases already in the queue.
func queuedMovieReleases(queue []domain.TrackedDownload, movies map[int64]domain.Movie) []decision.QueuedRelease {
	out := make([]decision.QueuedRelease, 0, len(queue))
	for _, td := range queue {
		if td.State == domain.TrackedDownloadStateImported ||
			td.State == domain.TrackedDownloadStateFailed ||
			td.State == domain.TrackedDownloadStateIgnored {
			continue
		}
		if td.MovieID == nil {
			continue
		}
		movie, ok := movies[*td.MovieID]
		if !ok {
			continue
		}

		parsed := parser.ParseMovieTitle(td.Title)
		var parsedVal domain.ParsedMovieInfo
		if parsed != nil {
			parsedVal = *parsed
		} else {
			parsedVal = domain.ParsedMovieInfo{
				ReleaseTitle: td.Title,
				Quality:      parser.ParseQuality(td.Title),
				Languages:    parser.ParseLanguages(td.Title),
			}
		}
		if td.Quality != nil && td.Quality.Quality.ID != 0 {
			parsedVal.Quality = *td.Quality
		}

		mCopy := movie
		out = append(out, decision.QueuedRelease{
			Movie:  &mCopy,
			Parsed: parsedVal,
			Release: domain.ReleaseInfo{
				Title:    td.Title,
				Size:     td.Size,
				Protocol: td.Protocol,
				Indexer:  td.Indexer,
			},
			Size:  td.Size,
			State: td.State,
		})
	}
	return out
}
