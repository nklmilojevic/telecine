package scheduler

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// ErrInsufficientDiskSpace is returned when available disk space does not satisfy the configured
// TV import free-space requirement.
var ErrInsufficientDiskSpace = errors.New("insufficient disk space")

func episodeFileFullPath(seriesDir string, series domain.Series, ef domain.EpisodeFile) string {
	if p := strings.TrimSpace(ef.Path); p != "" {
		return p
	}
	baseDir := strings.TrimSpace(seriesDir)
	if baseDir == "" {
		baseDir = strings.TrimSpace(series.Path)
	}
	if baseDir != "" && strings.TrimSpace(ef.RelativePath) != "" {
		return filepath.Join(baseDir, filepath.FromSlash(ef.RelativePath))
	}
	return ""
}

func pathsEqualForEpisodeDest(seriesDir string, series domain.Series, ef domain.EpisodeFile, destPath string) bool {
	if destPath == "" {
		return false
	}
	efPath := episodeFileFullPath(seriesDir, series, ef)
	if efPath == "" {
		return false
	}
	cleanedDest := filepath.Clean(destPath)
	if filepath.Clean(efPath) == cleanedDest {
		return true
	}
	baseDir := strings.TrimSpace(seriesDir)
	if baseDir == "" {
		baseDir = strings.TrimSpace(series.Path)
	}
	if baseDir != "" {
		if resolved, err := importer.EnsureContained(baseDir, efPath); err == nil && filepath.Clean(resolved) == cleanedDest {
			return true
		}
	}
	if resolved, err := resolvePathForScanIdentity(efPath); err == nil && filepath.Clean(resolved) == cleanedDest {
		return true
	}
	return false
}

func effectiveEpisodeTransferMode(
	reqMode importer.TransferMode,
	protocol domain.Protocol,
	canMoveFiles bool,
	hardlinkEnabled bool,
) importer.TransferMode {
	if reqMode != "" {
		return reqMode
	}
	if protocol == domain.ProtocolUsenet && canMoveFiles {
		return importer.TransferModeMove
	}
	if hardlinkEnabled && protocol != domain.ProtocolUsenet {
		return importer.TransferModeHardlink
	}
	if canMoveFiles {
		return importer.TransferModeMove
	}
	return importer.TransferModeCopy
}

func (s *Service) isSameFilesystem(srcPath, dstPath string) (bool, error) {
	if s.sameFilesystemProvider != nil {
		return s.sameFilesystemProvider(srcPath, dstPath)
	}
	return defaultSameFilesystem(srcPath, dstPath)
}

func (s *Service) isSameCapacityFilesystem(pathA, pathB string) (bool, error) {
	if s.sameCapacityProvider != nil {
		return s.sameCapacityProvider(pathA, pathB)
	}
	if s.sameFilesystemProvider != nil {
		return s.sameFilesystemProvider(pathA, pathB)
	}
	return defaultSameStorageDevice(pathA, pathB)
}

func resolveExistingAncestorOrClean(targetPath string) string {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return ""
	}
	cur := filepath.Clean(trimmed)
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(trimmed)
		}
		cur = parent
	}
}

func (s *Service) measureAvailableSpaceForPath(targetPath string) (int64, error) {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return 0, errors.New("destination path is empty")
	}
	key := filepath.Clean(trimmed)
	provider := s.freeSpaceProvider
	if provider == nil {
		provider = defaultAvailableDiskSpace
	}
	avail, err := provider(key)
	if err != nil {
		return 0, fmt.Errorf("measure available disk space for %q: %w", key, err)
	}
	if avail < 0 {
		return 0, fmt.Errorf("measure available disk space for %q: negative value %d", key, avail)
	}
	return avail, nil
}

