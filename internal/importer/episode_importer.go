package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var (
	// ErrSeriesNotFound indicates the target series ID does not exist in SQLite.
	ErrSeriesNotFound = errors.New("series not found")
	// ErrNoMatchedEpisodes indicates candidate video files could not be matched to any episode.
	ErrNoMatchedEpisodes = errors.New("no episodes matched")
	// ErrAmbiguousEpisodeCandidates indicates multiple pending video files target the same episode.
	ErrAmbiguousEpisodeCandidates = errors.New("multiple video files target the same episode")
)

var defaultSubtitleExtensions = map[string]struct{}{
	".srt": {},
	".ass": {},
	".ssa": {},
	".sub": {},
	".idx": {},
	".vtt": {},
}

// EpisodeCandidateAssessment describes a resolved video file candidate before transfer.
type EpisodeCandidateAssessment struct {
	SourcePath      string
	DestinationPath string
	Episodes        []domain.Episode
	EpisodeFile     domain.EpisodeFile
	CustomFormats   []domain.CustomFormat
	ExistingFiles   []domain.EpisodeFile
	Parsed          *domain.ParsedEpisodeInfo
	AlreadyImported bool
	DestinationNoOp bool // The destination already links every matched episode and shares the source inode.
	SingleVideo     bool // The scan retained exactly one video, before matching episodes.
}

// EpisodeSidecarCandidates is the resolved pool shared by preflight and transfer.
type EpisodeSidecarCandidates struct {
	Paths       []string
	DownloadDir string
}

// ImportEpisodeRequest describes a completed TV download (single episode, multi-episode, or season pack).
type ImportEpisodeRequest struct {
	Series              domain.Series
	Episodes            []domain.Episode
	SourcePath          string
	SourcePathIsLocal   bool // Preserve an already-resolved local scan path without remote path mapping.
	DownloadClientID    int64
	DownloadClientHost  string
	DownloadID          string
	DownloadGeneration  time.Time // Zero when the adapter cannot identify a stable generation.
	GrabbedEpisodeIDs   []int64   // Recorded intent; not evidence that an episode was imported.
	ClientTitle         string    // The title the client reports; a changed title is a different download.
	SceneName           string
	ReleaseGroup        string
	Mode                TransferMode
	Naming              domain.TVNamingConfig
	CustomFormats       []domain.CustomFormat
	IsUpgrade           bool
	ExtraFileExtensions []string
	AllowedDownloadDirs []string
	Protocol            domain.Protocol
	CanMoveFiles        bool
	IndexerFlags        domain.IndexerFlag
	ValidateCandidates  func(candidates []EpisodeCandidateAssessment, sidecars EpisodeSidecarCandidates) error
	PlanSidecars        func(candidates []EpisodeCandidateAssessment, sidecars EpisodeSidecarCandidates) ([]EpisodeSidecarIntent, error)
}

// ImportedEpisodeFile describes a single video file imported into a series library folder.
type ImportedEpisodeFile struct {
	EpisodeFile     domain.EpisodeFile
	Episodes        []domain.Episode
	DestinationPath string
	TransferUsed    TransferMode
	ReplacedFiles   []domain.EpisodeFile
	RecycledFiles   []string
	ExtraFiles      []string
	AlreadyImported bool
}

// ImportEpisodeResult captures the outcome of ImportEpisodeDownload.
type ImportEpisodeResult struct {
	ImportedFiles   []ImportedEpisodeFile
	SkippedFiles    []SkippedImportFile
	AlreadyImported bool
}

// RescanSeriesResult summarizes changes reconciled by RescanSeries.
type RescanSeriesResult struct {
	SeriesID int64
	Added    int
	Removed  int
	Existing int
	Updated  int
}

