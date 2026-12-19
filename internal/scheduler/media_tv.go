package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// tvAdapter decides for a series download.
type tvAdapter struct {
	s        *Service
	imp      *importer.Importer
	settings loadedSettings
	state    *tvDecisionState
	// what the TV downloads that failed in this poll targeted, to search
	// again
	failedTargets []failedTVRetryTarget
	seenFailed    map[failedTVRetryKey]struct{}
	// lazy adapters (the live refresh) load the series, and the episodes of
	// each series an item names, on demand.
	lazy, seriesLoaded bool
	loadedEpisodes     map[int64]bool
}

// newLazyTVAdapter is the live refresh's TV adapter: nothing is loaded
// until an item needs it.
func newLazyTVAdapter(s *Service) *tvAdapter {
	return &tvAdapter{
		s: s, lazy: true, loadedEpisodes: make(map[int64]bool),
		state: &tvDecisionState{
			episodesBySeries: make(map[int64][]domain.Episode),
			episodesByID:     make(map[int64]domain.Episode),
		},
	}
}

func (a *tvAdapter) mediaType() domain.MediaType { return domain.MediaTypeSeries }

// ensureSeries loads the library's series for title matching, once.
func (a *tvAdapter) ensureSeries(ctx context.Context) error {
	if !a.lazy || a.seriesLoaded {
		return nil
	}
	byID, list, err := a.s.loadSeriesForTitleMatching(ctx)
	if err != nil {
		return err
	}
	a.state.seriesByID, a.state.series, a.seriesLoaded = byID, list, true
	return nil
}

// prepare loads the series and the episodes of the series the item names:
// they name the job's target, and an item whose episodes cannot be read now
// waits for them.
func (a *tvAdapter) prepare(ctx context.Context, title string, knownSeriesID int64) error {
	if !a.lazy {
		return nil
	}
	if err := a.ensureSeries(ctx); err != nil {
		return err
	}
	seriesID := knownSeriesID
	if seriesID == 0 {
		if ser := matchTitleToSeries(title, a.state.series); ser != nil {
			seriesID = ser.ID
		}
	}
	if seriesID <= 0 || a.loadedEpisodes[seriesID] {
		return nil
	}
	rows, err := a.s.store.ReadQueries().ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return err
	}
	eps := make([]domain.Episode, 0, len(rows))
	for _, row := range rows {
		ep := episodeFromSQLC(row)
		eps = append(eps, ep)
		a.state.episodesByID[ep.ID] = ep
	}
	a.state.episodesBySeries[seriesID] = eps
	a.loadedEpisodes[seriesID] = true
	return nil
}

func (a *tvAdapter) target(title string, d *jobs.Details) {
	st := a.state
	if st == nil {
		return
	}
	if d.SeriesID == 0 && len(st.series) > 0 {
		if ser := matchTitleToSeries(title, st.series); ser != nil {
			d.SeriesID = ser.ID
		}
	}
	if d.SeriesID > 0 && len(d.EpisodeIDs) == 0 {
		if ser, ok := st.seriesByID[d.SeriesID]; ok {
			if parsed := parseEpisodeOrSeasonTitle(title); parsed != nil && parsed.Episode != nil {
				for _, ep := range decision.MatchParsedEpisodes(ser, st.episodesBySeries[ser.ID], parsed.Episode, parsed.SeasonNumbers) {
					if !slices.Contains(d.EpisodeIDs, ep.ID) {
						d.EpisodeIDs = append(d.EpisodeIDs, ep.ID)
					}
				}
			}
		}
	}
	if d.SeasonNumber == nil {
		for _, id := range d.EpisodeIDs {
			if ep, ok := st.episodesByID[id]; ok {
				sn := ep.SeasonNumber
				d.SeasonNumber = &sn
				break
			}
		}
	}
}

// importUnfinished reports whether an import of a TV job's files began and
// has not finished: it recorded its plan and the job is not imported, or a
// subtitle transfer planned for the download before the file journal is
// unresolved.
func (a *tvAdapter) importUnfinished(ctx context.Context, job sqlc.DownloadJob) (bool, error) {
	switch domain.DownloadJobState(job.State) {
	case domain.DownloadJobCompleted, domain.DownloadJobImporting, domain.DownloadJobImportBlocked:
		if job.PlanJson != "{}" && job.PlanJson != "" {
			return true, nil
		}
	}
	return importer.LegacySubtitleTransfersPending(ctx, a.s.store, job.ClientID, job.DownloadID)
}

