package scheduler

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Downloads live in download_jobs (internal/jobs): the job is the only
// record of where a download is, and the queue is read from it. What only
// the client knows about the item now, its progress, is this overlay in
// memory, keyed by job: shown, never decided on, and lost on a restart.

// TV downloads live in download_jobs, as movie downloads do: the series
// job records the series, the episodes the grab targeted and the season,
// and the TV queue is read from the jobs with the clients' live progress.

// trackedFromJob is the queue entry of a job, with the client's live
// progress when this process has seen it.
func trackedFromJob(job sqlc.DownloadJob, p liveProgress, live bool) domain.TrackedDownload {
	d := jobs.DetailsOf(job)
	state, _ := domain.DownloadJobState(job.State).Wire()
	td := domain.TrackedDownload{
		ID: d.ClientDownloadID, DownloadClientID: job.ClientID, Title: d.Title, Protocol: d.Protocol,
		Indexer: d.Indexer, OutputPath: d.OutputPath, Size: d.Size, State: state,
		Status: domain.TrackedDownloadStatusOk, StatusMessages: append([]domain.TrackedDownloadStatusMessage{}, d.Messages...),
		Quality: jobQuality(job), AddedAt: jobTime(job.AddedAt), UpdatedAt: jobTime(job.UpdatedAt),
	}
	if d.MovieID > 0 {
		id := d.MovieID
		td.MovieID = &id
	}
	switch domain.DownloadJobState(job.State) {
	case domain.DownloadJobGrabbed, domain.DownloadJobDownloading:
		td.SizeLeft = td.Size
	}
	if live {
		td.ClientStatus, td.ClientStatusDetail = p.clientStatus, p.clientStatusDetail
		if td.State == domain.TrackedDownloadStateDownloading || td.State == domain.TrackedDownloadStateQueued {
			td.SizeLeft, td.TimeLeft = p.sizeLeft, p.timeLeft
		}
		if len(p.warnings) > 0 {
			td.StatusMessages = append(td.StatusMessages, p.warnings...)
			if td.State == domain.TrackedDownloadStateDownloading {
				td.State = domain.TrackedDownloadStateImportBlocked
			}
		}
	}
	switch {
	case td.State == domain.TrackedDownloadStateFailed:
		td.Status = domain.TrackedDownloadStatusError
	case len(td.StatusMessages) > 0:
		td.Status = domain.TrackedDownloadStatusWarning
	}
	return td
}

// liveJobs are the live jobs of mediaType of configured clients, oldest
// first, as the queue shows them. An error means the queue is unknown, not
// empty.
func (s *Service) liveJobs(ctx context.Context, mediaType domain.MediaType) ([]sqlc.DownloadJob, error) {
	all, err := jobs.Live(ctx, s.store.ReadQueries())
	if err != nil {
		return nil, fmt.Errorf("read the %s queue: %w", mediaType, err)
	}
	clients, err := s.store.ReadQueries().ListDownloadClients(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the %s queue's download clients: %w", mediaType, err)
	}
	known := make(map[int64]bool, len(clients))
	for _, c := range clients {
		known[c.ID] = true
	}
	out := make([]sqlc.DownloadJob, 0, len(all))
	for _, job := range all {
		if job.MediaType == string(mediaType) && known[job.ClientID] {
			out = append(out, job)
		}
	}
	slices.SortFunc(out, func(a, b sqlc.DownloadJob) int {
		if c := jobTime(a.AddedAt).Compare(jobTime(b.AddedAt)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ClientID, b.ClientID); c != 0 {
			return c
		}
		return cmp.Compare(jobs.DetailsOf(a).ClientDownloadID, jobs.DetailsOf(b).ClientDownloadID)
	})
	return out, nil
}

// movieQueue is the movie queue: every live movie job of a configured
// client, oldest first.
func (s *Service) movieQueue(ctx context.Context) ([]domain.TrackedDownload, error) {
	live, err := s.liveJobs(ctx, domain.MediaTypeMovie)
	if err != nil {
		return nil, err
	}
	out := make([]domain.TrackedDownload, 0, len(live))
	for _, job := range live {
		p, seen := s.progress.get(job.ID)
		out = append(out, trackedFromJob(job, p, seen))
	}
	return out, nil
}

// publishMovieQueue publishes the movie queue with action, unless it cannot
// be read: an unread queue is not an empty one.
func (s *Service) publishMovieQueue(ctx context.Context, action EventAction) {
	if q, err := s.movieQueue(ctx); err == nil {
		s.publishEvent(EventQueue, action, q)
	}
}

// publishTVQueue publishes the TV queue with action, unless it cannot be
// read.
func (s *Service) publishTVQueue(ctx context.Context, action EventAction) {
	if q, err := s.tvQueue(ctx); err == nil {
		s.publishEvent(EventQueueUpdated, action, q)
	}
}

