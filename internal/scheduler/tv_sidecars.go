package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/parser"
)

var defaultTVSubtitleExtensions = map[string]struct{}{
	".srt": {},
	".ass": {},
	".ssa": {},
	".sub": {},
	".idx": {},
	".vtt": {},
}

func tvAllowedSidecarExtensions(extraExts []string) map[string]struct{} {
	allowedExts := make(map[string]struct{}, len(defaultTVSubtitleExtensions)+len(extraExts))
	for ext := range defaultTVSubtitleExtensions {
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
	return allowedExts
}

func scanTVSidecarPool(
	resolvedSource string,
	matchedDownloadDir string,
	sourceIsDir bool,
	sourceExists bool,
	allowedExts map[string]struct{},
) (sourceVideos []string, sidecarPool []string, err error) {
	seenSidecars := make(map[string]struct{})
	addSidecar := func(p string) {
		cleaned := filepath.Clean(p)
		if _, ok := allowedExts[strings.ToLower(filepath.Ext(cleaned))]; !ok {
			return
		}
		if _, dup := seenSidecars[cleaned]; dup {
			return
		}
		seenSidecars[cleaned] = struct{}{}
		sidecarPool = append(sidecarPool, cleaned)
	}

	if !sourceIsDir {
		if sourceExists && importer.IsVideoFile(resolvedSource) {
			sourceVideos = append(sourceVideos, resolvedSource)
		}
		parentDir := filepath.Dir(resolvedSource)
		vidStem := strings.TrimSuffix(filepath.Base(resolvedSource), filepath.Ext(resolvedSource))
		entries, rerr := os.ReadDir(parentDir)
		if rerr != nil {
			return nil, nil, fmt.Errorf("read sidecar directory %q: %w", parentDir, rerr)
		}
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 || importer.HasPartialMarker(e.Name()) ||
				strings.HasSuffix(e.Name(), fsjournal.TempFileSuffix) ||
				strings.HasSuffix(e.Name(), importer.BackupFileSuffix) {
				continue
			}
			candidate := filepath.Join(parentDir, e.Name())
			resolvedCand, cerr := importer.EnsureContained(matchedDownloadDir, candidate)
			if cerr != nil {
				continue
			}
			if tvSidecarHasStemPrefix(filepath.Base(resolvedCand), vidStem) {
				addSidecar(resolvedCand)
			}
		}
	} else {
		walkErr := filepath.WalkDir(resolvedSource, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			name := d.Name()
			if importer.HasPartialMarker(name) ||
				strings.HasSuffix(name, fsjournal.TempFileSuffix) ||
				strings.HasSuffix(name, importer.BackupFileSuffix) {
				return nil
			}
			if resolvedFile, cerr := importer.EnsureContained(matchedDownloadDir, p); cerr == nil {
				if importer.IsVideoFile(resolvedFile) {
					sourceVideos = append(sourceVideos, resolvedFile)
				} else {
					addSidecar(resolvedFile)
				}
			}
			return nil
		})
		if walkErr != nil {
			return nil, nil, walkErr
		}
	}
	slices.Sort(sidecarPool)
	slices.Sort(sourceVideos)
	return sourceVideos, sidecarPool, nil
}

// errUninstalledTVSidecar keeps a download whose subtitle an earlier import
// matched to a video but never installed; nothing guesses where it goes.
var errUninstalledTVSidecar = errors.New("a subtitle from this download was matched to an imported video but not installed")