// retryLater queues a search for what a failed TV job targeted, once per
// poll for each series, season and set of episodes.
func (a *tvAdapter) retryLater(job sqlc.DownloadJob) {
	d := jobs.DetailsOf(job)
	if d.SeriesID <= 0 {
		return
	}
	target := failedTVRetryTarget{seriesID: d.SeriesID, episodeIDs: d.EpisodeIDs, seasonNumber: d.SeasonNumber}
	key := target.key()
	if _, seen := a.seenFailed[key]; seen {
		return
	}
	if a.seenFailed == nil {
		a.seenFailed = make(map[failedTVRetryKey]struct{})
	}
	a.seenFailed[key] = struct{}{}
	a.failedTargets = append(a.failedTargets, target)
}

// retry searches again for what the TV downloads that failed in this poll
// targeted.
func (a *tvAdapter) retry(ctx context.Context) (int, []error) {
	if len(a.failedTargets) == 0 {
		return 0, nil
	}
	return a.s.retryFailedTVTargets(ctx, a.failedTargets)
}

func (a *tvAdapter) completedHandling() bool {
	return a.settings.tvMediaManagement.enableCompletedDownloadHandling
}

// importable blocks a job with no series, whose series is gone, or whose
// series' state this poll could not refresh after an earlier import.
func (a *tvAdapter) importable(_ context.Context, job sqlc.DownloadJob, item download.DownloadItem) (string, string) {
	d := jobs.DetailsOf(job)
	if d.SeriesID <= 0 {
		return "Unknown series", fmt.Sprintf("Could not match %q to any series in library", item.Title)
	}
	series, exists := a.state.seriesByID[d.SeriesID]
	if !exists {
		return "Series missing", fmt.Sprintf("Series ID %d no longer exists", d.SeriesID)
	}
	if a.state.staleSeries[series.ID] {
		return "Series state stale", fmt.Sprintf("Skipped import for series %d after earlier state refresh error", series.ID)
	}
	return "", ""
}