// ImportEpisodeDownload validates, probes, transfers, and commits a single episode,
// multi-episode file, or full season pack download into SQLite and the series folder.
func (imp *Importer) ImportEpisodeDownload(ctx context.Context, req ImportEpisodeRequest) (*ImportEpisodeResult, error) {
	if imp.store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidConfiguration)
	}
	if req.Series.ID <= 0 {
		return nil, fmt.Errorf("%w: invalid series id %d", ErrSeriesNotFound, req.Series.ID)
	}

	unlock, lockErr := imp.lockSeries(ctx, req.Series.ID)
	if lockErr != nil {
		return nil, lockErr
	}
	defer unlock()

	now := imp.cfg.Clock().UTC()
	naming := effectiveTVNaming(req.Naming)

	seriesRow, err := imp.store.ReadQueries().GetSeries(ctx, req.Series.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %d", ErrSeriesNotFound, req.Series.ID)
		}
		return nil, fmt.Errorf("get series %d: %w", req.Series.ID, err)
	}
	series := mergeSeriesWithDB(seriesFromSQLC(seriesRow), req.Series)

	// Collect already-imported episode IDs for this DownloadID so partial season-pack
	// retries skip already-imported episodes without falsely skipping remaining ones.
	importedEpisodeIDs := make(map[int64]struct{})
	hasLegacyDownloadImport := false
	if strings.TrimSpace(req.DownloadID) != "" {
		historyRows, herr := imp.store.ReadQueries().ListHistoryByDownloadID(ctx, req.DownloadID)
		if herr != nil {
			return nil, fmt.Errorf("list history by download id: %w", herr)
		}
		hasOtherClient := historyHasOtherClientOwnership(historyRows, req.DownloadClientID)
		for _, h := range historyRows {
			if h.EventType == string(domain.HistoryEventImported) && h.SeriesID.Valid && h.SeriesID.Int64 == series.ID &&
				historyRowMatchesClient(h.DataJson, req.DownloadClientID, hasOtherClient) {
				if h.EpisodeID.Valid && h.EpisodeID.Int64 > 0 {
					importedEpisodeIDs[h.EpisodeID.Int64] = struct{}{}
				} else {
					hasLegacyDownloadImport = true
				}
			}
		}
		if hasLegacyDownloadImport && len(importedEpisodeIDs) == 0 {
			return &ImportEpisodeResult{AlreadyImported: true}, nil
		}
	}

	seriesDir, matchedRoot, err := imp.resolveSeriesDestinationDir(ctx, series, naming)
	if err != nil {
		return nil, err
	}

	if hasDotDotSegment(req.SourcePath) {
		return nil, fmt.Errorf("%w: '..' segment in source path %q", ErrPathTraversal, req.SourcePath)
	}

	mappedSource := req.SourcePath
	if !req.SourcePathIsLocal {
		mappings, err := imp.effectiveMappings(ctx)
		if err != nil {
			return nil, err
		}
		mappedSource = ApplyRemotePathMappings(req.DownloadClientHost, req.SourcePath, mappings)
	}

	allowedDirs := req.AllowedDownloadDirs
	if len(allowedDirs) == 0 {
		allowedDirs = imp.cfg.AllowedDownloadDirs
	}
	resolvedSource, matchedDownloadDir, err := EnsureContainedInAny(allowedDirs, mappedSource)
	if err != nil {
		return nil, err
	}

	proofs := make(videoProofs)
	blockedSidecars, err := imp.reconcileSidecarPromotions(ctx, series.ID, seriesDir, matchedRoot, req.DownloadID, req.DownloadClientID, proofs)
	if err != nil {
		return nil, err
	}
	if _, err := CleanupStaleTempFiles(ctx, []string{seriesDir}); err != nil {
		return nil, err
	}

	dbEpRows, eerr := imp.store.ReadQueries().ListEpisodesBySeries(ctx, series.ID)
	if eerr != nil {
		return nil, fmt.Errorf("list episodes for series %d: %w", series.ID, eerr)
	}
	dbEpisodesByID := make(map[int64]domain.Episode, len(dbEpRows))
	dbEpisodes := make([]domain.Episode, 0, len(dbEpRows))
	for _, r := range dbEpRows {
		ep := episodeFromSQLC(r)
		dbEpisodesByID[ep.ID] = ep
		dbEpisodes = append(dbEpisodes, ep)
	}

	episodes := req.Episodes
	if len(episodes) == 0 {
		episodes = dbEpisodes
	} else {
		copied := make([]domain.Episode, len(episodes))
		copy(copied, episodes)
		for i := range copied {
			if dbEp, ok := dbEpisodesByID[copied[i].ID]; ok {
				copied[i].EpisodeFileID = dbEp.EpisodeFileID
			}
		}
		episodes = copied
	}

	existingRows, err := imp.store.ReadQueries().ListEpisodeFilesBySeries(ctx, series.ID)
	if err != nil {
		return nil, fmt.Errorf("list existing episode files: %w", err)
	}
	existingByID := make(map[int64]sqlc.EpisodeFile, len(existingRows))
	for _, row := range existingRows {
		existingByID[row.ID] = row
	}

	mode := imp.selectEpisodeTransferMode(req)

	scanRes, err := scanDownloadMedia(
		ctx,
		imp.prober,
		matchedDownloadDir,
		resolvedSource,
		series.Runtime,
		imp.cfg.ReadinessAge,
		imp.cfg.SampleMinDuration,
		now,
	)
	if err != nil {
		skippedSamples := append([]SkippedImportFile(nil), scanRes.SkippedSamples...)
		if errors.Is(err, ErrSourceNotFound) || errors.Is(err, ErrNoVideoFiles) || errors.Is(err, ErrSampleOnly) {
			if len(importedEpisodeIDs) > 0 {
				var canRecover bool
				if mode == TransferModeMove {
					explicitExpected := matchExplicitDownloadEpisodes(series, episodes, parseDownloadEpisodeCandidates(req))
					canRecover = len(explicitExpected) == 0 || allEpisodesInIDSet(explicitExpected, importedEpisodeIDs)
				} else {
					expected := expectedEpisodesForDownload(series, episodes, req)
					canRecover = len(expected) > 0 && allEpisodesInIDSet(expected, importedEpisodeIDs)
				}
				if canRecover {
					importedEps := episodesFromIDSet(importedEpisodeIDs, dbEpisodesByID)
					if len(importedEps) > 0 {
						allPending, perr := imp.loadPendingCleanup(ctx, seriesPendingCleanupKey(series.ID))
						if perr != nil {
							return &ImportEpisodeResult{SkippedFiles: skippedSamples}, perr
						}
						if rerr := imp.reconcileSeriesRecoveryBackups(ctx, existingRows, seriesDir, matchedRoot, allPending); rerr != nil {
							return &ImportEpisodeResult{SkippedFiles: skippedSamples}, rerr
						}
						resolvedFiles, resolveErr := resolveExistingEpisodeFiles(importedEps, dbEpisodesByID, existingByID, mode)
						if resolveErr != nil {
							return &ImportEpisodeResult{SkippedFiles: skippedSamples}, resolveErr
						}
						if _, cleanupErr := imp.reconcilePendingEpisodeCleanup(ctx, series.ID, req.DownloadID, req.DownloadClientID, importedEps, "", seriesDir, matchedRoot, allowedDirs, existingByID); cleanupErr != nil {
							return &ImportEpisodeResult{
								ImportedFiles:   resolvedFiles,
								SkippedFiles:    skippedSamples,
								AlreadyImported: true,
							}, cleanupErr
						}
						return &ImportEpisodeResult{
							ImportedFiles:   resolvedFiles,
							SkippedFiles:    skippedSamples,
							AlreadyImported: true,
						}, nil
					}
				}
			} else if strings.TrimSpace(req.DownloadID) == "" {
				if manualRes, manualErr, handled := imp.tryReconcileManualEpisodeCleanupOnEmptySource(
					ctx,
					series.ID,
					req.DownloadClientID,
					resolvedSource,
					seriesDir,
					matchedRoot,
					allowedDirs,
					dbEpisodesByID,
					existingByID,
					existingRows,
					mode,
					skippedSamples,
				); handled {
					return manualRes, manualErr
				}
			}
		}
		return &ImportEpisodeResult{SkippedFiles: skippedSamples}, err
	}

	allPending, perr := imp.loadPendingCleanup(ctx, seriesPendingCleanupKey(series.ID))
	if perr != nil {
		return nil, perr
	}

	// Reconcile any leftover recovery backups confined to this series before checking SameFile or staging a new upgrade.
	if rerr := imp.reconcileSeriesRecoveryBackups(ctx, existingRows, seriesDir, matchedRoot, allPending); rerr != nil {
		return nil, rerr
	}

	sidecarPool, extraExts := collectSidecarPool(resolvedSource, matchedDownloadDir, scanRes.NonVideoFiles, req.ExtraFileExtensions)
	claimedSidecars := make(map[string]bool)

	result := &ImportEpisodeResult{
		SkippedFiles: append([]SkippedImportFile(nil), scanRes.SkippedSamples...),
	}

	var manualPendingActions []pendingCleanupAction
	var manualCommittedCleanPaths map[string]struct{}
	if strings.TrimSpace(req.DownloadID) == "" {
		for _, act := range allPending {
			if act.matchesDownload(req.DownloadID, req.DownloadClientID) {
				manualPendingActions = append(manualPendingActions, act)
			}
		}
		if len(manualPendingActions) > 0 {
			manualCommittedCleanPaths = buildCommittedEpisodeCleanPaths(seriesDir, matchedRoot, existingByID)
		}
	}

	isSingleVideo := len(scanRes.Videos) == 1
	seriesForBuild := series
	seriesForBuild.Path = seriesDir
	sceneParsed := parser.ParseEpisodeTitle(req.SceneName)

	type preparedEpisodeCandidate struct {
		cand            VideoCandidate
		fileParsed      *domain.ParsedEpisodeInfo
		matchedEpisodes []domain.Episode
		newEF           domain.EpisodeFile
		matchedCFs      []domain.CustomFormat
		alreadyImported bool
		manualPending   []pendingCleanupAction
		destinationPath string
		destinationNoOp bool
	}
	destinationPath := func(item preparedEpisodeCandidate) (string, error) {
		ext := filepath.Ext(item.cand.Path)
		rawPath := organizer.BuildEpisodeFilePath(item.matchedEpisodes, seriesForBuild, item.newEF, naming, ext, item.matchedCFs)
		return resolveEpisodeDestination(matchedRoot, seriesDir, rawPath)
	}

	prepared := make([]preparedEpisodeCandidate, 0, len(scanRes.Videos))
	matchedManualActionIDs := make(map[string]struct{})
	historySkippedCount := 0

	for _, cand := range scanRes.Videos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		fileParsed := parser.ParseEpisodePath(cand.Path)
		if (fileParsed == nil || !hasParsedEpisodeTarget(fileParsed)) && isSingleVideo && sceneParsed != nil {
			fileParsed = sceneParsed
		}
		if fileParsed == nil || !hasParsedEpisodeTarget(fileParsed) {
			result.SkippedFiles = append(result.SkippedFiles, SkippedImportFile{
				Path:   cand.Path,
				Reason: "unmatched episode",
			})
			continue
		}

		matchedEpisodes := matchEpisodes(series, episodes, fileParsed, decision.PreferSceneNumbering)
		if len(matchedEpisodes) == 0 {
			result.SkippedFiles = append(result.SkippedFiles, SkippedImportFile{
				Path:   cand.Path,
				Reason: "unmatched episode",
			})
			continue
		}

		alreadyHit := len(importedEpisodeIDs) > 0 && allEpisodesInIDSet(matchedEpisodes, importedEpisodeIDs)
		var matchedManual []pendingCleanupAction
		if !alreadyHit && len(manualPendingActions) > 0 {
			matchedManual = matchManualPendingActionsForCandidate(ctx, manualPendingActions, cand.Path, manualCommittedCleanPaths)
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if len(matchedManual) > 0 {
				alreadyHit = true
				for _, act := range matchedManual {
					matchedManualActionIDs[act.ID] = struct{}{}
				}
			}
		}
		newEF := buildEpisodeFileMetadata(series, matchedEpisodes, req, resolvedSource, cand, fileParsed, sceneParsed, isSingleVideo, now)
		var matchedCFs []domain.CustomFormat
		if !alreadyHit && len(req.CustomFormats) > 0 {
			releaseTitle := strings.TrimSpace(newEF.SceneName)
			if releaseTitle == "" {
				releaseTitle = filepath.Base(cand.Path)
			}
			// For season packs where inner episode files omit release/streaming tags (e.g. "S01E01.mkv"),
			// include the pack's SceneName so release-level Custom Formats ([ATVP], [DV], etc.) still match.
			if packScene := strings.TrimSpace(req.SceneName); packScene != "" && !strings.EqualFold(releaseTitle, packScene) {
				releaseTitle = releaseTitle + " " + packScene
			}
			cfInput := customformat.Input{
				SimpleReleaseTitle: parser.SimplifyTitle(releaseTitle),
				Filename:           filepath.Base(cand.Path),
				ReleaseGroup:       newEF.ReleaseGroup,
				Quality:            newEF.Quality,
				Languages:          newEF.Languages,
				OriginalLanguage:   series.OriginalLanguage,
				IndexerFlags:       newEF.IndexerFlags,
				Size:               newEF.Size,
				Year:               series.Year,
			}
			if matched, cerr := customformat.Calculate(req.CustomFormats, cfInput); cerr == nil {
				matchedCFs = matched
			}
		}

		prepared = append(prepared, preparedEpisodeCandidate{
			cand:            cand,
			fileParsed:      fileParsed,
			matchedEpisodes: matchedEpisodes,
			newEF:           newEF,
			matchedCFs:      matchedCFs,
			alreadyImported: alreadyHit,
			manualPending:   matchedManual,
		})
	}

	seenEpisodeSource := make(map[int64]string)
	for _, item := range prepared {
		if item.alreadyImported {
			continue
		}
		for _, ep := range item.matchedEpisodes {
			if prevPath, dup := seenEpisodeSource[ep.ID]; dup {
				return result, fmt.Errorf(
					"%w: episode S%02dE%02d (id=%d) matched by both %q and %q",
					ErrAmbiguousEpisodeCandidates,
					ep.SeasonNumber,
					ep.EpisodeNumber,
					ep.ID,
					filepath.Base(prevPath),
					filepath.Base(item.cand.Path),
				)
			}
			seenEpisodeSource[ep.ID] = item.cand.Path
		}
	}

	var sidecarIntents []EpisodeSidecarIntent
	if (req.ValidateCandidates != nil || req.PlanSidecars != nil) && len(prepared) > 0 {
		assessments := make([]EpisodeCandidateAssessment, 0, len(prepared))
		for i := range prepared {
			item := &prepared[i]
			existingFiles, err := existingFilesForEpisodes(item.matchedEpisodes, dbEpisodesByID, existingByID)
			if err != nil {
				return result, err
			}
			if !item.alreadyImported {
				item.destinationPath, err = destinationPath(*item)
				if err != nil {
					return result, err
				}
				existing, _, err := matchingEpisodeDestination(item.cand.Path, item.destinationPath, item.matchedEpisodes, existingByID)
				if err != nil {
					return result, err
				}
				item.destinationNoOp = existing.ID > 0
			}
			assessments = append(assessments, EpisodeCandidateAssessment{
				SourcePath:      item.cand.Path,
				DestinationPath: item.destinationPath,
				Episodes:        append([]domain.Episode(nil), item.matchedEpisodes...),
				EpisodeFile:     item.newEF,
				CustomFormats:   append([]domain.CustomFormat(nil), item.matchedCFs...),
				ExistingFiles:   existingFiles,
				Parsed:          item.fileParsed,
				AlreadyImported: item.alreadyImported,
				DestinationNoOp: item.destinationNoOp,
				SingleVideo:     isSingleVideo,
			})
		}
		sidecars := EpisodeSidecarCandidates{Paths: slices.Clone(sidecarPool), DownloadDir: matchedDownloadDir}
		if req.ValidateCandidates != nil {
			if err := req.ValidateCandidates(assessments, sidecars); err != nil {
				return result, err
			}
		}
		if req.PlanSidecars != nil {
			sidecarIntents, err = req.PlanSidecars(assessments, sidecars)
			if err != nil {
				return result, err
			}
		}
	}

	var attemptID int64
	if !req.DownloadGeneration.IsZero() && len(prepared) > 0 {
		plan := episodeImportPlan{
			SourceRoot:  resolvedSource,
			ClientTitle: strings.TrimSpace(req.ClientTitle),
			Videos:      make(map[string][]int64, len(prepared)),
			Sidecars:    slices.Clone(sidecarPool),
		}
		// Use explicit release targets when available, but don't treat every
		// episode supplied for matching as part of the pack.
		matchReq := req
		matchReq.Episodes = nil
		for _, id := range req.GrabbedEpisodeIDs {
			if id > 0 {
				plan.EpisodeIDs = append(plan.EpisodeIDs, id)
			}
		}
		plan.Targets = episodeTargetsGrabbed
		if plan.Inventory, err = sourceVideoInventory(resolvedSource); err != nil {
			return result, err
		}
		if len(plan.EpisodeIDs) == 0 {
			plan.EpisodeIDs = episodeIDsForImport(expectedEpisodesForDownload(series, episodes, matchReq))
			plan.Targets = episodeTargetsRelease
		}
		inferTargets := len(plan.EpisodeIDs) == 0
		if inferTargets {
			plan.Targets = episodeTargetsInferred
		}
		for _, item := range prepared {
			ids := episodeIDsForImport(item.matchedEpisodes)
			plan.Videos[filepath.Clean(item.cand.Path)] = ids
			if inferTargets {
				plan.EpisodeIDs = append(plan.EpisodeIDs, ids...)
			}
		}
		slices.Sort(plan.EpisodeIDs)
		plan.EpisodeIDs = slices.Compact(plan.EpisodeIDs)
		slices.Sort(plan.Sidecars)
		for _, skipped := range result.SkippedFiles {
			if skipped.Reason == "unmatched episode" {
				plan.Unmatched = append(plan.Unmatched, filepath.Clean(skipped.Path))
			}
		}
		slices.Sort(plan.Unmatched)
		attemptID, err = imp.recordEpisodeImportPlan(ctx, req, plan, now)
		if err != nil {
			return result, err
		}
	}

	reportedFileIndex := make(map[int64]int)
	appendImportedFiles := func(files ...ImportedEpisodeFile) {
		for _, f := range files {
			if i, seen := reportedFileIndex[f.EpisodeFile.ID]; seen {
				reported := &result.ImportedFiles[i]
				additionalEpisodes := f.Episodes
				if reported.AlreadyImported && !f.AlreadyImported {
					additionalEpisodes = reported.Episodes
					*reported = f
				}
				for _, ep := range additionalEpisodes {
					if !slices.ContainsFunc(reported.Episodes, func(existing domain.Episode) bool { return existing.ID == ep.ID }) {
						reported.Episodes = append(reported.Episodes, ep)
					}
				}
				sortMatchedEpisodes(reported.Episodes)
				continue
			}
			if f.EpisodeFile.ID > 0 {
				reportedFileIndex[f.EpisodeFile.ID] = len(result.ImportedFiles)
			}
			result.ImportedFiles = append(result.ImportedFiles, f)
		}
	}

	// Reconcile committed members of this download whose source videos already moved and are
	// absent from the retry scan before processing remaining candidates.
	if len(importedEpisodeIDs) > 0 {
		presentAlreadyIDs := make(map[int64]struct{})
		for _, item := range prepared {
			if !item.alreadyImported {
				continue
			}
			for _, ep := range item.matchedEpisodes {
				presentAlreadyIDs[ep.ID] = struct{}{}
			}
		}
		var absentImported []domain.Episode
		for epID := range importedEpisodeIDs {
			if _, present := presentAlreadyIDs[epID]; present {
				continue
			}
			if ep, ok := dbEpisodesByID[epID]; ok {
				absentImported = append(absentImported, ep)
			}
		}
		if len(absentImported) > 0 {
			sortMatchedEpisodes(absentImported)
			cleanedPaths, cleanupErr := imp.reconcilePendingEpisodeCleanup(ctx, series.ID, req.DownloadID, req.DownloadClientID, absentImported, "", seriesDir, matchedRoot, allowedDirs, existingByID)
			for _, cp := range cleanedPaths {
				claimedSidecars[filepath.Clean(cp)] = true
			}
			resolvedFiles, resolveErr := resolveExistingEpisodeFiles(absentImported, dbEpisodesByID, existingByID, mode)
			appendImportedFiles(resolvedFiles...)
			historySkippedCount++
			if err := errors.Join(cleanupErr, resolveErr); err != nil {
				return result, err
			}
		}
	} else if len(manualPendingActions) > 0 {
		absentManualActions, absentEpIDSet, retainedErr := matchAbsentManualPendingActions(
			ctx,
			manualPendingActions,
			req.DownloadClientID,
			resolvedSource,
			seriesDir,
			matchedRoot,
			manualCommittedCleanPaths,
			matchedManualActionIDs,
		)
		if err := errors.Join(ctx.Err(), retainedErr); err != nil {
			return result, err
		}
		if len(absentManualActions) > 0 {
			cleanedPaths, cleanupErr := imp.executeEpisodePendingActionsWithCommitted(
				ctx,
				series.ID,
				seriesDir,
				matchedRoot,
				allowedDirs,
				manualCommittedCleanPaths,
				absentManualActions,
			)
			for _, cp := range cleanedPaths {
				claimedSidecars[filepath.Clean(cp)] = true
			}
			absentEps := episodesFromIDSet(absentEpIDSet, dbEpisodesByID)
			resolvedFiles, resolveErr := resolveExistingEpisodeFiles(absentEps, dbEpisodesByID, existingByID, mode)
			appendImportedFiles(resolvedFiles...)
			historySkippedCount++
			if err := errors.Join(cleanupErr, resolveErr); err != nil {
				return result, err
			}
		}
	}

	for _, item := range prepared {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		cand := item.cand
		matchedEpisodes := item.matchedEpisodes
		newEF := item.newEF

		if item.alreadyImported {
			var (
				cleanedPaths []string
				cleanupErr   error
			)
			if len(item.manualPending) > 0 {
				cleanedPaths, cleanupErr = imp.executeEpisodePendingActionsWithCommitted(ctx, series.ID, seriesDir, matchedRoot, allowedDirs, manualCommittedCleanPaths, item.manualPending)
			} else {
				cleanedPaths, cleanupErr = imp.reconcilePendingEpisodeCleanup(ctx, series.ID, req.DownloadID, req.DownloadClientID, matchedEpisodes, cand.Path, seriesDir, matchedRoot, allowedDirs, existingByID)
			}
			for _, cp := range cleanedPaths {
				claimedSidecars[filepath.Clean(cp)] = true
			}
			resolvedFiles, resolveErr := resolveExistingEpisodeFiles(matchedEpisodes, dbEpisodesByID, existingByID, mode)
			appendImportedFiles(resolvedFiles...)
			historySkippedCount++
			if err := errors.Join(cleanupErr, resolveErr); err != nil {
				return result, err
			}
			continue
		}

		// Refresh matched episode file links from current in-memory state in case an earlier
		// file in this same download already updated an episode.
		for i := range matchedEpisodes {
			if cur, ok := dbEpisodesByID[matchedEpisodes[i].ID]; ok {
				matchedEpisodes[i].EpisodeFileID = cur.EpisodeFileID
			}
		}

		plannedPath := item.destinationPath
		if plannedPath == "" {
			plannedPath, err = destinationPath(item)
		} else {
			plannedPath, err = resolveEpisodeDestination(matchedRoot, seriesDir, plannedPath)
		}
		if err != nil {
			return result, err
		}
		if err := os.MkdirAll(filepath.Dir(plannedPath), 0o750); err != nil {
			return result, fmt.Errorf("create episode destination directory: %w", err)
		}
		destPath, err := ensureContainedNonSymlinkLeaf(seriesDir, plannedPath)
		if err != nil {
			return result, err
		}
		if _, err := ensureContainedNonSymlinkLeaf(matchedRoot, destPath); err != nil {
			return result, err
		}

		relPath, err := filepath.Rel(seriesDir, destPath)
		if err != nil {
			return result, fmt.Errorf("compute relative episode path: %w", err)
		}
		newEF.Path = destPath
		newEF.RelativePath = filepath.ToSlash(relPath)

		existingEF, sameInode, err := matchingEpisodeDestination(cand.Path, destPath, matchedEpisodes, existingByID)
		if err != nil {
			return result, err
		}
		if item.destinationNoOp && (existingEF.ID == 0 || destPath != item.destinationPath) {
			return result, fmt.Errorf("episode no-op destination changed during validation: %q", item.destinationPath)
		}
		if existingEF.ID > 0 {
			efDomain, convErr := episodeFileFromSQLC(existingEF)
			if convErr != nil {
				return result, convErr
			}
			appendImportedFiles(ImportedEpisodeFile{
				EpisodeFile:     efDomain,
				Episodes:        matchedEpisodes,
				DestinationPath: destPath,
				TransferUsed:    mode,
				AlreadyImported: true,
			})
			continue
		}

		matchedIDSet := make(map[int64]struct{}, len(matchedEpisodes))
		for _, ep := range matchedEpisodes {
			matchedIDSet[ep.ID] = struct{}{}
		}
		supersededRows, err := imp.findSupersededEpisodeFiles(ctx, matchedEpisodes, episodes, existingByID)
		if err != nil {
			return result, err
		}
		if len(supersededRows) > 0 {
			pending, err := imp.loadPendingCleanup(ctx, seriesPendingCleanupKey(series.ID))
			if err != nil {
				return result, err
			}
			if len(pending) > 0 {
				replacedFiles := make(map[int64]sqlc.EpisodeFile, len(supersededRows))
				for _, row := range supersededRows {
					replacedFiles[row.ID] = row
				}
				replacing := buildCommittedEpisodeCleanPaths(seriesDir, matchedRoot, replacedFiles)
				for _, action := range pending {
					if isCommittedLibraryPath(action.KeepPath, replacing) || actionMatchesEpisodes(action, matchedIDSet, "") {
						return result, fmt.Errorf("retry pending import cleanup before replacing the retained episode file %q", action.KeepPath)
					}
				}
			}
		}
		replacedRow, hasSameDest := findEpisodeRowAtPath(supersededRows, seriesDir, destPath)
		sameDestPathAsOld := hasSameDest && !sameInode

		needsSourceIdentity := mode == TransferModeMove || len(supersededRows) > 0 ||
			(strings.TrimSpace(req.DownloadID) == "" && len(sidecarPool) > 0)
		preTransferSrcID, srcIDErr := captureTransferIdentity(ctx, cand.Path, needsSourceIdentity)
		if srcIDErr != nil {
			return result, fmt.Errorf("inspect source episode file %q: %w", cand.Path, srcIDErr)
		}

		var (
			transferRes  TransferResult
			stagedTmp    string
			backupTmp    string
			placedNew    bool
			verifiedInfo = cand.MediaInfo
		)

		renameFn := imp.cfg.TransferHooks.renameFn()
		if sameDestPathAsOld {
			stagedTmp = tempPathForDest(destPath)
			stageMode := mode
			if stageMode == TransferModeMove {
				stageMode = TransferModeCopy
			}
			transferRes, err = TransferFile(ctx, cand.Path, stagedTmp, stageMode, imp.cfg.TransferHooks)
			if err != nil {
				return result, err
			}
			if imp.prober != nil {
				verifiedInfo, err = imp.prober.Probe(ctx, stagedTmp)
				if err != nil {
					_ = os.Remove(stagedTmp)
					return result, fmt.Errorf("verify staged episode file %q: %w", stagedTmp, err)
				}
			}

			destInfo, statErr := os.Lstat(destPath)
			if statErr == nil {
				if destInfo.Mode()&os.ModeSymlink != 0 {
					_ = os.Remove(stagedTmp)
					return result, fmt.Errorf("%w: refusing to back up symlink destination %q", ErrPathTraversal, destPath)
				}
				if !destInfo.Mode().IsRegular() {
					_ = os.Remove(stagedTmp)
					return result, fmt.Errorf("refusing to back up non-regular destination %q (mode %s)", destPath, destInfo.Mode())
				}
				existingBackups, berr := findRecoveryBackups(destPath)
				if berr != nil {
					_ = os.Remove(stagedTmp)
					return result, berr
				}
				if len(existingBackups) > 0 {
					_ = os.Remove(stagedTmp)
					return result, fmt.Errorf("refusing to overwrite existing recovery backup %q for %q", existingBackups[0].path, destPath)
				}
				candBackup := backupPathForDestRow(destPath, replacedRow.ID)
				if err := renameFn(destPath, candBackup); err != nil {
					_ = os.Remove(stagedTmp)
					return result, fmt.Errorf("backup replaced episode file: %w", err)
				}
				backupTmp = candBackup
			} else if !errors.Is(statErr, os.ErrNotExist) {
				_ = os.Remove(stagedTmp)
				return result, fmt.Errorf("lstat destination %q: %w", destPath, statErr)
			}
			if err := renameFn(stagedTmp, destPath); err != nil {
				promoteErr := fmt.Errorf("promote staged upgrade episode file %q -> %q: %w", stagedTmp, destPath, err)
				if backupTmp != "" {
					if restoreErr := renameFn(backupTmp, destPath); restoreErr != nil {
						promoteErr = errors.Join(promoteErr, fmt.Errorf("restore backup %q to %q: %w", backupTmp, destPath, restoreErr))
					}
				}
				_ = os.Remove(stagedTmp)
				return result, promoteErr
			}
		} else {
			transferRes, err = TransferFile(ctx, cand.Path, destPath, mode, imp.cfg.TransferHooks)
			if err != nil {
				return result, err
			}
			placedNew = !transferRes.AlreadyPresent
			if imp.prober != nil {
				verifiedInfo, err = imp.prober.Probe(ctx, destPath)
				if err != nil {
					if placedNew {
						imp.rollbackPlacedFile(destPath, cand.Path, transferRes)
					}
					return result, fmt.Errorf("verify placed episode file %q: %w", destPath, err)
				}
			}
		}
		newEF.MediaInfo = verifiedInfo

		existingAtSameInodeID := int64(0)
		if sameInode {
			if existingEF, ok := findEpisodeFileByPath(existingByID, destPath); ok {
				existingAtSameInodeID = existingEF.ID
			}
		}

		matchedEpIDs := make([]int64, 0, len(matchedEpisodes))
		for _, ep := range matchedEpisodes {
			matchedEpIDs = append(matchedEpIDs, ep.ID)
		}

		needsSourceCleanup := mode == TransferModeMove && (sameDestPathAsOld || transferRes.FallbackCopied)
		var pendingActions []pendingCleanupAction
		var replacedActions []pendingCleanupAction
		var replacedPrepErr error
		var sourceAction pendingCleanupAction
		hasSourceAction := false
		var backupAction pendingCleanupAction
		hasBackupAction := false
		var sourceIdentity *fileIdentity
		if needsSourceIdentity {
			sourceIdentity = &preTransferSrcID
		}
		var destID fileIdentity
		if needsSourceCleanup {
			sourceAction = newPendingCleanupAction(pendingCleanupKindSource, req.DownloadID, req.DownloadClientID, matchedEpIDs, cand.Path, destPath, preTransferSrcID)
			sourceAction.KeepIdentity = &destID
			sourceAction.SourcePath = filepath.Clean(cand.Path)
			sourceAction.SourceIdentity = sourceIdentity
			pendingActions = append(pendingActions, sourceAction)
			hasSourceAction = true
		}
		if backupTmp != "" {
			bakID, berr := captureFileIdentity(ctx, backupTmp)
			if berr != nil {
				if !errors.Is(berr, os.ErrNotExist) {
					replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("inspect backup episode file %q: %w", backupTmp, berr))
				}
			} else {
				backupAction = newPendingCleanupAction(pendingCleanupKindReplaced, req.DownloadID, req.DownloadClientID, matchedEpIDs, backupTmp, destPath, bakID)
				backupAction.KeepIdentity = &destID
				backupAction.SourcePath = filepath.Clean(cand.Path)
				backupAction.SourceIdentity = sourceIdentity
				pendingActions = append(pendingActions, backupAction)
				hasBackupAction = true
			}
		}
		destClean := filepath.Clean(destPath)
		for _, oldRow := range supersededRows {
			oldPath, perr := storedRowPathChecked(oldRow.Path, oldRow.RelativePath, seriesDir)
			if perr != nil {
				replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("refusing to remove old episode file outside series folder: %w", perr))
				continue
			}
			if oldPath == "" {
				continue
			}
			leafOld, cerr := ensureContainedNonSymlinkLeaf(seriesDir, oldPath)
			if cerr != nil {
				replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("refusing to remove old episode file outside series folder: %w", cerr))
				continue
			}
			if _, cerr := ensureContainedNonSymlinkLeaf(matchedRoot, leafOld); cerr != nil {
				replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("refusing to remove old episode file outside root folder: %w", cerr))
				continue
			}
			if filepath.Clean(leafOld) == destClean {
				continue
			}
			oldID, oerr := captureFileIdentity(ctx, leafOld)
			if errors.Is(oerr, os.ErrNotExist) {
				continue
			}
			if oerr != nil {
				replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("inspect replaced episode file %q: %w", leafOld, oerr))
				continue
			}
			act := newPendingCleanupAction(pendingCleanupKindReplaced, req.DownloadID, req.DownloadClientID, matchedEpIDs, leafOld, destPath, oldID)
			act.KeepIdentity = &destID
			act.SourcePath = filepath.Clean(cand.Path)
			act.SourceIdentity = sourceIdentity
			pendingActions = append(pendingActions, act)
			replacedActions = append(replacedActions, act)
		}
		if replacedPrepErr != nil {
			if sameDestPathAsOld {
				if restoreErr := imp.rollbackSamePathUpgrade(destPath, backupTmp); restoreErr != nil {
					replacedPrepErr = errors.Join(replacedPrepErr, restoreErr)
				}
			} else if placedNew {
				imp.rollbackPlacedFile(destPath, cand.Path, transferRes)
			}
			return result, replacedPrepErr
		}

		destID, destIDErr := captureTransferIdentity(ctx, destPath, attemptID != 0 || len(pendingActions) > 0 || len(sidecarPool) > 0)
		if destIDErr == nil && needsSourceCleanup {
			destIDErr = verifyMoveCopyContents(preTransferSrcID, destID, destPath)
		}
		if destIDErr != nil {
			if sameDestPathAsOld {
				if restoreErr := imp.rollbackSamePathUpgrade(destPath, backupTmp); restoreErr != nil {
					destIDErr = errors.Join(destIDErr, restoreErr)
				}
			} else if placedNew {
				imp.rollbackPlacedFile(destPath, cand.Path, transferRes)
			}
			return result, fmt.Errorf("inspect destination episode file %q: %w", destPath, destIDErr)
		}

		createdEF, err := imp.commitEpisodeImportTx(
			ctx,
			series,
			newEF,
			matchedEpisodes,
			supersededRows,
			existingAtSameInodeID,
			req,
			cand.Path,
			destPath,
			pendingActions,
			attemptID,
			destID,
			sidecarIntents,
			now,
		)
		if err != nil {
			if sameDestPathAsOld {
				if restoreErr := imp.rollbackSamePathUpgrade(destPath, backupTmp); restoreErr != nil {
					err = errors.Join(err, restoreErr)
				}
			} else if placedNew {
				imp.rollbackPlacedFile(destPath, cand.Path, transferRes)
			}
			return result, err
		}

		// Update in-memory episode and file state so later files in a season pack see the commit.
		linkedID := createdEF.ID
		for i := range matchedEpisodes {
			idCopy := linkedID
			matchedEpisodes[i].EpisodeFileID = &idCopy
			if dbEp, ok := dbEpisodesByID[matchedEpisodes[i].ID]; ok {
				dbEp.EpisodeFileID = &idCopy
				dbEpisodesByID[matchedEpisodes[i].ID] = dbEp
			}
		}
		for i := range episodes {
			if _, ok := matchedIDSet[episodes[i].ID]; ok {
				idCopy := linkedID
				episodes[i].EpisodeFileID = &idCopy
			}
		}
		for _, oldRow := range supersededRows {
			delete(existingByID, oldRow.ID)
		}
		if row, gerr := imp.store.ReadQueries().GetEpisodeFile(ctx, createdEF.ID); gerr == nil {
			existingByID[createdEF.ID] = row
		}
		retireIDs := make(map[string]struct{}, len(pendingActions))
		committedClean := buildCommittedEpisodeCleanPaths(seriesDir, matchedRoot, existingByID)
		committedClean[destClean] = struct{}{}
		if manualCommittedCleanPaths != nil {
			manualCommittedCleanPaths = committedClean
		}
		var sourceCleanupErr error
		if hasSourceAction {
			retire, _, _, aerr := imp.executePendingCleanupAction(ctx, sourceAction, seriesDir, matchedRoot, allowedDirs, committedClean)
			sourceCleanupErr = aerr
			if retire {
				retireIDs[sourceAction.ID] = struct{}{}
			}
		}

		replacedDomain := make([]domain.EpisodeFile, 0, len(supersededRows))
		for _, oldRow := range supersededRows {
			oldDomain, convErr := episodeFileFromSQLC(oldRow)
			if convErr == nil {
				replacedDomain = append(replacedDomain, oldDomain)
			}
		}

		var recycledFiles []string
		var rerr error
		for _, act := range replacedActions {
			retire, _, recycledPath, aerr := imp.executePendingCleanupAction(ctx, act, seriesDir, matchedRoot, allowedDirs, committedClean)
			if aerr != nil {
				rerr = errors.Join(rerr, aerr)
			}
			if recycledPath != "" {
				recycledFiles = append(recycledFiles, recycledPath)
			}
			if retire {
				retireIDs[act.ID] = struct{}{}
			}
		}

		var backupErr error
		if hasBackupAction {
			retire, _, recycledPath, berr := imp.executePendingCleanupAction(ctx, backupAction, seriesDir, matchedRoot, allowedDirs, committedClean)
			backupErr = berr
			if retire {
				retireIDs[backupAction.ID] = struct{}{}
			}
			if recycledPath != "" {
				recycledFiles = append(recycledFiles, recycledPath)
			}
		}

		// Transfer matched subtitles/sidecars before returning any post-commit cleanup error so
		// pending subtitles are not skipped when the committed episode is marked already-imported on retry.
		transferredExtras, sidecarErr := imp.transferMatchedSidecars(
			ctx,
			series.ID,
			retireIDs,
			cand.Path,
			sourceIdentity,
			proofs,
			blockedSidecars,
			episodeVideoBinding{
				SeriesID: series.ID, FileID: createdEF.ID, EpisodeIDs: matchedEpIDs,
				Destination: destPath, Identity: destID,
			},
			seriesDir,
			matchedRoot,
			allowedDirs,
			req.DownloadID,
			req.DownloadClientID,
			matchedEpIDs,
			matchedEpisodes,
			sidecarPool,
			extraExts,
			claimedSidecars,
			mode,
			isSingleVideo,
			allPending,
		)
		retireErr := imp.updatePendingCleanup(ctx, seriesPendingCleanupKey(series.ID), retireIDs, nil, now)

		appendImportedFiles(ImportedEpisodeFile{
			EpisodeFile:     createdEF,
			Episodes:        matchedEpisodes,
			DestinationPath: destPath,
			TransferUsed:    transferRes.ModeUsed,
			ReplacedFiles:   replacedDomain,
			RecycledFiles:   recycledFiles,
			ExtraFiles:      transferredExtras,
		})

		if postCommitErr := errors.Join(rerr, backupErr, sourceCleanupErr, sidecarErr, retireErr); postCommitErr != nil {
			return result, postCommitErr
		}
	}

	for _, nonVid := range scanRes.NonVideoFiles {
		if !claimedSidecars[filepath.Clean(nonVid)] {
			result.SkippedFiles = append(result.SkippedFiles, SkippedImportFile{
				Path:   nonVid,
				Reason: "non-video",
			})
		}
	}

	if len(result.ImportedFiles) == 0 {
		if historySkippedCount > 0 {
			result.AlreadyImported = true
			return result, nil
		}
		return result, ErrNoMatchedEpisodes
	}

	allAlready := true
	for _, f := range result.ImportedFiles {
		if !f.AlreadyImported {
			allAlready = false
			break
		}
	}
	result.AlreadyImported = allAlready

	return result, nil
}

