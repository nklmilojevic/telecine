package scheduler

import (
	"cmp"
	"context"
	"errors"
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
func trackedFromJob(job queueJob, p liveProgress, live bool) domain.TrackedDownload {
	d := jobs.DetailsOf(job.DownloadJob)
	state, _ := jobs.Facts(job.DownloadJob).Wire()
	td := domain.TrackedDownload{
		QueueID: job.queueID, ID: d.ClientDownloadID, DownloadClientID: job.ClientID, Title: d.Title, Protocol: d.Protocol,
		Indexer: d.Indexer, OutputPath: d.OutputPath, Size: d.Size, State: state,
		Status: domain.TrackedDownloadStatusOk, StatusMessages: append([]domain.TrackedDownloadStatusMessage{}, d.Messages...),
		Quality: jobQuality(job.DownloadJob), AddedAt: jobTime(job.AddedAt), UpdatedAt: jobTime(job.UpdatedAt),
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
		if p.queued && td.State == domain.TrackedDownloadStateDownloading {
			// The client has not started it: the job is bound to its item
			// all the same.
			td.State = domain.TrackedDownloadStateQueued
		}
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
	case live && p.failed && (td.State == domain.TrackedDownloadStateDownloading || td.State == domain.TrackedDownloadStateQueued):
		// The client has failed it and the full poll, which fails the job,
		// has not yet run: shown in error, and no longer on its way.
		td.Status = domain.TrackedDownloadStatusError
	case len(td.StatusMessages) > 0:
		td.Status = domain.TrackedDownloadStatusWarning
	}
	return td
}

// queueJob is a live job and the ID of its queue entry.
type queueJob struct {
	sqlc.DownloadJob
	queueID int64
}

// liveJobs are the live jobs of mediaType of configured clients, oldest
// first, as the queue shows them. An error is a failed read, never an
// empty queue.
func (s *Service) liveJobs(ctx context.Context, mediaType domain.MediaType) ([]queueJob, error) {
	all, err := s.store.ReadQueries().ListQueueDownloadJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list download jobs: %w", err)
	}
	clients, err := s.store.ReadQueries().ListDownloadClients(ctx)
	if err != nil {
		return nil, fmt.Errorf("list download clients: %w", err)
	}
	known := make(map[int64]bool, len(clients))
	for _, c := range clients {
		known[c.ID] = true
	}
	out := make([]queueJob, 0, len(all))
	for _, row := range all {
		job := row.DownloadJob
		if _, shown := jobs.Facts(job).Wire(); shown && job.MediaType == string(mediaType) && known[job.ClientID] {
			out = append(out, queueJob{DownloadJob: job, queueID: queueID(job, row.FirstID)})
		}
	}
	slices.SortFunc(out, func(a, b queueJob) int {
		if c := jobTime(a.AddedAt).Compare(jobTime(b.AddedAt)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ClientID, b.ClientID); c != 0 {
			return c
		}
		return cmp.Compare(clientDownloadID(a.DownloadJob), clientDownloadID(b.DownloadJob))
	})
	return out, nil
}

// clientDownloadID is the download ID as the client spells it, as
// jobs.DetailsOf reads it.
func clientDownloadID(job sqlc.DownloadJob) string {
	if job.ClientDownloadID != "" {
		return job.ClientDownloadID
	}
	return job.DownloadID
}

// queueID is the ID of a live job's queue entry, given the first job ever
// made for its client download ID. A download's client and ID name the
// first job's entry (QueueItemID); a later job of the same ID (the client
// reused it) has an ID of its own. Both depend only on the job, so a queue
// row keeps its ID for the job's life and an ID once shown never comes to
// name another job.
func queueID(job sqlc.DownloadJob, firstID int64) int64 {
	if firstID == job.ID {
		return QueueItemID(job.ClientID, job.DownloadID)
	}
	return QueueItemID(job.ClientID, fmt.Sprintf("%s#%d", job.DownloadID, job.ID))
}