// importDownload imports a completed TV download. The importer commits the
// job imported with the episode file that completes its plan; an import
// whose last videos were already in place is finished here.
func (a *tvAdapter) importDownload(ctx context.Context, p *clientPoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, importOutcome, error) {
	d := jobs.DetailsOf(job)
	series := a.state.seriesByID[d.SeriesID]
	sceneName := releaseTitle(job, item)
	// Only a grab's episodes approve replacing existing files without an
	// upgrade check, and only they can prove the whole download imported.
	var grabbedEpIDs map[int64]struct{}
	if job.Origin == string(domain.DownloadJobOriginGrab) {
		grabbedEpIDs = make(map[int64]struct{}, len(d.EpisodeIDs))
		for _, id := range d.EpisodeIDs {
			grabbedEpIDs[id] = struct{}{}
		}
	}
	seriesDir := a.s.resolveTVSeriesDir(ctx, series, a.settings.tvNaming)
	validateCandidates := func(candidates []importer.EpisodeCandidateAssessment) error {
		toValidate := unapprovedGrabCandidates(candidates, grabbedEpIDs)
		if err := a.s.validateCompletedTVUpgradeCandidates(series, *a.state, sceneName, a.settings.tvMediaManagement, toValidate); err != nil {
			return err
		}
		return a.s.validateTVImportFreeSpace(series, seriesDir, a.settings.tvMediaManagement, "", item.Protocol, item.CanMoveFiles, candidates)
	}
	impRes, importErr := a.imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series: series, Episodes: a.state.episodesBySeries[series.ID], SourcePath: item.OutputPath,
		DownloadClientID: p.cfg.ID, DownloadClientHost: p.clientHost, DownloadID: item.DownloadID, DownloadGeneration: download.Generation(p.cfg.Kind, item),
		JobID: job.ID, GrabbedEpisodeIDs: slices.Collect(maps.Keys(grabbedEpIDs)), ClientTitle: item.Title,
		SceneName: sceneName, Naming: a.settings.tvNaming, CustomFormats: a.state.formats,
		ExtraFileExtensions: a.settings.tvMediaManagement.extraFileExtensions, AllowedDownloadDirs: p.allowedDirs,
		Protocol: item.Protocol, CanMoveFiles: item.CanMoveFiles, ValidateCandidates: validateCandidates,
	})
	impErr := importErr
	if impErr == nil {
		impErr = unmatchedVideoInDownload(impRes)
	}
	if impErr == nil && hasAlreadyImportedEpisodeFiles(impRes) {
		// A subtitle beside an earlier import's video that was never
		// installed keeps the download until someone installs it.
		impErr = a.s.checkUninstalledTVSidecars(ctx, series, seriesDir, item, p.clientHost, p.allowedDirs, a.settings, impRes)
	}
	if impErr == nil {
		impErr = a.imp.FinishEpisodeJob(ctx, job.ID)
	}
	job, err := a.s.store.ReadQueries().GetDownloadJob(ctx, job.ID)
	if err != nil {
		return job, importOutcome{}, err
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		if impRes != nil {
			updateTVStateAfterImport(a.state, series.ID, impRes)
		}
		// The files committed whatever follows: their effects are
		// announced now, as a partial commit's are below.
		if impRes != nil && !impRes.AlreadyImported {
			a.s.emitTVImportEffects(ctx, series, impRes, p.cfg.Name, item.DownloadID, now)
		}
		out := committedTVImport(importErr, impErr)
		out.kept = notInstalledNotices(impRes)
		return job, out, nil
	}
	// A multi-file import may have committed earlier episodes before failing
	// on a later file or sidecar. Refresh the series from the database so
	// later items in this poll see what committed, and announce it now.
	var upgErr *tvUpgradeRejectedError
	isUpgradeReject := errors.As(impErr, &upgErr)
	if !isUpgradeReject {
		if rerr := a.s.refreshSeriesTVState(ctx, a.state, series.ID); rerr != nil {
			if impRes != nil && len(impRes.ImportedFiles) > 0 {
				updateTVStateAfterImport(a.state, series.ID, impRes)
			}
			if a.state.staleSeries == nil {
				a.state.staleSeries = make(map[int64]bool)
			}
			a.state.staleSeries[series.ID] = true
		}
		if impRes != nil && len(impRes.ImportedFiles) > 0 {
			a.s.emitTVImportEffects(ctx, series, impRes, p.cfg.Name, item.DownloadID, now)
		}
	}
	if impErr == nil {
		impErr = errors.New("the import did not finish this download's episodes")
	}
	title := "Import blocked"
	if isUpgradeReject {
		title = "Not an upgrade"
	} else if !isBlockedTVImportErr(impErr) && !errors.Is(impErr, importer.ErrEpisodesNotImported) {
		title = "Import failed"
	}
	return job, importOutcome{err: impErr, title: title}, nil
}

// Titles of what an import that went through left for the user.
const (
	subtitleNotInstalledTitle = "Subtitle not installed"
	fileKeptTitle             = "File kept"
)

// notInstalledNotices are the messages of what an import committed without:
// matched subtitles it could not install beside their video, which stay in
// the download, and files the journal refused to retire, which it kept.
func notInstalledNotices(impRes *importer.ImportEpisodeResult) []domain.TrackedDownloadStatusMessage {
	if impRes == nil {
		return nil
	}
	var out []domain.TrackedDownloadStatusMessage
	if len(impRes.Unplaced) > 0 {
		msg := domain.TrackedDownloadStatusMessage{Title: subtitleNotInstalledTitle}
		for _, u := range impRes.Unplaced {
			msg.Messages = append(msg.Messages, fmt.Sprintf("subtitle %q stays in the download: %s", u.Path, u.Reason))
		}
		out = append(out, msg)
	}
	msg := domain.TrackedDownloadStatusMessage{Title: fileKeptTitle}
	for _, k := range impRes.Kept {
		if k.Retry {
			// Still open: the cleanup retries it, and says so while it
			// does.
			continue
		}
		msg.Messages = append(msg.Messages, fmt.Sprintf("%q was kept: %s", k.Path, k.Reason))
	}
	if len(msg.Messages) > 0 {
		out = append(out, msg)
	}
	return out
}

