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
		return sqlc.DownloadJob{}, false, fmt.Errorf("find the job of download %s: %w", item.DownloadID, err)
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

// createExternalJob tracks an item nothing grabbed, as the client first
// shows it, with the target its title names.
func (s *Service) createExternalJob(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem, gen string, mediaType domain.MediaType, target jobs.Details, now time.Time) (sqlc.DownloadJob, error) {
	// An item first listed as failed starts as downloading: the full poll
	// then fails it as it fails any other, recording the failure once.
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

// pollJob does what the full poll does with a tracked item: handles its
// failure, imports it, and removes it once that is proven.
func (s *Service) pollJob(ctx context.Context, p *clientPoll, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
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
	justImported := false
	switch state {
	case domain.DownloadJobCompleted, domain.DownloadJobImportBlocked, domain.DownloadJobImporting:
		if !a.completedHandling() {
			return nil
		}
		var err error
		if job, err = s.importJob(ctx, p, a, job, item, now); err != nil {
			return err
		}
		if domain.DownloadJobState(job.State) != domain.DownloadJobImported {
			return nil
		}
		justImported = true
		fallthrough
	case domain.DownloadJobImported, domain.DownloadJobRemovalAuthorised:
		return s.finishImported(ctx, p, a, job, item, justImported, now)
	}
	return nil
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

// finishImported does what is left of an imported download. An import
// whose cleanup did not finish has it retried, as the next import of the
// movie or series would: the download counts as blocked until it finishes,
// and as imported when it does. Then, with completed-download removal on,
// the download is removed from its client once the import is proven for
// the item the client lists now: the job is authorised, the client removes
// the item, and the job is removed. The media's lock is held throughout, so
// nothing changes the library between the proof and the removal. A job
// authorised before a restart is proven again.
//
// A download the poll removes is marked imported, which can give it a
// post-import category, only once it is kept: by the poll that imported
// it or finished its cleanup.
func (s *Service) finishImported(ctx context.Context, p *clientPoll, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, justImported bool, now time.Time) error {
	media, known := jobMedia(job)
	if !known || !a.owns(job) {
		return nil
	}
	cleanup := hasMessage(job, importCleanupUnfinished)
	remove := removesCompleted(p.cfg, item) && job.Generation != ""
	if !cleanup && !remove {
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
	proof, err := a.settle(ctx, p, lock, job, item, cleanup)
	if err != nil {
		return err
	}
	if cleanup {
		if proof != nil {
			p.res.Blocked++
			_, err := s.setJobMessages(ctx, job, message(importCleanupUnfinished, proof.Error()), now)
			return err
		}
		p.res.Imported++
		if !remove {
			_ = p.client.MarkItemAsImported(ctx, item.DownloadID)
		}
		if job, err = s.setJobMessages(ctx, job, nil, now); err != nil {
			return err
		}
	}
	if !remove {
		return nil
	}
	if proof == nil {
		proof = a.proveRemoval(ctx, p, lock, job, item)
	}
	if proof == nil {
		proof = sameLiveItem(ctx, p.client, p.cfg, item)
	}
	if proof != nil {
		if justImported || cleanup {
			_ = p.client.MarkItemAsImported(ctx, item.DownloadID)
		}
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

// removesCompleted reports whether the poll removes item from its client
// once its import is proven. Such an item keeps its category until then:
// a post-import category can take it out of the listing that removal
// rechecks.
func removesCompleted(cfg domain.DownloadClientConfig, item download.DownloadItem) bool {
	return cfg.RemoveCompletedDownloads && item.CanBeRemoved && download.Generation(cfg.Kind, item) != ""
}

// failJob records a failed download: the release is blocklisted and
// recorded failed in history, the job fails, and its adapter is told.
func (s *Service) failJob(ctx context.Context, cfg domain.DownloadClientConfig, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, error) {
	failMsg := strings.TrimSpace(item.Message)
	if failMsg == "" {
		failMsg = "Download failed"
	}
	if err := a.recordFailure(ctx, cfg, job, item.DownloadID, failMsg, "", now); err != nil {
		return job, err
	}
	next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobClientFailed, download.Generation(cfg.Kind, item), now)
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

// grabJob records a grab as its job, in the grab's transaction. A grab the
// client names like a job still waiting for its item is that job: the
// client added nothing new. A client that names no download creates none.
//
// since is when the grab began, before the client was asked to add it. A
// poll that listed the new item before the grab was recorded created an
// external job for it; that job, made since and of this media type, is
// the grab's, and takes its target and details.
func grabJob(ctx context.Context, q *sqlc.Queries, clientID int64, downloadID string, mediaType domain.MediaType, target jobs.Details,
	release domain.ReleaseInfo, quality domain.QualityModel, grab grabInfo, since, now time.Time) (sqlc.DownloadJob, error) {
	if strings.TrimSpace(downloadID) == "" {
		return sqlc.DownloadJob{}, nil
	}
	if open, err := jobs.Find(ctx, q, clientID, downloadID, ""); err == nil && open.Generation == "" &&
		slices.Contains([]domain.DownloadJobState{domain.DownloadJobGrabbed, domain.DownloadJobDownloading, domain.DownloadJobCompleted,
			domain.DownloadJobImporting, domain.DownloadJobImportBlocked}, domain.DownloadJobState(open.State)) {
		if open.MediaType != string(mediaType) {
			// The client already has this download as the other media
			// type's: this grab added nothing it could track.
			return sqlc.DownloadJob{}, fmt.Errorf("download %s on this client is already tracked as a %s download", downloadID, open.MediaType)
		}
		return open, nil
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
	polled, err := polledSince(ctx, q, clientID, downloadID, since)
	if err != nil {
		return sqlc.DownloadJob{}, err
	}
	if len(polled) == 1 && polled[0].MediaType == string(mediaType) {
		return jobs.AdoptGrab(ctx, q, polled[0].ID, n, now)
	}
	return jobs.Create(ctx, q, n, now)
}

// polledSince lists the live external jobs of a client's download ID that
// a poll created at or after since.
func polledSince(ctx context.Context, q *sqlc.Queries, clientID int64, downloadID string, since time.Time) ([]sqlc.DownloadJob, error) {
	live, err := jobs.Live(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("read the jobs a poll may have made for %s: %w", downloadID, err)
	}
	id := jobs.NormalizeDownloadID(downloadID)
	var out []sqlc.DownloadJob
	for _, j := range live {
		if j.ClientID == clientID && j.DownloadID == id && j.Origin == string(domain.DownloadJobOriginExternal) &&
			!jobTime(j.CreatedAt).Before(since) {
			out = append(out, j)
		}
	}
	return out, nil
}

// importJob imports a completed download: the adapter says whether it can
// be imported and runs the import, and the job is left imported, with its
// cleanup unfinished, or blocked.
func (s *Service) importJob(ctx context.Context, p *clientPoll, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, error) {
	if title, msg := a.importable(ctx, job, item); title != "" {
		p.res.Blocked++
		return s.blockJob(ctx, job, title, msg, now)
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
	started, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportStarted, download.Generation(p.cfg.Kind, item), now)
	if err != nil {
		return job, err
	}
	job, out, err := a.importDownload(ctx, p, started, item, now)
	if err != nil {
		return job, err
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		if out.committedErr != nil {
			// The import committed; its cleanup did not finish. Finishing
			// the job retries it and counts the download blocked until it
			// is done; until then nothing proves the download may go.
			return s.setJobMessages(ctx, job, message(importCleanupUnfinished, out.committedErr.Error()), now)
		}
		if out.keepErr != nil {
			// Everything targeted is in the library, but the download
			// holds what the import did not take: it stays, and says why.
			p.res.Blocked++
			return s.setJobMessages(ctx, job, message("Import blocked", out.keepErr.Error()), now)
		}
		p.res.Imported++
		if !removesCompleted(p.cfg, item) {
			_ = p.client.MarkItemAsImported(ctx, item.DownloadID)
		}
		if out.announce != nil {
			out.announce()
		}
		return s.setJobMessages(ctx, job, out.kept, now)
	}
	p.res.Blocked++
	return s.blockJob(ctx, job, out.title, out.err.Error(), now)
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