func (imp *Importer) selectEpisodeTransferMode(req ImportEpisodeRequest) TransferMode {
	if req.Mode != "" {
		return req.Mode
	}
	if req.Protocol == domain.ProtocolUsenet && req.CanMoveFiles {
		return TransferModeMove
	}
	if imp.cfg.HardlinkEnabled && req.Protocol != domain.ProtocolUsenet {
		return TransferModeHardlink
	}
	if req.CanMoveFiles {
		return TransferModeMove
	}
	return TransferModeCopy
}

func effectiveTVNaming(cfg domain.TVNamingConfig) domain.TVNamingConfig {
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

func hasParsedEpisodeTarget(info *domain.ParsedEpisodeInfo) bool {
	if info == nil {
		return false
	}
	return len(info.EpisodeNumbers) > 0 ||
		len(info.AbsoluteEpisodeNumbers) > 0 ||
		strings.TrimSpace(info.AirDate) != ""
}

func matchEpisodes(series domain.Series, episodes []domain.Episode, parsed *domain.ParsedEpisodeInfo, pref decision.NumberingPreference) []domain.Episode {
	if parsed == nil || len(episodes) == 0 || !hasParsedEpisodeTarget(parsed) {
		return nil
	}

	fileParsed := *parsed
	fileParsed.FullSeason = false

	matched := decision.MatchParsedEpisodesWithPreference(series, episodes, &fileParsed, nil, pref)
	sortMatchedEpisodes(matched)
	return matched
}

func sortMatchedEpisodes(eps []domain.Episode) {
	sort.SliceStable(eps, func(i, j int) bool {
		if eps[i].SeasonNumber != eps[j].SeasonNumber {
			return eps[i].SeasonNumber < eps[j].SeasonNumber
		}
		if eps[i].EpisodeNumber != eps[j].EpisodeNumber {
			return eps[i].EpisodeNumber < eps[j].EpisodeNumber
		}
		return eps[i].ID < eps[j].ID
	})
}

func buildEpisodeFileMetadata(
	series domain.Series,
	matchedEpisodes []domain.Episode,
	req ImportEpisodeRequest,
	resolvedSource string,
	cand VideoCandidate,
	fileParsed *domain.ParsedEpisodeInfo,
	sceneParsed *domain.ParsedEpisodeInfo,
	isSingleVideo bool,
	now time.Time,
) domain.EpisodeFile {
	quality := domain.QualityModel{Quality: domain.QualityUnknown}
	var langs []domain.Language
	releaseGroup := strings.TrimSpace(req.ReleaseGroup)

	fileQualityFromName := false
	if fileParsed != nil {
		if fileParsed.Quality.Quality.ID != domain.QualityUnknown.ID {
			qSrc := parser.ParseQualityWithSources(filepath.Base(cand.Path))
			fileQualityFromName = qSrc.SourceDetectionSource == parser.QualityDetectionName ||
				qSrc.ResolutionDetectionSource == parser.QualityDetectionName
			quality = fileParsed.Quality
		}
		if len(fileParsed.Languages) > 0 {
			langs = fileParsed.Languages
		}
		if releaseGroup == "" {
			releaseGroup = fileParsed.ReleaseGroup
		}
	}
	if sceneParsed != nil {
		if (!fileQualityFromName || quality.Quality.ID == domain.QualityUnknown.ID) && sceneParsed.Quality.Quality.ID != domain.QualityUnknown.ID {
			quality = sceneParsed.Quality
		}
		if len(langs) == 0 && len(sceneParsed.Languages) > 0 {
			langs = sceneParsed.Languages
		}
		if releaseGroup == "" {
			releaseGroup = sceneParsed.ReleaseGroup
		}
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}

	sceneName := strings.TrimSuffix(filepath.Base(cand.Path), filepath.Ext(cand.Path))
	// A pack may have only one video left on retry; its release title is not that video's name.
	if isSingleVideo && (sceneParsed == nil || !sceneParsed.FullSeason) && strings.TrimSpace(req.SceneName) != "" {
		sceneName = strings.TrimSpace(req.SceneName)
	}

	origPath := filepath.Base(cand.Path)
	if resolvedSource != cand.Path {
		if rel, err := filepath.Rel(resolvedSource, cand.Path); err == nil {
			origPath = filepath.ToSlash(rel)
		}
	}

	seasonNum := 0
	if len(matchedEpisodes) > 0 {
		seasonNum = matchedEpisodes[0].SeasonNumber
	} else if fileParsed != nil {
		seasonNum = fileParsed.SeasonNumber
	}

	return domain.EpisodeFile{
		SeriesID:         series.ID,
		SeasonNumber:     seasonNum,
		Size:             cand.Size,
		DateAdded:        now,
		OriginalFilePath: origPath,
		SceneName:        sceneName,
		ReleaseGroup:     releaseGroup,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     req.IndexerFlags,
		MediaInfo:        cand.MediaInfo,
	}
}

func (imp *Importer) findSupersededEpisodeFiles(
	ctx context.Context,
	matchedEpisodes []domain.Episode,
	allEpisodes []domain.Episode,
	existingByID map[int64]sqlc.EpisodeFile,
) ([]sqlc.EpisodeFile, error) {
	matchedSet := make(map[int64]struct{}, len(matchedEpisodes))
	oldIDSet := make(map[int64]struct{})
	for _, ep := range matchedEpisodes {
		matchedSet[ep.ID] = struct{}{}
		if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
			oldIDSet[*ep.EpisodeFileID] = struct{}{}
		}
	}
	if len(oldIDSet) == 0 {
		return nil, nil
	}

	var superseded []sqlc.EpisodeFile
	for oldID := range oldIDSet {
		stillReferenced := false
		for _, ep := range allEpisodes {
			if _, isMatched := matchedSet[ep.ID]; isMatched {
				continue
			}
			if ep.EpisodeFileID != nil && *ep.EpisodeFileID == oldID {
				stillReferenced = true
				break
			}
		}
		if stillReferenced {
			continue
		}

		// Also verify against DB in case req.Episodes only provided a subset of series episodes.
		dbLinked, err := imp.store.ReadQueries().ListEpisodesByEpisodeFile(ctx, sql.NullInt64{Int64: oldID, Valid: true})
		if err != nil {
			return nil, fmt.Errorf("list episodes linked to episode_file %d: %w", oldID, err)
		}
		for _, epRow := range dbLinked {
			if _, isMatched := matchedSet[epRow.ID]; !isMatched {
				stillReferenced = true
				break
			}
		}
		if stillReferenced {
			continue
		}

		if row, ok := existingByID[oldID]; ok {
			superseded = append(superseded, row)
		} else {
			row, err := imp.store.ReadQueries().GetEpisodeFile(ctx, oldID)
			if err == nil {
				superseded = append(superseded, row)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("get superseded episode_file %d: %w", oldID, err)
			}
		}
	}

	sort.SliceStable(superseded, func(i, j int) bool {
		return superseded[i].ID < superseded[j].ID
	})
	return superseded, nil
}

