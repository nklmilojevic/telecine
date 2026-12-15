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

// tvPoll is what the full poll of one client needs for its TV items.
type tvPoll struct {
	clientPoll
	settings loadedSettings
	imp      *importer.Importer
	tvState  *tvDecisionState
	failed   func(failedTVRetryTarget)
	adapter  *tvAdapter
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
			if job, err = s.failJob(ctx, p.cfg, p.adapter, job, item, now); err != nil {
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
		if !p.adapter.completedHandling() {
			return nil
		}
		var err error
		if job, err = s.importJob(ctx, &p.clientPoll, p.adapter, job, item, now); err != nil {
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
		out := committedTVImport(importErr, impErr)
		if out.committedErr == nil && out.keepErr == nil && impRes != nil && !impRes.AlreadyImported {
			out.announce = func() { a.s.emitTVImportEffects(ctx, series, impRes, p.cfg.Name, item.DownloadID, now) }
		}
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

// recordFailure blocklists a TV job's release for its series and, for a
// failed download (blocklistOnly ""), records the failure in history, in
// one transaction. A blocklist message names a manual blocklisting.
func (a *tvAdapter) recordFailure(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, downloadID, failMsg, blocklistOnly string, now time.Time) error {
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
	return a.s.store.WithTx(ctx, func(q *sqlc.Queries) error {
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
				DownloadID: downloadID, DataJson: string(dataJSON), Date: now.Format(time.RFC3339Nano),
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
