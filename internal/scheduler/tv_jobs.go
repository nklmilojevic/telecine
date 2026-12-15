package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// TV downloads live in download_jobs, as movie downloads do: the series
// job records the series, the episodes the grab targeted and the season,
// and the TV queue is read from the jobs with the clients' live progress.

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
func (s *Service) tvQueue(ctx context.Context) []TrackedTVDownload {
	live := s.liveJobs(ctx, domain.MediaTypeSeries)
	out := make([]TrackedTVDownload, 0, len(live))
	for _, job := range live {
		p, seen := s.progress.get(job.ID)
		out = append(out, tvQueueEntry(job, p, seen))
	}
	return out
}

// tvTarget is the series, episodes and season a TV item's title names.
func tvTarget(title string, tvState *tvDecisionState, d *jobs.Details) {
	if tvState == nil {
		return
	}
	if d.SeriesID == 0 && len(tvState.series) > 0 {
		if ser := matchTitleToSeries(title, tvState.series); ser != nil {
			d.SeriesID = ser.ID
		}
	}
	if d.SeriesID > 0 && len(d.EpisodeIDs) == 0 {
		if ser, ok := tvState.seriesByID[d.SeriesID]; ok {
			if parsed := parseEpisodeOrSeasonTitle(title); parsed != nil && parsed.Episode != nil {
				for _, ep := range decision.MatchParsedEpisodes(ser, tvState.episodesBySeries[ser.ID], parsed.Episode, parsed.SeasonNumbers) {
					if !slices.Contains(d.EpisodeIDs, ep.ID) {
						d.EpisodeIDs = append(d.EpisodeIDs, ep.ID)
					}
				}
			}
		}
	}
	if d.SeasonNumber == nil {
		for _, id := range d.EpisodeIDs {
			if ep, ok := tvState.episodesByID[id]; ok {
				sn := ep.SeasonNumber
				d.SeasonNumber = &sn
				break
			}
		}
	}
}

// trackTVItem matches a TV item the client lists to its job, creating an
// external job for an item nothing tracks; see trackItem. tvState holds the
// series and the episodes of the series the item names.
func (s *Service) trackTVItem(ctx context.Context, cfg domain.DownloadClientConfig, item download.DownloadItem, tvState *tvDecisionState, now time.Time) (sqlc.DownloadJob, bool, error) {
	target := func(d *jobs.Details) { tvTarget(item.Title, tvState, d) }
	return s.trackItem(ctx, cfg, item, now,
		func(gen string) (sqlc.DownloadJob, error) {
			var d jobs.Details
			target(&d)
			return s.createExternalJob(ctx, cfg, item, gen, domain.MediaTypeSeries, d, now)
		}, target)
}

// tvPoll is what the full poll of one client needs for its TV items.
type tvPoll struct {
	client      download.Client
	cfg         domain.DownloadClientConfig
	clientHost  string
	allowedDirs []string
	settings    loadedSettings
	imp         *importer.Importer
	tvState     *tvDecisionState
	res         *DownloadPollResult
	failed      func(failedTVRetryTarget)
}

