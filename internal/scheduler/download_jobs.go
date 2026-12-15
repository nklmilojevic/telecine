package scheduler

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Movie downloads live in download_jobs (internal/jobs): the job is the only
// record of where a movie download is, and the queue is read from it. What
// only the client knows about the item now, its progress, is an overlay in
// memory: shown, never decided on, and lost on a restart.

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

// grabInfo is what a grab knew about the release, kept in a job's grab_json
// for the import's source title and the blocklist.
type grabInfo struct {
	Title         string            `json:"title,omitempty"`
	GUID          string            `json:"guid,omitempty"`
	InfoHash      string            `json:"infoHash,omitempty"`
	PublishedDate string            `json:"publishedDate,omitempty"`
	Languages     []domain.Language `json:"languages,omitempty"`
}

func grabInfoOf(job sqlc.DownloadJob) grabInfo {
	var g grabInfo
	_ = json.Unmarshal([]byte(job.GrabJson), &g)
	return g
}

func jobQuality(job sqlc.DownloadJob) *domain.QualityModel {
	if job.QualityJson == "" {
		return nil
	}
	var q domain.QualityModel
	if err := json.Unmarshal([]byte(job.QualityJson), &q); err != nil || q.Quality.ID == 0 {
		return nil
	}
	return &q
}

func qualityJSON(q domain.QualityModel) string {
	if q.Quality.ID == 0 {
		return ""
	}
	b, err := json.Marshal(q)
	if err != nil {
		return ""
	}
	return string(b)
}