// queueJobOf is a job with the ID of its queue entry; 0 when it is not live.
func (s *Service) queueJobOf(ctx context.Context, job sqlc.DownloadJob) queueJob {
	live, err := s.liveJobs(ctx, domain.MediaType(job.MediaType))
	if err == nil {
		for _, q := range live {
			if q.ID == job.ID {
				return q
			}
		}
	}
	return queueJob{DownloadJob: job}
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

// jobForQueueID finds the live job of mediaType behind a queue id. An id
// two jobs share names neither, whether both are live or one has ended:
// a request naming an ended job's entry must not reach a later job whose
// ID collides with it.
func (s *Service) jobForQueueID(ctx context.Context, mediaType domain.MediaType, id int64) (queueJob, bool, error) {
	live, err := s.liveJobs(ctx, mediaType)
	if err != nil {
		return queueJob{}, false, err
	}
	var found []queueJob
	for _, job := range live {
		if job.queueID == id {
			found = append(found, job)
		}
	}
	if len(found) != 1 {
		return queueJob{}, false, nil
	}
	keys, err := s.store.ReadQueries().ListDownloadJobQueueKeys(ctx)
	if err != nil {
		return queueJob{}, false, fmt.Errorf("list download job queue IDs: %w", err)
	}
	for _, k := range keys {
		if k.ID != found[0].ID && queueID(sqlc.DownloadJob{ID: k.ID, ClientID: k.ClientID, DownloadID: k.DownloadID}, k.FirstID) == id {
			return queueJob{}, false, nil
		}
	}
	return found[0], true, nil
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
	deleted func(job queueJob, p liveProgress, live bool)) error {
	// The poll is held off from the lookup to the job's last write, so it
	// cannot act on the job between the user's authorisation and its
	// removal. The replacement search runs after.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case s.pollGate <- struct{}{}:
	}
	gated := true
	release := func() {
		if gated {
			gated = false
			<-s.pollGate
		}
	}
	defer release()
	qjob, ok, err := s.jobForQueueID(ctx, a.mediaType(), queueID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %d", ErrTrackedDownloadNotFound, queueID)
	}
	job := qjob.DownloadJob
	p, live := s.progress.get(job.ID)
	now := s.nowFn().UTC()
	_, known := jobMedia(job)
	blocklisted := blocklist && known
	recordBlocklist := func() error {
		if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
			return a.recordFailure(ctx, q, job, manualBlocklistMessage, nil, now)
		}); err != nil {
			if a.mediaType() == domain.MediaTypeSeries {
				return fmt.Errorf("record series blocklist item: %w", err)
			}
			return fmt.Errorf("record blocklist item: %w", err)
		}
		return nil
	}
	// A client that deletes its items' files itself can refuse the removal
	// up to the delete itself (an item written to again, a tree that would
	// reach the library): its blocklist entry is recorded only once the
	// removal went ahead, so a refusal records none. A crash between the
	// two leaves the item removed and the release unblocked, as before the
	// request. Other clients record it first.
	own := false
	if removeFromClient && blocklisted {
		if own, err = s.removesFilesItself(ctx, job); err != nil {
			return err
		}
		if own {
			// Checked before anything is recorded too, as the request
			// first saw the item.
			if _, err := s.planUserRemoval(ctx, job, now); err != nil {
				return err
			}
		}
	}
	if blocklisted && !own {
		if err := recordBlocklist(); err != nil {
			return err
		}
	}
	if removeFromClient {
		// Every client is listed just before its removal, after any
		// blocklist entry recorded first: an item replaced under the ID
		// meanwhile, or no longer listed as ready, is what the listing
		// finds.
		removal, err := s.planUserRemoval(ctx, job, now)
		if err != nil {
			return err
		}
		rerr := s.removeForUser(ctx, job, removal, now)
		wentAhead := rerr == nil
		if own && rerr != nil {
			// A delete that failed part-way leaves the user's removal
			// authorised; anything else (a refusal, a transition that
			// failed before the client was asked) removed nothing.
			cur, err := s.store.ReadQueries().GetDownloadJob(ctx, job.ID)
			if err != nil {
				return errors.Join(rerr, fmt.Errorf("get download job %d: %w", job.ID, err))
			}
			wentAhead = domain.DownloadJobState(cur.State) == domain.DownloadJobRemovalAuthorised && cur.Removal == string(domain.DownloadJobRemovalUser)
		}
		if own && wentAhead {
			if err := recordBlocklist(); err != nil {
				return errors.Join(rerr, err)
			}
		}
		if rerr != nil {
			return rerr
		}
	} else if _, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobIgnore, "", now); err != nil {
		return err
	}
	s.progress.drop(job.ID)
	release()
	deleted(qjob, p, live)
	if !skipRedownload && blocklist {
		a.redownload(ctx, job)
	}
	return nil
}

