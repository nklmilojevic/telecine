package subtitle

import (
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

	lowerStem := strings.ToLower(stem)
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
		lowerNoExt := strings.ToLower(nameNoExt)
		if !strings.HasPrefix(lowerNoExt, lowerStem) {
			continue
		}
		rest := nameNoExt[len(stem):]
		if rest != "" && !strings.HasPrefix(rest, ".") {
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
			Path:         filepath.Join(dir, name),
			Embedded:     false,
		})
	}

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
func BuildSidecarPath(videoPath, code2 string, forced, hi, singleNoSuffix bool) string {
	dir := filepath.Dir(videoPath)
	base := filepath.Base(videoPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	norm, ok := NormalizeLanguageCode(code2)
	if !ok {
		norm = strings.ToLower(strings.TrimSpace(code2))
	}
	if norm == "" {
		norm = "en"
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
	return filepath.Join(dir, b.String())
}

// WriteSidecarAtomic writes subtitle bytes atomically adjacent to videoPath.
func WriteSidecarAtomic(destPath string, content []byte) error {
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("ensure subtitle dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".telecine-sub-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp subtitle file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp subtitle file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp subtitle file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp subtitle file: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("rename subtitle into place: %w", err)
	}
	cleanup = false
	return nil
}

// DeleteSidecarSafely deletes subPath only if it is an adjacent subtitle file inside videoPath's directory.
func DeleteSidecarSafely(videoPath, subPath string) error {
	if strings.TrimSpace(videoPath) == "" || strings.TrimSpace(subPath) == "" {
		return ErrInvalidSubtitlePath
	}
	cleanSub := filepath.Clean(subPath)
	cleanVideoDir := filepath.Clean(filepath.Dir(videoPath))
	if filepath.Dir(cleanSub) != cleanVideoDir {
		return ErrInvalidSubtitlePath
	}
	ext := strings.ToLower(filepath.Ext(cleanSub))
	if _, ok := subtitleExtensions[ext]; !ok {
		return ErrInvalidSubtitlePath
	}
	if err := os.Remove(cleanSub); err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return fmt.Errorf("remove subtitle %q: %w", cleanSub, err)
	}
	return nil
}