func jobTime(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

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
// first, as the queue shows them.
func (s *Service) liveJobs(ctx context.Context, mediaType domain.MediaType) []sqlc.DownloadJob {
	all, err := jobs.Live(ctx, s.store.ReadQueries())
	if err != nil {
		return nil
	}
	clients, err := s.store.ReadQueries().ListDownloadClients(ctx)
	if err != nil {
		return nil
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
	return out
}

// movieQueue is the movie queue: every live movie job of a configured
// client, oldest first.
func (s *Service) movieQueue(ctx context.Context) []domain.TrackedDownload {
	live := s.liveJobs(ctx, domain.MediaTypeMovie)
	out := make([]domain.TrackedDownload, 0, len(live))
	for _, job := range live {
		p, seen := s.progress.get(job.ID)
		out = append(out, trackedFromJob(job, p, seen))
	}
	return out
}

// jobForQueueID finds the live job of mediaType behind a queue id.
func (s *Service) jobForQueueID(ctx context.Context, mediaType domain.MediaType, queueID int64) (sqlc.DownloadJob, bool) {
	for _, job := range s.liveJobs(ctx, mediaType) {
		if QueueItemID(job.ClientID, job.DownloadID) == queueID {
			return job, true
		}
	}
	return sqlc.DownloadJob{}, false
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

// jobOf returns the job of a listed item, if one exists.
func (s *Service) jobOf(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem) (sqlc.DownloadJob, bool) {
	job, err := jobs.Find(ctx, s.store.ReadQueries(), cfg.ID, item.DownloadID, download.Generation(cfg.Kind, item))
	if err != nil {
		return sqlc.DownloadJob{}, false
	}
	return job, true
}

// trackMovieItem matches a movie item the client lists to its job, creating
// an external job for an item nothing tracks; see trackItem.
func (s *Service) trackMovieItem(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem, movies []domain.Movie, now time.Time) (sqlc.DownloadJob, bool, error) {
	return s.trackItem(ctx, cfg, item, now,
		func(gen string) (sqlc.DownloadJob, error) {
			return s.createExternalMovieJob(ctx, cfg, item, gen, movies, now)
		},
		func(d *jobs.Details) {
			if d.MovieID == 0 {
				if m := matchTitleToMovie(item.Title, movies); m != nil {
					d.MovieID = m.ID
				}
			}
		})
}

// trackItem matches an item the client lists to its job, creating one with
// create for an item nothing tracks, and moves the job along as the client
// reports the item: listed, completed, or downloading again. Failure and
// import are the full poll's. It records the item's details, with target
// filling in what the job does not know yet, and its live progress, and
// reports whether the queue entry changed.
func (s *Service) trackItem(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem, now time.Time,
	create func(gen string) (sqlc.DownloadJob, error), target func(*jobs.Details)) (sqlc.DownloadJob, bool, error) {
	gen := download.Generation(cfg.Kind, item)
	job, err := jobs.Find(ctx, s.store.ReadQueries(), cfg.ID, item.DownloadID, gen)
	created := false
	if errors.Is(err, sql.ErrNoRows) {
		job, err = create(gen)
		created = true
	}
	if err != nil {
		return sqlc.DownloadJob{}, false, err
	}
	if domain.DownloadJobState(job.State).Terminal() {
		// The item of a finished job: ignored by the user, removed, or gone
		// before. Nothing more is done with it.
		return job, false, nil
	}
	before := job
	state := domain.DownloadJobState(job.State)
	var ev domain.DownloadJobEvent
	switch item.Status {
	case download.ItemStatusCompleted:
		if state == domain.DownloadJobGrabbed || state == domain.DownloadJobDownloading {
			ev = domain.DownloadJobClientCompleted
		}
	case download.ItemStatusFailed:
	default:
		switch state {
		case domain.DownloadJobGrabbed:
			ev = domain.DownloadJobListed
		case domain.DownloadJobImportBlocked:
			if item.Status == download.ItemStatusDownloading {
				ev = domain.DownloadJobClientResumed
			}
		}
	}
	if ev != "" {
		next, err := jobs.TransitionDurable(ctx, s.store, job.ID, ev, gen, now)
		switch {
		case err == nil:
			job = next
			if ev == domain.DownloadJobClientResumed {
				if job, err = s.setJobMessages(ctx, job, nil, now); err != nil {
					return job, false, err
				}
			}
		case ev == domain.DownloadJobClientResumed && errors.Is(err, jobs.ErrImportedFrom):
			// An import read its files: it stays blocked for that import.
		case ev == domain.DownloadJobClientResumed && errors.Is(err, domain.ErrInvalidStateTransition):
			// Its generation is unknown for good: it stays blocked, and is
			// never removed on an import's proof (I6).
		default:
			return job, false, err
		}
	}
	d := jobs.DetailsOf(job)
	next := d
	next.ClientDownloadID = strings.TrimSpace(item.DownloadID)
	if t := strings.TrimSpace(item.Title); t != "" {
		next.Title = t
	}
	if p := strings.TrimSpace(item.OutputPath); p != "" {
		next.OutputPath = p
	}
	if item.TotalSize > 0 {
		next.Size = item.TotalSize
	}
	target(&next)
	if next.QualityJSON == "" {
		next.QualityJSON = qualityJSON(parser.ParseQuality(next.Title))
	}
	if next.Protocol == "" {
		next.Protocol = item.Protocol
	}
	if !reflect.DeepEqual(d, next) {
		if job, err = s.setJobDetails(ctx, job.ID, next, now); err != nil {
			return job, false, err
		}
	}
	live := progressOf(item, job.Size)
	prior, seen := s.progress.get(job.ID)
	s.progress.set(job.ID, live)
	changed := created || job.State != before.State || !reflect.DeepEqual(jobs.DetailsOf(before), jobs.DetailsOf(job)) ||
		!seen || !reflect.DeepEqual(prior, live)
	return job, changed, nil
}

// createExternalMovieJob tracks a movie item nothing grabbed, as the client
// first shows it.
func (s *Service) createExternalMovieJob(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem, gen string, movies []domain.Movie, now time.Time) (sqlc.DownloadJob, error) {
	var d jobs.Details
	if m := matchTitleToMovie(item.Title, movies); m != nil {
		d.MovieID = m.ID
	}
	return s.createExternalJob(ctx, cfg, item, gen, domain.MediaTypeMovie, d, now)
}

// createExternalJob tracks an item nothing grabbed, as the client first
// shows it, with the target its title names.
func (s *Service) createExternalJob(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem, gen string, mediaType domain.MediaType, target jobs.Details, now time.Time) (sqlc.DownloadJob, error) {
	state := domain.DownloadJobDownloading
	switch item.Status {
	case download.ItemStatusCompleted:
		state = domain.DownloadJobCompleted
	case download.ItemStatusFailed:
		state = domain.DownloadJobFailed
	}
	added := now
	if item.AddedAt != nil && !item.AddedAt.IsZero() {
		added = item.AddedAt.UTC()
	}
	var job sqlc.DownloadJob
	err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		var err error
		job, err = jobs.Create(ctx, q, jobs.New{
			ClientID: cfg.ID, DownloadID: item.DownloadID, ClientDownloadID: item.DownloadID, Generation: gen,
			Origin: domain.DownloadJobOriginExternal, MediaType: mediaType, MovieID: target.MovieID,
			SeriesID: target.SeriesID, EpisodeIDs: target.EpisodeIDs, SeasonNumber: target.SeasonNumber,
			ReleaseTitle: item.Title, Protocol: item.Protocol, QualityJSON: qualityJSON(parser.ParseQuality(item.Title)),
			Size: item.TotalSize, OutputPath: item.OutputPath, State: state, AddedAt: added,
		}, now)
		return err
	})
	return job, err
}

func (s *Service) setJobMessages(ctx context.Context, job sqlc.DownloadJob, messages []domain.TrackedDownloadStatusMessage, now time.Time) (sqlc.DownloadJob, error) {
	d := jobs.DetailsOf(job)
	if len(d.Messages) == 0 && len(messages) == 0 || reflect.DeepEqual(d.Messages, messages) {
		return job, nil
	}
	d.Messages = messages
	return s.setJobDetails(ctx, job.ID, d, now)
}

func (s *Service) setJobDetails(ctx context.Context, id int64, d jobs.Details, now time.Time) (sqlc.DownloadJob, error) {
	var job sqlc.DownloadJob
	err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		var err error
		job, err = jobs.SetDetails(ctx, q, id, d, now)
		return err
	})
	return job, err
}