// pollTVJob does what the full poll does with a tracked TV item: handles
// its failure, imports it, and removes it once that is proven.
func (s *Service) pollTVJob(ctx context.Context, p tvPoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	state := domain.DownloadJobState(job.State)
	if state == domain.DownloadJobRemovalAuthorised && job.Removal == string(domain.DownloadJobRemovalFailed) {
		return s.removeFailedAuthorised(ctx, p.client, p.cfg, job, item, now)
	}
	if state == domain.DownloadJobRemovalAuthorised && job.Removal == string(domain.DownloadJobRemovalUser) {
		return s.resumeUserRemoval(ctx, p.client, p.cfg, job, now)
	}
	switch item.Status {
	case download.ItemStatusFailed:
		if unfinished, err := s.tvImportUnfinished(ctx, job); err != nil || unfinished {
			// An import of these files has not finished: the client's
			// failure is not acted on, and the files stay for it.
			return err
		}
		switch state {
		case domain.DownloadJobGrabbed, domain.DownloadJobDownloading, domain.DownloadJobCompleted, domain.DownloadJobImportBlocked:
			var err error
			if job, err = s.failTVJob(ctx, p, job, item, now); err != nil {
				return err
			}
			p.res.Failed++
			if d := jobs.DetailsOf(job); d.SeriesID > 0 {
				p.failed(failedTVRetryTarget{seriesID: d.SeriesID, episodeIDs: d.EpisodeIDs, seasonNumber: d.SeasonNumber})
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
		if !p.settings.tvMediaManagement.enableCompletedDownloadHandling {
			return nil
		}
		var err error
		if job, err = s.importTVJob(ctx, p, job, item, now); err != nil {
			return err
		}
		if domain.DownloadJobState(job.State) != domain.DownloadJobImported {
			return nil
		}
		fallthrough
	case domain.DownloadJobImported, domain.DownloadJobRemovalAuthorised:
		return s.finishImportedTV(ctx, p, job, item, now)
	}
	return nil
}

// tvImportUnfinished reports whether an import of a TV job's files began and
// has not finished: it recorded its plan and the job is not imported, or a
// subtitle transfer planned for the download before the file journal is
// unresolved.
func (s *Service) tvImportUnfinished(ctx context.Context, job sqlc.DownloadJob) (bool, error) {
	switch domain.DownloadJobState(job.State) {
	case domain.DownloadJobCompleted, domain.DownloadJobImporting, domain.DownloadJobImportBlocked:
		if job.PlanJson != "{}" && job.PlanJson != "" {
			return true, nil
		}
	}
	return importer.LegacySubtitleTransfersPending(ctx, s.store, job.ClientID, job.DownloadID)
}

// importTVJob imports a completed TV download. The importer commits the job
// imported with the episode file that completes its plan; an import whose
// last videos were already in place is finished here.
func (s *Service) importTVJob(ctx context.Context, p tvPoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, error) {
	d := jobs.DetailsOf(job)
	if d.SeriesID <= 0 {
		p.res.Blocked++
		return s.blockJob(ctx, job, "Unknown series", fmt.Sprintf("Could not match %q to any series in library", item.Title), now)
	}
	series, exists := p.tvState.seriesByID[d.SeriesID]
	if !exists {
		p.res.Blocked++
		return s.blockJob(ctx, job, "Series missing", fmt.Sprintf("Series ID %d no longer exists", d.SeriesID), now)
	}
	if p.tvState.staleSeries[series.ID] {
		p.res.Blocked++
		return s.blockJob(ctx, job, "Series state stale", fmt.Sprintf("Skipped import for series %d after earlier state refresh error", series.ID), now)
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
	sceneName := item.Title
	if g := grabInfoOf(job); strings.TrimSpace(g.Title) != "" {
		sceneName = g.Title
	}
	// Only a grab's episodes approve replacing existing files without an
	// upgrade check, and only they can prove the whole download imported.
	var grabbedEpIDs map[int64]struct{}
	if job.Origin == string(domain.DownloadJobOriginGrab) {
		grabbedEpIDs = make(map[int64]struct{}, len(d.EpisodeIDs))
		for _, id := range d.EpisodeIDs {
			grabbedEpIDs[id] = struct{}{}
		}
	}
	seriesDir := s.resolveTVSeriesDir(ctx, series, p.settings.tvNaming)
	validateCandidates := func(candidates []importer.EpisodeCandidateAssessment) error {
		toValidate := unapprovedGrabCandidates(candidates, grabbedEpIDs)
		if err := s.validateCompletedTVUpgradeCandidates(series, *p.tvState, sceneName, p.settings.tvMediaManagement, toValidate); err != nil {
			return err
		}
		return s.validateTVImportFreeSpace(series, seriesDir, p.settings.tvMediaManagement, "", item.Protocol, item.CanMoveFiles, candidates)
	}
	gen := download.Generation(p.cfg.Kind, item)
	started, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportStarted, gen, now)
	if err != nil {
		return job, err
	}
	job = started
	impRes, importErr := p.imp.ImportEpisodeDownload(ctx, importer.ImportEpisodeRequest{
		Series: series, Episodes: p.tvState.episodesBySeries[series.ID], SourcePath: item.OutputPath,
		DownloadClientID: p.cfg.ID, DownloadClientHost: p.clientHost, DownloadID: item.DownloadID, DownloadGeneration: gen,
		JobID: job.ID, GrabbedEpisodeIDs: slices.Collect(maps.Keys(grabbedEpIDs)), ClientTitle: item.Title,
		SceneName: sceneName, Naming: p.settings.tvNaming, CustomFormats: p.tvState.formats,
		ExtraFileExtensions: p.settings.tvMediaManagement.extraFileExtensions, AllowedDownloadDirs: p.allowedDirs,
		Protocol: item.Protocol, CanMoveFiles: item.CanMoveFiles, ValidateCandidates: validateCandidates,
	})
	impErr := importErr
	if impErr == nil {
		impErr = unmatchedVideoInDownload(impRes)
	}
	if impErr == nil && hasAlreadyImportedEpisodeFiles(impRes) {
		// A subtitle beside an earlier import's video that was never
		// installed keeps the download until someone installs it.
		impErr = s.checkUninstalledTVSidecars(ctx, series, seriesDir, item, p.clientHost, p.allowedDirs, p.settings, impRes)
	}
	if impErr == nil {
		impErr = p.imp.FinishEpisodeJob(ctx, job.ID)
	}
	if job, err = s.store.ReadQueries().GetDownloadJob(ctx, job.ID); err != nil {
		return job, err
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		if impRes != nil {
			updateTVStateAfterImport(p.tvState, series.ID, impRes)
		}
		if importErr != nil {
			// The import committed; its cleanup did not finish. Finishing
			// the job retries it.
			return s.setJobMessages(ctx, job, message(importCleanupUnfinished, importErr.Error()), now)
		}
		if impErr != nil {
			// Every targeted episode is in the library, but the download
			// holds what the import did not take: it stays, and says why.
			p.res.Blocked++
			return s.setJobMessages(ctx, job, message("Import blocked", impErr.Error()), now)
		}
		p.res.Imported++
		_ = p.client.MarkItemAsImported(ctx, item.DownloadID)
		if impRes != nil && !impRes.AlreadyImported {
			s.emitTVImportEffects(ctx, series, impRes, p.cfg.Name, item.DownloadID, now)
		}
		return s.setJobMessages(ctx, job, nil, now)
	}
	// A multi-file import may have committed earlier episodes before failing
	// on a later file or sidecar. Refresh the series from the database so
	// later items in this poll see what committed, and announce it now.
	var upgErr *tvUpgradeRejectedError
	isUpgradeReject := errors.As(impErr, &upgErr)
	if !isUpgradeReject {
		if rerr := s.refreshSeriesTVState(ctx, p.tvState, series.ID); rerr != nil {
			if impRes != nil && len(impRes.ImportedFiles) > 0 {
				updateTVStateAfterImport(p.tvState, series.ID, impRes)
			}
			if p.tvState.staleSeries == nil {
				p.tvState.staleSeries = make(map[int64]bool)
			}
			p.tvState.staleSeries[series.ID] = true
		}
		if impRes != nil && len(impRes.ImportedFiles) > 0 {
			s.emitTVImportEffects(ctx, series, impRes, p.cfg.Name, item.DownloadID, now)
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
	p.res.Blocked++
	return s.blockJob(ctx, job, title, impErr.Error(), now)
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

// finishImportedTV does what is left of an imported TV download, as
// finishImportedMovie does for a movie: an unfinished import cleanup is
// retried, and with completed-download removal on the download is removed
// once the whole import is proven for the item the client lists now, under
// the series' lock.
func (s *Service) finishImportedTV(ctx context.Context, p tvPoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	d := jobs.DetailsOf(job)
	if d.SeriesID <= 0 {
		return nil
	}
	cleanup := hasMessage(job, importCleanupUnfinished)
	remove := p.cfg.RemoveCompletedDownloads && item.CanBeRemoved && job.Generation != ""
	if !cleanup && !remove {
		return s.noRemoval(ctx, p.cfg, job, now)
	}
	series, ok := p.tvState.seriesByID[d.SeriesID]
	if !ok {
		return nil
	}
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(d.SeriesID))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	gen := download.Generation(p.cfg.Kind, item)
	// Removals the import left to retry run now, as the next import of the
	// series would run them.
	proof := p.imp.SettleSeries(ctx, lock, p.allowedDirs)
	if proof == nil && cleanup {
		if open, err := fsjournal.HasOpenOps(ctx, s.store.ReadQueries(), fsjournal.Series(d.SeriesID)); err != nil {
			return err
		} else if open {
			proof = errors.New("file operations of this series are unfinished")
		}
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
		var source string
		if source, proof = s.resolveDownloadSource(ctx, p.clientHost, p.allowedDirs, item); proof == nil {
			proof = p.imp.ProveEpisodeDownload(ctx, lock, importer.EpisodeRemoval{
				JobID: job.ID, SeriesID: d.SeriesID, SeriesDir: s.resolveTVSeriesDir(ctx, series, p.settings.tvNaming),
				Source: source, ClientTitle: item.Title,
			})
		}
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

// failTVJob records a failed TV download: the job fails, and the release is
// blocklisted and recorded failed in history.
func (s *Service) failTVJob(ctx context.Context, p tvPoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, error) {
	failMsg := strings.TrimSpace(item.Message)
	if failMsg == "" {
		failMsg = "Download failed"
	}
	if err := s.recordTVFailure(ctx, p.cfg, job, item, failMsg, "", now); err != nil {
		return job, err
	}
	next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobClientFailed, download.Generation(p.cfg.Kind, item), now)
	if err != nil {
		return job, err
	}
	d := jobs.DetailsOf(next)
	if ser, ok := p.tvState.seriesByID[d.SeriesID]; ok {
		eps := make([]domain.Episode, 0, len(d.EpisodeIDs))
		for _, id := range d.EpisodeIDs {
			if ep, ok := p.tvState.episodesByID[id]; ok {
				eps = append(eps, ep)
			}
		}
		serCopy := ser
		s.dispatchNotification(ctx, notify.Event{
			Type: notify.EventManualInteractionRequired, InstanceName: s.instanceName, ApplicationURL: s.applicationURL,
			Series: &serCopy, Episodes: eps, DownloadClient: p.cfg.Name, DownloadID: item.DownloadID,
			HealthMessage: failMsg, HealthLevel: "error", Timestamp: now,
		})
	}
	return s.setJobMessages(ctx, next, message("Download failed", failMsg), now)
}

// recordTVFailure blocklists a TV job's release for its series and, for a
// failed download (blocklistOnly ""), records the failure in history, in
// one transaction. A blocklist message names a manual blocklisting.
func (s *Service) recordTVFailure(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, failMsg, blocklistOnly string, now time.Time) error {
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
	dataJSON, err := json.Marshal(map[string]string{
		"message": failMsg, "downloadClient": cfg.Name, "indexer": meta.indexerName, "episodeIds": string(epIDsJSON),
		"downloadClientId": strconv.FormatInt(cfg.ID, 10),
	})
	if err != nil {
		return fmt.Errorf("marshal failed TV history data: %w", err)
	}
	message := failMsg
	if blocklistOnly != "" {
		message = blocklistOnly
	}
	return s.store.WithTx(ctx, func(q *sqlc.Queries) error {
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
		if blocklistOnly != "" {
			return nil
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
				DownloadID: item.DownloadID, DataJson: string(dataJSON), Date: now.Format(time.RFC3339Nano),
			}); err != nil {
				return fmt.Errorf("insert failed series history event: %w", err)
			}
		}
		return nil
	})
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