func (imp *Importer) commitEpisodeImportTx(
	ctx context.Context,
	series domain.Series,
	newFile domain.EpisodeFile,
	matchedEpisodes []domain.Episode,
	supersededRows []sqlc.EpisodeFile,
	existingAtSameInodeID int64,
	req ImportEpisodeRequest,
	sourceFilePath string,
	destPath string,
	pendingActions []pendingCleanupAction,
	attemptID int64,
	destID fileIdentity,
	sidecarIntents []EpisodeSidecarIntent,
	now time.Time,
) (domain.EpisodeFile, error) {
	createParams, err := createEpisodeFileParams(newFile)
	if err != nil {
		return domain.EpisodeFile{}, err
	}

	sourceTitle := strings.TrimSpace(req.SceneName)
	if sourceTitle == "" {
		sourceTitle = newFile.SceneName
	}

	dataMap := map[string]string{
		"droppedPath":  sourceFilePath,
		"importedPath": destPath,
	}
	if req.DownloadClientID > 0 {
		dataMap["downloadClientId"] = strconv.FormatInt(req.DownloadClientID, 10)
	}
	if req.IsUpgrade || len(supersededRows) > 0 {
		dataMap["upgrade"] = "true"
	}
	dataBytes, err := json.Marshal(dataMap)
	if err != nil {
		return domain.EpisodeFile{}, fmt.Errorf("marshal episode history data: %w", err)
	}

	var committed domain.EpisodeFile
	withTx := imp.store.WithTx
	if attemptID != 0 {
		withTx = imp.store.WithDurableTx
	}
	err = withTx(ctx, func(q *sqlc.Queries) error {
		var efRow sqlc.EpisodeFile
		if existingAtSameInodeID > 0 {
			row, gerr := q.GetEpisodeFile(ctx, existingAtSameInodeID)
			if gerr != nil {
				return fmt.Errorf("get existing episode_file %d: %w", existingAtSameInodeID, gerr)
			}
			efRow = row
		} else {
			row, cerr := q.CreateEpisodeFile(ctx, createParams)
			if cerr != nil {
				return fmt.Errorf("insert episode_files row: %w", cerr)
			}
			efRow = row
		}

		for _, ep := range matchedEpisodes {
			if serr := q.SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
				EpisodeFileID: sql.NullInt64{Int64: efRow.ID, Valid: true},
				ID:            ep.ID,
			}); serr != nil {
				return fmt.Errorf("link episode %d to episode_file %d: %w", ep.ID, efRow.ID, serr)
			}
		}

		for _, oldRow := range supersededRows {
			if oldRow.ID == efRow.ID {
				continue
			}
			if derr := q.DeleteEpisodeFile(ctx, oldRow.ID); derr != nil {
				return fmt.Errorf("delete superseded episode_files row %d: %w", oldRow.ID, derr)
			}
		}

		for _, ep := range matchedEpisodes {
			if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
				SeriesID:      sql.NullInt64{Int64: series.ID, Valid: true},
				EpisodeID:     sql.NullInt64{Int64: ep.ID, Valid: true},
				SourceTitle:   sourceTitle,
				QualityJson:   createParams.QualityJson,
				LanguagesJson: createParams.LanguagesJson,
				EventType:     string(domain.HistoryEventImported),
				DownloadID:    req.DownloadID,
				DataJson:      string(dataBytes),
				Date:          now.UTC().Format(time.RFC3339Nano),
			}); herr != nil {
				return fmt.Errorf("insert series history for episode %d: %w", ep.ID, herr)
			}
		}

		if err := appendPendingCleanupTx(ctx, q, seriesPendingCleanupKey(series.ID), pendingActions, now); err != nil {
			return err
		}

		if attemptID != 0 {
			video := committedEpisodeVideo{
				EpisodeIDs: episodeIDsForImport(matchedEpisodes), Destination: destPath, Identity: destID,
			}
			for _, intent := range sidecarIntents {
				if intent.VideoSource == sourceFilePath && intent.VideoDestination == destPath {
					video.Sidecars = append(video.Sidecars, intent)
				}
			}
			for _, action := range pendingActions {
				video.CleanupIDs = append(video.CleanupIDs, action.ID)
			}
			if err := recordEpisodeImportCommit(ctx, q, attemptID, efRow.ID, sourceFilePath, video); err != nil {
				return err
			}
		}

		ef, convErr := episodeFileFromSQLC(efRow)
		if convErr != nil {
			return convErr
		}
		committed = ef
		return nil
	})
	if err != nil {
		return domain.EpisodeFile{}, err
	}
	return committed, nil
}