// committedTVImport is what an import that committed the job left: an
// error from the import means its cleanup did not finish; a refusal after
// it, that the download holds what the import did not take.
func committedTVImport(importErr, refusal error) importOutcome {
	if importErr != nil {
		return importOutcome{committedErr: importErr}
	}
	return importOutcome{keepErr: refusal}
}

// unmatchedVideoInDownload refuses an import that left a video it could not
// match: the download is not what was grabbed.
func unmatchedVideoInDownload(result *importer.ImportEpisodeResult) error {
	if result == nil {
		return fmt.Errorf("%w: import returned no episode files", importer.ErrNoMatchedEpisodes)
	}
	for _, skipped := range result.SkippedFiles {
		if skipped.Reason == "unmatched episode" {
			return fmt.Errorf("%w: download contains an unmatched video %q", importer.ErrNoMatchedEpisodes, skipped.Path)
		}
	}
	return nil
}

func (a *tvAdapter) owns(job sqlc.DownloadJob) bool {
	return job.SeriesID.Valid && job.SeriesID.Int64 > 0
}

// loaded: a series this poll does not have is left alone.
func (a *tvAdapter) loaded(job sqlc.DownloadJob) bool {
	_, ok := a.state.seriesByID[job.SeriesID.Int64]
	return ok
}

// settle runs the removals the import left to retry, as the next import of
// the series would run them. Cleanup is unfinished while that fails or the
// series' file operations are open; a failed settlement also keeps the
// download, whose whole import proveRemoval proves.
func (a *tvAdapter) settle(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, _ sqlc.DownloadJob, _ download.DownloadItem) (cleanup, removal, err error) {
	if settled := a.imp.SettleSeries(ctx, lock, p.allowedDirs); settled != nil {
		return settled, settled, nil
	}
	open, err := fsjournal.HasOpenOps(ctx, a.s.store.ReadQueries(), lock.Media())
	if err != nil {
		return nil, nil, err
	}
	if open {
		cleanup = errors.New("file operations of this series are unfinished")
	}
	return cleanup, nil, nil
}

// proveRemoval proves the whole import for the folder the client would
// delete.
func (a *tvAdapter) proveRemoval(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem) error {
	return a.proveEpisodes(ctx, p, lock, job, item, false)
}

// proveWhole proves the whole import for telling the client: an external
// download's episodes, named by its title or files, count too.
func (a *tvAdapter) proveWhole(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem) error {
	return a.proveEpisodes(ctx, p, lock, job, item, true)
}

func (a *tvAdapter) proveEpisodes(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem, forMark bool) error {
	source, err := a.s.resolveDownloadSource(ctx, p.clientHost, p.allowedDirs, item)
	if err != nil {
		return err
	}
	seriesID := lock.Media().ID
	return a.imp.ProveEpisodeDownload(ctx, lock, importer.EpisodeRemoval{
		JobID: job.ID, SeriesID: seriesID, SeriesDir: a.s.resolveTVSeriesDir(ctx, a.state.seriesByID[seriesID], a.settings.tvNaming),
		Source: source, ClientTitle: item.Title, ForMark: forMark,
	})
}

// resolveDownloadSource is the folder the client would delete for item,
// resolved as an import resolves it.
func (s *Service) resolveDownloadSource(ctx context.Context, clientHost string, allowedDirs []string, item download.DownloadItem) (string, error) {
	mappings, err := s.loadRemotePathMappings(ctx)
	if err != nil {
		return "", err
	}
	source, _, err := importer.EnsureContainedInAny(allowedDirs, importer.ApplyRemotePathMappings(clientHost, item.OutputPath, mappings))
	return source, err
}