func message(title string, messages ...string) []domain.TrackedDownloadStatusMessage {
	return []domain.TrackedDownloadStatusMessage{{Title: title, Messages: messages}}
}

// blockJob records why a job cannot import now; the next poll retries.
func (s *Service) blockJob(ctx context.Context, job sqlc.DownloadJob, title, msg string, now time.Time) (sqlc.DownloadJob, error) {
	switch domain.DownloadJobState(job.State) {
	case domain.DownloadJobCompleted, domain.DownloadJobImporting:
		next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportFailed, "", now)
		if err != nil {
			return job, err
		}
		job = next
	}
	return s.setJobMessages(ctx, job, message(title, msg), now)
}

// vanishMissesBeforeGone is how many listings in a row must miss an item
// before its job is gone. A job does not come back from gone, so one
// listing that missed an item (a client moving it between queue and
// history, say) is not enough.
const vanishMissesBeforeGone = 2

// vanishJobs ends every live job of a client whose item the
// client no longer lists: removed at once if its removal was authorised,
// gone once listings have missed it vanishMissesBeforeGone times in a row.
func (s *Service) vanishJobs(ctx context.Context, clientID int64, seen map[int64]bool, now time.Time) (bool, error) {
	all, err := jobs.Live(ctx, s.store.ReadQueries())
	if err != nil {
		return false, err
	}
	changed := false
	var errs []error
	for _, job := range all {
		if job.ClientID != clientID || seen[job.ID] {
			continue
		}
		if domain.DownloadJobState(job.State) != domain.DownloadJobRemovalAuthorised && s.progress.missed(job.ID) < vanishMissesBeforeGone {
			continue
		}
		if _, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobVanish, "", now); err != nil {
			errs = append(errs, err)
			continue
		}
		s.progress.drop(job.ID)
		changed = true
	}
	return changed, errors.Join(errs...)
}

// moviePoll is what the full poll of one client needs for its movie items.
type moviePoll struct {
	client      download.Client
	cfg         domain.DownloadClientConfig
	clientHost  string
	allowedDirs []string
	settings    loadedSettings
	imp         *importer.Importer
	movieByID   map[int64]domain.Movie
	movieFiles  map[int64]domain.MovieFile
	res         *DownloadPollResult
	failed      func(movieID int64)
}

// pollMovieJob does what the full poll does with a tracked movie item:
// handles its failure, imports it, and removes it once that is proven.
func (s *Service) pollMovieJob(ctx context.Context, p moviePoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	state := domain.DownloadJobState(job.State)
	if state == domain.DownloadJobRemovalAuthorised && job.Removal == string(domain.DownloadJobRemovalFailed) {
		// A failed download's cleanup was cut short: it is retried for the
		// item it was authorised for.
		return s.removeFailedAuthorised(ctx, p.client, p.cfg, job, item, now)
	}
	if state == domain.DownloadJobRemovalAuthorised && job.Removal == string(domain.DownloadJobRemovalUser) {
		// The user's removal was cut short: it is still asked for, and
		// needs no proof, for the item the user asked about.
		return s.resumeUserRemoval(ctx, p.client, p.cfg, job, now)
	}
	switch item.Status {
	case download.ItemStatusFailed:
		switch state {
		case domain.DownloadJobGrabbed, domain.DownloadJobDownloading, domain.DownloadJobCompleted, domain.DownloadJobImportBlocked:
			var err error
			if job, err = s.failMovieJob(ctx, p, job, item, now); err != nil {
				return err
			}
			p.res.Failed++
			if job.MovieID.Valid {
				p.failed(job.MovieID.Int64)
			}
		}
		if domain.DownloadJobState(job.State) == domain.DownloadJobFailed && p.cfg.RemoveFailedDownloads {
			return s.removeFailedDownload(ctx, p.client, p.cfg, job, item, now)
		}
		return nil
	case download.ItemStatusCompleted:
	default:
		return nil
	}
	switch state {
	case domain.DownloadJobCompleted, domain.DownloadJobImportBlocked, domain.DownloadJobImporting:
		if !p.settings.mediaManagement.EnableCompletedDownloadHandling {
			return nil
		}
		var err error
		if job, err = s.importMovieJob(ctx, p, job, item, now); err != nil {
			return err
		}
		if domain.DownloadJobState(job.State) != domain.DownloadJobImported {
			return nil
		}
		fallthrough
	case domain.DownloadJobImported, domain.DownloadJobRemovalAuthorised:
		return s.finishImportedMovie(ctx, p, job, item, now)
	}
	return nil
}