const longSidecarBackupDir = ".telecine-sidecar-backups"

func sidecarBackupPath(dest string) string {
	if len(filepath.Base(dest))+len(BackupFileSuffix) <= maxTempNameLen {
		return dest + BackupFileSuffix
	}
	return filepath.Join(filepath.Dir(dest), longSidecarBackupDir, filepath.Base(dest))
}

func readLongSidecarBackups(dir string) ([]os.DirEntry, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("sidecar backup path %q is not a directory", dir)
	}
	return os.ReadDir(dir)
}

func (imp *Importer) reconcileSeriesRecoveryBackups(
	ctx context.Context,
	existingRows []sqlc.EpisodeFile,
	seriesDir string,
	matchedRoot string,
	pendingActions []pendingCleanupAction,
) error {
	backupScanner := newRecoveryBackupScanner()
	stemsByDir := make(map[string][]string)
	for _, row := range existingRows {
		rowPath := storedRowPath(row.Path, row.RelativePath, seriesDir)
		if rowPath == "" {
			continue
		}
		leafOld, cerr := resolveContainedLeaf(seriesDir, rowPath)
		if cerr != nil {
			continue
		}
		if _, cerr := resolveContainedLeaf(matchedRoot, leafOld); cerr != nil {
			continue
		}
		if _, rerr := imp.reconcileInterruptedBackupWithScanner(ctx, backupScanner, leafOld, row.ID, matchedRoot, pendingActions); rerr != nil {
			return rerr
		}
		dir := filepath.Clean(filepath.Dir(leafOld))
		stem := strings.TrimSuffix(filepath.Base(leafOld), filepath.Ext(leafOld))
		if stem != "" {
			stemsByDir[dir] = append(stemsByDir[dir], stem)
		}
	}

	dirs := make([]string, 0, len(stemsByDir))
	for dir := range stemsByDir {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		entries, rerr := os.ReadDir(dir)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("read directory %q for sidecar backups: %w", dir, rerr)
		}
		stems := stemsByDir[dir]
		reconcile := func(backupPath, origName string) error {
			if origName == "" || IsVideoFile(origName) {
				return nil
			}
			for _, stem := range stems {
				if !hasStemPrefix(origName, stem) {
					continue
				}
				backup, err := resolveContainedLeaf(seriesDir, backupPath)
				if err != nil {
					return err
				}
				if _, err := resolveContainedLeaf(matchedRoot, backup); err != nil {
					return err
				}
				original, err := resolveContainedLeaf(seriesDir, filepath.Join(dir, origName))
				if err != nil {
					return err
				}
				if _, err := resolveContainedLeaf(matchedRoot, original); err != nil {
					return err
				}
				return imp.reconcileInterruptedSidecarBackupPath(ctx, backup, original, matchedRoot, pendingActions)
			}
			return nil
		}
		for _, entry := range entries {
			name := entry.Name()
			var origName string
			switch {
			case strings.HasSuffix(name, BackupFileSuffix):
				origName = strings.TrimSuffix(name, BackupFileSuffix)
				if tagPos := strings.LastIndex(origName, backupRowTagPrefix); tagPos > 0 {
					if _, ok := parsePositiveRowID(origName[tagPos+len(backupRowTagPrefix):]); ok {
						continue
					}
				}
			default:
				continue
			}
			// Old truncated names end in a digest rather than the sidecar extension.
			// Only a retry that knows the original name can reconcile those backups.
			if ext := filepath.Ext(origName); len(ext) == 17 {
				if _, err := strconv.ParseUint(ext[1:], 16, 64); err == nil {
					continue
				}
			}
			if err := reconcile(filepath.Join(dir, name), origName); err != nil {
				return err
			}
		}
		longDir := filepath.Join(dir, longSidecarBackupDir)
		longEntries, err := readLongSidecarBackups(longDir)
		if err != nil {
			return err
		}
		for _, entry := range longEntries {
			backupPath := filepath.Join(longDir, entry.Name())
			if backupPath == sidecarBackupPath(filepath.Join(dir, entry.Name())) {
				if err := reconcile(backupPath, entry.Name()); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (imp *Importer) reconcileInterruptedSidecarBackup(
	ctx context.Context,
	sidecarDest string,
	matchedRoot string,
	pendingActions []pendingCleanupAction,
) error {
	backupPath := sidecarBackupPath(sidecarDest)
	paths := []string{backupPath}
	if legacy := backupPathForDest(sidecarDest); legacy != backupPath {
		if info, err := os.Lstat(filepath.Dir(backupPath)); err == nil && !info.IsDir() {
			return fmt.Errorf("sidecar backup path %q is not a directory", filepath.Dir(backupPath))
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		paths = append(paths, legacy)
	}
	for _, backupPath := range paths {
		if err := imp.reconcileInterruptedSidecarBackupPath(ctx, backupPath, sidecarDest, matchedRoot, pendingActions); err != nil {
			return err
		}
	}
	return nil
}

func (imp *Importer) reconcileInterruptedSidecarBackupPath(
	ctx context.Context,
	backupPath string,
	sidecarDest string,
	matchedRoot string,
	pendingActions []pendingCleanupAction,
) error {
	binfo, berr := os.Lstat(backupPath)
	if errors.Is(berr, os.ErrNotExist) {
		return nil
	}
	if berr != nil {
		return fmt.Errorf("lstat sidecar backup %q: %w", backupPath, berr)
	}
	if binfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing symlink sidecar backup %q", ErrPathTraversal, backupPath)
	}
	if !binfo.Mode().IsRegular() {
		return fmt.Errorf("sidecar backup %q is not a regular file (mode %s)", backupPath, binfo.Mode())
	}

	if hasPendingReplacedActionForPath(pendingActions, backupPath) {
		// Tracked by pendingCleanupKindReplaced: defer disposal to executePendingCleanupAction
		// so KeepIdentity is verified via verifyRetainedCopy before deleting or recycling.
		return nil
	}

	renameFn := imp.cfg.TransferHooks.renameFn()
	destInfo, derr := os.Lstat(sidecarDest)
	if errors.Is(derr, os.ErrNotExist) {
		if err := renameFn(backupPath, sidecarDest); err != nil {
			return fmt.Errorf("restore interrupted sidecar backup %q -> %q: %w", backupPath, sidecarDest, err)
		}
		return nil
	}
	if derr != nil {
		return fmt.Errorf("lstat sidecar destination %q during backup reconciliation: %w", sidecarDest, derr)
	}
	if destInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing symlink sidecar destination %q during backup reconciliation", ErrPathTraversal, sidecarDest)
	}
	if !destInfo.Mode().IsRegular() {
		return fmt.Errorf("sidecar destination %q is not a regular file during backup reconciliation (mode %s)", sidecarDest, destInfo.Mode())
	}

	if _, rerr := imp.disposeBackedUpFile(ctx, backupPath, sidecarDest, matchedRoot); rerr != nil {
		return rerr
	}
	return nil
}

func buildCommittedEpisodeCleanPaths(seriesDir, matchedRoot string, existingByID map[int64]sqlc.EpisodeFile) map[string]struct{} {
	committedCleanPaths := make(map[string]struct{}, len(existingByID))
	for _, row := range existingByID {
		rowPath := storedRowPath(row.Path, row.RelativePath, seriesDir)
		if rowPath == "" {
			continue
		}
		leafPath, cerr := resolveContainedLeaf(seriesDir, rowPath)
		if cerr != nil {
			continue
		}
		if _, cerr := resolveContainedLeaf(matchedRoot, leafPath); cerr != nil {
			continue
		}
		committedCleanPaths[filepath.Clean(leafPath)] = struct{}{}
	}
	return committedCleanPaths
}

func matchManualPendingActionsForCandidate(
	ctx context.Context,
	manualPending []pendingCleanupAction,
	candidatePath string,
	committedCleanPaths map[string]struct{},
) []pendingCleanupAction {
	if len(committedCleanPaths) == 0 {
		return nil
	}
	candClean := filepath.Clean(candidatePath)
	candInfo, lerr := os.Lstat(candClean)
	if lerr != nil {
		return nil
	}

	var matched []pendingCleanupAction
	for _, act := range manualPending {
		if strings.TrimSpace(act.SourcePath) == "" || filepath.Clean(act.SourcePath) != candClean {
			continue
		}
		if act.SourceIdentity == nil {
			continue
		}
		srcMatched, merr := act.SourceIdentity.matchesFile(ctx, candClean, candInfo)
		if merr != nil || !srcMatched {
			continue
		}
		if strings.TrimSpace(act.KeepPath) == "" {
			continue
		}
		if !act.IsSidecar && !isCommittedLibraryPath(act.KeepPath, committedCleanPaths) {
			continue
		}
		matched = append(matched, act)
	}
	return matched
}

func matchAbsentManualPendingActions(
	ctx context.Context,
	manualPending []pendingCleanupAction,
	downloadClientID int64,
	resolvedSource string,
	seriesDir string,
	matchedRoot string,
	committedCleanPaths map[string]struct{},
	excludeActionIDs map[string]struct{},
) ([]pendingCleanupAction, map[int64]struct{}, error) {
	if len(manualPending) == 0 {
		return nil, nil, nil
	}
	srcClean := filepath.Clean(resolvedSource)
	var matchedActions []pendingCleanupAction
	epIDSet := make(map[int64]struct{})
	for _, act := range manualPending {
		if _, excluded := excludeActionIDs[act.ID]; excluded {
			continue
		}
		if !act.matchesDownload("", downloadClientID) {
			continue
		}
		if act.Kind != pendingCleanupKindSource && act.Kind != pendingCleanupKindReplaced {
			continue
		}
		if strings.TrimSpace(act.SourcePath) == "" {
			continue
		}
		actSrcClean := filepath.Clean(act.SourcePath)
		if actSrcClean != srcClean && !isWithinDir(srcClean, actSrcClean) {
			continue
		}
		// Only treat the member as absent when its original source video no longer exists on disk.
		if _, lerr := os.Lstat(actSrcClean); !errors.Is(lerr, os.ErrNotExist) {
			continue
		}
		if act.IsSidecar && len(committedCleanPaths) == 0 {
			return nil, nil, fmt.Errorf("reconcile manual episode cleanup for %q: no committed episode files", act.Path)
		}
		if _, _, err := verifyRetainedCopy(ctx, act, "reconcile manual episode cleanup for", act.Path, seriesDir, matchedRoot, committedCleanPaths); err != nil {
			return nil, nil, err
		}
		matchedActions = append(matchedActions, act)
		for _, epID := range act.EpisodeIDs {
			epIDSet[epID] = struct{}{}
		}
	}
	return matchedActions, epIDSet, nil
}

func (imp *Importer) tryReconcileManualEpisodeCleanupOnEmptySource(
	ctx context.Context,
	seriesID int64,
	downloadClientID int64,
	resolvedSource string,
	seriesDir string,
	matchedRoot string,
	allowedDirs []string,
	dbEpisodesByID map[int64]domain.Episode,
	existingByID map[int64]sqlc.EpisodeFile,
	existingRows []sqlc.EpisodeFile,
	mode TransferMode,
	skippedSamples []SkippedImportFile,
) (*ImportEpisodeResult, error, bool) {
	allPending, perr := imp.loadPendingCleanup(ctx, seriesPendingCleanupKey(seriesID))
	if perr != nil {
		return &ImportEpisodeResult{SkippedFiles: skippedSamples}, perr, true
	}
	committedCleanPaths := buildCommittedEpisodeCleanPaths(seriesDir, matchedRoot, existingByID)
	matchedActions, epIDSet, retainedErr := matchAbsentManualPendingActions(
		ctx,
		allPending,
		downloadClientID,
		resolvedSource,
		seriesDir,
		matchedRoot,
		committedCleanPaths,
		nil,
	)
	if err := errors.Join(ctx.Err(), retainedErr); err != nil {
		return &ImportEpisodeResult{SkippedFiles: skippedSamples}, err, true
	}
	if len(matchedActions) == 0 {
		return nil, nil, false
	}

	if rerr := imp.reconcileSeriesRecoveryBackups(ctx, existingRows, seriesDir, matchedRoot, allPending); rerr != nil {
		return &ImportEpisodeResult{SkippedFiles: skippedSamples}, rerr, true
	}
	matchedEps := episodesFromIDSet(epIDSet, dbEpisodesByID)
	resolvedFiles, resolveErr := resolveExistingEpisodeFiles(matchedEps, dbEpisodesByID, existingByID, mode)
	if resolveErr != nil {
		return &ImportEpisodeResult{SkippedFiles: skippedSamples}, resolveErr, true
	}
	_, cleanupErr := imp.executeEpisodePendingActionsWithCommitted(ctx, seriesID, seriesDir, matchedRoot, allowedDirs, committedCleanPaths, matchedActions)
	return &ImportEpisodeResult{
		ImportedFiles:   resolvedFiles,
		SkippedFiles:    skippedSamples,
		AlreadyImported: true,
	}, cleanupErr, true
}

func (imp *Importer) executeEpisodePendingActions(
	ctx context.Context,
	seriesID int64,
	seriesDir string,
	matchedRoot string,
	allowedDirs []string,
	existingByID map[int64]sqlc.EpisodeFile,
	actions []pendingCleanupAction,
) ([]string, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	committedCleanPaths := buildCommittedEpisodeCleanPaths(seriesDir, matchedRoot, existingByID)
	return imp.executeEpisodePendingActionsWithCommitted(ctx, seriesID, seriesDir, matchedRoot, allowedDirs, committedCleanPaths, actions)
}

func (imp *Importer) executeEpisodePendingActionsWithCommitted(
	ctx context.Context,
	seriesID int64,
	seriesDir string,
	matchedRoot string,
	allowedDirs []string,
	committedCleanPaths map[string]struct{},
	actions []pendingCleanupAction,
) ([]string, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	retireIDs := make(map[string]struct{}, len(actions))
	var cleanedSourcePaths []string
	var errs []error
	proofs := make(videoProofs)
	for _, act := range actions {
		retire, _, _, aerr := imp.executePendingCleanupActionWithProofs(ctx, proofs, act, seriesDir, matchedRoot, allowedDirs, committedCleanPaths)
		if aerr != nil {
			errs = append(errs, aerr)
		}
		if retire {
			retireIDs[act.ID] = struct{}{}
			if act.Kind == pendingCleanupKindSource && aerr == nil {
				cleanedSourcePaths = append(cleanedSourcePaths, act.Path)
			}
		}
	}
	if len(retireIDs) > 0 {
		if uerr := imp.updatePendingCleanup(ctx, seriesPendingCleanupKey(seriesID), retireIDs, nil, imp.cfg.Clock().UTC()); uerr != nil {
			errs = append(errs, uerr)
		}
	}
	return cleanedSourcePaths, errors.Join(errs...)
}

func (imp *Importer) reconcilePendingEpisodeCleanup(
	ctx context.Context,
	seriesID int64,
	downloadID string,
	downloadClientID int64,
	matchedEpisodes []domain.Episode,
	candidatePath string,
	seriesDir string,
	matchedRoot string,
	allowedDirs []string,
	existingByID map[int64]sqlc.EpisodeFile,
) ([]string, error) {
	pendingActions, err := imp.loadPendingCleanup(ctx, seriesPendingCleanupKey(seriesID))
	if err != nil {
		return nil, err
	}
	if len(pendingActions) == 0 {
		return nil, nil
	}

	epIDSet := make(map[int64]struct{}, len(matchedEpisodes))
	for _, ep := range matchedEpisodes {
		epIDSet[ep.ID] = struct{}{}
	}

	var toRun []pendingCleanupAction
	for _, act := range pendingActions {
		if !act.matchesDownload(downloadID, downloadClientID) {
			continue
		}
		if !actionMatchesEpisodes(act, epIDSet, candidatePath) {
			continue
		}
		toRun = append(toRun, act)
	}
	return imp.executeEpisodePendingActions(ctx, seriesID, seriesDir, matchedRoot, allowedDirs, existingByID, toRun)
}

func collectSidecarPool(
	resolvedSource string,
	allowedBaseDir string,
	nonVideoFiles []string,
	extraExts []string,
) ([]string, map[string]struct{}) {
	allowedExts := make(map[string]struct{}, len(defaultSubtitleExtensions)+len(extraExts))
	for ext := range defaultSubtitleExtensions {
		allowedExts[ext] = struct{}{}
	}
	for _, ext := range extraExts {
		norm := strings.ToLower(strings.TrimSpace(ext))
		if norm == "" {
			continue
		}
		if !strings.HasPrefix(norm, ".") {
			norm = "." + norm
		}
		allowedExts[norm] = struct{}{}
	}

	seen := make(map[string]struct{})
	var pool []string
	add := func(p string) {
		cleaned := filepath.Clean(p)
		if _, ok := allowedExts[strings.ToLower(filepath.Ext(cleaned))]; !ok {
			return
		}
		if _, dup := seen[cleaned]; dup {
			return
		}
		seen[cleaned] = struct{}{}
		pool = append(pool, cleaned)
	}

	for _, f := range nonVideoFiles {
		add(f)
	}

	// If SourcePath was a single video file, also check its directory for stem-matched sidecars.
	info, err := os.Stat(resolvedSource)
	if err == nil && !info.IsDir() {
		parentDir := filepath.Dir(resolvedSource)
		vidStem := strings.TrimSuffix(filepath.Base(resolvedSource), filepath.Ext(resolvedSource))
		if entries, rerr := os.ReadDir(parentDir); rerr == nil {
			for _, e := range entries {
				if e.IsDir() || HasPartialMarker(e.Name()) || strings.HasSuffix(e.Name(), TempFileSuffix) || strings.HasSuffix(e.Name(), BackupFileSuffix) {
					continue
				}
				candidate := filepath.Join(parentDir, e.Name())
				resolvedCand, cerr := EnsureContained(allowedBaseDir, candidate)
				if cerr != nil {
					continue
				}
				if hasStemPrefix(filepath.Base(resolvedCand), vidStem) {
					add(resolvedCand)
				}
			}
		}
	}

	sort.Strings(pool)
	return pool, allowedExts
}

// TrimCaseFoldStemPrefix matches srcStem as a case-folded prefix of sidecarStem (either an exact
// match or immediately followed by '.') using rune-by-rune Unicode simple case folding, and returns
// the trailing suffix sliced at the exact byte offset in sidecarStem.
func TrimCaseFoldStemPrefix(sidecarStem, srcStem string) (string, bool) {
	if srcStem == "" {
		return "", false
	}
	si := 0
	for _, sr := range srcStem {
		if si >= len(sidecarStem) {
			return "", false
		}
		cr, size := utf8.DecodeRuneInString(sidecarStem[si:])
		if !equalFoldRune(cr, sr) {
			return "", false
		}
		si += size
	}
	if si == len(sidecarStem) {
		return "", true
	}
	if sidecarStem[si] == '.' {
		return sidecarStem[si:], true
	}
	return "", false
}

func equalFoldRune(a, b rune) bool {
	if a == b {
		return true
	}
	if a < b {
		a, b = b, a
	}
	if a < utf8.RuneSelf {
		return 'A' <= b && b <= 'Z' && a == b+'a'-'A'
	}
	for r := unicode.SimpleFold(b); r != b; r = unicode.SimpleFold(r) {
		if r == a {
			return true
		}
	}
	return false
}

func hasStemPrefix(fileName, vidStem string) bool {
	ext := filepath.Ext(fileName)
	base := strings.TrimSuffix(fileName, ext)
	_, ok := TrimCaseFoldStemPrefix(base, vidStem)
	return ok
}

func (imp *Importer) transferMatchedSidecars(
	ctx context.Context,
	seriesID int64,
	retireIDs map[string]struct{},
	videoSrcPath string,
	videoSrcID *fileIdentity,
	proofs videoProofs,
	blockedSidecars map[string]error,
	video episodeVideoBinding,
	seriesDir string,
	matchedRoot string,
	allowedDirs []string,
	downloadID string,
	downloadClientID int64,
	matchedEpIDs []int64,
	matchedEpisodes []domain.Episode,
	sidecarPool []string,
	allowedExts map[string]struct{},
	claimed map[string]bool,
	videoMode TransferMode,
	isSingleVideo bool,
	pendingActions []pendingCleanupAction,
) ([]string, error) {
	if len(sidecarPool) == 0 {
		return nil, nil
	}

	srcStem := strings.TrimSuffix(filepath.Base(videoSrcPath), filepath.Ext(videoSrcPath))
	srcDir := filepath.Clean(filepath.Dir(videoSrcPath))
	destBase := strings.TrimSuffix(video.Destination, filepath.Ext(video.Destination))

	var transferred []string
	var cleanupErrs []error
	for _, sidecarSrc := range sidecarPool {
		if claimed[sidecarSrc] {
			continue
		}
		ext := filepath.Ext(sidecarSrc)
		if _, ok := allowedExts[strings.ToLower(ext)]; !ok {
			continue
		}

		sidecarName := filepath.Base(sidecarSrc)
		sidecarStem := strings.TrimSuffix(sidecarName, ext)
		sameDir := filepath.Clean(filepath.Dir(sidecarSrc)) == srcDir

		suffix := ""
		matched := false
		if sameDir {
			if trimmedSuffix, ok := TrimCaseFoldStemPrefix(sidecarStem, srcStem); ok {
				matched = true
				suffix = trimmedSuffix
			}
		}
		if !matched {
			if parsedSidecar := parser.ParseEpisodePath(sidecarSrc); parsedSidecar != nil && hasParsedEpisodeTarget(parsedSidecar) {
				if sameEpisodeNumberSet(parsedSidecar, matchedEpisodes) {
					matched = true
					suffix = extractLanguageTagSuffix(sidecarStem)
				}
			} else if isSingleVideo && sameDir && !HasSampleName(sidecarSrc) {
				matched = true
				suffix = extractLanguageTagSuffix(sidecarStem)
			}
		}

		if !matched {
			continue
		}

		rawSidecarDest := destBase + suffix + ext
		if hasDotDotSegment(rawSidecarDest) {
			return transferred, errors.Join(append(cleanupErrs, fmt.Errorf("%w: invalid sidecar destination %q", ErrPathTraversal, rawSidecarDest))...)
		}
		sidecarDest, err := ensureContainedNonSymlinkLeaf(seriesDir, rawSidecarDest)
		if err != nil {
			return transferred, errors.Join(append(cleanupErrs, err)...)
		}
		if _, err := ensureContainedNonSymlinkLeaf(matchedRoot, sidecarDest); err != nil {
			return transferred, errors.Join(append(cleanupErrs, err)...)
		}

		if err := blockedSidecarPath(blockedSidecars, sidecarDest); err != nil {
			cleanupErrs = append(cleanupErrs, err)
			continue
		}

		// Reconcile any leftover backup from a prior interrupted subtitle replacement
		// before inspecting sidecarDest or staging a new replacement.
		if rerr := imp.reconcileInterruptedSidecarBackup(ctx, sidecarDest, matchedRoot, pendingActions); rerr != nil {
			return transferred, errors.Join(append(cleanupErrs, rerr)...)
		}

		sameSidecar, err := SameFile(sidecarSrc, sidecarDest)
		if err != nil {
			return transferred, errors.Join(append(cleanupErrs, err)...)
		}
		if sameSidecar {
			claimed[sidecarSrc] = true
			transferred = append(transferred, sidecarDest)
			continue
		}

		preSidecarSrcID, srcIDErr := captureFileIdentity(ctx, sidecarSrc)
		if srcIDErr != nil {
			return transferred, errors.Join(append(cleanupErrs, fmt.Errorf("inspect sidecar source %q: %w", sidecarSrc, srcIDErr))...)
		}

		oldSidecarID, lerr := captureFileIdentity(ctx, sidecarDest)
		destExists := lerr == nil
		if !destExists && !errors.Is(lerr, os.ErrNotExist) {
			return transferred, errors.Join(append(cleanupErrs, fmt.Errorf("inspect sidecar destination %q: %w", sidecarDest, lerr))...)
		}

		sidecarMode := videoMode
		if sidecarMode == "" {
			sidecarMode = TransferModeCopy
		}

		var actions []pendingCleanupAction
		var sidecarDestID fileIdentity
		var stagedSidecar string
		if destExists {
			stagedSidecar = tempPathForDest(sidecarDest)
			stageMode := sidecarMode
			if stageMode == TransferModeMove {
				stageMode = TransferModeCopy
			}
			if _, err := TransferFile(ctx, sidecarSrc, stagedSidecar, stageMode, imp.cfg.TransferHooks); err != nil {
				return transferred, errors.Join(append(cleanupErrs, fmt.Errorf("stage sidecar %q: %w", sidecarSrc, err))...)
			}
			sidecarDestID, err = captureFileIdentity(ctx, stagedSidecar)
			if err != nil {
				_ = os.Remove(stagedSidecar)
				return transferred, errors.Join(append(cleanupErrs, fmt.Errorf("inspect staged sidecar %q: %w", stagedSidecar, err))...)
			}
			if sidecarDestID.ContentHash != preSidecarSrcID.ContentHash {
				_ = os.Remove(stagedSidecar)
				return transferred, errors.Join(append(cleanupErrs, fmt.Errorf("staged sidecar %q differs from source", stagedSidecar))...)
			}
			actions = append(actions, newPendingCleanupAction(pendingCleanupKindReplaced, downloadID, downloadClientID, matchedEpIDs, sidecarBackupPath(sidecarDest), sidecarDest, oldSidecarID))
			if sidecarMode == TransferModeMove {
				actions = append(actions, newPendingCleanupAction(pendingCleanupKindSource, downloadID, downloadClientID, matchedEpIDs, sidecarSrc, sidecarDest, preSidecarSrcID))
			}
		} else {
			res, err := TransferFile(ctx, sidecarSrc, sidecarDest, sidecarMode, imp.cfg.TransferHooks)
			if err != nil {
				return transferred, errors.Join(append(cleanupErrs, fmt.Errorf("transfer sidecar %q: %w", sidecarSrc, err))...)
			}
			if sidecarMode == TransferModeMove && res.FallbackCopied {
				sidecarDestID, err = captureFileIdentity(ctx, sidecarDest)
				if err != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("inspect transferred sidecar destination %q: %w", sidecarDest, err))
				} else if sidecarDestID.ContentHash != preSidecarSrcID.ContentHash {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("transferred sidecar %q differs from source", sidecarDest))
				} else {
					actions = append(actions, newPendingCleanupAction(pendingCleanupKindSource, downloadID, downloadClientID, matchedEpIDs, sidecarSrc, sidecarDest, preSidecarSrcID))
				}
			}
		}

		for i := range actions {
			actions[i].IsSidecar = true
			actions[i].KeepIdentity = &sidecarDestID
			actions[i].SourcePath = filepath.Clean(videoSrcPath)
			actions[i].SourceIdentity = videoSrcID
			actions[i].BoundVideo = &video
			if destExists {
				actions[i].SidecarStagePath = sidecarStagePath(sidecarDest)
			}
		}
		key := seriesPendingCleanupKey(seriesID)
		if err := imp.updatePendingCleanup(ctx, key, nil, actions, imp.cfg.Clock().UTC()); err != nil {
			return transferred, errors.Join(append(cleanupErrs, err)...)
		}
		if destExists {
			if err := proofs.verify(ctx, imp.store, seriesDir, &video); err != nil {
				return transferred, errors.Join(append(cleanupErrs, err)...)
			}
			stage := actions[0].SidecarStagePath
			if err := moveVerifiedSidecarFileNoReplace(ctx, stagedSidecar, stage, sidecarDestID, imp.cfg.TransferHooks); err != nil {
				_, restoreErr := imp.reconcileSidecarPromotion(ctx, proofs, key, seriesDir, matchedRoot, actions[0], actions, false)
				stageErr := fmt.Errorf("preserve staged subtitle %q: %w", stagedSidecar, err)
				return transferred, errors.Join(append(cleanupErrs, stageErr, restoreErr)...)
			}
			if err := stageSidecarBackup(ctx, sidecarDest, actions[0].Path, oldSidecarID, imp.cfg.TransferHooks); err != nil {
				return transferred, errors.Join(append(cleanupErrs, err)...)
			}
			promoted, err := imp.reconcileSidecarPromotion(ctx, proofs, key, seriesDir, matchedRoot, actions[0], actions, true)
			if err != nil {
				_, restoreErr := imp.reconcileSidecarPromotion(ctx, proofs, key, seriesDir, matchedRoot, actions[0], actions, false)
				return transferred, errors.Join(append(cleanupErrs, err, restoreErr)...)
			}
			if !promoted {
				return transferred, errors.Join(append(cleanupErrs, fmt.Errorf("staged subtitle unavailable; preserved original subtitle %q", sidecarDest))...)
			}
			for i := range actions {
				actions[i].SidecarStagePath = ""
			}
		}
		for _, action := range actions {
			retire, _, _, err := imp.executePendingCleanupActionWithProofs(ctx, proofs, action, seriesDir, matchedRoot, allowedDirs, nil)
			if err != nil {
				cleanupErrs = append(cleanupErrs, err)
			}
			if retire {
				retireIDs[action.ID] = struct{}{}
			}
		}

		claimed[sidecarSrc] = true
		transferred = append(transferred, sidecarDest)
	}

	return transferred, errors.Join(cleanupErrs...)
}