// failed tells of a TV job that just failed in this poll: the user is asked
// to step in, for the series and episodes the job names.
func (a *tvAdapter) failed(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, failMsg string, now time.Time) {
	if a.state == nil {
		return
	}
	d := jobs.DetailsOf(job)
	if ser, ok := a.state.seriesByID[d.SeriesID]; ok {
		eps := make([]domain.Episode, 0, len(d.EpisodeIDs))
		for _, id := range d.EpisodeIDs {
			if ep, ok := a.state.episodesByID[id]; ok {
				eps = append(eps, ep)
			}
		}
		serCopy := ser
		a.s.dispatchNotification(ctx, notify.Event{
			Type: notify.EventManualInteractionRequired, InstanceName: a.s.instanceName, ApplicationURL: a.s.applicationURL,
			Series: &serCopy, Episodes: eps, DownloadClient: cfg.Name, DownloadID: item.DownloadID,
			HealthMessage: failMsg, HealthLevel: "error", Timestamp: now,
		})
	}
}

// redownload searches again for what a TV job grabbed: its episodes, else
// its season, else the series.
func (a *tvAdapter) redownload(ctx context.Context, job sqlc.DownloadJob) {
	d := jobs.DetailsOf(job)
	if d.SeriesID <= 0 {
		return
	}
	switch {
	case len(d.EpisodeIDs) > 0:
		_, _ = a.s.SearchEpisodes(ctx, d.EpisodeIDs, true)
	case d.SeasonNumber != nil:
		_, _ = a.s.SearchSeason(ctx, d.SeriesID, *d.SeasonNumber, true)
	default:
		_, _ = a.s.SearchSeries(ctx, d.SeriesID, true)
	}
}

// recordFailure blocklists a TV job's release for its series and, given
// hist, records the failed download in history, in q's transaction.
func (a *tvAdapter) recordFailure(ctx context.Context, q *sqlc.Queries, job sqlc.DownloadJob, message string, hist *failureHistory, now time.Time) error {
	d := jobs.DetailsOf(job)
	meta := blocklistMetadataForJob(job)
	qualJSON, err := json.Marshal(meta.quality)
	if err != nil {
		return fmt.Errorf("marshal failed TV quality: %w", err)
	}
	langJSON, err := json.Marshal(meta.languages)
	if err != nil {
		return fmt.Errorf("marshal failed TV languages: %w", err)
	}
	episodes := d.EpisodeIDs
	if episodes == nil {
		episodes = []int64{}
	}
	epIDsJSON, err := json.Marshal(episodes)
	if err != nil {
		return fmt.Errorf("marshal failed TV episode IDs: %w", err)
	}
	if d.SeriesID > 0 {
		if _, err := q.CreateSeriesBlocklist(ctx, sqlc.CreateSeriesBlocklistParams{
			SeriesID: d.SeriesID, EpisodeIdsJson: string(epIDsJSON), SourceTitle: meta.sourceTitle,
			QualityJson: string(qualJSON), LanguagesJson: string(langJSON), Protocol: string(d.Protocol),
			Indexer: meta.indexerName, TorrentInfohash: meta.infoHash, Message: message,
			PublishedDate: meta.pubDateNull, Date: now.Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("insert series_blocklist item: %w", err)
		}
	}
	if hist == nil {
		return nil
	}
	dataJSON, err := json.Marshal(map[string]string{
		"message": message, "downloadClient": hist.cfg.Name, "indexer": meta.indexerName, "episodeIds": string(epIDsJSON),
		"downloadClientId": strconv.FormatInt(hist.cfg.ID, 10),
	})
	if err != nil {
		return fmt.Errorf("marshal failed TV history data: %w", err)
	}
	var seriesNull sql.NullInt64
	if d.SeriesID > 0 {
		seriesNull = sql.NullInt64{Int64: d.SeriesID, Valid: true}
	}
	rows := []sql.NullInt64{{}}
	if len(episodes) > 0 {
		rows = rows[:0]
		for _, id := range episodes {
			rows = append(rows, sql.NullInt64{Int64: id, Valid: true})
		}
	}
	for _, ep := range rows {
		if _, err := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
			SeriesID: seriesNull, EpisodeID: ep, SourceTitle: meta.sourceTitle, QualityJson: string(qualJSON),
			LanguagesJson: string(langJSON), EventType: string(domain.HistoryEventFailed),
			DownloadID: hist.downloadID, DataJson: string(dataJSON), Date: now.Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("insert failed series history event: %w", err)
		}
	}
	return nil
}

