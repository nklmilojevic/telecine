package importer

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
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

// planEpisodeSidecars gives each extra file in pool to the first video it
// belongs to: one in the same directory whose name it starts with, one
// whose episodes its name gives, or the only video beside it. It returns the
// transfers for each video, in videos' order, and every file it claimed.
func planEpisodeSidecars(
	videos []sidecarVideo,
	pool []string,
	allowedExts map[string]struct{},
	singleVideo bool,
	seriesDir, root string,
	mode TransferMode,
) ([][]EpisodeSidecarIntent, map[string]bool, error) {
	if mode == "" {
		mode = TransferModeCopy
	}
	planned := make([][]EpisodeSidecarIntent, len(videos))
	claimed := make(map[string]bool)
	byDestination := make(map[string]string)
	for i, v := range videos {
		srcStem := strings.TrimSuffix(filepath.Base(v.source), filepath.Ext(v.source))
		srcDir := filepath.Clean(filepath.Dir(v.source))
		destBase := strings.TrimSuffix(v.dest, filepath.Ext(v.dest))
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
			if v.skip {
				continue
			}
			// Contained like the video: the series folder may not exist yet.
			dest, err := resolveEpisodeDestination(root, seriesDir, destBase+suffix+ext)
			if err != nil {
				return nil, nil, err
			}
			// Case variants may alias even on a case-sensitive mount.
			folded := strings.ToLower(dest)
			if prior, taken := byDestination[folded]; taken {
				return nil, nil, fmt.Errorf("%w: %q and %q both map to %q", ErrSidecarDestinationConflict, prior, sidecarSrc, dest)
			}
			byDestination[folded] = sidecarSrc
			planned[i] = append(planned[i], EpisodeSidecarIntent{Source: sidecarSrc, Destination: dest, Mode: mode})
		}
	}
	return planned, claimed, nil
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