func blockedSidecarPath(blocked map[string]error, dest string) error {
	for _, path := range []string{dest, sidecarStagePath(dest), sidecarBackupPath(dest)} {
		if err := blocked[filepath.Clean(path)]; err != nil {
			return fmt.Errorf("subtitle %q is held by an unresolved replacement: %w", dest, err)
		}
	}
	return nil
}

func stageSidecarBackup(ctx context.Context, dest, backup string, identity fileIdentity, hooks TransferHooks) error {
	if dir := filepath.Dir(backup); dir != filepath.Dir(dest) {
		if err := os.Mkdir(dir, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create sidecar backup directory %q: %w", dir, err)
		}
		if info, err := os.Lstat(dir); err != nil {
			return err
		} else if !info.IsDir() {
			return fmt.Errorf("sidecar backup path %q is not a directory", dir)
		}
	}
	if err := moveVerifiedSidecarFileNoReplace(ctx, dest, backup, identity, hooks); err != nil {
		return fmt.Errorf("backup existing sidecar %q: %w", dest, err)
	}
	return nil
}

func sameEpisodeNumberSet(parsed *domain.ParsedEpisodeInfo, matched []domain.Episode) bool {
	if parsed == nil || len(matched) == 0 {
		return false
	}
	if strings.TrimSpace(parsed.AirDate) != "" {
		return matched[0].AirDate == strings.TrimSpace(parsed.AirDate)
	}
	if len(parsed.EpisodeNumbers) > 0 {
		if len(parsed.EpisodeNumbers) != len(matched) {
			return false
		}
		epSet := make(map[int]struct{}, len(parsed.EpisodeNumbers))
		for _, n := range parsed.EpisodeNumbers {
			epSet[n] = struct{}{}
		}
		for _, ep := range matched {
			if ep.SeasonNumber != parsed.SeasonNumber {
				return false
			}
			if _, ok := epSet[ep.EpisodeNumber]; !ok {
				return false
			}
		}
		return true
	}
	if len(parsed.AbsoluteEpisodeNumbers) > 0 {
		if len(parsed.AbsoluteEpisodeNumbers) != len(matched) {
			return false
		}
		absSet := make(map[int]struct{}, len(parsed.AbsoluteEpisodeNumbers))
		for _, n := range parsed.AbsoluteEpisodeNumbers {
			absSet[n] = struct{}{}
		}
		for _, ep := range matched {
			if ep.AbsoluteEpisodeNumber == nil {
				return false
			}
			if _, ok := absSet[*ep.AbsoluteEpisodeNumber]; !ok {
				return false
			}
		}
		return true
	}
	return false
}