// checkUninstalledTVSidecars reports a subtitle in the download that belongs
// to an already imported video and is not installed beside it, which an
// import from before subtitles joined their video's journal group may have
// left. It never transfers anything.
func (s *Service) checkUninstalledTVSidecars(
	ctx context.Context,
	series domain.Series,
	seriesDir string,
	item download.DownloadItem,
	clientHost string,
	allowedDirs []string,
	settings loadedSettings,
	impRes *importer.ImportEpisodeResult,
) error {
	roots, err := s.loadRootFolders(ctx)
	if err != nil {
		return fmt.Errorf("load root folders for subtitle check: %w", err)
	}
	if rf := strings.TrimSpace(series.RootFolderPath); rf != "" {
		roots = append(roots, filepath.Clean(rf))
	}
	resolvedSeriesDir := seriesDir
	if resolvedSeriesDir == "" {
		resolvedSeriesDir = s.resolveTVSeriesDir(ctx, series, settings.tvNaming)
	}
	resolvedSeriesDir, matchedRoot, err := importer.EnsureContainedInAny(roots, resolvedSeriesDir)
	if err != nil {
		return err
	}

	if impRes == nil || !hasAlreadyImportedEpisodeFiles(impRes) || len(impRes.ImportedFiles) == 0 || strings.TrimSpace(item.OutputPath) == "" {
		return nil
	}

	mappings, err := s.loadRemotePathMappings(ctx)
	if err != nil {
		return fmt.Errorf("load remote path mappings for subtitle check: %w", err)
	}
	mappedSource := importer.ApplyRemotePathMappings(clientHost, item.OutputPath, mappings)
	resolvedSource, matchedDownloadDir, err := importer.EnsureContainedInAny(allowedDirs, mappedSource)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	sourceInfo, statErr := os.Stat(resolvedSource)
	sourceIsDir := false
	sourceExists := true
	if statErr != nil {
		if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		sourceExists = false
	} else {
		sourceIsDir = sourceInfo.IsDir()
	}

	allowedExts := tvAllowedSidecarExtensions(settings.tvMediaManagement.extraFileExtensions)
	sourceVideos, sidecarPool, err := scanTVSidecarPool(resolvedSource, matchedDownloadDir, sourceIsDir, sourceExists, allowedExts)
	if err != nil {
		return err
	}
	if len(sidecarPool) == 0 {
		return nil
	}

	sourceVideos = slices.DeleteFunc(sourceVideos, importer.HasSampleName)
	isSingleVideo := len(sourceVideos) == 1 || (len(sourceVideos) == 0 && len(impRes.ImportedFiles) == 1)
	claimed := make(map[string]bool)
	// Each matched subtitle with its destination; aliases are found across
	// all of them before installed copies are set aside.
	type sidecarMatch struct{ src, dest string }
	var matches []sidecarMatch

	for _, impFile := range impRes.ImportedFiles {
		if !impFile.AlreadyImported || len(impFile.Episodes) == 0 {
			continue
		}
		videoDestPath := strings.TrimSpace(impFile.DestinationPath)
		if videoDestPath == "" {
			videoDestPath = episodeFileFullPath(resolvedSeriesDir, series, impFile.EpisodeFile)
		}
		if videoDestPath == "" {
			continue
		}

		if len(sourceVideos) == 1 {
			parsed := parser.ParseEpisodePath(sourceVideos[0])
			if hasParsedTVEpisodeTarget(parsed) {
				cleanTitle := parser.CleanSeriesTitle(parsed.SeriesTitle)
				if !sameTVEpisodeNumberSet(parsed, impFile.Episodes) || (cleanTitle != "" && !decision.SeriesMatchesCleanTitle(series, cleanTitle)) {
					return fmt.Errorf("%w: source video %q does not match the imported episodes", importer.ErrNoMatchedEpisodes, sourceVideos[0])
				}
			}
		}
		videoSrcPath := matchSourceVideoForImportedEpisode(resolvedSource, sourceIsDir, sourceVideos, impFile)
		var srcStem, srcDir string
		if videoSrcPath != "" {
			srcStem = strings.TrimSuffix(filepath.Base(videoSrcPath), filepath.Ext(videoSrcPath))
			srcDir = filepath.Clean(filepath.Dir(videoSrcPath))
		} else if sourceIsDir {
			srcDir = filepath.Clean(resolvedSource)
		} else {
			srcDir = filepath.Clean(filepath.Dir(resolvedSource))
		}
		destBase := strings.TrimSuffix(videoDestPath, filepath.Ext(videoDestPath))

		for _, sidecarSrc := range sidecarPool {
			if claimed[sidecarSrc] {
				continue
			}
			ext := filepath.Ext(sidecarSrc)
			sidecarName := filepath.Base(sidecarSrc)
			sidecarStem := strings.TrimSuffix(sidecarName, ext)
			sameDir := filepath.Clean(filepath.Dir(sidecarSrc)) == srcDir

			suffix := ""
			matched := false
			if srcStem != "" && sameDir {
				if trimmed, ok := importer.TrimCaseFoldStemPrefix(sidecarStem, srcStem); ok {
					matched = true
					suffix = trimmed
				}
			}
			if !matched {
				if parsedSidecar := parser.ParseEpisodePath(sidecarSrc); parsedSidecar != nil && hasParsedTVEpisodeTarget(parsedSidecar) {
					if sameTVEpisodeNumberSet(parsedSidecar, impFile.Episodes) {
						matched = true
						suffix = extractTVSidecarLanguageSuffix(sidecarStem)
					}
				} else if isSingleVideo && sameDir && !importer.HasSampleName(sidecarSrc) {
					matched = true
					suffix = extractTVSidecarLanguageSuffix(sidecarStem)
				}
			}
			if !matched {
				continue
			}

			rawSidecarDest := destBase + suffix + ext
			sidecarDest, err := ensureContainedNonSymlinkLeaf(resolvedSeriesDir, rawSidecarDest)
			if err != nil {
				return err
			}
			if _, err := ensureContainedNonSymlinkLeaf(matchedRoot, sidecarDest); err != nil {
				return err
			}

			claimed[sidecarSrc] = true
			matches = append(matches, sidecarMatch{src: sidecarSrc, dest: sidecarDest})
		}
	}
	// Two different subtitles that belong at one destination cannot both be
	// installed there: copying one and then the other would only trade
	// which one blocks the download. The user chooses.
	// Destinations are compared folded, as the import plans them: on a
	// case-insensitive library, .en.srt and .EN.srt are one file. A group
	// whose every subtitle is already installed at its own destination is
	// no conflict: the library told those destinations apart. One subtitle
	// in several copies is installed once any copy is: another copy at its
	// own case variant would only duplicate it.
	var keys []string
	byDest := make(map[string][]sidecarMatch, len(matches))
	for _, m := range matches {
		key := strings.ToLower(m.dest)
		if _, ok := byDest[key]; !ok {
			keys = append(keys, key)
		}
		byDest[key] = append(byDest[key], m)
	}
	var planned []string
	for _, key := range keys {
		group := byDest[key]
		var uninstalled []string
		for _, m := range group {
			// An identical installed copy needs no transfer and no binding;
			// this branch never transfers, it only reports subtitles still
			// left to install.
			if !installedSidecarMatchesSource(m.src, m.dest) {
				uninstalled = append(uninstalled, m.src)
			}
		}
		if len(uninstalled) == 0 {
			continue
		}
		first := group[0]
		for _, m := range group[1:] {
			same, err := sameSidecarContent(first.src, m.src)
			if err != nil {
				return fmt.Errorf("%w: subtitles %q and %q both belong at %q and could not be compared: %w", errUninstalledTVSidecar, first.src, m.src, m.dest, err)
			}
			if !same {
				return fmt.Errorf("%w: subtitles %q and %q both belong at %q; keep the right one there and move the other out of the download", errUninstalledTVSidecar, first.src, m.src, m.dest)
			}
		}
		if len(uninstalled) < len(group) {
			continue
		}
		planned = append(planned, uninstalled...)
	}
	if len(planned) > 0 {
		return fmt.Errorf("%w: verify which video %q belongs to, then copy it beside that video with the matching filename stem", errUninstalledTVSidecar, planned[0])
	}
	return nil
}

