package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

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

// jobOf returns the job of a listed item, if one exists. An error means
// the lookup failed, not that nothing tracks the item.
func (s *Service) jobOf(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem) (sqlc.DownloadJob, bool, error) {
	job, err := jobs.Find(ctx, s.store.ReadQueries(), cfg.ID, item.DownloadID, download.Generation(cfg.Kind, item))
	if errors.Is(err, sql.ErrNoRows) {
		return sqlc.DownloadJob{}, false, nil
	}
	if err != nil {
		return sqlc.DownloadJob{}, false, fmt.Errorf("find the job of download %s on client %d: %w", item.DownloadID, cfg.ID, err)
	}
	return job, true, nil
}

// trackItem matches an item the client lists to its job, creating one with
// create for an item nothing tracks, and moves the job along as the client
// reports the item: listed, completed, or downloading again. Failure and
// import are the full poll's. It records the item's details, with target
// filling in what the job does not know yet, and its live progress, and
// reports whether the queue entry changed.
func (s *Service) trackItem(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem, known sqlc.DownloadJob, now time.Time,
	create func(gen string) (sqlc.DownloadJob, error), target func(*jobs.Details)) (sqlc.DownloadJob, bool, error) {
	gen := download.Generation(cfg.Kind, item)
	// known is the job the caller already found for the item, if any.
	job := known
	var err error
	if job.ID == 0 {
		job, err = jobs.Find(ctx, s.store.ReadQueries(), cfg.ID, item.DownloadID, gen)
	}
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
		if job, err = s.setJobDetails(ctx, job, next, now); err != nil {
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

// createExternalJob tracks an item nothing grabbed, as the client first
// shows it, with the target its title names.
func (s *Service) createExternalJob(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem, gen string, mediaType domain.MediaType, target jobs.Details, now time.Time) (sqlc.DownloadJob, error) {
	// An item first seen failed starts downloading: the full poll fails it
	// as it fails any other, recording, blocklisting and retrying once.
	state := domain.DownloadJobDownloading
	if item.Status == download.ItemStatusCompleted {
		state = domain.DownloadJobCompleted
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
	return s.setJobDetails(ctx, job, d, now)
}

// setJobDetails writes the details d, derived from the row read, merged
// onto the job as it is now: a grab that adopted the job since keeps its
// target and details.
func (s *Service) setJobDetails(ctx context.Context, read sqlc.DownloadJob, d jobs.Details, now time.Time) (sqlc.DownloadJob, error) {
	var job sqlc.DownloadJob
	err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		var err error
		job, err = jobs.MergeDetails(ctx, q, read.ID, jobs.DetailsOf(read), d, now)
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

// vanishJobs ends every live job of a client whose item the client no
// longer lists once listings have missed it vanishMissesBeforeGone times in
// a row: removed if its removal was authorised, gone otherwise.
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
		// An authorised removal is permission, not proof the client
		// removed anything: its item must be missed as often.
		if s.progress.missed(job.ID) < vanishMissesBeforeGone {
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

// pollJob does what the full poll does with a tracked item: handles its
// failure, imports it, and removes it once that is proven.
func (s *Service) pollJob(ctx context.Context, p *clientPoll, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	state := domain.DownloadJobState(job.State)
	if state == domain.DownloadJobRemovalAuthorised && job.Removal == string(domain.DownloadJobRemovalFailed) {
		if !p.cfg.RemoveFailedDownloads {
			// Failed-download removal was turned off since: the cleanup
			// waits for it to be on again, and the download stays.
			return nil
		}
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
		if unfinished, err := a.importUnfinished(ctx, job); err != nil || unfinished {
			// An import of these files has not finished: the client's
			// failure is not acted on, and the files stay for it.
			return err
		}
		switch state {
		case domain.DownloadJobGrabbed, domain.DownloadJobDownloading, domain.DownloadJobCompleted, domain.DownloadJobImportBlocked:
			var err error
			if job, err = s.failJob(ctx, p.cfg, a, job, item, now); err != nil {
				return err
			}
			p.res.Failed++
			a.retryLater(job)
		}
		if domain.DownloadJobState(job.State) == domain.DownloadJobFailed && p.cfg.RemoveFailedDownloads {
			return s.removeFailedDownload(ctx, p.client, p.cfg, job, item, now)
		}
		return nil
	case download.ItemStatusCompleted:
	default:
		return nil
	}
	fresh := false
	switch state {
	case domain.DownloadJobCompleted, domain.DownloadJobImportBlocked, domain.DownloadJobImporting:
		if !a.completedHandling() {
			return nil
		}
		var err error
		if job, fresh, err = s.importJob(ctx, p, a, job, item, now); err != nil {
			return err
		}
		if domain.DownloadJobState(job.State) != domain.DownloadJobImported {
			return nil
		}
		fallthrough
	case domain.DownloadJobImported, domain.DownloadJobRemovalAuthorised:
		return s.finishImported(ctx, p, a, job, item, fresh, now)
	}
	return nil
}

// keptUnknownGeneration is the message of a download Telecine never
// removes because its client names no generation for it.
const keptUnknownGeneration = "The download client gives no way to tell this download from a later one with the same ID, so Telecine never removes it. Remove it in the client once it is no longer needed."

// noRemoval says why an imported job's download stays when no removal is
// attempted: its client names no generation for it, with completed-download
// removal on. A reason from an earlier attempt to remove it no longer holds.
// Other messages, such as an import's warnings, stay.
func (s *Service) noRemoval(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, now time.Time) error {
	var want []string
	if job.Generation == "" && cfg.RemoveCompletedDownloads && domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		want = []string{keptUnknownGeneration}
	}
	_, err := s.setJobMessage(ctx, job, keptInClientTitle, want, now)
	return err
}

// setJobMessage replaces a job's message titled title with one of msgs,
// or drops it when there are none, and keeps its other messages.
func (s *Service) setJobMessage(ctx context.Context, job sqlc.DownloadJob, title string, msgs []string, now time.Time) (sqlc.DownloadJob, error) {
	var out []domain.TrackedDownloadStatusMessage
	for _, m := range jobs.DetailsOf(job).Messages {
		if m.Title != title {
			out = append(out, m)
		}
	}
	if len(msgs) > 0 {
		out = append(out, domain.TrackedDownloadStatusMessage{Title: title, Messages: msgs})
	}
	return s.setJobMessages(ctx, job, out, now)
}

// importCleanupUnfinished titles the message of an imported job whose
// import committed but whose file cleanup has not finished.
const importCleanupUnfinished = "Import cleanup unfinished"

// importKeptPart titles the message of an imported job whose download
// holds what the import did not take: the import is not whole.
const importKeptPart = "Import blocked"

func hasMessage(job sqlc.DownloadJob, title string) bool {
	return slices.ContainsFunc(jobs.DetailsOf(job).Messages, func(m domain.TrackedDownloadStatusMessage) bool { return m.Title == title })
}

// finishImported does what is left of an imported download. An import
// whose cleanup did not finish (its job says so, or the file journal has
// open operations of this job) has it retried, as the next import of the
// movie or series would: the download counts as blocked until it finishes,
// and as imported, and the client told, when it does. Then, with completed-download removal on,
// the download is removed from its client once the import is proven for
// the item the client lists now: the job is authorised, the client removes
// the item, and the job is removed. The media's lock is held throughout, so
// nothing changes the library between the proof and the removal. A job
// authorised before a restart is proven again. fresh is an import that
// finished in this poll; the client is told an import finished only when
// the item stays, after the removal was tried, and a recheck of the
// client, the removal's own or one just before telling it, still lists the
// imported item under its ID, since telling it (a qBittorrent post-import
// category) can take the item out of the listing that proves it, or out
// of the listing of a replacement re-added under the same ID.
//
// A client that says telling it does nothing (download.ImportMarker with
// no post-import category) is neither rechecked nor told. One that moves a
// marked item to its post-import category is told again, on a later poll
// that still lists the imported item outside that category: telling it
// failed, or its recheck could not list the client.
func (s *Service) finishImported(ctx context.Context, p *clientPoll, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, fresh bool, now time.Time) error {
	postImport, marker := "", false
	if m, ok := p.client.(download.ImportMarker); ok {
		postImport, marker = strings.TrimSpace(m.PostImportCategory()), true
	}
	noop := marker && postImport == ""
	mark, removed, rechecked := fresh && !noop, false, false
	defer func() {
		if !mark || removed {
			return
		}
		if !rechecked {
			if _, err := sameListedItem(ctx, p.client, p.cfg, item); err != nil {
				return
			}
		}
		_ = p.client.MarkItemAsImported(ctx, item.DownloadID)
	}()
	media, known := jobMedia(job)
	if !known || !a.owns(job) {
		return nil
	}
	flagged := hasMessage(job, importCleanupUnfinished)
	// Only this job's operations: another download of the media with
	// cleanup to finish is that download's, and settling the media below
	// still finishes it before anything is removed.
	open, err := s.store.ReadQueries().CountOpenFileOpsForJob(ctx, sql.NullInt64{Int64: job.ID, Valid: true})
	if err != nil {
		return err
	}
	cleanup := flagged || open > 0
	remove := p.cfg.RemoveCompletedDownloads && item.CanBeRemoved && job.Generation != ""
	// Still listed by this poll as this job's own item, of its generation,
	// so not marked: a candidate to tell again. The poll's listing is a
	// snapshot, so the client is rechecked before it is told, as for a
	// fresh import. Only for remarkWindow after the import, so a mark that
	// keeps failing is not sent forever, and imports older than a
	// post-import category set since are left alone. An import that kept
	// part of the download is not whole, and is never told, as on its own
	// poll: it says so, or, its warning never written, its whole import
	// cannot be proven below.
	remark := !fresh && marker && !noop && domain.DownloadJobState(job.State) == domain.DownloadJobImported && !hasMessage(job, importKeptPart) &&
		job.Generation != "" && download.Generation(p.cfg.Kind, item) == job.Generation &&
		job.ImportedAt.Valid && now.Sub(jobTime(job.ImportedAt.String)) < remarkWindow &&
		!strings.EqualFold(strings.TrimSpace(item.Category), postImport)
	if !cleanup && !remove && !remark {
		return s.noRemoval(ctx, p.cfg, job, now)
	}
	if !a.loaded(job) {
		return nil
	}
	lock, err := fsjournal.LockMedia(ctx, s.store, media)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	gen := download.Generation(p.cfg.Kind, item)
	unfinished, proof, err := a.settle(ctx, p, lock, job, item)
	if err != nil {
		return err
	}
	if !cleanup && !remove {
		// A later mark is told only for an import proven whole, as a
		// removal would prove it, whatever named its targets.
		if unfinished == nil && proof == nil {
			proof = a.proveWhole(ctx, p, lock, job, item)
		}
		mark = unfinished == nil && proof == nil
		return s.noRemoval(ctx, p.cfg, job, now)
	}
	if cleanup {
		if unfinished != nil {
			p.res.Blocked++
			_, err := s.setJobMessage(ctx, job, importCleanupUnfinished, []string{unfinished.Error()}, now)
			return err
		}
		if !fresh {
			p.res.Imported++
			// Told only for an import proven whole, as a later mark is:
			// an import whose cleanup failed never wrote whether it kept
			// part of the download. Removal below still needs its own
			// proof.
			whole := proof
			if whole == nil {
				whole = a.proveWhole(ctx, p, lock, job, item)
			}
			mark = !noop && whole == nil
		}
		if flagged {
			if job, err = s.setJobMessage(ctx, job, importCleanupUnfinished, nil, now); err != nil {
				return err
			}
		}
	}
	if !remove {
		return s.noRemoval(ctx, p.cfg, job, now)
	}
	if proof == nil {
		proof = a.proveRemoval(ctx, p, lock, job, item)
	}
	if proof == nil {
		proof = sameLiveItem(ctx, p.client, p.cfg, item)
		rechecked = proof == nil
		if errors.Is(proof, errNotTheProvenItem) {
			// The item the client lists now was not imported.
			mark = false
		}
	}
	if proof != nil {
		if domain.DownloadJobState(job.State) == domain.DownloadJobRemovalAuthorised && job.Removal == string(domain.DownloadJobRemovalImport) {
			if job, err = jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobProofLost, gen, now); err != nil {
				return err
			}
		}
		_, err := s.setJobMessage(ctx, job, keptInClientTitle, []string{proof.Error()}, now)
		return err
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		if job, err = jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobAuthorise, gen, now); err != nil {
			return err
		}
	}
	if err := s.removeAuthorised(ctx, p.client, job, item, gen, now); err != nil {
		if keptByClient(err) {
			return nil
		}
		// The job stays authorised and the next poll removes the item:
		// telling the client the import finished could take the item out
		// of the listing that retry needs.
		mark = false
		return err
	}
	removed = true
	return nil
}

// failJob records a failed download: the release is blocklisted and
// recorded failed in history and the job fails, in one transaction, and
// its adapter is told.
func (s *Service) failJob(ctx context.Context, cfg domain.DownloadClientConfig, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, error) {
	failMsg := strings.TrimSpace(item.Message)
	if failMsg == "" {
		failMsg = "Download failed"
	}
	// The failure's history and blocklist and the job's failed state
	// commit together: a crash between them would record the failure
	// again on the next poll. They are recorded from the job as it is in
	// that transaction, not as the poll read it: a grab may have adopted
	// it since, giving it its target and release.
	var next sqlc.DownloadJob
	err := s.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		cur, err := q.GetDownloadJob(ctx, job.ID)
		if err != nil {
			return fmt.Errorf("get download job %d: %w", job.ID, err)
		}
		if err := a.recordFailure(ctx, q, cur, failMsg, &failureHistory{cfg: cfg, downloadID: item.DownloadID}, now); err != nil {
			return err
		}
		next, err = jobs.Transition(ctx, q, job.ID, domain.DownloadJobClientFailed, download.Generation(cfg.Kind, item), now)
		return err
	})
	if err != nil {
		return job, err
	}
	a.failed(ctx, cfg, next, item, failMsg, now)
	return s.setJobMessages(ctx, next, message("Download failed", failMsg), now)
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

type blocklistMetadata struct {
	sourceTitle string
	quality     domain.QualityModel
	languages   []domain.Language
	indexerName string
	infoHash    string
	pubDateNull sql.NullString
}

func buildBlocklistMetadata(
	downloadID, title string,
	protocol domain.Protocol,
	indexerName string,
	trackedQuality *domain.QualityModel,
	dlHistory []domain.HistoryEvent,
) blocklistMetadata {
	sourceTitle := strings.TrimSpace(title)
	quality := parser.ParseQuality(sourceTitle)
	if trackedQuality != nil && trackedQuality.Quality.ID != 0 {
		quality = *trackedQuality
	}
	langs := parser.ParseLanguages(sourceTitle)
	var infoHash string
	var pubDateNull sql.NullString

	if grabbed := latestHistoryEventOfType(dlHistory, domain.HistoryEventGrabbed); grabbed != nil {
		if strings.TrimSpace(grabbed.SourceTitle) != "" {
			sourceTitle = grabbed.SourceTitle
		}
		if grabbed.Quality.Quality.ID != 0 {
			quality = grabbed.Quality
		}
		if len(grabbed.Languages) > 0 {
			langs = grabbed.Languages
		}
		if idx := grabbed.Data["indexer"]; idx != "" {
			indexerName = idx
		}
		if h := grabbed.Data["torrentInfoHash"]; h != "" {
			infoHash = strings.ToUpper(h)
		}
		if pd := strings.TrimSpace(grabbed.Data["publishedDate"]); pd != "" {
			pubDateNull = sql.NullString{String: pd, Valid: true}
		}
	}

	if infoHash == "" && protocol == domain.ProtocolTorrent && isHexHash(downloadID) {
		infoHash = strings.ToUpper(strings.TrimSpace(downloadID))
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}
	if sourceTitle == "" {
		sourceTitle = downloadID
	}

	return blocklistMetadata{
		sourceTitle: sourceTitle,
		quality:     quality,
		languages:   langs,
		indexerName: indexerName,
		infoHash:    infoHash,
		pubDateNull: pubDateNull,
	}
}

func latestHistoryEventOfType(events []domain.HistoryEvent, eventType domain.HistoryEventType) *domain.HistoryEvent {
	var latest *domain.HistoryEvent
	for i := range events {
		if events[i].EventType != eventType {
			continue
		}
		if latest == nil || events[i].Date.After(latest.Date) {
			latest = &events[i]
		}
	}
	return latest
}

// sameGrabTarget reports whether a job is of the target a grab is for:
// the same movie, or the same series, season and episodes in any order.
func sameGrabTarget(job sqlc.DownloadJob, mediaType domain.MediaType, target jobs.Details) bool {
	if job.MediaType != string(mediaType) || job.MovieID.Int64 != target.MovieID || job.SeriesID.Int64 != target.SeriesID {
		return false
	}
	d := jobs.DetailsOf(job)
	if len(d.EpisodeIDs) > 0 || len(target.EpisodeIDs) > 0 {
		// A grab's season is its first episode's, which depends on the
		// episodes' order: the episodes alone name the target.
		have, want := slices.Clone(d.EpisodeIDs), slices.Clone(target.EpisodeIDs)
		slices.Sort(have)
		slices.Sort(want)
		return slices.Equal(slices.Compact(have), slices.Compact(want))
	}
	return (d.SeasonNumber == nil) == (target.SeasonNumber == nil) && (d.SeasonNumber == nil || *d.SeasonNumber == *target.SeasonNumber)
}

// fillsGrabTarget reports whether a grab's target only fills in what a
// job knows of its own: each part the job names (movie, series, episodes
// in any order, or a season when it names no episodes) is the grab's.
func fillsGrabTarget(job sqlc.DownloadJob, target jobs.Details) bool {
	if job.MovieID.Valid && job.MovieID.Int64 != target.MovieID || job.SeriesID.Valid && job.SeriesID.Int64 != target.SeriesID {
		return false
	}
	d := jobs.DetailsOf(job)
	if len(d.EpisodeIDs) > 0 {
		have, want := slices.Clone(d.EpisodeIDs), slices.Clone(target.EpisodeIDs)
		slices.Sort(have)
		slices.Sort(want)
		return slices.Equal(slices.Compact(have), slices.Compact(want))
	}
	return d.SeasonNumber == nil || target.SeasonNumber != nil && *d.SeasonNumber == *target.SeasonNumber
}

// errGrabOfFailedDownload is a grab the client named like a live job whose
// item it lists failed: it added nothing, and the full poll fails that job.
var errGrabOfFailedDownload = errors.New("the download client has already failed this release")

// refuseFailedDownload refuses a grab that grabJob found to be a live job
// the client last listed failed, so a search tries its next release rather
// than counting the failed item as its grab. recordGrab checks the refusal
// against the client again.
func (s *Service) refuseFailedDownload(job sqlc.DownloadJob) error {
	if p, seen := s.progress.get(job.ID); job.ID > 0 && seen && p.failed {
		return fmt.Errorf("%w: %s is download job %d", errGrabOfFailedDownload, job.DownloadID, job.ID)
	}
	return nil
}

// recordGrab runs a grab's transaction, record, which sets *job. A refusal
// on the failure the last listing showed is checked against the client
// again, outside the transaction: an item the client lists unfailed now
// has its progress replaced by the listing, and the grab is recorded as
// that download's. One the client still lists failed, or does not list,
// or a listing that fails, leaves the refusal.
func (s *Service) recordGrab(ctx context.Context, g submittedGrab, job *sqlc.DownloadJob, listing *grabListing, record func(q *sqlc.Queries) error) error {
	err := s.store.WithTx(ctx, record)
	if errors.Is(err, errGrabNeedsListing) {
		// Listed outside the transaction, then recorded again knowing
		// which item the client has under the grab's ID now.
		if lerr := listing.list(ctx, g); lerr != nil {
			// Which item the client has under the ID is not known: the
			// grab is not recorded, rather than recorded as a new job of
			// an item the client may already have under another one.
			return lerr
		}
		err = s.store.WithTx(ctx, record)
	}
	if !errors.Is(err, errGrabOfFailedDownload) || g.client == nil {
		return err
	}
	items, lerr := g.client.GetItems(ctx)
	if lerr != nil {
		return err
	}
	for _, item := range items {
		if !sameClientID(g.cfg.Kind, item.DownloadID, *job) {
			continue
		}
		if item.Status == download.ItemStatusFailed {
			return err
		}
		s.progress.set(job.ID, progressOf(item, job.Size))
		return s.store.WithTx(ctx, record)
	}
	return err
}

// remarkWindow is how long after its import an import the client still
// lists unmarked is told again.
const remarkWindow = 24 * time.Hour

// errGrabNeedsListing is a grab the client named like a job bound to an
// item: whether the client still has that item, or replaced it, is known
// only from a listing.
var errGrabNeedsListing = errors.New("the grab's job depends on the item the client lists")

// grabListing is the item a client lists under a grab's ID, looked up once
// when a job bound to an item under that ID could be the grab's.
type grabListing struct {
	listed bool
	// generation is the listed item's, when found is set.
	generation string
	found      bool
}

// list lists the client for the item under the grab's ID. A listing that
// does not show the item finds nothing, which confirms no job; one that
// fails is an error.
func (l *grabListing) list(ctx context.Context, g submittedGrab) error {
	l.listed = true
	if g.client == nil {
		return nil
	}
	items, err := g.client.GetItems(ctx)
	if err != nil {
		return fmt.Errorf("list %q to record its grab of %q: %w", g.cfg.Name, g.downloadID, err)
	}
	for _, item := range items {
		if sameListedID(g.cfg.Kind, item.DownloadID, g.downloadID) {
			l.generation, l.found = download.Generation(g.cfg.Kind, item), true
			return nil
		}
	}
	return nil
}

// errGrabConflict is a grab the client named like a live job of another
// target: the client added nothing new for this grab.
var errGrabConflict = errors.New("the download client named this grab like a download of another movie or series")

// grabJob records a grab as its job, in the grab's transaction. A grab the
// client names like a job still on its way (waiting for its item, or bound
// to the item the client has now) is that job: the client added nothing
// new. One of another target (another movie or series, or other episodes
// or season of the series) is a conflict, which rolls the grab's
// transaction back. A job past its import may be of an item the client has
// since replaced under the same name, so the grab gets its own job, which
// the next listing binds to a new item or, if there is none, ends. A client
// that names no download creates no job. A job bound to an item is the
// grab's only while the client lists that item under the ID: one it
// replaced (removed, and the release added again) is not, and the grab
// gets its own job for the new item. Telling which needs a listing, done
// outside the transaction: without one, grabJob fails with
// errGrabNeedsListing. Only a listing that shows the job's own item under
// the ID makes the bound job the grab's; one that does not show the item
// yet gives the grab its own job, which the next listing binds, and one
// that fails records no grab.
//
// since is when the grab began, before the client was asked to add it. A
// poll that listed the new item before the grab was recorded created an
// external job for it; that job, made since and of this media type, is
// the grab's, and takes its target and details, while no import has
// started on it and it names no other target.
func grabJob(ctx context.Context, q *sqlc.Queries, clientID int64, downloadID string, mediaType domain.MediaType, target jobs.Details,
	release domain.ReleaseInfo, quality domain.QualityModel, grab grabInfo, listing *grabListing, since, now time.Time) (sqlc.DownloadJob, error) {
	if strings.TrimSpace(downloadID) == "" {
		return sqlc.DownloadJob{}, nil
	}
	live, err := jobs.Live(ctx, q)
	if err != nil {
		return sqlc.DownloadJob{}, err
	}
	grabJSON, err := json.Marshal(grab)
	if err != nil {
		return sqlc.DownloadJob{}, fmt.Errorf("marshal grab: %w", err)
	}
	n := jobs.New{
		ClientID: clientID, DownloadID: downloadID, ClientDownloadID: downloadID,
		Origin: domain.DownloadJobOriginGrab, MediaType: mediaType, MovieID: target.MovieID,
		SeriesID: target.SeriesID, EpisodeIDs: target.EpisodeIDs, SeasonNumber: target.SeasonNumber,
		ReleaseTitle: release.Title, Protocol: release.Protocol, Indexer: release.Indexer,
		QualityJSON: qualityJSON(quality), Size: release.Size, GrabJSON: string(grabJSON),
		State: domain.DownloadJobGrabbed, AddedAt: now,
	}
	if polled := polledSince(live, clientID, downloadID, since); len(polled) == 1 && polled[0].MediaType == string(mediaType) &&
		fillsGrabTarget(polled[0], target) {
		// A job a poll made since the grab began is the grab's while
		// nothing has been imported from it and it names no other target.
		// Otherwise, as for a client that named an item it already had,
		// the job stands as it is and the grab is checked against it.
		if job, ok, err := jobs.AdoptGrab(ctx, q, polled[0].ID, n, now); err != nil || ok {
			return job, err
		}
	}
	id := jobs.NormalizeDownloadID(downloadID)
	for _, job := range live {
		if job.ClientID != clientID || job.DownloadID != id {
			continue
		}
		open := slices.Contains([]domain.DownloadJobState{domain.DownloadJobGrabbed, domain.DownloadJobDownloading, domain.DownloadJobCompleted,
			domain.DownloadJobImporting, domain.DownloadJobImportBlocked}, domain.DownloadJobState(job.State))
		if !open {
			continue
		}
		if job.Generation != "" {
			if !listing.listed {
				return sqlc.DownloadJob{}, errGrabNeedsListing
			}
			if !listing.found || listing.generation != job.Generation {
				// The client does not list the job's item under the ID: it
				// replaced it, or the new item is not listed yet. The grab
				// gets its own job, which the next listing binds to
				// whatever item the client has; one the client never adds
				// ends.
				continue
			}
		}
		if !sameGrabTarget(job, mediaType, target) {
			return sqlc.DownloadJob{}, fmt.Errorf("%w: %s is download job %d", errGrabConflict, downloadID, job.ID)
		}
		return job, nil
	}
	return jobs.Create(ctx, q, n, now)
}

// polledSince lists the live external jobs of a client's download ID that
// a poll created at or after since.
func polledSince(live []sqlc.DownloadJob, clientID int64, downloadID string, since time.Time) []sqlc.DownloadJob {
	id := jobs.NormalizeDownloadID(downloadID)
	var out []sqlc.DownloadJob
	for _, j := range live {
		if j.ClientID == clientID && j.DownloadID == id && j.Origin == string(domain.DownloadJobOriginExternal) &&
			!jobTime(j.CreatedAt).Before(since) {
			out = append(out, j)
		}
	}
	return out
}

// importJob imports a completed download: the adapter says whether it can
// be imported and runs the import, and the job is left imported, with its
// cleanup unfinished, or blocked. fresh is an import that finished whole.
func (s *Service) importJob(ctx context.Context, p *clientPoll, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, bool, error) {
	if title, msg := a.importable(ctx, job, item); title != "" {
		p.res.Blocked++
		job, err := s.blockJob(ctx, job, title, msg, now)
		return job, false, err
	}
	if hasMessage(job, importKeptPart) {
		// A block's message says nothing of the import that starts now.
		// Left on a job this import leaves imported, before its own
		// messages are written, it would read as a kept part.
		var err error
		if job, err = s.setJobMessage(ctx, job, importKeptPart, nil, now); err != nil {
			return job, false, err
		}
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImporting {
		// An import this process did not finish: the journal recovered
		// it. It starts again.
		next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportFailed, "", now)
		if err != nil {
			return job, false, err
		}
		job = next
	}
	started, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportStarted, download.Generation(p.cfg.Kind, item), now)
	if err != nil {
		return job, false, err
	}
	job, out, err := a.importDownload(ctx, p, started, item, now)
	if err != nil {
		return job, false, err
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		if out.committedErr != nil {
			// The import committed; its cleanup did not finish. Finishing
			// the job retries it and counts the download blocked until it
			// is done; until then nothing proves the download may go.
			job, err := s.setJobMessages(ctx, job, append(message(importCleanupUnfinished, out.committedErr.Error()), out.kept...), now)
			return job, false, err
		}
		if out.keepErr != nil {
			// Everything targeted is in the library, but the download
			// holds what the import did not take: it stays, and says why.
			p.res.Blocked++
			job, err := s.setJobMessages(ctx, job, append(message(importKeptPart, out.keepErr.Error()), out.kept...), now)
			return job, false, err
		}
		p.res.Imported++
		job, err := s.setJobMessages(ctx, job, out.kept, now)
		return job, true, err
	}
	p.res.Blocked++
	job, err = s.blockJob(ctx, job, out.title, out.err.Error(), now)
	return job, false, err
}

// releaseTitle is the title a job's release was grabbed under, or the
// client's title of an item nothing grabbed.
func releaseTitle(job sqlc.DownloadJob, item download.DownloadItem) string {
	if g := grabInfoOf(job); strings.TrimSpace(g.Title) != "" {
		return g.Title
	}
	return item.Title
}

// trackJob matches an item the client lists to its job, creating an
// external job for an item nothing tracks; see trackItem. known is what the
// item's job, if it has one, already records.
func (s *Service) trackJob(ctx context.Context, cfg domain.DownloadClientConfig, a mediaAdapter, known sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, bool, error) {
	if err := a.prepare(ctx, item.Title, known.SeriesID.Int64); err != nil {
		return sqlc.DownloadJob{}, false, err
	}
	target := func(d *jobs.Details) { a.target(item.Title, d) }
	return s.trackItem(ctx, cfg, item, known, now,
		func(gen string) (sqlc.DownloadJob, error) {
			var d jobs.Details
			target(&d)
			return s.createExternalJob(ctx, cfg, item, gen, a.mediaType(), d, now)
		}, target)
}

const keptInClientTitle = "Download kept in client"