type tvUpgradeRejectedError struct {
	reason decision.UpgradeRejectReason
}

func (e *tvUpgradeRejectedError) Error() string {
	return fmt.Sprintf("Not an upgrade for existing episode file (%s)", e.reason)
}

type failedTVRetryTarget struct {
	seriesID     int64
	episodeIDs   []int64
	seasonNumber *int
}

// failedTVRetryKey is what one retry searches for: two failed downloads
// with the same key in one poll retry once.
type failedTVRetryKey struct {
	scope      tvRetryScope
	seriesID   int64
	season     int
	episodeIDs string
}

// tvRetryScope is what a failed TV download's retry searches.
type tvRetryScope int

const (
	retrySeries tvRetryScope = iota
	retrySeason
	retryEpisodes
)

// scope is what the retry of t searches: a multi-episode download's
// season, else its episodes, else its season, else the series.
func (t failedTVRetryTarget) scope() tvRetryScope {
	switch {
	case len(t.episodeIDs) > 1 && t.seasonNumber != nil:
		return retrySeason
	case len(t.episodeIDs) > 0:
		return retryEpisodes
	case t.seasonNumber != nil:
		return retrySeason
	}
	return retrySeries
}

// key names only what the retry searches, so two targets that search the
// same thing (two packs of one season, two releases of one episode) retry
// once.
func (t failedTVRetryTarget) key() failedTVRetryKey {
	k := failedTVRetryKey{scope: t.scope(), seriesID: t.seriesID}
	switch k.scope {
	case retrySeason:
		k.season = *t.seasonNumber
	case retryEpisodes:
		ids := slices.Clone(t.episodeIDs)
		slices.Sort(ids)
		k.episodeIDs = fmt.Sprint(ids)
	}
	return k
}

func updateTVStateAfterImport(tvState *tvDecisionState, seriesID int64, impRes *importer.ImportEpisodeResult) {
	if tvState == nil || impRes == nil {
		return
	}
	if tvState.episodeFilesByID == nil {
		tvState.episodeFilesByID = make(map[int64]domain.EpisodeFile)
	}
	if tvState.episodesByFileID == nil {
		tvState.episodesByFileID = make(map[int64][]domain.Episode)
	}
	if tvState.episodesByID == nil {
		tvState.episodesByID = make(map[int64]domain.Episode)
	}
	if tvState.episodesBySeries == nil {
		tvState.episodesBySeries = make(map[int64][]domain.Episode)
	}
	if tvState.episodeFilesBySeries == nil {
		tvState.episodeFilesBySeries = make(map[int64][]domain.EpisodeFile)
	}

	seriesEps := tvState.episodesBySeries[seriesID]
	seriesFiles := append([]domain.EpisodeFile(nil), tvState.episodeFilesBySeries[seriesID]...)
	replacedIDs := make(map[int64]struct{})
	for _, impFile := range impRes.ImportedFiles {
		for _, rf := range impFile.ReplacedFiles {
			replacedIDs[rf.ID] = struct{}{}
			delete(tvState.episodeFilesByID, rf.ID)
			delete(tvState.episodesByFileID, rf.ID)
		}
		if impFile.EpisodeFile.ID <= 0 {
			continue
		}
		efID := impFile.EpisodeFile.ID
		delete(replacedIDs, efID)
		tvState.episodeFilesByID[efID] = impFile.EpisodeFile
		linkedIDSet := make(map[int64]struct{}, len(impFile.Episodes))
		for _, ep := range impFile.Episodes {
			linkedIDSet[ep.ID] = struct{}{}
			if existing, ok := tvState.episodesByID[ep.ID]; ok {
				idCopy := efID
				existing.EpisodeFileID = &idCopy
				tvState.episodesByID[ep.ID] = existing
			}
		}
		var updatedLinked []domain.Episode
		for i := range seriesEps {
			if _, ok := linkedIDSet[seriesEps[i].ID]; ok {
				idCopy := efID
				seriesEps[i].EpisodeFileID = &idCopy
				updatedLinked = append(updatedLinked, seriesEps[i])
			}
		}
		tvState.episodesByFileID[efID] = updatedLinked

		updatedSeriesFile := false
		for i := range seriesFiles {
			if seriesFiles[i].ID == efID {
				seriesFiles[i] = impFile.EpisodeFile
				updatedSeriesFile = true
				break
			}
		}
		if !updatedSeriesFile {
			seriesFiles = append(seriesFiles, impFile.EpisodeFile)
		}
	}
	if len(replacedIDs) > 0 {
		filtered := seriesFiles[:0]
		for _, ef := range seriesFiles {
			if _, removed := replacedIDs[ef.ID]; !removed {
				filtered = append(filtered, ef)
			}
		}
		seriesFiles = filtered
	}
	tvState.episodesBySeries[seriesID] = seriesEps
	tvState.episodeFilesBySeries[seriesID] = seriesFiles
}