// sameSidecarContent reports whether two subtitle files hold the same
// bytes; an error is one it could not read.
func sameSidecarContent(a, b string) (bool, error) {
	ha, err := regularSidecarSHA256(a)
	if err != nil {
		return false, fmt.Errorf("read subtitle %q: %w", a, err)
	}
	hb, err := regularSidecarSHA256(b)
	if err != nil {
		return false, fmt.Errorf("read subtitle %q: %w", b, err)
	}
	return ha == hb, nil
}

func installedSidecarMatchesSource(source, dest string) bool {
	want, err := regularSidecarSHA256(source)
	if err != nil {
		return false
	}
	got, err := regularSidecarSHA256(dest)
	return err == nil && got == want
}

func regularSidecarSHA256(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular sidecar", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) {
		return "", fmt.Errorf("%q changed before verification", path)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !after.Mode().IsRegular() || !os.SameFile(opened, after) || opened.Size() != after.Size() || !opened.ModTime().Equal(after.ModTime()) {
		return "", fmt.Errorf("%q changed during verification", path)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hasPathDotDotSegment(p string) bool {
	parts := strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	for _, seg := range parts {
		if seg == ".." {
			return true
		}
	}
	return false
}

// ensureContainedNonSymlinkLeaf validates that targetPath resides within baseDir without
// following a symlink at the final leaf component, preventing symlink targets inside the
// library from being removed or overwritten.
func ensureContainedNonSymlinkLeaf(baseDir, targetPath string) (string, error) {
	if hasPathDotDotSegment(targetPath) {
		return "", fmt.Errorf("%w: invalid sidecar destination %q", importer.ErrPathTraversal, targetPath)
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("resolve sidecar destination %q: %w", targetPath, err)
	}
	resolvedParent, err := importer.EnsureContained(baseDir, filepath.Dir(absTarget))
	if err != nil {
		return "", err
	}
	leafPath := filepath.Join(resolvedParent, filepath.Base(absTarget))
	if linfo, lerr := os.Lstat(leafPath); lerr == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: refusing symlink destination %q", importer.ErrPathTraversal, targetPath)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", fmt.Errorf("lstat %q: %w", leafPath, lerr)
	}
	return importer.EnsureContained(baseDir, leafPath)
}

func matchSourceVideoForImportedEpisode(
	resolvedSource string,
	sourceIsDir bool,
	sourceVideos []string,
	impFile importer.ImportedEpisodeFile,
) string {
	for _, vid := range sourceVideos {
		if parsed := parser.ParseEpisodePath(vid); parsed != nil && hasParsedTVEpisodeTarget(parsed) {
			if sameTVEpisodeNumberSet(parsed, impFile.Episodes) {
				return vid
			}
		}
	}
	if len(sourceVideos) == 1 {
		return sourceVideos[0]
	}
	if orig := strings.TrimSpace(impFile.EpisodeFile.OriginalFilePath); orig != "" {
		if sourceIsDir {
			return filepath.Join(resolvedSource, filepath.FromSlash(orig))
		}
		return filepath.Join(filepath.Dir(resolvedSource), filepath.Base(filepath.FromSlash(orig)))
	}
	if !sourceIsDir {
		return resolvedSource
	}
	return ""
}

func tvSidecarHasStemPrefix(fileName, vidStem string) bool {
	ext := filepath.Ext(fileName)
	base := strings.TrimSuffix(fileName, ext)
	_, ok := importer.TrimCaseFoldStemPrefix(base, vidStem)
	return ok
}

func hasParsedTVEpisodeTarget(info *domain.ParsedEpisodeInfo) bool {
	if info == nil {
		return false
	}
	return len(info.EpisodeNumbers) > 0 ||
		len(info.AbsoluteEpisodeNumbers) > 0 ||
		strings.TrimSpace(info.AirDate) != ""
}

func sameTVEpisodeNumberSet(parsed *domain.ParsedEpisodeInfo, matched []domain.Episode) bool {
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

func extractTVSidecarLanguageSuffix(stem string) string {
	parts := strings.Split(stem, ".")
	if len(parts) < 2 {
		return ""
	}
	var suffixParts []string
	for i := len(parts) - 1; i >= 1; i-- {
		tok := strings.ToLower(parts[i])
		if isTVSubtitleTagToken(tok) {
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

func isTVSubtitleTagToken(tok string) bool {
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
