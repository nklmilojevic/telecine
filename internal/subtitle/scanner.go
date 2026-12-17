package subtitle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
)

var subtitleExtensions = map[string]string{
	".srt": "srt",
	".ass": "ass",
	".ssa": "ssa",
	".vtt": "vtt",
	".sub": "sub",
}

var videoExtensions = map[string]struct{}{
	".mkv":  {},
	".mp4":  {},
	".m4v":  {},
	".avi":  {},
	".ts":   {},
	".m2ts": {},
	".mov":  {},
	".wmv":  {},
	".webm": {},
	".mpg":  {},
	".mpeg": {},
	".flv":  {},
	".vob":  {},
	".ogm":  {},
	".ogv":  {},
	".divx": {},
	".xvid": {},
	".mk3d": {},
	".wtv":  {},
	".asf":  {},
	".rm":   {},
	".rmvb": {},
	".3gp":  {},
	".m2v":  {},
	".iso":  {},
	".img":  {},
}

// ScanVideoSubtitles discovers sidecar subtitle files adjacent to videoPath and merges
// embedded tracks from mediaInfo when settings.UseEmbeddedSubtitles is enabled.
func ScanVideoSubtitles(videoPath string, mediaInfo *domain.MediaInfo, cfg Settings) []DiskSubtitle {
	out := make([]DiskSubtitle, 0, 4)

	if cfg.UseEmbeddedSubtitles && mediaInfo != nil {
		seenEmbedded := make(map[string]struct{})
		for _, stream := range mediaInfo.SubtitleStreams {
			if cfg.IgnoreEmbeddedForced && stream.Forced {
				continue
			}
			code2, ok := NormalizeLanguageCode(stream.Language)
			if !ok {
				continue
			}
			key := fmt.Sprintf("%s:%v:%v", code2, stream.Forced, stream.HearingImpaired)
			if _, dup := seenEmbedded[key]; dup {
				continue
			}
			seenEmbedded[key] = struct{}{}
			out = append(out, DiskSubtitle{
				Language:     code2,
				LanguageName: LanguageDisplayName(code2),
				Forced:       stream.Forced,
				HI:           stream.HearingImpaired,
				Format:       stream.Format,
				Embedded:     true,
			})
		}
		if len(mediaInfo.SubtitleStreams) == 0 {
			for _, rawLang := range mediaInfo.Subtitles {
				code2, ok := NormalizeLanguageCode(rawLang)
				if !ok {
					continue
				}
				key := fmt.Sprintf("%s:false:false", code2)
				if _, dup := seenEmbedded[key]; dup {
					continue
				}
				seenEmbedded[key] = struct{}{}
				out = append(out, DiskSubtitle{
					Language:     code2,
					LanguageName: LanguageDisplayName(code2),
					Embedded:     true,
				})
			}
		}
	}

	if strings.TrimSpace(videoPath) == "" {
		return out
	}

	dir := filepath.Dir(videoPath)
	base := filepath.Base(videoPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		return out
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	out = append(out, sidecarsAmong(videoPath, entries)...)

	slices.SortFunc(out, func(a, b DiskSubtitle) int {
		if a.Embedded != b.Embedded {
			if a.Embedded {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.Language, b.Language); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})
	return out
}

// SidecarsAmong lists the subtitle files ScanVideoSubtitles finds beside
// videoPath, among entries, the listing of the video's directory the caller
// already read.
func SidecarsAmong(videoPath string, entries []os.DirEntry) []DiskSubtitle {
	return sidecarsAmong(videoPath, entries)
}

// VideoStems lists the stems of the videos among entries of dir as the
// scanner sees them: files, or links to files, with a video extension or
// videoExt.
func VideoStems(dir string, entries []os.DirEntry, videoExt string) []string {
	return collectSiblingVideoStems(dir, entries, strings.ToLower(videoExt))
}

// OwnsSidecar reports whether the scanner gives the subtitle named
// subNameNoExt, without its extension, to the video with videoStem when
// siblingVideoStems are the videos in its folder.
func OwnsSidecar(videoStem, subNameNoExt string, siblingVideoStems []string) bool {
	_, ok := ownedSidecarSuffix(videoStem, subNameNoExt, siblingVideoStems)
	return ok
}

func sidecarsAmong(videoPath string, entries []os.DirEntry) []DiskSubtitle {
	dir := filepath.Dir(videoPath)
	base := filepath.Base(videoPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		return nil
	}
	var out []DiskSubtitle
	videoExt := strings.ToLower(filepath.Ext(base))
	siblingVideoStems := collectSiblingVideoStems(dir, entries, videoExt)

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		format, isSub := subtitleExtensions[ext]
		if !isSub {
			continue
		}
		nameNoExt := strings.TrimSuffix(name, filepath.Ext(name))
		rest, ok := ownedSidecarSuffix(stem, nameNoExt, siblingVideoStems)
		if !ok {
			continue
		}
		subPath := filepath.Join(dir, name)
		if !isRegularFile(subPath) {
			continue
		}
		lang, forced, hi := parseSidecarSuffix(rest)
		if lang == "" {
			lang = "en"
		}
		out = append(out, DiskSubtitle{
			Language:     lang,
			LanguageName: LanguageDisplayName(lang),
			Forced:       forced,
			HI:           hi,
			Format:       format,
			Path:         subPath,
			Embedded:     false,
		})
	}

	return out
}

func sidecarSuffix(videoStem, subNameNoExt string) (string, bool) {
	lowerStem := strings.ToLower(videoStem)
	lowerNoExt := strings.ToLower(subNameNoExt)
	if !strings.HasPrefix(lowerNoExt, lowerStem) {
		return "", false
	}
	rest := lowerNoExt[len(lowerStem):]
	if rest != "" && !strings.HasPrefix(rest, ".") {
		return "", false
	}
	return rest, true
}

// SidecarSuffix returns what follows videoStem in a subtitle's name without
// its extension, as written, when the scanner would match the two: the
// stems compare case-insensitively and the rest is empty or starts with a
// dot.
func SidecarSuffix(videoStem, subNameNoExt string) (string, bool) {
	lowerStem := strings.ToLower(videoStem)
	// The stem can only end where the rest starts: at a dot or the end.
	for i := range len(subNameNoExt) + 1 {
		if i < len(subNameNoExt) && subNameNoExt[i] != '.' {
			continue
		}
		if strings.ToLower(subNameNoExt[:i]) != lowerStem {
			continue
		}
		if rest := subNameNoExt[i:]; rest == "" || rest[0] == '.' {
			return rest, true
		}
	}
	return "", false
}

// IsSubtitleExtension reports whether the scanner reads a file with the
// extension ext as a subtitle.
func IsSubtitleExtension(ext string) bool {
	_, ok := subtitleExtensions[strings.ToLower(ext)]
	return ok
}

// IsVideoFile reports whether name has a video extension or videoExt.
func IsVideoFile(name, videoExt string) bool {
	return isSiblingVideoFile(name, strings.ToLower(videoExt))
}

func ownedSidecarSuffix(videoStem, subNameNoExt string, siblingVideoStems []string) (string, bool) {
	rest, ok := sidecarSuffix(videoStem, subNameNoExt)
	if !ok {
		return "", false
	}
	if rest != "" && hasLongerMatchingVideoStem(videoStem, subNameNoExt, siblingVideoStems) {
		return "", false
	}
	return rest, true
}

func hasLongerMatchingVideoStem(videoStem, subNameNoExt string, siblingVideoStems []string) bool {
	lowerStemLen := len(strings.ToLower(videoStem))
	for _, sib := range siblingVideoStems {
		if len(strings.ToLower(sib)) <= lowerStemLen {
			continue
		}
		if _, ok := sidecarSuffix(sib, subNameNoExt); ok {
			return true
		}
	}
	return false
}

func collectSiblingVideoStems(dir string, entries []os.DirEntry, videoExt string) []string {
	var stems []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !isSiblingVideoFile(name, videoExt) {
			continue
		}
		if !isRegularFile(filepath.Join(dir, name)) {
			continue
		}
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		if stem != "" {
			stems = append(stems, stem)
		}
	}
	return stems
}

