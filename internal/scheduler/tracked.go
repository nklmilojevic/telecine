package scheduler

import (
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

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