func extractLanguageTagSuffix(stem string) string {
	parts := strings.Split(stem, ".")
	if len(parts) < 2 {
		return ""
	}
	var suffixParts []string
	for i := len(parts) - 1; i >= 1; i-- {
		tok := strings.ToLower(parts[i])
		if isSubtitleTagToken(tok) {
			suffixParts = append([]string{parts[i]}, suffixParts...)
			continue
		}
		break
	}
	if len(suffixParts) == 0 {
		return ""
	}
	return "." + strings.Join(suffixParts, ".")
}

func isSubtitleTagToken(tok string) bool {
	switch tok {
	case "en", "eng", "english", "es", "spa", "fr", "fre", "fra", "de", "ger", "deu",
		"it", "ita", "ja", "jpn", "ko", "kor", "zh", "chi", "zho", "pt", "por", "ru", "rus",
		"nl", "dut", "nld", "sv", "swe", "no", "nor", "da", "dan", "fi", "fin", "pl", "pol",
		"forced", "sdh", "cc", "hi", "default":
		return true
	default:
		return false
	}
}

func resolveEpisodeDestination(matchedRoot, seriesDir, rawPath string) (string, error) {
	if strings.TrimSpace(rawPath) == "" || hasDotDotSegment(rawPath) {
		return "", fmt.Errorf("%w: invalid organized episode destination path %q", ErrPathTraversal, rawPath)
	}
	path, err := ensureContainedNonSymlinkLeaf(matchedRoot, rawPath)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(seriesDir); err == nil {
		return ensureContainedNonSymlinkLeaf(seriesDir, path)
	}
	return path, nil
}