func (s *Service) validateTVImportFreeSpace(
	series domain.Series,
	seriesDir string,
	tvMM tvMediaManagementSettings,
	reqMode importer.TransferMode,
	protocol domain.Protocol,
	canMoveFiles bool,
	candidates []importer.EpisodeCandidateAssessment,
) error {
	if tvMM.skipFreeSpaceCheckWhenImporting {
		return nil
	}
	const bytesPerMiB = 1 << 20
	if tvMM.minimumFreeSpaceWhenImporting > math.MaxInt64/bytesPerMiB {
		return fmt.Errorf("%w: TV import reserve %d MiB exceeds the supported range", ErrInsufficientDiskSpace, tvMM.minimumFreeSpaceWhenImporting)
	}
	minFreeBytes := max(tvMM.minimumFreeSpaceWhenImporting, 0) * bytesPerMiB
	mode := effectiveEpisodeTransferMode(reqMode, protocol, canMoveFiles, tvMM.hardlinkEnabled)

	var probePaths []string
	probeBytes := make(map[string]int64)
	addCharge := func(probePath string, charge int64) {
		if _, ok := probeBytes[probePath]; !ok {
			probePaths = append(probePaths, probePath)
		}
		probeBytes[probePath] += charge
	}

	for _, c := range candidates {
		if c.AlreadyImported || c.DestinationNoOp || len(c.Episodes) == 0 {
			continue
		}

		destPath := c.DestinationPath
		if destPath == "" {
			return errors.New("episode assessment has no destination path")
		}
		probeTarget := resolveExistingAncestorOrClean(destPath)

		sameInode, _ := importer.SameFile(c.SourcePath, destPath)
		sameDestPathAsOld := !sameInode && slices.ContainsFunc(c.ExistingFiles, func(ef domain.EpisodeFile) bool {
			return pathsEqualForEpisodeDest(seriesDir, series, ef, destPath)
		})

		chargesCopyBytes := false
		switch {
		case mode == importer.TransferModeCopy:
			chargesCopyBytes = true
		case sameDestPathAsOld && mode == importer.TransferModeMove:
			// Same-path move upgrades stage via TransferModeCopy before promoting over the old file.
			chargesCopyBytes = true
		default:
			sameFS, fsErr := s.isSameFilesystem(c.SourcePath, probeTarget)
			if fsErr != nil || !sameFS {
				// Cross-device link/move falls back to an atomic copy on the destination filesystem.
				chargesCopyBytes = true
			}
		}

		var charge int64
		if chargesCopyBytes {
			size := c.EpisodeFile.Size
			if size <= 0 && strings.TrimSpace(c.SourcePath) != "" {
				if info, err := os.Stat(c.SourcePath); err == nil {
					size = info.Size()
				}
			}
			if size > 0 {
				charge = size
			}
		}

		addCharge(probeTarget, charge)
	}

	for _, c := range candidates {
		if c.AlreadyImported || c.DestinationNoOp {
			continue
		}
		for _, sc := range c.Sidecars {
			if same, serr := importer.SameFile(sc.Source, sc.Destination); serr == nil && same {
				continue
			}
			sinfo, serr := os.Stat(sc.Source)
			if serr != nil || !sinfo.Mode().IsRegular() {
				continue
			}
			// Every mode may copy: a link that fails, as across filesystems
			// or at the source's link limit, falls back to a copy.
			addCharge(resolveExistingAncestorOrClean(sc.Destination), max(sinfo.Size(), 0))
		}
	}

	type capacityProbe struct {
		path  string
		bytes int64
	}
	var groups []capacityProbe
	var unknownCapacity bool
groupPaths:
	for _, probe := range probePaths {
		for i := range groups {
			same, err := s.isSameCapacityFilesystem(groups[i].path, probe)
			if err != nil {
				unknownCapacity = true
				break groupPaths
			}
			if same {
				groups[i].bytes += probeBytes[probe]
				continue groupPaths
			}
		}
		groups = append(groups, capacityProbe{probe, probeBytes[probe]})
	}
	if unknownCapacity {
		// An unidentified volume (for example, an SMB share) may share capacity with any destination.
		var totalBytes int64
		for _, bytes := range probeBytes {
			totalBytes += bytes
		}
		groups = groups[:0]
		for _, probe := range probePaths {
			groups = append(groups, capacityProbe{probe, totalBytes})
		}
	}
	for _, group := range groups {
		probe, requiredBytes := group.path, group.bytes
		avail, err := s.measureAvailableSpaceForPath(probe)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInsufficientDiskSpace, err)
		}
		remaining := avail - requiredBytes
		if remaining < minFreeBytes {
			return fmt.Errorf(
				"%w: destination %q needs %d bytes for media and %d bytes in reserve, only %d bytes available",
				ErrInsufficientDiskSpace,
				probe,
				requiredBytes,
				minFreeBytes,
				avail,
			)
		}
	}
	return nil
}