func (s *Service) refreshSeriesTVState(ctx context.Context, tvState *tvDecisionState, seriesID int64) error {
	if tvState == nil {
		return nil
	}
	q := s.store.ReadQueries()
	epRows, err := q.ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return fmt.Errorf("reload episodes for series %d: %w", seriesID, err)
	}
	efRows, err := q.ListEpisodeFilesBySeries(ctx, seriesID)
	if err != nil {
		return fmt.Errorf("reload episode files for series %d: %w", seriesID, err)
	}

	for _, oldEF := range tvState.episodeFilesBySeries[seriesID] {
		delete(tvState.episodeFilesByID, oldEF.ID)
		delete(tvState.episodesByFileID, oldEF.ID)
	}

	eps := make([]domain.Episode, 0, len(epRows))
	for _, r := range epRows {
		ep := episodeFromSQLC(r)
		eps = append(eps, ep)
		tvState.episodesByID[ep.ID] = ep
		if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
			tvState.episodesByFileID[*ep.EpisodeFileID] = append(tvState.episodesByFileID[*ep.EpisodeFileID], ep)
		}
	}
	tvState.episodesBySeries[seriesID] = eps

	efs := make([]domain.EpisodeFile, 0, len(efRows))
	for _, efr := range efRows {
		ef, convErr := episodeFileFromSQLC(efr)
		if convErr != nil {
			return convErr
		}
		efs = append(efs, ef)
		tvState.episodeFilesByID[ef.ID] = ef
	}
	tvState.episodeFilesBySeries[seriesID] = efs
	return nil
}

func effectiveTVNamingCfg(cfg domain.TVNamingConfig) domain.TVNamingConfig {
	def := domain.DefaultTVNamingConfig()
	if cfg == (domain.TVNamingConfig{}) {
		return def
	}
	if strings.TrimSpace(cfg.StandardEpisodeFormat) == "" {
		cfg.StandardEpisodeFormat = def.StandardEpisodeFormat
	}
	if strings.TrimSpace(cfg.DailyEpisodeFormat) == "" {
		cfg.DailyEpisodeFormat = def.DailyEpisodeFormat
	}
	if strings.TrimSpace(cfg.AnimeEpisodeFormat) == "" {
		cfg.AnimeEpisodeFormat = def.AnimeEpisodeFormat
	}
	if strings.TrimSpace(cfg.SeriesFolderFormat) == "" {
		cfg.SeriesFolderFormat = def.SeriesFolderFormat
	}
	if strings.TrimSpace(cfg.SeasonFolderFormat) == "" {
		cfg.SeasonFolderFormat = def.SeasonFolderFormat
	}
	if strings.TrimSpace(cfg.SpecialsFolderFormat) == "" {
		cfg.SpecialsFolderFormat = def.SpecialsFolderFormat
	}
	if !cfg.ColonReplacementFormat.Valid() {
		cfg.ColonReplacementFormat = def.ColonReplacementFormat
	}
	if !cfg.MultiEpisodeStyle.Valid() {
		cfg.MultiEpisodeStyle = def.MultiEpisodeStyle
	}
	return cfg
}