// importMovieJob imports a completed movie download. The importer commits
// the job imported with the movie's new catalog row.
func (s *Service) importMovieJob(ctx context.Context, p moviePoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, error) {
	if !job.MovieID.Valid {
		p.res.Blocked++
		return s.blockJob(ctx, job, "Unknown movie", fmt.Sprintf("Could not match %q to any movie in library", item.Title), now)
	}
	movie, exists := p.movieByID[job.MovieID.Int64]
	if !exists {
		p.res.Blocked++
		return s.blockJob(ctx, job, "Movie missing", fmt.Sprintf("Movie ID %d no longer exists", job.MovieID.Int64), now)
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImporting {
		// An import this process did not finish: the journal recovered
		// it. It starts again.
		next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportFailed, "", now)
		if err != nil {
			return job, err
		}
		job = next
	}
	sourceTitle := item.Title
	if g := grabInfoOf(job); strings.TrimSpace(g.Title) != "" {
		sourceTitle = g.Title
	}
	existingFile, hadExistingFile := p.movieFiles[movie.ID]
	// A download Telecine did not grab (an old torrent still seeding, say)
	// replaces a movie's file only as an upgrade.
	if hadExistingFile && job.Origin != string(domain.DownloadJobOriginGrab) {
		if reason := s.checkCompletedMovieUpgrade(ctx, movie, existingFile, sourceTitle, jobQuality(job), p.settings.mediaManagement); reason != decision.UpgradeRejectNone {
			p.res.Blocked++
			return s.blockJob(ctx, job, "Not an upgrade", fmt.Sprintf("Not an upgrade for existing movie file (%s)", reason), now)
		}
	}
	started, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportStarted, download.Generation(p.cfg.Kind, item), now)
	if err != nil {
		return job, err
	}
	job = started
	td := trackedFromJob(job, liveProgress{}, false)
	impRes, impErr := p.imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: item.DownloadID, DownloadClientID: p.cfg.ID, Host: p.clientHost, Title: sourceTitle,
		SourcePath: item.OutputPath, AllowedDownloadDirs: p.allowedDirs, MovieID: movie.ID, Protocol: item.Protocol,
		CanMoveFiles: item.CanMoveFiles, Indexer: job.Indexer, TrackedDownload: &td, JobID: job.ID,
	})
	if job, err = s.store.ReadQueries().GetDownloadJob(ctx, job.ID); err != nil {
		return job, err
	}
	// The importer found the download already in the library: a committed
	// placement of this content, by an earlier job or before jobs existed.
	if impErr == nil && impRes != nil && impRes.AlreadyImported && domain.DownloadJobState(job.State) == domain.DownloadJobImporting {
		if impRes.MovieFile.ID <= 0 || impRes.MovieFile.MovieID != movie.ID || !impRes.Transfer.AlreadyPresent {
			impErr = errors.New("no committed import proven for this movie download")
		} else if job, err = jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportCommitted, "", now); err != nil {
			return job, err
		}
	}
	if impRes != nil && impRes.MovieFile.ID > 0 && !impRes.AlreadyImported {
		s.announceMovieImport(ctx, p, movie, impRes.MovieFile, hadExistingFile, item, now)
	}
	var kept []domain.TrackedDownloadStatusMessage
	if impRes != nil && impRes.TrackedDownload != nil {
		kept = impRes.TrackedDownload.StatusMessages
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		if impErr != nil {
			// The import committed; its cleanup did not finish. Finishing
			// the job retries it and counts the download blocked until it
			// is done; until then nothing proves the download may go.
			return s.setJobMessages(ctx, job, message(importCleanupUnfinished, impErr.Error()), now)
		}
		p.res.Imported++
		_ = p.client.MarkItemAsImported(ctx, item.DownloadID)
		return s.setJobMessages(ctx, job, kept, now)
	}
	if impErr == nil {
		impErr = errors.New("no committed import proven for this movie download")
	}
	p.res.Blocked++
	return s.blockJob(ctx, job, "Import failed", impErr.Error(), now)
}

func (s *Service) announceMovieImport(ctx context.Context, p moviePoll, movie domain.Movie, mf domain.MovieFile, upgrade bool, item download.DownloadItem, now time.Time) {
	mCopy, mfCopy := movie, mf
	mCopy.MovieFileID = &mfCopy.ID
	p.movieFiles[movie.ID] = mfCopy
	p.movieByID[movie.ID] = mCopy
	evType := notify.EventDownload
	if upgrade {
		evType = notify.EventUpgrade
	}
	s.dispatchNotification(ctx, notify.Event{
		Type: evType, InstanceName: s.instanceName, ApplicationURL: s.applicationURL,
		Movie: &mCopy, MovieFile: &mfCopy, DownloadClient: p.cfg.Name, DownloadID: item.DownloadID,
		IsUpgrade: upgrade, Timestamp: now,
	})
	s.publishEvent(EventMovieFile, EventActionCreated, mfCopy)
	s.triggerMovieImported(movie.ID)
}