func matchingEpisodeDestination(src, dest string, episodes []domain.Episode, byID map[int64]sqlc.EpisodeFile) (sqlc.EpisodeFile, bool, error) {
	sameInode, err := SameFile(src, dest)
	if err != nil || !sameInode {
		return sqlc.EpisodeFile{}, sameInode, err
	}
	if row, found := findEpisodeFileByPath(byID, dest); found && allEpisodesLinkedTo(episodes, row.ID) {
		return row, true, nil
	}
	return sqlc.EpisodeFile{}, true, nil
}

func findEpisodeFileByPath(byID map[int64]sqlc.EpisodeFile, targetPath string) (sqlc.EpisodeFile, bool) {
	cleaned := filepath.Clean(targetPath)
	for _, row := range byID {
		if filepath.Clean(row.Path) == cleaned {
			return row, true
		}
	}
	return sqlc.EpisodeFile{}, false
}

func allEpisodesInIDSet(episodes []domain.Episode, idSet map[int64]struct{}) bool {
	if len(episodes) == 0 {
		return false
	}
	for _, ep := range episodes {
		if _, ok := idSet[ep.ID]; !ok {
			return false
		}
	}
	return true
}

func episodesFromIDSet(idSet map[int64]struct{}, dbEpisodesByID map[int64]domain.Episode) []domain.Episode {
	if len(idSet) == 0 {
		return nil
	}
	out := make([]domain.Episode, 0, len(idSet))
	for epID := range idSet {
		if ep, ok := dbEpisodesByID[epID]; ok {
			out = append(out, ep)
		}
	}
	sortMatchedEpisodes(out)
	return out
}

func allEpisodesLinkedTo(episodes []domain.Episode, episodeFileID int64) bool {
	for _, ep := range episodes {
		if ep.EpisodeFileID == nil || *ep.EpisodeFileID != episodeFileID {
			return false
		}
	}
	return true
}

func findEpisodeRowAtPath(rows []sqlc.EpisodeFile, seriesDir, targetPath string) (sqlc.EpisodeFile, bool) {
	cleaned := filepath.Clean(targetPath)
	for _, r := range rows {
		rowPath, err := storedRowPathChecked(r.Path, r.RelativePath, seriesDir)
		if err != nil || rowPath == "" {
			continue
		}
		if filepath.Clean(rowPath) == cleaned {
			return r, true
		}
		if resolved, err := resolvePathParentKeepingLeaf(rowPath); err == nil && filepath.Clean(resolved) == cleaned {
			return r, true
		}
	}
	return sqlc.EpisodeFile{}, false
}

func parseDownloadEpisodeCandidates(req ImportEpisodeRequest) []*parser.EpisodeParseResult {
	var candidates []*parser.EpisodeParseResult
	if title := strings.TrimSpace(req.SceneName); title != "" {
		candidates = append(candidates, parser.ParseEpisodeTitleDetailed(title))
	}
	if path := strings.TrimSpace(req.SourcePath); path != "" {
		candidates = append(candidates, parser.ParseEpisodePathDetailed(path))
	}
	return candidates
}

// For packs or unparsed folders, move-mode recovery uses the episodes actually recorded in history.
func matchExplicitDownloadEpisodes(series domain.Series, episodes []domain.Episode, candidates []*parser.EpisodeParseResult) []domain.Episode {
	for _, res := range candidates {
		if res == nil || res.Episode == nil || res.Episode.FullSeason {
			continue
		}
		parsed := res.Episode
		if hasParsedEpisodeTarget(parsed) {
			if matched := matchEpisodes(series, episodes, parsed, decision.PreferSceneNumbering); len(matched) > 0 {
				return matched
			}
		}
	}
	return nil
}

// expectedEpisodesForDownload returns the full set of episodes expected for a non-move
// download retry where source files are not removed by the importer.
func expectedEpisodesForDownload(series domain.Series, episodes []domain.Episode, req ImportEpisodeRequest) []domain.Episode {
	candidates := parseDownloadEpisodeCandidates(req)
	if explicit := matchExplicitDownloadEpisodes(series, episodes, candidates); len(explicit) > 0 {
		return explicit
	}
	for _, res := range candidates {
		if res == nil || res.Episode == nil || !res.Episode.FullSeason {
			continue
		}
		if matched := decision.MatchParsedEpisodes(series, episodes, res.Episode, res.SeasonNumbers); len(matched) > 0 {
			sortMatchedEpisodes(matched)
			return matched
		}
	}
	if len(req.Episodes) > 0 {
		return episodes
	}
	return nil
}

func resolveExistingEpisodeFiles(
	matchedEpisodes []domain.Episode,
	dbEpisodesByID map[int64]domain.Episode,
	existingByID map[int64]sqlc.EpisodeFile,
	mode TransferMode,
) ([]ImportedEpisodeFile, error) {
	var fileOrder []int64
	epsByFile := make(map[int64][]domain.Episode)
	for _, ep := range matchedEpisodes {
		cur := ep
		if dbEp, ok := dbEpisodesByID[ep.ID]; ok {
			cur.EpisodeFileID = dbEp.EpisodeFileID
		}
		if cur.EpisodeFileID == nil || *cur.EpisodeFileID <= 0 {
			continue
		}
		fid := *cur.EpisodeFileID
		if _, ok := existingByID[fid]; !ok {
			continue
		}
		if _, seen := epsByFile[fid]; !seen {
			fileOrder = append(fileOrder, fid)
		}
		epsByFile[fid] = append(epsByFile[fid], cur)
	}

	out := make([]ImportedEpisodeFile, 0, len(fileOrder))
	for _, fid := range fileOrder {
		row := existingByID[fid]
		efDomain, err := episodeFileFromSQLC(row)
		if err != nil {
			return out, fmt.Errorf("decode existing episode file %d: %w", fid, err)
		}
		out = append(out, ImportedEpisodeFile{
			EpisodeFile:     efDomain,
			Episodes:        epsByFile[fid],
			DestinationPath: efDomain.Path,
			TransferUsed:    mode,
			AlreadyImported: true,
		})
	}
	return out, nil
}

func existingFilesForEpisodes(
	matchedEpisodes []domain.Episode,
	dbEpisodesByID map[int64]domain.Episode,
	existingByID map[int64]sqlc.EpisodeFile,
) ([]domain.EpisodeFile, error) {
	seen := make(map[int64]struct{})
	var files []domain.EpisodeFile
	for _, ep := range matchedEpisodes {
		fidPtr := ep.EpisodeFileID
		if dbEp, ok := dbEpisodesByID[ep.ID]; ok {
			fidPtr = dbEp.EpisodeFileID
		}
		if fidPtr == nil || *fidPtr <= 0 {
			continue
		}
		fid := *fidPtr
		if _, dup := seen[fid]; dup {
			continue
		}
		row, ok := existingByID[fid]
		if !ok {
			continue
		}
		ef, err := episodeFileFromSQLC(row)
		if err != nil {
			return nil, fmt.Errorf("decode existing episode file %d: %w", fid, err)
		}
		seen[fid] = struct{}{}
		files = append(files, ef)
	}
	return files, nil
}