// publishMovieQueue publishes the movie queue; a queue that cannot be
// read is not published.
func (s *Service) publishMovieQueue(ctx context.Context, action EventAction) {
	if queue, err := s.movieQueue(ctx); err == nil {
		s.publishEvent(EventQueue, action, queue)
	}
}

// publishTVQueue publishes the TV queue; a queue that cannot be read is
// not published.
func (s *Service) publishTVQueue(ctx context.Context, action EventAction) {
	if queue, err := s.tvQueue(ctx); err == nil {
		s.publishEvent(EventQueueUpdated, action, queue)
	}
}

// TrackedDownloads returns the movie queue for /api/v3/queue: the live movie
// download jobs, with the progress their clients last reported.
// A failed read shows an empty queue.
func (s *Service) TrackedDownloads() []domain.TrackedDownload {
	queue, _ := s.movieQueue(s.bgCtx)
	return queue
}

// TrackedDownloadByQueueID looks up a tracked download by its deterministic queue ID.
func (s *Service) TrackedDownloadByQueueID(queueID int64) (domain.TrackedDownload, bool) {
	job, ok, err := s.jobForQueueID(s.bgCtx, domain.MediaTypeMovie, queueID)
	if err != nil || !ok {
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
		func(job queueJob, p liveProgress, live bool) {
			s.publishEvent(EventQueue, EventActionDeleted, trackedFromJob(job, p, live))
		})
}

// liveProgress is what the client last reported about a job's item.
type liveProgress struct {
	sizeLeft           int64
	timeLeft           *time.Duration
	clientStatus       string
	clientStatusDetail string
	// queued: the client lists the item queued, not yet downloading.
	queued bool
	// failed: the client lists the item failed; the next full poll fails
	// its job.
	failed bool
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
	p := liveProgress{clientStatus: strings.TrimSpace(item.ClientStatus), queued: item.Status == download.ItemStatusQueued,
		failed: item.Status == download.ItemStatusFailed}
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
			td.State == domain.TrackedDownloadStateIgnored ||
			td.Status == domain.TrackedDownloadStatusError {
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
func tvQueueEntry(job queueJob, p liveProgress, live bool) TrackedTVDownload {
	d := jobs.DetailsOf(job.DownloadJob)
	return TrackedTVDownload{
		TrackedDownload: trackedFromJob(job, p, live),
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
			td.State == domain.TrackedDownloadStateIgnored ||
			td.Status == domain.TrackedDownloadStatusError {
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
// progress their clients last reported. A failed read shows an empty queue.
func (s *Service) ListTVQueue() []TrackedTVDownload {
	queue, _ := s.tvQueue(s.bgCtx)
	return queue
}

// RemoveTVQueueItem removes a TV download from the queue, optionally recording a
// series_blocklist entry, deleting it from the download client, and triggering a replacement search.
// Without removal from the client the job is ignored: it leaves the queue and stays in the client.
func (s *Service) RemoveTVQueueItem(ctx context.Context, queueID int64, removeFromClient, blocklist, skipRedownload bool) error {
	return s.removeQueueItem(ctx, &tvAdapter{s: s}, queueID, removeFromClient, blocklist, skipRedownload,
		func(job queueJob, p liveProgress, live bool) {
			s.publishEvent(EventQueueUpdated, EventActionDeleted, tvQueueEntry(job, p, live))
		})
}
