package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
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
	Episodes        []domain.Episode
	EpisodeFile     domain.EpisodeFile
	CustomFormats   []domain.CustomFormat
	ExistingFiles   []domain.EpisodeFile
	Parsed          *domain.ParsedEpisodeInfo
	AlreadyImported bool
}

// ImportEpisodeRequest describes a completed TV download (single episode, multi-episode, or season pack).
type ImportEpisodeRequest struct {
	Series              domain.Series
	Episodes            []domain.Episode
	SourcePath          string
	DownloadClientHost  string
	DownloadID          string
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
	ValidateCandidates  func(candidates []EpisodeCandidateAssessment) error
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
		for _, h := range historyRows {
			if h.EventType == string(domain.HistoryEventImported) && h.SeriesID.Valid && h.SeriesID.Int64 == series.ID {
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

	mappings, err := imp.effectiveMappings(ctx)
	if err != nil {
		return nil, err
	}
	mappedSource := ApplyRemotePathMappings(req.DownloadClientHost, req.SourcePath, mappings)

	allowedDirs := req.AllowedDownloadDirs
	if len(allowedDirs) == 0 {
		allowedDirs = imp.cfg.AllowedDownloadDirs
	}
	resolvedSource, matchedDownloadDir, err := EnsureContainedInAny(allowedDirs, mappedSource)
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
		if len(importedEpisodeIDs) > 0 && (errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrNoVideoFiles)) {
			expected := expectedEpisodesForDownload(series, episodes, req)
			if len(expected) > 0 && allEpisodesInIDSet(expected, importedEpisodeIDs) {
				backupScanner := newRecoveryBackupScanner()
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
					if _, rerr := imp.reconcileInterruptedBackupWithScanner(ctx, backupScanner, leafOld, row.ID, matchedRoot); rerr != nil {
						return nil, rerr
					}
				}
				resolvedFiles := resolveExistingEpisodeFiles(expected, dbEpisodesByID, existingByID, mode)
				if cleanupErr := imp.reconcilePendingEpisodeCleanup(ctx, series.ID, req.DownloadID, expected, "", seriesDir, matchedRoot, allowedDirs, existingByID); cleanupErr != nil {
					return &ImportEpisodeResult{
						ImportedFiles:   resolvedFiles,
						AlreadyImported: true,
					}, cleanupErr
				}
				return &ImportEpisodeResult{
					ImportedFiles:   resolvedFiles,
					AlreadyImported: true,
				}, nil
			}
		}
		return &ImportEpisodeResult{SkippedFiles: append([]SkippedImportFile(nil), scanRes.SkippedSamples...)}, err
	}

	// Reconcile any leftover recovery backups confined to this series before checking SameFile or staging a new upgrade.
	backupScanner := newRecoveryBackupScanner()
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
		if _, rerr := imp.reconcileInterruptedBackupWithScanner(ctx, backupScanner, leafOld, row.ID, matchedRoot); rerr != nil {
			return nil, rerr
		}
	}

	sidecarPool, extraExts := collectSidecarPool(resolvedSource, matchedDownloadDir, scanRes.NonVideoFiles, req.ExtraFileExtensions)
	claimedSidecars := make(map[string]bool)

	result := &ImportEpisodeResult{
		SkippedFiles: append([]SkippedImportFile(nil), scanRes.SkippedSamples...),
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
	}

	prepared := make([]preparedEpisodeCandidate, 0, len(scanRes.Videos))
	assessments := make([]EpisodeCandidateAssessment, 0, len(scanRes.Videos))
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

		matchedEpisodes := matchEpisodes(series, episodes, fileParsed)
		if len(matchedEpisodes) == 0 {
			result.SkippedFiles = append(result.SkippedFiles, SkippedImportFile{
				Path:   cand.Path,
				Reason: "unmatched episode",
			})
			continue
		}

		alreadyHit := len(importedEpisodeIDs) > 0 && allEpisodesInIDSet(matchedEpisodes, importedEpisodeIDs)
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
		})

		if req.ValidateCandidates != nil {
			assessments = append(assessments, EpisodeCandidateAssessment{
				SourcePath:      cand.Path,
				Episodes:        append([]domain.Episode(nil), matchedEpisodes...),
				EpisodeFile:     newEF,
				CustomFormats:   append([]domain.CustomFormat(nil), matchedCFs...),
				ExistingFiles:   existingFilesForEpisodes(matchedEpisodes, dbEpisodesByID, existingByID),
				Parsed:          fileParsed,
				AlreadyImported: alreadyHit,
			})
		}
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

	if req.ValidateCandidates != nil && len(assessments) > 0 {
		if err := req.ValidateCandidates(assessments); err != nil {
			return result, err
		}
	}

	for _, item := range prepared {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		cand := item.cand
		matchedEpisodes := item.matchedEpisodes
		newEF := item.newEF
		matchedCFs := item.matchedCFs

		if item.alreadyImported {
			if cleanupErr := imp.reconcilePendingEpisodeCleanup(ctx, series.ID, req.DownloadID, matchedEpisodes, cand.Path, seriesDir, matchedRoot, allowedDirs, existingByID); cleanupErr != nil {
				return result, cleanupErr
			}
			historySkippedCount++
			resolvedFiles := resolveExistingEpisodeFiles(matchedEpisodes, dbEpisodesByID, existingByID, mode)
			result.ImportedFiles = append(result.ImportedFiles, resolvedFiles...)
			continue
		}

		// Refresh matched episode file links from current in-memory state in case an earlier
		// file in this same download already updated an episode.
		for i := range matchedEpisodes {
			if cur, ok := dbEpisodesByID[matchedEpisodes[i].ID]; ok {
				matchedEpisodes[i].EpisodeFileID = cur.EpisodeFileID
			}
		}

		ext := filepath.Ext(cand.Path)
		rawDestPath := organizer.BuildEpisodeFilePath(matchedEpisodes, seriesForBuild, newEF, naming, ext, matchedCFs)
		if strings.TrimSpace(rawDestPath) == "" || hasDotDotSegment(rawDestPath) {
			return result, fmt.Errorf("%w: invalid organized episode destination path %q", ErrPathTraversal, rawDestPath)
		}

		// Verify parent containment and reject a symlink at the destination leaf BEFORE creating
		// directories or resolving the leaf symlink into a target file.
		if _, cerr := ensureContainedNonSymlinkLeaf(matchedRoot, rawDestPath); cerr != nil {
			return result, cerr
		}
		if _, statErr := os.Lstat(seriesDir); statErr == nil {
			if _, cerr := ensureContainedNonSymlinkLeaf(seriesDir, rawDestPath); cerr != nil {
				return result, cerr
			}
		}
		if err := os.MkdirAll(filepath.Dir(rawDestPath), 0o750); err != nil {
			return result, fmt.Errorf("create episode destination directory: %w", err)
		}
		destPath, err := ensureContainedNonSymlinkLeaf(seriesDir, rawDestPath)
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

		sameInode, sameErr := SameFile(cand.Path, destPath)
		if sameErr != nil {
			return result, sameErr
		}
		if sameInode {
			if existingEF, ok := findEpisodeFileByPath(existingByID, destPath); ok && allEpisodesLinkedTo(matchedEpisodes, existingEF.ID) {
				efDomain, convErr := episodeFileFromSQLC(existingEF)
				if convErr != nil {
					return result, convErr
				}
				result.ImportedFiles = append(result.ImportedFiles, ImportedEpisodeFile{
					EpisodeFile:     efDomain,
					Episodes:        matchedEpisodes,
					DestinationPath: destPath,
					TransferUsed:    mode,
					AlreadyImported: true,
				})
				continue
			}
		}

		supersededRows, err := imp.findSupersededEpisodeFiles(ctx, matchedEpisodes, episodes, existingByID)
		if err != nil {
			return result, err
		}
		replacedRow, hasSameDest := findEpisodeRowAtPath(supersededRows, seriesDir, destPath)
		sameDestPathAsOld := hasSameDest && !sameInode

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
		var sourceActionID string
		replacedActionIDByPath := make(map[string]string)
		if needsSourceCleanup {
			if srcID, serr := captureFileIdentity(cand.Path); serr == nil {
				act := newPendingCleanupAction(pendingCleanupKindSource, req.DownloadID, matchedEpIDs, cand.Path, destPath, srcID)
				pendingActions = append(pendingActions, act)
				sourceActionID = act.ID
			}
		}
		destClean := filepath.Clean(destPath)
		for _, oldRow := range supersededRows {
			oldPath := storedRowPath(oldRow.Path, oldRow.RelativePath, seriesDir)
			if oldPath == "" {
				continue
			}
			leafOld, cerr := resolveContainedLeaf(matchedRoot, oldPath)
			if cerr != nil {
				continue
			}
			if filepath.Clean(leafOld) == destClean {
				continue
			}
			if oldID, oerr := captureFileIdentity(leafOld); oerr == nil {
				act := newPendingCleanupAction(pendingCleanupKindReplaced, req.DownloadID, matchedEpIDs, leafOld, destPath, oldID)
				pendingActions = append(pendingActions, act)
				replacedActionIDByPath[filepath.Clean(leafOld)] = act.ID
			}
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

		retireIDs := make(map[string]struct{}, len(pendingActions))
		var sourceCleanupErr error
		if needsSourceCleanup {
			if rmErr := os.Remove(cand.Path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				sourceCleanupErr = fmt.Errorf("remove moved source episode file %q: %w", cand.Path, rmErr)
			} else if sourceActionID != "" {
				retireIDs[sourceActionID] = struct{}{}
			}
		}

		// Update in-memory episode and file state so later files in a season pack see the commit.
		linkedID := createdEF.ID
		matchedIDSet := make(map[int64]struct{}, len(matchedEpisodes))
		for i := range matchedEpisodes {
			idCopy := linkedID
			matchedEpisodes[i].EpisodeFileID = &idCopy
			matchedIDSet[matchedEpisodes[i].ID] = struct{}{}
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

		replacedDomain := make([]domain.EpisodeFile, 0, len(supersededRows))
		for _, oldRow := range supersededRows {
			oldDomain, convErr := episodeFileFromSQLC(oldRow)
			if convErr == nil {
				replacedDomain = append(replacedDomain, oldDomain)
			}
		}

		var recycledFiles []string
		recycled, removed, rerr := imp.disposeReplacedEpisodeFiles(ctx, supersededRows, destPath, seriesDir, matchedRoot)
		recycledFiles = append(recycledFiles, recycled...)
		for _, removedPath := range removed {
			if actID, ok := replacedActionIDByPath[filepath.Clean(removedPath)]; ok {
				retireIDs[actID] = struct{}{}
			}
		}
		for oldClean, actID := range replacedActionIDByPath {
			if _, alreadyRetired := retireIDs[actID]; alreadyRetired {
				continue
			}
			if _, lerr := os.Lstat(oldClean); errors.Is(lerr, os.ErrNotExist) {
				retireIDs[actID] = struct{}{}
			}
		}

		var backupErr error
		if backupTmp != "" {
			recycledPath, berr := imp.disposeBackedUpFile(ctx, backupTmp, destPath, matchedRoot)
			if berr != nil {
				backupErr = berr
			} else if recycledPath != "" {
				recycledFiles = append(recycledFiles, recycledPath)
			}
		}

		// Transfer matched subtitles/sidecars before returning any post-commit cleanup error so
		// pending subtitles are not skipped when the committed episode is marked already-imported on retry.
		transferredExtras, failedMoveSidecars, sidecarErr := imp.transferMatchedSidecars(
			ctx,
			cand.Path,
			destPath,
			seriesDir,
			matchedRoot,
			matchedEpisodes,
			sidecarPool,
			extraExts,
			claimedSidecars,
			mode,
			isSingleVideo,
		)

		var extraPending []pendingCleanupAction
		for _, sidecarSrc := range failedMoveSidecars {
			if sid, serr := captureFileIdentity(sidecarSrc); serr == nil {
				extraPending = append(extraPending, newPendingCleanupAction(
					pendingCleanupKindSource,
					req.DownloadID,
					matchedEpIDs,
					sidecarSrc,
					destPath,
					sid,
				))
			}
		}
		retireErr := imp.updatePendingCleanup(ctx, seriesPendingCleanupKey(series.ID), retireIDs, extraPending, now)

		result.ImportedFiles = append(result.ImportedFiles, ImportedEpisodeFile{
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

func matchEpisodes(series domain.Series, episodes []domain.Episode, parsed *domain.ParsedEpisodeInfo) []domain.Episode {
	if parsed == nil || len(episodes) == 0 {
		return nil
	}

	var matched []domain.Episode
	seenID := make(map[int64]struct{})
	add := func(ep domain.Episode) {
		if _, ok := seenID[ep.ID]; ok {
			return
		}
		seenID[ep.ID] = struct{}{}
		matched = append(matched, ep)
	}

	// 1. Daily series / air-date match.
	if (series.SeriesType == domain.SeriesTypeDaily || parsed.IsDaily) && strings.TrimSpace(parsed.AirDate) != "" {
		targetDate := strings.TrimSpace(parsed.AirDate)
		for _, ep := range episodes {
			if strings.TrimSpace(ep.AirDate) == targetDate {
				add(ep)
			}
		}
		if len(matched) > 0 {
			sortMatchedEpisodes(matched)
			return matched
		}
	}

	// 2. Anime absolute episode number match.
	if (series.SeriesType == domain.SeriesTypeAnime || (parsed.IsAbsoluteNumbering && len(parsed.EpisodeNumbers) == 0)) && len(parsed.AbsoluteEpisodeNumbers) > 0 {
		absSet := make(map[int]struct{}, len(parsed.AbsoluteEpisodeNumbers))
		for _, n := range parsed.AbsoluteEpisodeNumbers {
			absSet[n] = struct{}{}
		}
		for _, ep := range episodes {
			if ep.AbsoluteEpisodeNumber != nil {
				if _, ok := absSet[*ep.AbsoluteEpisodeNumber]; ok {
					add(ep)
					continue
				}
			}
			if series.UseSceneNumbering && ep.SceneAbsoluteEpisodeNumber != nil {
				if _, ok := absSet[*ep.SceneAbsoluteEpisodeNumber]; ok {
					add(ep)
				}
			}
		}
		if len(matched) > 0 {
			sortMatchedEpisodes(matched)
			return matched
		}
	}

	// 3. Standard season + episode number match (including multi-episode files).
	if len(parsed.EpisodeNumbers) > 0 {
		epSet := make(map[int]struct{}, len(parsed.EpisodeNumbers))
		for _, n := range parsed.EpisodeNumbers {
			epSet[n] = struct{}{}
		}
		for _, ep := range episodes {
			if ep.SeasonNumber == parsed.SeasonNumber {
				if _, ok := epSet[ep.EpisodeNumber]; ok {
					add(ep)
					continue
				}
			}
			if series.UseSceneNumbering && ep.SceneSeasonNumber != nil && ep.SceneEpisodeNumber != nil && *ep.SceneSeasonNumber == parsed.SeasonNumber {
				if _, ok := epSet[*ep.SceneEpisodeNumber]; ok {
					add(ep)
				}
			}
		}
	}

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
	if isSingleVideo && strings.TrimSpace(req.SceneName) != "" {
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
	if req.IsUpgrade || len(supersededRows) > 0 {
		dataMap["upgrade"] = "true"
	}
	dataBytes, err := json.Marshal(dataMap)
	if err != nil {
		return domain.EpisodeFile{}, fmt.Errorf("marshal episode history data: %w", err)
	}

	var committed domain.EpisodeFile
	err = imp.store.WithTx(ctx, func(q *sqlc.Queries) error {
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

func (imp *Importer) reconcilePendingEpisodeCleanup(
	ctx context.Context,
	seriesID int64,
	downloadID string,
	matchedEpisodes []domain.Episode,
	candidatePath string,
	seriesDir string,
	matchedRoot string,
	allowedDirs []string,
	existingByID map[int64]sqlc.EpisodeFile,
) error {
	pendingActions, err := imp.loadPendingCleanup(ctx, seriesPendingCleanupKey(seriesID))
	if err != nil {
		return err
	}
	if len(pendingActions) == 0 {
		return nil
	}

	epIDSet := make(map[int64]struct{}, len(matchedEpisodes))
	for _, ep := range matchedEpisodes {
		epIDSet[ep.ID] = struct{}{}
	}

	committedCleanPaths := make(map[string]struct{}, len(existingByID))
	for _, row := range existingByID {
		rowPath := storedRowPath(row.Path, row.RelativePath, seriesDir)
		if rowPath == "" {
			continue
		}
		if leafPath, cerr := resolveContainedLeaf(seriesDir, rowPath); cerr == nil {
			committedCleanPaths[filepath.Clean(leafPath)] = struct{}{}
		}
		committedCleanPaths[filepath.Clean(rowPath)] = struct{}{}
	}

	retireIDs := make(map[string]struct{})
	var errs []error
	for _, act := range pendingActions {
		if act.DownloadID != downloadID {
			continue
		}
		if !actionMatchesEpisodes(act, epIDSet, candidatePath) {
			continue
		}
		retire, _, _, aerr := imp.executePendingCleanupAction(ctx, act, seriesDir, matchedRoot, allowedDirs, committedCleanPaths)
		if aerr != nil {
			errs = append(errs, aerr)
		}
		if retire {
			retireIDs[act.ID] = struct{}{}
		}
	}

	if len(retireIDs) > 0 {
		if uerr := imp.updatePendingCleanup(ctx, seriesPendingCleanupKey(seriesID), retireIDs, nil, imp.cfg.Clock().UTC()); uerr != nil {
			errs = append(errs, uerr)
		}
	}

	return errors.Join(errs...)
}

func (imp *Importer) disposeReplacedEpisodeFiles(
	ctx context.Context,
	supersededRows []sqlc.EpisodeFile,
	keepDestPath string,
	seriesDir string,
	matchedRoot string,
) (recycled []string, removed []string, err error) {
	keepClean := ""
	if keepDestPath != "" {
		keepClean = filepath.Clean(keepDestPath)
	}

	for _, oldRow := range supersededRows {
		oldPath := storedRowPath(oldRow.Path, oldRow.RelativePath, seriesDir)
		if oldPath == "" {
			continue
		}
		resolvedOld, cerr := ensureContainedNonSymlinkLeaf(matchedRoot, oldPath)
		if cerr != nil {
			return recycled, removed, fmt.Errorf("refusing to remove old episode file outside root folder: %w", cerr)
		}
		if keepClean != "" && filepath.Clean(resolvedOld) == keepClean {
			continue
		}
		if _, statErr := os.Lstat(resolvedOld); errors.Is(statErr, os.ErrNotExist) {
			continue
		} else if statErr != nil {
			return recycled, removed, fmt.Errorf("lstat replaced episode file %q: %w", resolvedOld, statErr)
		}

		if strings.TrimSpace(imp.cfg.RecycleBinPath) != "" {
			recycledPath, rerr := moveToRecycleBin(ctx, resolvedOld, matchedRoot, imp.cfg.RecycleBinPath, imp.cfg.TransferHooks)
			if rerr != nil {
				return recycled, removed, rerr
			}
			recycled = append(recycled, recycledPath)
		} else {
			if rerr := os.Remove(resolvedOld); rerr != nil && !os.IsNotExist(rerr) {
				return recycled, removed, fmt.Errorf("remove replaced episode file %q: %w", resolvedOld, rerr)
			}
			oldStem := strings.TrimSuffix(filepath.Base(resolvedOld), filepath.Ext(resolvedOld))
			keepStem := strings.TrimSuffix(filepath.Base(keepClean), filepath.Ext(keepClean))
			if keepClean == "" || !strings.EqualFold(oldStem, keepStem) {
				subtitle.CleanupOrphanSidecars(resolvedOld)
			}
		}
		removed = append(removed, resolvedOld)
	}
	return recycled, removed, nil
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
		vidStem := strings.ToLower(strings.TrimSuffix(filepath.Base(resolvedSource), filepath.Ext(resolvedSource)))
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

func hasStemPrefix(fileName, stemLower string) bool {
	ext := filepath.Ext(fileName)
	baseLower := strings.ToLower(strings.TrimSuffix(fileName, ext))
	return baseLower == stemLower || strings.HasPrefix(baseLower, stemLower+".")
}

func (imp *Importer) transferMatchedSidecars(
	ctx context.Context,
	videoSrcPath string,
	videoDestPath string,
	seriesDir string,
	matchedRoot string,
	matchedEpisodes []domain.Episode,
	sidecarPool []string,
	allowedExts map[string]struct{},
	claimed map[string]bool,
	videoMode TransferMode,
	isSingleVideo bool,
) ([]string, []string, error) {
	if len(sidecarPool) == 0 {
		return nil, nil, nil
	}

	srcStem := strings.TrimSuffix(filepath.Base(videoSrcPath), filepath.Ext(videoSrcPath))
	srcStemLower := strings.ToLower(srcStem)
	srcDir := filepath.Clean(filepath.Dir(videoSrcPath))
	destBase := strings.TrimSuffix(videoDestPath, filepath.Ext(videoDestPath))

	epIDSet := make(map[int64]struct{}, len(matchedEpisodes))
	for _, ep := range matchedEpisodes {
		epIDSet[ep.ID] = struct{}{}
	}

	var transferred []string
	var failedMoveSources []string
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
		sidecarStemLower := strings.ToLower(sidecarStem)
		sameDir := filepath.Clean(filepath.Dir(sidecarSrc)) == srcDir

		suffix := ""
		matched := false
		if sameDir && (sidecarStemLower == srcStemLower || strings.HasPrefix(sidecarStemLower, srcStemLower+".")) {
			matched = true
			suffix = sidecarStem[len(srcStem):]
		} else if parsedSidecar := parser.ParseEpisodePath(sidecarSrc); parsedSidecar != nil && hasParsedEpisodeTarget(parsedSidecar) {
			if sameEpisodeNumberSet(parsedSidecar, matchedEpisodes) {
				matched = true
				suffix = extractLanguageTagSuffix(sidecarStem)
			}
		} else if isSingleVideo && sameDir && !hasSampleNameHeuristic(sidecarSrc) {
			matched = true
			suffix = extractLanguageTagSuffix(sidecarStem)
		}

		if !matched {
			continue
		}

		rawSidecarDest := destBase + suffix + ext
		if hasDotDotSegment(rawSidecarDest) {
			return transferred, failedMoveSources, errors.Join(append(cleanupErrs, fmt.Errorf("%w: invalid sidecar destination %q", ErrPathTraversal, rawSidecarDest))...)
		}
		sidecarDest, err := ensureContainedNonSymlinkLeaf(seriesDir, rawSidecarDest)
		if err != nil {
			return transferred, failedMoveSources, errors.Join(append(cleanupErrs, err)...)
		}
		if _, err := ensureContainedNonSymlinkLeaf(matchedRoot, sidecarDest); err != nil {
			return transferred, failedMoveSources, errors.Join(append(cleanupErrs, err)...)
		}

		sameSidecar, err := SameFile(sidecarSrc, sidecarDest)
		if err != nil {
			return transferred, failedMoveSources, errors.Join(append(cleanupErrs, err)...)
		}
		if sameSidecar {
			claimed[sidecarSrc] = true
			transferred = append(transferred, sidecarDest)
			continue
		}

		// If an older sidecar sits at the exact destination path during an upgrade, remove or recycle it first.
		if _, lerr := os.Lstat(sidecarDest); lerr == nil {
			if strings.TrimSpace(imp.cfg.RecycleBinPath) != "" {
				if _, rerr := moveToRecycleBin(ctx, sidecarDest, matchedRoot, imp.cfg.RecycleBinPath, imp.cfg.TransferHooks); rerr != nil {
					return transferred, failedMoveSources, errors.Join(append(cleanupErrs, rerr)...)
				}
			} else if rerr := os.Remove(sidecarDest); rerr != nil && !os.IsNotExist(rerr) {
				return transferred, failedMoveSources, errors.Join(append(cleanupErrs, fmt.Errorf("remove existing sidecar %q: %w", sidecarDest, rerr))...)
			}
		}

		sidecarMode := videoMode
		if sidecarMode == "" {
			sidecarMode = TransferModeCopy
		}
		sidecarRes, err := TransferFile(ctx, sidecarSrc, sidecarDest, sidecarMode, imp.cfg.TransferHooks)
		if err != nil {
			return transferred, failedMoveSources, errors.Join(append(cleanupErrs, fmt.Errorf("transfer sidecar %q: %w", sidecarSrc, err))...)
		}
		if sidecarMode == TransferModeMove && sidecarRes.FallbackCopied {
			if err := os.Remove(sidecarSrc); err != nil && !os.IsNotExist(err) {
				failedMoveSources = append(failedMoveSources, sidecarSrc)
				cleanupErrs = append(cleanupErrs, fmt.Errorf("remove moved sidecar source %q: %w", sidecarSrc, err))
			}
		}
		claimed[sidecarSrc] = true
		transferred = append(transferred, sidecarDest)
	}

	return transferred, failedMoveSources, errors.Join(cleanupErrs...)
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
		rowPath := storedRowPath(r.Path, r.RelativePath, seriesDir)
		if rowPath == "" {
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

func expectedEpisodesForDownload(series domain.Series, episodes []domain.Episode, req ImportEpisodeRequest) []domain.Episode {
	candidates := []string{strings.TrimSpace(req.SceneName), strings.TrimSpace(req.SourcePath)}
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		var parsed *domain.ParsedEpisodeInfo
		if raw == strings.TrimSpace(req.SourcePath) {
			parsed = parser.ParseEpisodePath(raw)
		} else {
			parsed = parser.ParseEpisodeTitle(raw)
		}
		if parsed == nil {
			continue
		}
		if hasParsedEpisodeTarget(parsed) {
			if matched := matchEpisodes(series, episodes, parsed); len(matched) > 0 {
				return matched
			}
		}
		if parsed.FullSeason && parsed.SeasonNumber >= 0 {
			var seasonEps []domain.Episode
			for _, ep := range episodes {
				if ep.SeasonNumber == parsed.SeasonNumber {
					seasonEps = append(seasonEps, ep)
				}
			}
			if len(seasonEps) > 0 {
				sortMatchedEpisodes(seasonEps)
				return seasonEps
			}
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
) []ImportedEpisodeFile {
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
			continue
		}
		out = append(out, ImportedEpisodeFile{
			EpisodeFile:     efDomain,
			Episodes:        epsByFile[fid],
			DestinationPath: efDomain.Path,
			TransferUsed:    mode,
			AlreadyImported: true,
		})
	}
	return out
}

func existingFilesForEpisodes(
	matchedEpisodes []domain.Episode,
	dbEpisodesByID map[int64]domain.Episode,
	existingByID map[int64]sqlc.EpisodeFile,
) []domain.EpisodeFile {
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
			continue
		}
		seen[fid] = struct{}{}
		files = append(files, ef)
	}
	return files
}