// keptUnknownGeneration is the message of a download Telecine never
// removes because its client names no generation for it.
const keptUnknownGeneration = "The download client gives no way to tell this download from a later one with the same ID, so Telecine never removes it. Remove it in the client once it is no longer needed."

// noRemoval says why an imported job's download stays when no removal is
// attempted: its client names no generation for it, with completed-download
// removal on. A reason from an earlier attempt to remove it no longer holds.
func (s *Service) noRemoval(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, now time.Time) error {
	var want []domain.TrackedDownloadStatusMessage
	if job.Generation == "" && cfg.RemoveCompletedDownloads && domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		want = message(keptInClientTitle, keptUnknownGeneration)
	}
	if len(want) == 0 && !hasMessage(job, keptInClientTitle) {
		return nil
	}
	_, err := s.setJobMessages(ctx, job, want, now)
	return err
}

// importCleanupUnfinished titles the message of an imported job whose
// import committed but whose file cleanup has not finished.
const importCleanupUnfinished = "Import cleanup unfinished"

func hasMessage(job sqlc.DownloadJob, title string) bool {
	return slices.ContainsFunc(jobs.DetailsOf(job).Messages, func(m domain.TrackedDownloadStatusMessage) bool { return m.Title == title })
}

// finishImportedMovie does what is left of an imported movie download. An
// import whose cleanup did not finish has it retried, as the next import of
// the movie would: the download counts as blocked until it finishes, and as
// imported when it does. Then, with completed-download removal on, the
// download is removed from its client once the import is proven for the
// item the client lists now: the job is authorised, the client removes the
// item, and the job is removed. The movie's lock is held throughout, so
// nothing changes the library between the proof and the removal. A job
// authorised before a restart is proven again.
func (s *Service) finishImportedMovie(ctx context.Context, p moviePoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	if !job.MovieID.Valid {
		return nil
	}
	cleanup := hasMessage(job, importCleanupUnfinished)
	remove := p.cfg.RemoveCompletedDownloads && item.CanBeRemoved && job.Generation != ""
	if !cleanup && !remove {
		return s.noRemoval(ctx, p.cfg, job, now)
	}
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Movie(job.MovieID.Int64))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	gen := download.Generation(p.cfg.Kind, item)
	// The download as the client lists it now must be what the committed
	// import took, with nothing arrived beside it since; removals the
	// import left to retry run first, as the next import would run them.
	proof := errors.New("no importer to prove the download imported")
	if p.imp != nil {
		proof = p.imp.ProveMovieDownload(ctx, lock, importer.ImportRequest{
			Host: p.clientHost, SourcePath: item.OutputPath, AllowedDownloadDirs: p.allowedDirs, MovieID: job.MovieID.Int64,
		})
	}
	if proof == nil {
		proof = s.proveMovieImport(ctx, job)
	}
	if cleanup {
		if proof != nil {
			p.res.Blocked++
			_, err := s.setJobMessages(ctx, job, message(importCleanupUnfinished, proof.Error()), now)
			return err
		}
		p.res.Imported++
		_ = p.client.MarkItemAsImported(ctx, item.DownloadID)
		if job, err = s.setJobMessages(ctx, job, nil, now); err != nil {
			return err
		}
	}
	if !remove {
		return nil
	}
	if proof == nil {
		proof = sameLiveItem(ctx, p.client, p.cfg, item)
	}
	if proof != nil {
		if domain.DownloadJobState(job.State) == domain.DownloadJobRemovalAuthorised && job.Removal == string(domain.DownloadJobRemovalImport) {
			if job, err = jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobProofLost, gen, now); err != nil {
				return err
			}
		}
		_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, proof.Error()), now)
		return err
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		if job, err = jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobAuthorise, gen, now); err != nil {
			return err
		}
	}
	return s.removeAuthorised(ctx, p.client, job, item, gen, now)
}

// removeAuthorised removes a job's item from its client and records it.
// A removal that fails leaves the job authorised; the next poll proves it
// again and retries.
func (s *Service) removeAuthorised(ctx context.Context, client download.Client, job sqlc.DownloadJob, item download.DownloadItem, gen string, now time.Time) error {
	if err := client.RemoveItem(ctx, item.DownloadID, true); err != nil && !errors.Is(err, download.ErrNotFound) {
		if errors.Is(err, download.ErrReadOnly) {
			return nil
		}
		return fmt.Errorf("remove %q from its client: %w", item.DownloadID, err)
	}
	if _, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobClientRemoved, gen, now); err != nil {
		return err
	}
	s.progress.drop(job.ID)
	return nil
}

