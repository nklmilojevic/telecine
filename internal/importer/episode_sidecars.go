package importer

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// ErrSidecarDestinationConflict means two subtitles of one import would be
// installed at the same path.
var ErrSidecarDestinationConflict = errors.New("multiple sidecar sources map to the same destination")

// EpisodeSidecarIntent is a subtitle or other extra file an import installs
// beside a video, in the same file journal group as the video.
type EpisodeSidecarIntent struct {
	Source      string       `json:"source"`
	Destination string       `json:"destination"`
	Mode        TransferMode `json:"mode"`
}

// sidecarVideo is one video candidate as subtitle planning sees it.
type sidecarVideo struct {
	source, dest string
	episodes     []domain.Episode
	// skip is set for a video the import does not place: its subtitles are
	// claimed, so no other video takes them, and left where they are.
	skip bool
}

// sidecarMatch is an extra file claimed by a video, and the end of its name,
// such as ".en.srt", that follows the video's name at its destination.
type sidecarMatch struct {
	source, tail string
}

// matchEpisodeSidecars gives each extra file in pool to the first video it
// belongs to: one in the same directory whose name it starts with, one
// whose episodes its name gives, or the only video beside it. It returns
// the matches of each video, in videos' order, and every file it claimed.
// Destinations are not needed: a video's name is rendered knowing how long
// its sidecars' names get.
func matchEpisodeSidecars(videos []sidecarVideo, pool []string, allowedExts map[string]struct{}, singleVideo bool) ([][]sidecarMatch, map[string]bool) {
	matches := make([][]sidecarMatch, len(videos))
	claimed := make(map[string]bool)
	for i, v := range videos {
		srcStem := strings.TrimSuffix(filepath.Base(v.source), filepath.Ext(v.source))
		srcDir := filepath.Clean(filepath.Dir(v.source))
		for _, sidecarSrc := range pool {
			ext := filepath.Ext(sidecarSrc)
			if _, ok := allowedExts[strings.ToLower(ext)]; claimed[sidecarSrc] || !ok {
				continue
			}
			suffix, matched := sidecarSuffix(sidecarSrc, srcStem, srcDir, v.episodes, singleVideo)
			if !matched {
				continue
			}
			claimed[sidecarSrc] = true
			matches[i] = append(matches[i], sidecarMatch{source: sidecarSrc, tail: suffix + ext})
		}
	}
	return matches, claimed
}

// nameBudget is the extension a video's name is rendered with so that every
// sidecar named after it fits the same limits: ext itself, or, when a
// sidecar's tail is longer, a placeholder of that length.
func nameBudget(ext string, matches []sidecarMatch) string {
	n := len(ext)
	for _, m := range matches {
		n = max(n, len(m.tail))
	}
	if n == len(ext) {
		return ext
	}
	return "." + strings.Repeat("_", n-1)
}

// shorterNameBudgets lists the name budgets shorter than budget, longest
// first: one for each distinct sidecar tail longer than ext, then ext.
func shorterNameBudgets(ext string, matches []sidecarMatch, budget string) []string {
	var lengths []int
	for _, m := range matches {
		if n := len(m.tail); n > len(ext) && n < len(budget) {
			lengths = append(lengths, n)
		}
	}
	slices.Sort(lengths)
	out := make([]string, 0, len(lengths)+1)
	for _, n := range slices.Backward(slices.Compact(lengths)) {
		out = append(out, "."+strings.Repeat("_", n-1))
	}
	return append(out, ext)
}

// fitSidecars splits the sidecars of the video at path, which ends in ext,
// into those whose names after the video's fit the organizer's name and
// path limits, and those that do not.
func fitSidecars(path, ext string, sidecars []sidecarMatch) (fit, unfit []sidecarMatch) {
	stem := strings.TrimSuffix(path, ext)
	for _, m := range sidecars {
		if len(filepath.Base(stem))+len(m.tail) <= organizer.MaxFileNameBytes && len(stem)+len(m.tail) <= organizer.MaxFilePathBytes {
			fit = append(fit, m)
		} else {
			unfit = append(unfit, m)
		}
	}
	return fit, unfit
}

// placeEpisodeSidecars returns the transfers that install each video's
// matched sidecars beside its destination, in videos' order.
func placeEpisodeSidecars(videos []sidecarVideo, matches [][]sidecarMatch, seriesDir, root string, mode TransferMode) ([][]EpisodeSidecarIntent, error) {
	if mode == "" {
		mode = TransferModeCopy
	}
	planned := make([][]EpisodeSidecarIntent, len(videos))
	byDestination := make(map[string]string)
	for i, v := range videos {
		if v.skip {
			continue
		}
		destBase := strings.TrimSuffix(v.dest, filepath.Ext(v.dest))
		for _, m := range matches[i] {
			// Contained like the video: the series folder may not exist yet.
			dest, err := resolveEpisodeDestination(root, seriesDir, destBase+m.tail)
			if err != nil {
				return nil, err
			}
			// Case variants may alias even on a case-sensitive mount.
			folded := strings.ToLower(dest)
			if prior, taken := byDestination[folded]; taken {
				return nil, fmt.Errorf("%w: %q and %q both map to %q", ErrSidecarDestinationConflict, prior, m.source, dest)
			}
			byDestination[folded] = m.source
			planned[i] = append(planned[i], EpisodeSidecarIntent{Source: m.source, Destination: dest, Mode: mode})
		}
	}
	return planned, nil
}

// sidecarSuffix reports whether sidecarSrc belongs to the video named
// srcStem in srcDir with episodes, and the part of its name, such as a
// language tag, that follows the video's name at its destination.
func sidecarSuffix(sidecarSrc, srcStem, srcDir string, episodes []domain.Episode, singleVideo bool) (string, bool) {
	ext := filepath.Ext(sidecarSrc)
	sidecarStem := strings.TrimSuffix(filepath.Base(sidecarSrc), ext)
	sameDir := filepath.Clean(filepath.Dir(sidecarSrc)) == srcDir
	if sameDir && srcStem != "" {
		if suffix, ok := TrimCaseFoldStemPrefix(sidecarStem, srcStem); ok {
			return suffix, true
		}
	}
	if parsed := parser.ParseEpisodePath(sidecarSrc); parsed != nil && hasParsedEpisodeTarget(parsed) {
		if sameEpisodeNumberSet(parsed, episodes) {
			return extractLanguageTagSuffix(sidecarStem), true
		}
		return "", false
	}
	if singleVideo && sameDir && !HasSampleName(sidecarSrc) {
		return extractLanguageTagSuffix(sidecarStem), true
	}
	return "", false
}