func (s *Service) resolveTVSeriesDir(ctx context.Context, series domain.Series, naming domain.TVNamingConfig) string {
	roots, _ := s.loadRootFolders(ctx)
	if rf := strings.TrimSpace(series.RootFolderPath); rf != "" {
		roots = append(roots, filepath.Clean(rf))
	}
	candidatePath := strings.TrimSpace(series.Path)
	if candidatePath == "" {
		baseRoot := strings.TrimSpace(series.RootFolderPath)
		if baseRoot == "" && len(roots) > 0 {
			baseRoot = roots[0]
		}
		folder := organizer.BuildSeriesFolderName(series, effectiveTVNamingCfg(naming))
		if baseRoot != "" && folder != "" {
			candidatePath = filepath.Join(baseRoot, folder)
		}
	}
	if candidatePath == "" {
		return ""
	}
	if len(roots) > 0 {
		if resolved, _, err := importer.EnsureContainedInAny(roots, candidatePath); err == nil {
			return resolved
		}
	}
	return filepath.Clean(candidatePath)
}

func (s *Service) emitTVImportEffects(
	ctx context.Context,
	series domain.Series,
	impRes *importer.ImportEpisodeResult,
	downloadClientName string,
	downloadID string,
	now time.Time,
) {
	if impRes == nil {
		return
	}
	seriesCopy := series
	emittedCount := 0
	var importedEpIDs []int64
	for _, impFile := range impRes.ImportedFiles {
		if impFile.AlreadyImported {
			continue
		}
		emittedCount++
		isUpgrade := len(impFile.ReplacedFiles) > 0
		evType := notify.EventDownload
		if isUpgrade {
			evType = notify.EventUpgrade
		}
		efCopy := impFile.EpisodeFile
		s.dispatchNotification(ctx, notify.Event{
			Type:           evType,
			InstanceName:   s.instanceName,
			ApplicationURL: s.applicationURL,
			Series:         &seriesCopy,
			Episodes:       impFile.Episodes,
			EpisodeFile:    &efCopy,
			DownloadClient: downloadClientName,
			DownloadID:     downloadID,
			IsUpgrade:      isUpgrade,
			Timestamp:      now,
		})
		s.publishEvent(EventEpisodeImported, EventActionCreated, impFile)
		s.publishEvent(EventEpisodeFile, EventActionCreated, efCopy)
		for _, ep := range impFile.Episodes {
			if ep.ID > 0 {
				importedEpIDs = append(importedEpIDs, ep.ID)
			}
		}
	}
	if emittedCount > 0 {
		s.publishEvent(EventSeriesUpdated, EventActionUpdated, seriesCopy)
		s.triggerEpisodesImported(importedEpIDs)
	}
}

func isBlockedTVImportErr(err error) bool {
	return errors.Is(err, importer.ErrDownloadNotReady) ||
		errors.Is(err, importer.ErrNoVideoFiles) ||
		errors.Is(err, importer.ErrSampleOnly) ||
		errors.Is(err, importer.ErrPathTraversal) ||
		errors.Is(err, importer.ErrPathOutsideAllowedRoot) ||
		errors.Is(err, importer.ErrNoMatchedEpisodes) ||
		errors.Is(err, importer.ErrAmbiguousEpisodeCandidates) ||
		errors.Is(err, importer.ErrSidecarDestinationConflict) ||
		errors.Is(err, ErrInsufficientDiskSpace)
}

func hasAlreadyImportedEpisodeFiles(impRes *importer.ImportEpisodeResult) bool {
	if impRes == nil {
		return false
	}
	if impRes.AlreadyImported {
		return true
	}
	for _, f := range impRes.ImportedFiles {
		if f.AlreadyImported {
			return true
		}
	}
	return false
}

func (s *Service) retryFailedTVTargets(ctx context.Context, targets []failedTVRetryTarget) (int, []error) {
	retried := 0
	var errs []error
	for _, target := range targets {
		if target.seriesID <= 0 {
			continue
		}
		var (
			grabbed int
			err     error
		)
		switch target.scope() {
		case retrySeason:
			grabbed, err = s.SearchSeason(ctx, target.seriesID, *target.seasonNumber, false)
		case retryEpisodes:
			grabbed, err = s.SearchEpisodes(ctx, target.episodeIDs, false)
		default:
			grabbed, err = s.SearchSeries(ctx, target.seriesID, false)
		}
		if err != nil {
			errs = append(errs, err)
		} else {
			retried += grabbed
		}
	}
	return retried, errs
}