// proveMovieImport checks, under the movie's lock, that the import of an
// imported job still stands: the movie has a catalogued file on disk with
// its recorded size, and no file operation, refused source removal or
// pre-journal cleanup of the movie is unfinished.
func (s *Service) proveMovieImport(ctx context.Context, job sqlc.DownloadJob) error {
	movieID := job.MovieID.Int64
	pending, err := importer.MovieCleanupPending(ctx, s.store, movieID)
	if err != nil {
		return err
	}
	if pending {
		return errors.New("file operations of this movie are unfinished")
	}
	movie, err := s.store.ReadQueries().GetMovie(ctx, movieID)
	if err != nil {
		return fmt.Errorf("read movie %d: %w", movieID, err)
	}
	rows, err := s.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return fmt.Errorf("list movie %d files: %w", movieID, err)
	}
	for _, row := range rows {
		path := row.Path
		if path == "" {
			path = filepath.Join(movie.Path, filepath.FromSlash(row.RelativePath))
		}
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == row.Size {
			return nil
		}
	}
	return errors.New("the movie has no imported file on disk")
}

// failMovieJob records a failed movie download: the job fails, and the
// release is blocklisted and recorded failed in history.
func (s *Service) failMovieJob(ctx context.Context, p moviePoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, error) {
	failMsg := strings.TrimSpace(item.Message)
	if failMsg == "" {
		failMsg = "Download failed"
	}
	if err := s.recordMovieFailure(ctx, p.cfg, job, item, failMsg, now); err != nil {
		return job, err
	}
	next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobClientFailed, download.Generation(p.cfg.Kind, item), now)
	if err != nil {
		return job, err
	}
	return s.setJobMessages(ctx, next, message("Download failed", failMsg), now)
}

// removeFailedDownload removes a failed download nothing was imported
// from. One an import read, in any generation, is kept: its files may be
// all that is left of what the import did not finish.
func (s *Service) removeFailedDownload(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	gen := download.Generation(cfg.Kind, item)
	if job.Generation != "" {
		if err := s.failedRemovalStands(ctx, client, cfg, job); err != nil {
			_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, err.Error()), now)
			return err
		}
	}
	next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobFailedCleanup, gen, now)
	switch {
	case errors.Is(err, jobs.ErrImportedFrom):
		_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, "an import of this download was started; remove it once its files are no longer needed"), now)
		return err
	case errors.Is(err, domain.ErrInvalidStateTransition):
		// Its generation is unknown: kept (I6).
		_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, keptUnknownGeneration), now)
		return err
	case err != nil:
		return err
	}
	return s.removeFailedAuthorised(ctx, client, cfg, next, item, now)
}

// removeFailedAuthorised removes the item of a failed download whose
// cleanup is authorised, once the cleanup still stands.
func (s *Service) removeFailedAuthorised(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	if media, ok := jobMedia(job); ok {
		// An import of the media starting now would read the files.
		lock, err := fsjournal.LockMedia(ctx, s.store, media)
		if err != nil {
			return err
		}
		defer lock.Unlock()
	}
	if err := s.failedRemovalStands(ctx, client, cfg, job); err != nil {
		_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, err.Error()), now)
		return err
	}
	return s.removeAuthorised(ctx, client, job, item, job.Generation, now)
}

// jobMedia is the movie or series a job's download is for, if one is known.
func jobMedia(job sqlc.DownloadJob) (fsjournal.Media, bool) {
	switch {
	case job.MovieID.Valid:
		return fsjournal.Movie(job.MovieID.Int64), true
	case job.SeriesID.Valid:
		return fsjournal.Series(job.SeriesID.Int64), true
	}
	return fsjournal.Media{}, false
}

// failedRemovalStands checks, just before a failed download's cleanup is
// authorised or carried out, what the client would delete. A cleanup of
// the movie or series recorded before file operations named their job may
// still need the download's files. The client deletes by ID, so the ID
// must still name the failed item of the job's generation.
func (s *Service) failedRemovalStands(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob) error {
	if job.Generation == "" {
		return errors.New("the client named no generation for this download")
	}
	var pending bool
	var err error
	switch {
	case job.MovieID.Valid:
		pending, err = importer.MovieCleanupPending(ctx, s.store, job.MovieID.Int64)
	case job.SeriesID.Valid:
		pending, err = importer.SeriesCleanupPending(ctx, s.store, job.SeriesID.Int64)
	default:
		// A manual import may have read its files into any movie or
		// series, and nothing says which: its cleanup cannot be checked.
		return errors.New("the download names no movie or series, so whether an import still needs its files cannot be checked")
	}
	if err != nil {
		return err
	}
	if pending {
		return errors.New("file operations of this download's media are unfinished")
	}
	live, found, err := liveItemOf(ctx, client, cfg, job)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%q is no longer listed by the client", jobs.DetailsOf(job).ClientDownloadID)
	}
	if live.Status != download.ItemStatusFailed || download.Generation(cfg.Kind, live) != job.Generation {
		return fmt.Errorf("%q changed in the client before removal", strings.TrimSpace(live.DownloadID))
	}
	return nil
}

