package subtitle

import (
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// ScoreCandidate evaluates how closely a subtitle candidate matches target and desired language item,
// returning a normalized 0..100 score and the matched attribute labels.
func ScoreCandidate(target SearchTarget, desired LanguageItem, cand *Candidate) {
	if cand == nil {
		return
	}

	matches := make([]string, 0, 8)
	score := 0
	maxScore := 100

	// Base identity points (already matched by search query / provider lookup).
	if target.MediaType == domain.MediaTypeSeries {
		score += 40
		matches = append(matches, "series", "season", "episode")
	} else {
		score += 40
		matches = append(matches, "title")
	}

	if cand.HashMatched {
		score = maxScore
		matches = append(matches, "hash")
	} else {
		relLower := strings.ToLower(cand.ReleaseInfo)
		sceneLower := strings.ToLower(target.SceneName)

		// Exact release string overlap.
		if sceneLower != "" && relLower != "" && (strings.Contains(relLower, sceneLower) || strings.Contains(sceneLower, relLower)) {
			score += 30
			matches = append(matches, "release")
		}

		// Release group match.
		if rg := strings.ToLower(strings.TrimSpace(target.ReleaseGroup)); rg != "" && relLower != "" {
			if containsToken(relLower, rg) {
				score += 20
				matches = append(matches, "release_group")
			}
		}

		// Source match (WEB-DL / WEBRip / BluRay / HDTV / Remux).
		if src := normalizeSourceToken(target.Source); src != "" && relLower != "" {
			if sourceMatches(relLower, src) {
				score += 15
				matches = append(matches, "source")
			}
		}

		// Resolution match (2160p, 1080p, 720p).
		if res := strings.ToLower(strings.TrimSpace(target.Resolution)); res != "" && relLower != "" {
			if strings.Contains(relLower, res) {
				score += 10
				matches = append(matches, "resolution")
			}
		}

		// Video codec match (x265/HEVC, x264/AVC, AV1).
		if vc := normalizeVideoCodec(target.VideoCodec); vc != "" && relLower != "" {
			if videoCodecMatches(relLower, vc) {
				score += 8
				matches = append(matches, "video_codec")
			}
		}

		// Audio codec match (DDP/EAC3, Atmos, DTS, TrueHD, AAC).
		if ac := strings.ToLower(strings.TrimSpace(target.AudioCodec)); ac != "" && relLower != "" {
			if containsToken(relLower, ac) {
				score += 5
				matches = append(matches, "audio_codec")
			}
		}
	}

	// Hearing impaired & forced alignment.
	// Apply positive bonuses before capping at maxScore so surplus release or
	// bonus points can never offset a mismatch penalty relative to a hash match.
	penalty := 0
	if cand.HI == desired.HI {
		if !cand.HashMatched {
			score += 2
		}
		if desired.HI {
			matches = append(matches, "hearing_impaired")
		}
	} else {
		penalty += 10
	}
	if cand.Forced == desired.Forced {
		if desired.Forced {
			if !cand.HashMatched {
				score += 5
			}
			matches = append(matches, "forced")
		}
	} else {
		penalty += 30
	}

	if score > maxScore {
		score = maxScore
	}
	score -= penalty

	if score < 0 {
		score = 0
	}
	if score > maxScore {
		score = maxScore
	}
	cand.Score = score
	cand.Matches = dedupStrings(matches)
}

// MatchesProfileFilters reports whether cand passes the profile's mustContain and mustNotContain rules.
func MatchesProfileFilters(profile Profile, cand Candidate) bool {
	haystack := strings.ToLower(cand.ReleaseInfo + " " + cand.Uploader)
	for _, must := range profile.MustContain {
		term := strings.ToLower(strings.TrimSpace(must))
		if term != "" && !strings.Contains(haystack, term) {
			return false
		}
	}
	for _, forbid := range profile.MustNotContain {
		term := strings.ToLower(strings.TrimSpace(forbid))
		if term != "" && strings.Contains(haystack, term) {
			return false
		}
	}
	return true
}

func containsToken(haystack, token string) bool {
	if token == "" || haystack == "" {
		return false
	}
	idx := strings.Index(haystack, token)
	for idx >= 0 {
		beforeOK := idx == 0 || !isAlphaNum(haystack[idx-1])
		end := idx + len(token)
		afterOK := end == len(haystack) || !isAlphaNum(haystack[end])
		if beforeOK && afterOK {
			return true
		}
		next := strings.Index(haystack[idx+1:], token)
		if next < 0 {
			return false
		}
		idx += 1 + next
	}
	return false
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func normalizeSourceToken(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(s, "webdl"), strings.Contains(s, "web-dl"), strings.Contains(s, "web"):
		return "web"
	case strings.Contains(s, "bluray"), strings.Contains(s, "blu-ray"), strings.Contains(s, "remux"):
		return "bluray"
	case strings.Contains(s, "hdtv"), strings.Contains(s, "tv"):
		return "hdtv"
	case strings.Contains(s, "dvd"):
		return "dvd"
	default:
		return s
	}
}

func sourceMatches(relLower, normSrc string) bool {
	switch normSrc {
	case "web":
		return strings.Contains(relLower, "web-dl") || strings.Contains(relLower, "webdl") || strings.Contains(relLower, "webrip") || containsToken(relLower, "web")
	case "bluray":
		return strings.Contains(relLower, "bluray") || strings.Contains(relLower, "blu-ray") || strings.Contains(relLower, "bdrip") || strings.Contains(relLower, "brrip") || strings.Contains(relLower, "remux")
	case "hdtv":
		return strings.Contains(relLower, "hdtv")
	case "dvd":
		return strings.Contains(relLower, "dvd")
	default:
		return containsToken(relLower, normSrc)
	}
}

func normalizeVideoCodec(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(s, "265"), strings.Contains(s, "hevc"):
		return "h265"
	case strings.Contains(s, "264"), strings.Contains(s, "avc"):
		return "h264"
	case strings.Contains(s, "av1"):
		return "av1"
	default:
		return s
	}
}

func videoCodecMatches(relLower, normCodec string) bool {
	switch normCodec {
	case "h265":
		return strings.Contains(relLower, "265") || strings.Contains(relLower, "hevc")
	case "h264":
		return strings.Contains(relLower, "264") || strings.Contains(relLower, "avc")
	case "av1":
		return containsToken(relLower, "av1")
	default:
		return containsToken(relLower, normCodec)
	}
}

func dedupStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