// jobForQueueID finds the live job of mediaType behind a queue id: the
// newest when a client reused the ID while its older item still shows.
func (s *Service) jobForQueueID(ctx context.Context, mediaType domain.MediaType, queueID int64) (sqlc.DownloadJob, bool) {
	matched, err := s.jobsForQueueID(ctx, mediaType, queueID)
	if err != nil || len(matched) == 0 {
		return sqlc.DownloadJob{}, false
	}
	return matched[len(matched)-1], true
}

// jobsForQueueID lists the live jobs of mediaType behind a queue id, oldest
// first. A queue id names a client and download ID, so a reused ID names
// every generation still in the queue.
func (s *Service) jobsForQueueID(ctx context.Context, mediaType domain.MediaType, queueID int64) ([]sqlc.DownloadJob, error) {
	live, err := s.liveJobs(ctx, mediaType)
	if err != nil {
		return nil, err
	}
	var out []sqlc.DownloadJob
	for _, job := range live {
		if QueueItemID(job.ClientID, job.DownloadID) == queueID {
			out = append(out, job)
		}
	}
	return out, nil
}

// hasLiveWork reports whether a download is still on its way:
// grabbed, downloading or waiting for its import.
func (s *Service) hasLiveWork(ctx context.Context) bool {
	all, err := jobs.Live(ctx, s.store.ReadQueries())
	if err != nil {
		return false
	}
	return slices.ContainsFunc(all, func(job sqlc.DownloadJob) bool {
		switch domain.DownloadJobState(job.State) {
		case domain.DownloadJobGrabbed, domain.DownloadJobDownloading, domain.DownloadJobCompleted,
			domain.DownloadJobImporting, domain.DownloadJobImportBlocked:
			return true
		}
		return false
	})
}

// manualBlocklistMessage is the blocklist message of a release the user
// blocklisted from the queue.
const manualBlocklistMessage = "Manually blocklisted from queue"

// removeQueueItem removes a download from the queue of a's media: its
// release is blocklisted if asked, the job's item is removed from its
// client or the job ignored, deleted is told with the queue entry as it
// was, and a blocklisted release is searched for again unless that is
// skipped.
func (s *Service) removeQueueItem(ctx context.Context, a mediaAdapter, queueID int64, removeFromClient, blocklist, skipRedownload bool,
	deleted func(job sqlc.DownloadJob, p liveProgress, live bool)) error {
	matched, err := s.jobsForQueueID(ctx, a.mediaType(), queueID)
	if err != nil {
		return err
	}
	switch len(matched) {
	case 0:
		return fmt.Errorf("%w: %d", ErrTrackedDownloadNotFound, queueID)
	case 1:
	default:
		// Which of the client's items the user meant cannot be told: none
		// is touched until the older one leaves the queue (I6).
		return fmt.Errorf("%w: queue item %d names %d downloads under one ID; try again once the client's older one is gone",
			ErrTrackedDownloadAmbiguous, queueID, len(matched))
	}
	job := matched[0]
	p, live := s.progress.get(job.ID)
	now := s.nowFn().UTC()
	if _, known := jobMedia(job); blocklist && known {
		if err := a.recordFailure(ctx, domain.DownloadClientConfig{ID: job.ClientID}, job, jobs.DetailsOf(job).ClientDownloadID, "", manualBlocklistMessage, now); err != nil {
			if a.mediaType() == domain.MediaTypeSeries {
				return fmt.Errorf("record series blocklist item: %w", err)
			}
			return fmt.Errorf("record blocklist item: %w", err)
		}
	}
	if removeFromClient {
		if err := s.removeForUser(ctx, job, now); err != nil {
			return err
		}
	} else if _, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobIgnore, "", now); err != nil {
		return err
	}
	s.progress.drop(job.ID)
	deleted(job, p, live)
	if !skipRedownload && blocklist {
		a.redownload(ctx, job)
	}
	return nil
}

// TrackedDownloads returns the movie queue for /api/v3/queue: the live movie
// download jobs, with the progress their clients last reported.
func (s *Service) TrackedDownloads() []domain.TrackedDownload {
	q, _ := s.movieQueue(s.bgCtx)
	return q
}

// TrackedDownloadByQueueID looks up a tracked download by its deterministic queue ID.
func (s *Service) TrackedDownloadByQueueID(queueID int64) (domain.TrackedDownload, bool) {
	job, ok := s.jobForQueueID(s.bgCtx, domain.MediaTypeMovie, queueID)
	if !ok {
		return domain.TrackedDownload{}, false
	}
	p, live := s.progress.get(job.ID)
	return trackedFromJob(job, p, live), true
}