// liveItemOf lists the client again and returns the item a job's ID names
// now. The client removes by ID, so the ID must name exactly one item: as
// the client spells it for SABnzbd, whose IDs are case-sensitive, and
// regardless of case for the others.
func liveItemOf(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob) (download.DownloadItem, bool, error) {
	if cfg.Kind == domain.DownloadClientKindSABnzbd && strings.TrimSpace(job.ClientDownloadID) == "" {
		return download.DownloadItem{}, false, fmt.Errorf("the client's spelling of %q is not known yet", job.DownloadID)
	}
	items, err := client.GetItems(ctx)
	if err != nil {
		return download.DownloadItem{}, false, fmt.Errorf("recheck %q before removal: %w", job.DownloadID, err)
	}
	var match []download.DownloadItem
	for _, item := range items {
		if sameClientID(cfg.Kind, item.DownloadID, job) {
			match = append(match, item)
		}
	}
	switch len(match) {
	case 0:
		return download.DownloadItem{}, false, nil
	case 1:
		return match[0], true, nil
	}
	return download.DownloadItem{}, false, fmt.Errorf("the client lists %d items under %q", len(match), job.ClientDownloadID)
}

// sameClientID reports whether a listed ID names a job's item: exactly as
// the job recorded it for SABnzbd, regardless of case for the others.
func sameClientID(kind domain.DownloadClientKind, listed string, job sqlc.DownloadJob) bool {
	if kind == domain.DownloadClientKindSABnzbd {
		return strings.TrimSpace(listed) == strings.TrimSpace(job.ClientDownloadID)
	}
	return jobs.NormalizeDownloadID(listed) == job.DownloadID
}

// blocklistMetadataForJob is buildBlocklistMetadata over what the job's
// grab recorded, not over history.
func blocklistMetadataForJob(job sqlc.DownloadJob) blocklistMetadata {
	d := jobs.DetailsOf(job)
	var grabs []domain.HistoryEvent
	if g := grabInfoOf(job); job.Origin == string(domain.DownloadJobOriginGrab) && g.Title != "" {
		ev := domain.HistoryEvent{EventType: domain.HistoryEventGrabbed, SourceTitle: g.Title, Languages: g.Languages,
			Data: map[string]string{"indexer": d.Indexer, "torrentInfoHash": g.InfoHash, "publishedDate": g.PublishedDate}}
		if q := jobQuality(job); q != nil {
			ev.Quality = *q
		}
		grabs = append(grabs, ev)
	}
	return buildBlocklistMetadata(d.ClientDownloadID, d.Title, d.Protocol, d.Indexer, jobQuality(job), grabs)
}

// recordMovieFailure blocklists a failed movie download's release and
// records the failure in history, in one transaction.
func (s *Service) recordMovieFailure(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, failMsg string, now time.Time) error {
	meta := blocklistMetadataForJob(job)
	qualJSON, err := json.Marshal(meta.quality)
	if err != nil {
		return fmt.Errorf("marshal failed quality: %w", err)
	}
	langJSON, err := json.Marshal(meta.languages)
	if err != nil {
		return fmt.Errorf("marshal failed languages: %w", err)
	}
	dataJSON, err := json.Marshal(map[string]string{
		"message": failMsg, "downloadClient": cfg.Name, "indexer": meta.indexerName,
		"downloadClientId": strconv.FormatInt(cfg.ID, 10),
	})
	if err != nil {
		return fmt.Errorf("marshal failed history data: %w", err)
	}
	return s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if job.MovieID.Valid {
			if _, err := q.CreateBlocklistItem(ctx, sqlc.CreateBlocklistItemParams{
				MovieID: job.MovieID.Int64, SourceTitle: meta.sourceTitle, QualityJson: string(qualJSON),
				LanguagesJson: string(langJSON), Protocol: string(item.Protocol), Indexer: meta.indexerName,
				TorrentInfohash: meta.infoHash, Message: failMsg, PublishedDate: meta.pubDateNull,
				Date: now.Format(time.RFC3339Nano),
			}); err != nil {
				return fmt.Errorf("insert blocklist item: %w", err)
			}
		}
		if _, err := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			MovieID: job.MovieID, SourceTitle: meta.sourceTitle, QualityJson: string(qualJSON),
			LanguagesJson: string(langJSON), EventType: string(domain.HistoryEventFailed),
			DownloadID: item.DownloadID, DataJson: string(dataJSON), Date: now.Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("insert failed history event: %w", err)
		}
		return nil
	})
}

// removeForUser removes a job's item from its client because the user
// asked: the request is the authority, whatever the job's generation. The
// item is the one the client lists now under the job's ID and generation;
// one it no longer lists needs no removal.
func (s *Service) removeForUser(ctx context.Context, job sqlc.DownloadJob, now time.Time) error {
	client, cfg, err := s.clientFor(ctx, job.ClientID)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobIgnore, "", now)
		return err
	}
	if err != nil {
		return err
	}
	item, found, err := liveItemOf(ctx, client, cfg, job)
	if err != nil {
		return fmt.Errorf("remove %q from %q: %w", job.DownloadID, cfg.Name, err)
	}
	gen := download.Generation(cfg.Kind, item)
	if !found || (job.Generation != "" && gen != job.Generation) {
		_, err = jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobVanish, "", now)
		return err
	}
	authorised, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobUserRemove, gen, now)
	if err != nil {
		return err
	}
	return s.removeAuthorised(ctx, client, authorised, item, gen, now)
}