func isSiblingVideoFile(name, videoExt string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" {
		return false
	}
	if _, isSub := subtitleExtensions[ext]; isSub {
		return false
	}
	if _, ok := videoExtensions[ext]; ok {
		return true
	}
	return videoExt != "" && ext == videoExt
}

func isRegularFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func parseSidecarSuffix(rest string) (code2 string, forced, hi bool) {
	rest = strings.TrimPrefix(rest, ".")
	if rest == "" {
		return "", false, false
	}
	parts := strings.Split(rest, ".")
	for _, p := range parts {
		low := strings.ToLower(strings.TrimSpace(p))
		switch low {
		case "forced":
			forced = true
		case "hi", "sdh", "cc":
			hi = true
		case "default":
			continue
		default:
			if c, ok := NormalizeLanguageCode(low); ok {
				code2 = c
			}
		}
	}
	return code2, forced, hi
}

// ComputeMissingLanguages compares a Profile against existing subtitles and returns desired languages still missing.
func ComputeMissingLanguages(profile Profile, existing []DiskSubtitle) []LanguageItem {
	if len(profile.Items) == 0 {
		return []LanguageItem{}
	}

	// If cutoff language is configured and already satisfied, nothing is missing.
	if cutoff := strings.TrimSpace(profile.CutoffCode2); cutoff != "" {
		if normCutoff, ok := NormalizeLanguageCode(cutoff); ok {
			for _, ex := range existing {
				if ex.Language == normCutoff && !ex.Forced {
					return []LanguageItem{}
				}
			}
		}
	}

	missing := make([]LanguageItem, 0, len(profile.Items))
	for _, item := range profile.Items {
		code2, ok := NormalizeLanguageCode(item.Code2)
		if !ok {
			continue
		}
		if hasMatchingSubtitle(existing, code2, item.Forced, item.HI) {
			continue
		}
		missing = append(missing, LanguageItem{
			Code2:  code2,
			Name:   LanguageDisplayName(code2),
			Forced: item.Forced,
			HI:     item.HI,
		})
	}
	return missing
}