func evaluateCompletedTVEpisodeUpgrade(
	profile domain.QualityProfile,
	current domain.QualityModel,
	currentCFs []domain.CustomFormat,
	candidate domain.QualityModel,
	candidateCFs []domain.CustomFormat,
	properType decision.ProperDownloadType,
) decision.UpgradeRejectReason {
	if !decision.IsUpgradeAllowed(profile, current, currentCFs, candidate, candidateCFs) {
		return decision.UpgradeRejectUpgradesNotAllowed
	}
	if strings.EqualFold(strings.TrimSpace(string(properType)), string(decision.ProperDownloadDoNotUpgrade)) &&
		decision.CompareProfileQuality(profile, candidate.Quality, current.Quality, false) == 0 &&
		candidate.Revision.Compare(current.Revision) > 0 {
		return decision.IsUpgradable(profile, current, currentCFs, candidate, candidateCFs, decision.ProperDownloadDoNotPrefer)
	}
	return decision.IsUpgradable(profile, current, currentCFs, candidate, candidateCFs, properType)
}

func unapprovedGrabCandidates(
	candidates []importer.EpisodeCandidateAssessment,
	grabbedEpIDs map[int64]struct{},
) []importer.EpisodeCandidateAssessment {
	var unapproved []importer.EpisodeCandidateAssessment
	for _, c := range candidates {
		if c.AlreadyImported || c.DestinationNoOp || len(c.Episodes) == 0 {
			continue
		}
		if len(grabbedEpIDs) == 0 {
			unapproved = append(unapproved, c)
			continue
		}
		var unapprovedEps []domain.Episode
		unapprovedFileIDs := make(map[int64]struct{})
		for _, ep := range c.Episodes {
			if _, ok := grabbedEpIDs[ep.ID]; !ok {
				unapprovedEps = append(unapprovedEps, ep)
				if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
					unapprovedFileIDs[*ep.EpisodeFileID] = struct{}{}
				}
			}
		}
		if len(unapprovedEps) == 0 {
			continue
		}
		cp := c
		cp.Episodes = unapprovedEps
		if len(c.ExistingFiles) > 0 {
			var filteredExisting []domain.EpisodeFile
			for _, ef := range c.ExistingFiles {
				if _, ok := unapprovedFileIDs[ef.ID]; ok {
					filteredExisting = append(filteredExisting, ef)
				}
			}
			cp.ExistingFiles = filteredExisting
		}
		unapproved = append(unapproved, cp)
	}
	return unapproved
}

func (s *Service) validateCompletedTVUpgradeCandidates(
	series domain.Series,
	tvState tvDecisionState,
	sourceTitle string,
	tvMM tvMediaManagementSettings,
	pending []importer.EpisodeCandidateAssessment,
) error {
	profile, ok := tvState.profiles[series.QualityProfileID]
	if !ok {
		return nil
	}

	if !slices.ContainsFunc(pending, func(c importer.EpisodeCandidateAssessment) bool {
		return len(c.ExistingFiles) > 0
	}) {
		return nil
	}

	parsedRes := parseEpisodeOrSeasonTitle(sourceTitle)
	var parsed *domain.ParsedEpisodeInfo
	if parsedRes != nil {
		parsed = parsedRes.Episode
	}
	isSeasonPack := parsed != nil && parsed.FullSeason

	if isSeasonPack {
		total := 0
		upgradedCount := 0
		var firstReject decision.UpgradeRejectReason
		for _, cand := range pending {
			existingByID := make(map[int64]domain.EpisodeFile, len(cand.ExistingFiles))
			for _, ef := range cand.ExistingFiles {
				existingByID[ef.ID] = ef
			}
			candQuality := cand.EpisodeFile.Quality
			for _, ep := range cand.Episodes {
				total++
				if ep.EpisodeFileID == nil || *ep.EpisodeFileID <= 0 {
					upgradedCount++
					continue
				}
				ef, exists := existingByID[*ep.EpisodeFileID]
				if !exists {
					ef, exists = tvState.episodeFilesByID[*ep.EpisodeFileID]
				}
				if !exists {
					upgradedCount++
					continue
				}
				if candQuality.Quality.ID == domain.QualityUnknown.ID || !profileAllowsQuality(profile, candQuality.Quality.ID) {
					return &tvUpgradeRejectedError{reason: decision.UpgradeRejectBetterQuality}
				}
				existingCFs := calculateEpisodeFileCFs(tvState.formats, series, ef)
				reason := evaluateCompletedTVEpisodeUpgrade(profile, ef.Quality, existingCFs, candQuality, cand.CustomFormats, tvMM.downloadPropersAndRepacks)
				if reason == decision.UpgradeRejectUpgradesNotAllowed {
					return &tvUpgradeRejectedError{reason: reason}
				}
				if reason == decision.UpgradeRejectNone {
					upgradedCount++
				} else if firstReject == decision.UpgradeRejectNone {
					firstReject = reason
				}
			}
		}

		if total == 0 {
			return nil
		}
		pct := float64(upgradedCount) / float64(total) * 100.0
		switch tvMM.seasonPackUpgrade {
		case decision.SeasonPackUpgradeAny:
			if upgradedCount > 0 {
				return nil
			}
		case decision.SeasonPackUpgradeThreshold:
			if pct >= tvMM.seasonPackUpgradeThreshold {
				return nil
			}
		default:
			if upgradedCount == total {
				return nil
			}
		}
		if firstReject == decision.UpgradeRejectNone {
			firstReject = decision.UpgradeRejectBetterQuality
		}
		return &tvUpgradeRejectedError{reason: firstReject}
	}

	for _, cand := range pending {
		if len(cand.ExistingFiles) == 0 {
			continue
		}
		candQuality := cand.EpisodeFile.Quality
		if candQuality.Quality.ID == domain.QualityUnknown.ID || !profileAllowsQuality(profile, candQuality.Quality.ID) {
			return &tvUpgradeRejectedError{reason: decision.UpgradeRejectBetterQuality}
		}
		for _, ef := range cand.ExistingFiles {
			existingCFs := calculateEpisodeFileCFs(tvState.formats, series, ef)
			if reason := evaluateCompletedTVEpisodeUpgrade(profile, ef.Quality, existingCFs, candQuality, cand.CustomFormats, tvMM.downloadPropersAndRepacks); reason != decision.UpgradeRejectNone {
				return &tvUpgradeRejectedError{reason: reason}
			}
		}
	}
	return nil
}