// RemoveTrackedDownload removes a movie download from the queue, optionally recording a blocklist
// entry, deleting it from the download client, and triggering a replacement movie search. Without
// removal from the client the job is ignored: it leaves the queue and stays in the client.
func (s *Service) RemoveTrackedDownload(ctx context.Context, queueID int64, removeFromClient, blocklist, skipRedownload bool) error {
	return s.removeQueueItem(ctx, &movieAdapter{s: s}, queueID, removeFromClient, blocklist, skipRedownload,
		func(job sqlc.DownloadJob, p liveProgress, live bool) {
			s.publishEvent(EventQueue, EventActionDeleted, trackedFromJob(job, p, live))
		})
}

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

// tvQueueEntry is a TV job as the TV queue shows it.
func tvQueueEntry(job sqlc.DownloadJob, p liveProgress, live bool) TrackedTVDownload {
	d := jobs.DetailsOf(job)
	return TrackedTVDownload{
		TrackedDownload: trackedFromJob(job, p, live),
		QueueID:         QueueItemID(job.ClientID, job.DownloadID),
		MediaType:       domain.MediaTypeSeries,
		SeriesID:        d.SeriesID,
		EpisodeIDs:      d.EpisodeIDs,
		SeasonNumber:    d.SeasonNumber,
	}
}

// tvQueue is the TV queue: every live series job of a configured client,
// oldest first.
func (s *Service) tvQueue(ctx context.Context) ([]TrackedTVDownload, error) {
	live, err := s.liveJobs(ctx, domain.MediaTypeSeries)
	if err != nil {
		return nil, err
	}
	out := make([]TrackedTVDownload, 0, len(live))
	for _, job := range live {
		p, seen := s.progress.get(job.ID)
		out = append(out, tvQueueEntry(job, p, seen))
	}
	return out, nil
}

// queuedEpisodeReleases are the TV queue's downloads still on their way, as
// the episode decision engine sees releases already in the queue.
func queuedEpisodeReleases(queue []TrackedTVDownload, seriesByID map[int64]domain.Series, episodesByID map[int64]domain.Episode) []decision.RemoteEpisode {
	out := make([]decision.RemoteEpisode, 0, len(queue))
	for _, e := range queue {
		td := e.TrackedDownload
		if td.State == domain.TrackedDownloadStateImported ||
			td.State == domain.TrackedDownloadStateFailed ||
			td.State == domain.TrackedDownloadStateIgnored {
			continue
		}
		ser, ok := seriesByID[e.SeriesID]
		if !ok {
			continue
		}

		parsed := parser.ParseEpisodeTitle(td.Title)
		if parsed == nil {
			if seasonRes := parser.ParseSeasonTitle(td.Title); seasonRes != nil {
				parsed = seasonRes.Episode
			}
		}
		if parsed == nil {
			parsed = &domain.ParsedEpisodeInfo{
				SeriesTitle:  ser.Title,
				ReleaseTitle: td.Title,
				Quality:      parser.ParseQuality(td.Title),
				Languages:    parser.ParseLanguages(td.Title),
			}
		}
		if td.Quality != nil && td.Quality.Quality.ID != 0 {
			parsed.Quality = *td.Quality
		}

		eps := make([]domain.Episode, 0, len(e.EpisodeIDs))
		for _, epID := range e.EpisodeIDs {
			if ep, exists := episodesByID[epID]; exists {
				eps = append(eps, ep)
			}
		}

		serCopy := ser
		out = append(out, decision.RemoteEpisode{
			Release: domain.ReleaseInfo{
				Title:    td.Title,
				Size:     td.Size,
				Protocol: td.Protocol,
				Indexer:  td.Indexer,
			},
			ParsedEpisodeInfo: parsed,
			Series:            &serCopy,
			Episodes:          eps,
			TrackedState:      td.State,
			QueueSize:         td.Size,
		})
	}
	return out
}

// ListTVQueue returns the TV queue: the live series download jobs, with the
// progress their clients last reported.
func (s *Service) ListTVQueue() []TrackedTVDownload {
	q, _ := s.tvQueue(s.bgCtx)
	return q
}

// RemoveTVQueueItem removes a TV download from the queue, optionally recording a
// series_blocklist entry, deleting it from the download client, and triggering a replacement search.
// Without removal from the client the job is ignored: it leaves the queue and stays in the client.
func (s *Service) RemoveTVQueueItem(ctx context.Context, queueID int64, removeFromClient, blocklist, skipRedownload bool) error {
	return s.removeQueueItem(ctx, &tvAdapter{s: s}, queueID, removeFromClient, blocklist, skipRedownload,
		func(job sqlc.DownloadJob, p liveProgress, live bool) {
			s.publishEvent(EventQueueUpdated, EventActionDeleted, tvQueueEntry(job, p, live))
		})
}