func hasMatchingSubtitle(existing []DiskSubtitle, code2 string, forced, hi bool) bool {
	for _, ex := range existing {
		if ex.Language != code2 {
			continue
		}
		if forced != ex.Forced {
			continue
		}
		// If profile asks for HI specifically, require HI; if profile does not require HI, accept non-HI (or HI if embedded/sidecar matches language).
		if hi && !ex.HI {
			continue
		}
		if !hi && !forced && ex.HI {
			continue
		}
		return true
	}
	return false
}

// BuildSidecarPath constructs the standard Plex/Jellyfin-compatible sidecar path for a video file.
func BuildSidecarPath(videoPath, code2 string, forced, hi, singleNoSuffix bool) (string, error) {
	if strings.TrimSpace(videoPath) == "" {
		return "", ErrInvalidSubtitlePath
	}
	if strings.ContainsAny(code2, `/\`) || strings.Contains(code2, "..") {
		return "", fmt.Errorf("%w: invalid language code %q", ErrInvalidSubtitlePath, code2)
	}
	norm, ok := NormalizeLanguageCode(code2)
	if !ok {
		return "", fmt.Errorf("%w: unsupported language code %q", ErrInvalidSubtitlePath, code2)
	}

	dir := filepath.Clean(filepath.Dir(videoPath))
	base := filepath.Base(videoPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" || stem == "." || stem == ".." {
		return "", ErrInvalidSubtitlePath
	}

	var b strings.Builder
	b.WriteString(stem)
	if !singleNoSuffix || forced || hi {
		b.WriteByte('.')
		b.WriteString(norm)
	}
	if hi {
		b.WriteString(".hi")
	}
	if forced {
		b.WriteString(".forced")
	}
	b.WriteString(".srt")

	destPath := filepath.Clean(filepath.Join(dir, b.String()))
	if filepath.Dir(destPath) != dir {
		return "", ErrInvalidSubtitlePath
	}
	return destPath, nil
}

func ensureRegularOrMissingDestination(destPath string) error {
	fi, err := os.Lstat(destPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat subtitle destination %q: %w", destPath, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: destination %q is not a regular file", ErrInvalidSubtitlePath, destPath)
	}
	return nil
}

func validateSidecarOwnership(videoPath, subPath string) error {
	if strings.TrimSpace(videoPath) == "" || strings.TrimSpace(subPath) == "" {
		return ErrInvalidSubtitlePath
	}
	cleanVideo := filepath.Clean(videoPath)
	cleanSub := filepath.Clean(subPath)
	cleanVideoDir := filepath.Clean(filepath.Dir(cleanVideo))
	if filepath.Dir(cleanSub) != cleanVideoDir {
		return ErrInvalidSubtitlePath
	}
	ext := strings.ToLower(filepath.Ext(cleanSub))
	if _, ok := subtitleExtensions[ext]; !ok {
		return ErrInvalidSubtitlePath
	}

	videoBase := filepath.Base(cleanVideo)
	videoStem := strings.TrimSuffix(videoBase, filepath.Ext(videoBase))
	if videoStem == "" {
		return ErrInvalidSubtitlePath
	}
	subBase := filepath.Base(cleanSub)
	subNoExt := strings.TrimSuffix(subBase, filepath.Ext(subBase))
	rest, ok := sidecarSuffix(videoStem, subNoExt)
	if !ok {
		return ErrInvalidSubtitlePath
	}
	if rest != "" {
		entries, readErr := os.ReadDir(cleanVideoDir)
		if readErr != nil {
			if !errors.Is(readErr, os.ErrNotExist) {
				return ErrInvalidSubtitlePath
			}
		} else {
			videoExt := strings.ToLower(filepath.Ext(videoBase))
			siblingVideoStems := collectSiblingVideoStems(cleanVideoDir, entries, videoExt)
			if _, owned := ownedSidecarSuffix(videoStem, subNoExt, siblingVideoStems); !owned {
				return fmt.Errorf("%w: %q is owned by a sibling video file", ErrInvalidSubtitlePath, subBase)
			}
		}
	}
	return nil
}

// checkSidecarDeletion returns nil only when subPath is an adjacent,
// non-symlink sidecar file belonging to videoPath inside videoPath's
// resolved directory, which a delete may remove.
func checkSidecarDeletion(videoPath, subPath string) error {
	if err := validateSidecarOwnership(videoPath, subPath); err != nil {
		return err
	}
	cleanVideo := filepath.Clean(videoPath)
	cleanSub := filepath.Clean(subPath)
	cleanVideoDir := filepath.Clean(filepath.Dir(cleanVideo))

	fi, err := os.Lstat(cleanSub)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return fmt.Errorf("stat subtitle %q: %w", cleanSub, err)
	}
	if !fi.Mode().IsRegular() {
		return ErrInvalidSubtitlePath
	}

	resolvedVideoDir, err := filepath.EvalSymlinks(cleanVideoDir)
	if err != nil {
		return ErrInvalidSubtitlePath
	}
	resolvedSubDir, err := filepath.EvalSymlinks(filepath.Dir(cleanSub))
	if err != nil {
		return ErrInvalidSubtitlePath
	}
	if filepath.Clean(resolvedSubDir) != filepath.Clean(resolvedVideoDir) {
		return ErrInvalidSubtitlePath
	}
	resolvedSub, err := filepath.EvalSymlinks(cleanSub)
	if err != nil || filepath.Clean(filepath.Dir(resolvedSub)) != filepath.Clean(resolvedVideoDir) {
		return ErrInvalidSubtitlePath
	}
	return nil
}