// resumeUserRemoval carries out a user's removal that was cut short, for
// the generation the user's request saw, after listing the client again.
// One of unknown generation cannot be told from a later item under its ID:
// it is dropped, never replayed, and the user asks again.
func (s *Service) resumeUserRemoval(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, now time.Time) error {
	if job.Generation == "" {
		_, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobIgnore, "", now)
		return err
	}
	item, found, err := liveItemOf(ctx, client, cfg, job)
	if err != nil {
		return err
	}
	if !found || download.Generation(cfg.Kind, item) != job.Generation {
		// Its item is gone; the listing that misses it ends the job.
		return nil
	}
	return s.removeAuthorised(ctx, client, job, item, job.Generation, now)
}

// clientFor builds the client of a configured download client.
func (s *Service) clientFor(ctx context.Context, clientID int64) (download.Client, domain.DownloadClientConfig, error) {
	row, err := s.store.ReadQueries().GetDownloadClient(ctx, clientID)
	if err != nil {
		return nil, domain.DownloadClientConfig{}, err
	}
	entry, err := downloadClientEntryFromSQLC(row)
	if err != nil {
		return nil, domain.DownloadClientConfig{}, err
	}
	client, err := s.buildDownloadClient(entry)
	if err != nil {
		return nil, entry.cfg, fmt.Errorf("build download client %q: %w", entry.cfg.Name, err)
	}
	return client, entry.cfg, nil
}

// sameListedID reports whether two listed IDs name one item: exactly for
// SABnzbd, whose IDs are case-sensitive, regardless of case for the others.
func sameListedID(kind domain.DownloadClientKind, a, b string) bool {
	if kind == domain.DownloadClientKindSABnzbd {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// sameLiveItem lists the client again and checks it still reports the item
// that was proven, unchanged: a re-added item reuses the ID.
func sameLiveItem(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, proven download.DownloadItem) error {
	items, err := client.GetItems(ctx)
	if err != nil {
		return fmt.Errorf("recheck %q before removal: %w", proven.DownloadID, err)
	}
	for _, live := range items {
		if !sameListedID(cfg.Kind, live.DownloadID, proven.DownloadID) {
			continue
		}
		if live.Title != proven.Title || live.OutputPath != proven.OutputPath ||
			download.Generation(cfg.Kind, live) != download.Generation(cfg.Kind, proven) ||
			live.Status != download.ItemStatusCompleted || !live.CanBeRemoved {
			return fmt.Errorf("%w: %q changed in the client before removal", importer.ErrEpisodeDownloadUnproven, proven.DownloadID)
		}
		return nil
	}
	return fmt.Errorf("%w: %q is no longer listed by the client", importer.ErrEpisodeDownloadUnproven, proven.DownloadID)
}

// grabJob records a grab as its job, in the grab's transaction. A grab the
// client names like a job still waiting for its item is that job: the
// client added nothing new. A client that names no download creates none.
func grabJob(ctx context.Context, q *sqlc.Queries, clientID int64, downloadID string, mediaType domain.MediaType, target jobs.Details,
	release domain.ReleaseInfo, quality domain.QualityModel, grab grabInfo, now time.Time) (sqlc.DownloadJob, error) {
	if strings.TrimSpace(downloadID) == "" {
		return sqlc.DownloadJob{}, nil
	}
	if open, err := jobs.Find(ctx, q, clientID, downloadID, ""); err == nil && open.Generation == "" &&
		slices.Contains([]domain.DownloadJobState{domain.DownloadJobGrabbed, domain.DownloadJobDownloading, domain.DownloadJobCompleted,
			domain.DownloadJobImporting, domain.DownloadJobImportBlocked}, domain.DownloadJobState(open.State)) {
		return open, nil
	}
	grabJSON, err := json.Marshal(grab)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("marshal grab: %w", err)
	}
	return jobs.Create(ctx, q, jobs.New{
		ClientID: clientID, DownloadID: downloadID, ClientDownloadID: downloadID,
		Origin: domain.DownloadJobOriginGrab, MediaType: mediaType, MovieID: target.MovieID,
		SeriesID: target.SeriesID, EpisodeIDs: target.EpisodeIDs, SeasonNumber: target.SeasonNumber,
		ReleaseTitle: release.Title, Protocol: release.Protocol, Indexer: release.Indexer,
		QualityJSON: qualityJSON(quality), Size: release.Size, GrabJSON: string(grabJSON),
		State: domain.DownloadJobGrabbed, AddedAt: now,
	}, now)
}