func episodeFileBaseName(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

// episodeFileCustomFormatInput mirrors decision.newCustomFormatInputFromEpisodeFile so import-time
// existing-file scoring matches search-time decision scoring, including OriginalFilePath fallback
// when SceneName is absent and relative filename handling.
func episodeFileCustomFormatInput(series domain.Series, ef domain.EpisodeFile) customformat.Input {
	var releaseTitle string
	switch {
	case strings.TrimSpace(ef.SceneName) != "":
		releaseTitle = strings.TrimSpace(ef.SceneName)
	case strings.TrimSpace(ef.OriginalFilePath) != "":
		releaseTitle = episodeFileBaseName(ef.OriginalFilePath)
	case strings.TrimSpace(ef.RelativePath) != "":
		releaseTitle = episodeFileBaseName(ef.RelativePath)
	case strings.TrimSpace(ef.Path) != "":
		releaseTitle = episodeFileBaseName(ef.Path)
	}
	filename := episodeFileBaseName(ef.RelativePath)
	if filename == "" {
		filename = episodeFileBaseName(ef.Path)
	}
	return customformat.Input{
		SimpleReleaseTitle: parser.SimplifyTitle(releaseTitle),
		Filename:           filename,
		ReleaseGroup:       ef.ReleaseGroup,
		Quality:            ef.Quality,
		Languages:          ef.Languages,
		OriginalLanguage:   series.OriginalLanguage,
		IndexerFlags:       ef.IndexerFlags,
		Size:               ef.Size,
		Year:               series.Year,
	}
}

func calculateEpisodeFileCFs(formats []domain.CustomFormat, series domain.Series, ef domain.EpisodeFile) []domain.CustomFormat {
	if len(formats) == 0 {
		return nil
	}
	input := episodeFileCustomFormatInput(series, ef)
	matched, err := customformat.Calculate(formats, input)
	if err != nil {
		return nil
	}
	return matched
}

type cachedFreeSpaceResult struct {
	avail int64
	err   error
}

func (s *Service) availableSpaceForSeriesCached(series domain.Series, cache map[string]cachedFreeSpaceResult) (int64, error) {
	targetPath := strings.TrimSpace(series.Path)
	if targetPath == "" {
		targetPath = strings.TrimSpace(series.RootFolderPath)
	}
	if targetPath == "" {
		return 0, fmt.Errorf("measure available disk space for series %q: destination path is empty", series.Title)
	}
	key := filepath.Clean(targetPath)
	if cache != nil {
		if cached, ok := cache[key]; ok {
			return cached.avail, cached.err
		}
	}
	avail, err := s.measureAvailableSpaceForPath(key)
	res := cachedFreeSpaceResult{avail: avail, err: err}
	if cache != nil {
		cache[key] = res
	}
	return res.avail, res.err
}
