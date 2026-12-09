package parser

import (
	"strconv"
	"strings"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
)

// QualityDetectionSource indicates whether a quality attribute was detected from name or extension.
type QualityDetectionSource string

const (
	QualityDetectionUnknown   QualityDetectionSource = "unknown"
	QualityDetectionName      QualityDetectionSource = "name"
	QualityDetectionExtension QualityDetectionSource = "extension"
)

// QualityParseResult holds a parsed QualityModel alongside detection-source metadata.
type QualityParseResult struct {
	Model                     domain.QualityModel
	SourceDetectionSource     QualityDetectionSource
	ResolutionDetectionSource QualityDetectionSource
	ModifierDetectionSource   QualityDetectionSource
	RevisionDetectionSource   QualityDetectionSource
}

type resolution int

const (
	resUnknown resolution = 0
	res360p    resolution = 360
	res480p    resolution = 480
	res540p    resolution = 540
	res576p    resolution = 576
	res720p    resolution = 720
	res1080p   resolution = 1080
	res2160p   resolution = 2160
)

var mediaFileExtensions = map[string]domain.Quality{
	// Unknown
	".webm": domain.QualityUnknown,

	// SDTV
	".m4v":    domain.QualitySDTV,
	".3gp":    domain.QualitySDTV,
	".nsv":    domain.QualitySDTV,
	".ty":     domain.QualitySDTV,
	".strm":   domain.QualitySDTV,
	".rm":     domain.QualitySDTV,
	".rmvb":   domain.QualitySDTV,
	".m3u":    domain.QualitySDTV,
	".ifo":    domain.QualitySDTV,
	".mov":    domain.QualitySDTV,
	".qt":     domain.QualitySDTV,
	".divx":   domain.QualitySDTV,
	".xvid":   domain.QualitySDTV,
	".bivx":   domain.QualitySDTV,
	".nrg":    domain.QualitySDTV,
	".pva":    domain.QualitySDTV,
	".wmv":    domain.QualitySDTV,
	".asf":    domain.QualitySDTV,
	".asx":    domain.QualitySDTV,
	".ogm":    domain.QualitySDTV,
	".ogv":    domain.QualitySDTV,
	".m2v":    domain.QualitySDTV,
	".avi":    domain.QualitySDTV,
	".bin":    domain.QualitySDTV,
	".dat":    domain.QualitySDTV,
	".dvr-ms": domain.QualitySDTV,
	".mpg":    domain.QualitySDTV,
	".mpeg":   domain.QualitySDTV,
	".mp4":    domain.QualitySDTV,
	".avc":    domain.QualitySDTV,
	".vp3":    domain.QualitySDTV,
	".svq3":   domain.QualitySDTV,
	".nuv":    domain.QualitySDTV,
	".viv":    domain.QualitySDTV,
	".dv":     domain.QualitySDTV,
	".fli":    domain.QualitySDTV,
	".flv":    domain.QualitySDTV,
	".wpl":    domain.QualitySDTV,

	// DVD
	".img": domain.QualityDVD,
	".iso": domain.QualityDVD,
	".vob": domain.QualityDVD,

	// HD
	".mkv":  domain.QualityWEBDL720p,
	".mk3d": domain.QualityWEBDL720p,
	".ts":   domain.QualitySDTV,
	".wtv":  domain.QualitySDTV,

	// Bluray
	".m2ts": domain.QualityBluray720p,
}

var (
	sourceRegex = mustCompile(`\b(?:
		(?<bluray>M?Blu[-_. ]?Ray|HD[-_. ]?DVD|BD(?!$)|UHD2?BD|BDISO|BDMux|BD25|BD50|BR[-_. ]?DISK)|
		(?<webdl>WEB[-_. ]?DL(?:mux)?|AmazonHD|AmazonSD|iTunesHD|MaxdomeHD|NetflixU?HD|WebHD|HBOMaxHD|DisneyHD|[. ]WEB[. ](?:[xh][ .]?26[456]|AVC|HEVC|DDP?5[. ]1)|[. ](?-i:WEB)$|(?:\d{3,4}0p)[-. ](?:Hybrid[-_. ]?)?WEB[-. ]|[-. ]WEB[-. ]\d{3,4}0p|\b\s\/\sWEB\s\/\s\b|(?:AMZN|NF|DP)[. -]WEB[. -](?!Rip))|
		(?<webrip>WebRip|Web-Rip|WEBMux)|
		(?<hdtv>HDTV)|
		(?<bdrip>BDRip|BDLight|HD[-_. ]?DVDRip|UHDBDRip)|
		(?<brrip>BRRip)|
		(?<dvdr>\d?x?M?DVD-?[R59])|
		(?<dvd>DVD(?!-R)|DVDRip|xvidvd)|
		(?<dsr>WS[-_. ]DSR|DSR)|
		(?<regional>R[0-9]{1}|REGIONAL)|
		(?<scr>SCR|SCREENER|DVDSCR|DVDSCREENER)|
		(?<ts>TS[-_. ]|TELESYNCH?|HD-TS|HDTS|PDVD|TSRip|HDTSRip)|
		(?<tc>TC|TELECINE|HD-TC|HDTC)|
		(?<cam>CAMRIP|(?:NEW)?CAM|HD-?CAM(?:Rip)?|HQCAM)|
		(?<wp>WORKPRINT|WP)|
		(?<pdtv>PDTV)|
		(?<sdtv>SDTV)|
		(?<tvrip>TVRip)
	)(?:\b|$|[ .])`, regexp2.IgnoreCase|regexp2.IgnorePatternWhitespace)

	rawHDRegex = mustCompile(`\b(?<rawhd>RawHD|Raw[-_. ]HD)\b`, regexp2.IgnoreCase)

	mpeg2Regex = mustCompile(`\b(?<mpeg2>MPEG[-_. ]?2)\b`, regexp2.None)

	brDiskRegex = mustCompile(
		`^(?!.*\b((?<!HD[._ -]|HD)DVD|BDRip|720p|MKV|XviD|WMV|d3g|(BD)?REMUX|^(?=.*1080p)(?=.*HEVC)|[xh][-_. ]?26[456]|German.*[DM]L|((?<=\d{4}).*German.*([DM]L)?)(?=.*\b(AVC|HEVC|VC[-_. ]?1|MVC|MPEG[-_. ]?2)\b))\b)(((?=.*\b(Blu[-_. ]?ray|BD|HD[-_. ]?DVD)\b)(?=.*\b(AVC|HEVC|VC[-_. ]?1|MVC|MPEG[-_. ]?2|BDMV|ISO)\b))|^((?=.*\b(((?=.*\b((.*_)?COMPLETE.*|Dis[ck])\b)(?=.*(Blu[-_. ]?ray|HD[-_. ]?DVD)))|3D[-_. ]?BD|BR[-_. ]?DISK|Full[-_. ]?Blu[-_. ]?ray|^((?=.*((BD|UHD)[-_. ]?(25|50|66|100|ISO)))))))).*`,
		regexp2.IgnoreCase,
	)

	properRegex = mustCompile(`\b(?<proper>proper)\b`, regexp2.IgnoreCase)

	repackRegex = mustCompile(`\b(?<repack>repack\d?|rerip\d?)\b`, regexp2.IgnoreCase)

	versionRegex = mustCompile(`\d[-._ ]?v(?<version>\d)[-._ ]|\[v(?<version>\d)\]|repack(?<version>\d)|rerip(?<version>\d)`, regexp2.IgnoreCase)

	realRegex = mustCompile(`\b(?<real>REAL)\b`, regexp2.None)

	resolutionRegex = mustCompile(
		`\b(?:(?<R360p>360p)|(?<R480p>480p|480i|640x480|848x480)|(?<R540p>540p)|(?<R576p>576p)|(?<R720p>720p|1280x720|960p)|(?<R1080p>1080p|1920x1080|1440p|FHD|1080i|4kto1080p)|(?<R2160p>2160p|3840x2160|4k[-_. ](?:UHD|HEVC|BD|H\.?26[56])|(?:UHD|HEVC|BD|H\.?26[56])[-_. ]4k))\b`,
		regexp2.IgnoreCase,
	)

	alternativeResolutionRegex = mustCompile(`\b(?<R2160p>UHD)\b|(?<R2160p>\[4K\])`, regexp2.IgnoreCase)

	codecRegex = mustCompile(`\b(?:(?<x264>x264)|(?<h264>h264)|(?<xvidhd>XvidHD)|(?<xvid>X-?vid)|(?<divx>divx))\b`, regexp2.IgnoreCase)

	otherSourceRegex = mustCompile(`(?<hdtv>HD[-_. ]TV)|(?<sdtv>SD[-_. ]TV)`, regexp2.IgnoreCase)

	animeBlurayRegex = mustCompile(`bd(?:720|1080|2160)|(?<=[-_. (\[])bd(?=[-_. )\]])`, regexp2.IgnoreCase)
	animeWebDLRegex  = mustCompile(`\[WEB\]|[\[\(]WEB[ .]`, regexp2.IgnoreCase)

	highDefPDTVRegex = mustCompile(`hr[-_. ]ws`, regexp2.IgnoreCase)

	remuxRegex = mustCompile(`(?:[_. \[]|\d{4}p-|\bHybrid-)(?<remux>(?:(BD|UHD)[-_. ]?)?Remux)\b|(?<remux>(?:(BD|UHD)[-_. ]?)?Remux[_. ]\d{4}p)`, regexp2.IgnoreCase)

	germanRemuxRegex = mustCompile(`((?<=\d{4}).*German.*([DM]L)?)(?=.*\b(AVC|HEVC|VC[_. -]?1|MVC|MPEG[_. -]?2))(?=.*Blu-?ray)`, regexp2.IgnoreCase)
)

// ParseQuality parses the media quality and revision from a release title or filename.
func ParseQuality(name string) domain.QualityModel {
	return ParseQualityWithSources(name).Model
}

// ParseQualityWithSources parses quality, revision, and detection source metadata from name.
func ParseQualityWithSources(name string) QualityParseResult {
	if strings.TrimSpace(name) == "" {
		return QualityParseResult{
			Model:                     domain.NewQualityModel(domain.QualityUnknown, domain.NewRevision()),
			SourceDetectionSource:     QualityDetectionUnknown,
			ResolutionDetectionSource: QualityDetectionUnknown,
			ModifierDetectionSource:   QualityDetectionUnknown,
			RevisionDetectionSource:   QualityDetectionUnknown,
		}
	}

	name = strings.TrimSpace(name)
	result := parseQualityName(name)

	if result.Model.Quality.ID == domain.QualityUnknown.ID && !strings.ContainsRune(name, '\x00') {
		ext := standardPathExtension(name)
		result.Model.Quality = qualityForExtension(ext)
		result.SourceDetectionSource = QualityDetectionExtension
		result.ResolutionDetectionSource = QualityDetectionExtension
		result.ModifierDetectionSource = QualityDetectionExtension
	}

	return result
}

// ParseQualityModifiers parses revision modifiers (version, PROPER, REPACK, RERIP, REAL) from name/normalizedName.
func ParseQualityModifiers(name, normalizedName string) domain.QualityModel {
	return parseQualityModifiersWithSources(name, normalizedName).Model
}

func parseQualityModifiersWithSources(name, normalizedName string) QualityParseResult {
	res := QualityParseResult{
		Model:                     domain.NewQualityModel(domain.QualityUnknown, domain.NewRevision()),
		SourceDetectionSource:     QualityDetectionUnknown,
		ResolutionDetectionSource: QualityDetectionUnknown,
		ModifierDetectionSource:   QualityDetectionUnknown,
		RevisionDetectionSource:   QualityDetectionUnknown,
	}

	versionMatch := versionRegex.FindMatch(normalizedName)
	var baseVersion int
	hasVersion := false
	if versionMatch != nil {
		if vStr, ok := groupValue(versionMatch, "version"); ok {
			if v, err := strconv.Atoi(vStr); err == nil {
				baseVersion = v
				hasVersion = true
				res.Model.Revision.Version = v
				res.RevisionDetectionSource = QualityDetectionName
			}
		}
	}

	if properRegex.IsMatch(normalizedName) {
		if hasVersion {
			res.Model.Revision.Version = baseVersion + 1
		} else {
			res.Model.Revision.Version = 2
		}
		res.RevisionDetectionSource = QualityDetectionName
	}

	if repackRegex.IsMatch(normalizedName) {
		if hasVersion {
			res.Model.Revision.Version = baseVersion + 1
		} else {
			res.Model.Revision.Version = 2
		}
		res.Model.Revision.IsRepack = true
		res.RevisionDetectionSource = QualityDetectionName
	}

	if realMatches := realRegex.FindAll(name); len(realMatches) > 0 {
		res.Model.Revision.Real = len(realMatches)
		res.RevisionDetectionSource = QualityDetectionName
	}

	return res
}

func parseQualityName(name string) QualityParseResult {
	normalizedName := strings.TrimSpace(strings.ReplaceAll(name, "_", " "))
	result := parseQualityModifiersWithSources(name, normalizedName)

	sourceMatches := sourceRegex.FindAll(normalizedName)
	var sourceMatch *regexp2.Match
	if len(sourceMatches) > 0 {
		sourceMatch = sourceMatches[len(sourceMatches)-1]
	}

	res := parseResolution(normalizedName)
	codecMatch := codecRegex.FindMatch(normalizedName)
	remuxMatch := remuxRegex.IsMatch(normalizedName) || germanRemuxRegex.IsMatch(normalizedName)
	brDiskMatch := brDiskRegex.IsMatch(normalizedName)

	if rawHDRegex.IsMatch(normalizedName) && !brDiskMatch {
		result.SourceDetectionSource = QualityDetectionName
		result.ResolutionDetectionSource = QualityDetectionName
		result.Model.Quality = domain.QualityRAWHD
		return result
	}

	if res != resUnknown {
		result.ResolutionDetectionSource = QualityDetectionName
	}

	if sourceMatch != nil {
		result.SourceDetectionSource = QualityDetectionName

		if _, ok := groupValue(sourceMatch, "bluray"); ok {
			if brDiskMatch {
				result.Model.Quality = domain.QualityBRDISK
				return result
			}

			if _, ok := groupValue(codecMatch, "xvid"); ok {
				result.Model.Quality = domain.QualityBluray480p
				return result
			}
			if _, ok := groupValue(codecMatch, "divx"); ok {
				result.Model.Quality = domain.QualityBluray480p
				return result
			}

			switch res {
			case res2160p:
				if remuxMatch {
					result.Model.Quality = domain.QualityRemux2160p
				} else {
					result.Model.Quality = domain.QualityBluray2160p
				}
				return result
			case res1080p:
				if remuxMatch {
					result.Model.Quality = domain.QualityRemux1080p
				} else {
					result.Model.Quality = domain.QualityBluray1080p
				}
				return result
			case res720p:
				result.Model.Quality = domain.QualityBluray720p
				return result
			case res576p:
				result.Model.Quality = domain.QualityBluray576p
				return result
			case res360p, res480p, res540p:
				result.Model.Quality = domain.QualityBluray480p
				return result
			}

			if remuxMatch && res != res720p {
				result.Model.Quality = domain.QualityRemux1080p
				return result
			}

			result.Model.Quality = domain.QualityBluray720p
			return result
		}

		if _, ok := groupValue(sourceMatch, "webdl"); ok {
			switch res {
			case res2160p:
				result.Model.Quality = domain.QualityWEBDL2160p
				return result
			case res1080p:
				result.Model.Quality = domain.QualityWEBDL1080p
				return result
			case res720p:
				result.Model.Quality = domain.QualityWEBDL720p
				return result
			}
			if strings.Contains(name, "[WEBDL]") {
				result.Model.Quality = domain.QualityWEBDL720p
				return result
			}
			result.Model.Quality = domain.QualityWEBDL480p
			return result
		}

		if _, ok := groupValue(sourceMatch, "webrip"); ok {
			switch res {
			case res2160p:
				result.Model.Quality = domain.QualityWEBRip2160p
			case res1080p:
				result.Model.Quality = domain.QualityWEBRip1080p
			case res720p:
				result.Model.Quality = domain.QualityWEBRip720p
			default:
				result.Model.Quality = domain.QualityWEBRip480p
			}
			return result
		}

		if _, ok := groupValue(sourceMatch, "scr"); ok {
			result.Model.Quality = domain.QualityDVDSCR
			return result
		}

		if _, ok := groupValue(sourceMatch, "cam"); ok {
			result.Model.Quality = domain.QualityCAM
			return result
		}

		if _, ok := groupValue(sourceMatch, "ts"); ok {
			q := domain.QualityTelesync
			q.Resolution = int(res)
			result.Model.Quality = q
			return result
		}

		if _, ok := groupValue(sourceMatch, "tc"); ok {
			result.Model.Quality = domain.QualityTelecine
			return result
		}

		if _, ok := groupValue(sourceMatch, "wp"); ok {
			result.Model.Quality = domain.QualityWorkprint
			return result
		}

		if _, ok := groupValue(sourceMatch, "regional"); ok {
			result.Model.Quality = domain.QualityRegional
			return result
		}

		if _, ok := groupValue(sourceMatch, "hdtv"); ok {
			if mpeg2Regex.IsMatch(normalizedName) {
				result.Model.Quality = domain.QualityRAWHD
				return result
			}
			switch res {
			case res2160p:
				result.Model.Quality = domain.QualityHDTV2160p
				return result
			case res1080p:
				result.Model.Quality = domain.QualityHDTV1080p
				return result
			case res720p:
				result.Model.Quality = domain.QualityHDTV720p
				return result
			}
			if strings.Contains(name, "[HDTV]") {
				result.Model.Quality = domain.QualityHDTV720p
				return result
			}
			result.Model.Quality = domain.QualitySDTV
			return result
		}

		if hasAnyGroup(sourceMatch, "bdrip", "brrip") {
			switch res {
			case res720p:
				result.Model.Quality = domain.QualityBluray720p
			case res1080p:
				result.Model.Quality = domain.QualityBluray1080p
			case res2160p:
				result.Model.Quality = domain.QualityBluray2160p
			case res576p:
				result.Model.Quality = domain.QualityBluray576p
			default:
				result.Model.Quality = domain.QualityBluray480p
			}
			return result
		}

		if _, ok := groupValue(sourceMatch, "dvdr"); ok {
			result.Model.Quality = domain.QualityDVDR
			return result
		}

		if _, ok := groupValue(sourceMatch, "dvd"); ok {
			result.Model.Quality = domain.QualityDVD
			return result
		}

		if hasAnyGroup(sourceMatch, "pdtv", "sdtv", "dsr", "tvrip") {
			if res == res1080p || containsIgnoreCase(normalizedName, "1080p") {
				result.Model.Quality = domain.QualityHDTV1080p
				return result
			}
			if res == res720p || containsIgnoreCase(normalizedName, "720p") {
				result.Model.Quality = domain.QualityHDTV720p
				return result
			}
			if highDefPDTVRegex.IsMatch(normalizedName) {
				result.ResolutionDetectionSource = QualityDetectionName
				result.Model.Quality = domain.QualityHDTV720p
				return result
			}
			result.Model.Quality = domain.QualitySDTV
			return result
		}
	}

	if sourceMatch == nil && remuxMatch && res != resUnknown {
		result.SourceDetectionSource = QualityDetectionUnknown
		switch res {
		case res480p:
			result.Model.Quality = domain.QualityBluray480p
			return result
		case res720p:
			result.Model.Quality = domain.QualityBluray720p
			return result
		case res2160p:
			result.Model.Quality = domain.QualityRemux2160p
			return result
		case res1080p:
			result.Model.Quality = domain.QualityRemux1080p
			return result
		}
	}

	if animeBlurayRegex.IsMatch(normalizedName) {
		result.SourceDetectionSource = QualityDetectionName
		if res == res360p || res == res480p || res == res540p || res == res576p || containsIgnoreCase(normalizedName, "480p") {
			result.ResolutionDetectionSource = QualityDetectionName
			result.Model.Quality = domain.QualityDVD
			return result
		}
		if res == res1080p || containsIgnoreCase(normalizedName, "1080p") {
			result.ResolutionDetectionSource = QualityDetectionName
			if remuxMatch {
				result.Model.Quality = domain.QualityRemux1080p
			} else {
				result.Model.Quality = domain.QualityBluray1080p
			}
			return result
		}
		if res == res2160p || containsIgnoreCase(normalizedName, "2160p") {
			result.ResolutionDetectionSource = QualityDetectionName
			if remuxMatch {
				result.Model.Quality = domain.QualityRemux2160p
			} else {
				result.Model.Quality = domain.QualityBluray2160p
			}
			return result
		}
		if remuxMatch && res != res720p {
			result.Model.Quality = domain.QualityRemux1080p
			return result
		}
		result.Model.Quality = domain.QualityBluray720p
		return result
	}

	if animeWebDLRegex.IsMatch(normalizedName) {
		result.SourceDetectionSource = QualityDetectionName
		if res == res360p || res == res480p || res == res540p || res == res576p || containsIgnoreCase(normalizedName, "480p") {
			result.ResolutionDetectionSource = QualityDetectionName
			result.Model.Quality = domain.QualityWEBDL480p
			return result
		}
		if res == res1080p || containsIgnoreCase(normalizedName, "1080p") {
			result.ResolutionDetectionSource = QualityDetectionName
			result.Model.Quality = domain.QualityWEBDL1080p
			return result
		}
		if res == res2160p || containsIgnoreCase(normalizedName, "2160p") {
			result.ResolutionDetectionSource = QualityDetectionName
			result.Model.Quality = domain.QualityWEBDL2160p
			return result
		}
		result.Model.Quality = domain.QualityWEBDL720p
		return result
	}

	if res != resUnknown {
		source := domain.QualitySourceUnknown
		modifier := domain.QualityModifierNone

		if remuxMatch {
			result.SourceDetectionSource = QualityDetectionName
			source = domain.QualitySourceBluray
			modifier = domain.QualityModifierRemux
		} else {
			q := qualityForExtension(lastDotExtension(name))
			if q.ID != domain.QualityUnknown.ID {
				result.SourceDetectionSource = QualityDetectionExtension
				source = q.Source
			}
		}

		findOrFallback := func(targetRes int, fallback domain.Quality) domain.Quality {
			if source == domain.QualitySourceUnknown {
				return fallback
			}
			if q, ok := domain.FindQuality(source, targetRes, modifier); ok {
				return q
			}
			return domain.QualityUnknown
		}

		switch res {
		case res2160p:
			result.ResolutionDetectionSource = QualityDetectionName
			result.Model.Quality = findOrFallback(2160, domain.QualityHDTV2160p)
			return result
		case res1080p:
			result.ResolutionDetectionSource = QualityDetectionName
			result.Model.Quality = findOrFallback(1080, domain.QualityHDTV1080p)
			return result
		case res720p:
			result.ResolutionDetectionSource = QualityDetectionName
			result.Model.Quality = findOrFallback(720, domain.QualityHDTV720p)
			return result
		case res360p, res480p, res540p, res576p:
			result.ResolutionDetectionSource = QualityDetectionName
			result.Model.Quality = findOrFallback(480, domain.QualitySDTV)
			return result
		}
	}

	if _, ok := groupValue(codecMatch, "x264"); ok {
		result.Model.Quality = domain.QualitySDTV
		return result
	}

	if containsIgnoreCase(normalizedName, "848x480") {
		result.ResolutionDetectionSource = QualityDetectionName
		switch {
		case strings.Contains(normalizedName, "dvd"):
			result.SourceDetectionSource = QualityDetectionName
			result.Model.Quality = domain.QualityDVD
		case containsIgnoreCase(normalizedName, "bluray"):
			result.SourceDetectionSource = QualityDetectionName
			result.Model.Quality = domain.QualityBluray480p
		default:
			result.Model.Quality = domain.QualitySDTV
		}
		return result
	}

	if containsIgnoreCase(normalizedName, "1280x720") {
		result.ResolutionDetectionSource = QualityDetectionName
		if containsIgnoreCase(normalizedName, "bluray") {
			result.SourceDetectionSource = QualityDetectionName
			result.Model.Quality = domain.QualityBluray720p
		} else {
			result.Model.Quality = domain.QualityHDTV720p
		}
		return result
	}

	if containsIgnoreCase(normalizedName, "1920x1080") {
		result.ResolutionDetectionSource = QualityDetectionName
		if containsIgnoreCase(normalizedName, "bluray") {
			result.SourceDetectionSource = QualityDetectionName
			result.Model.Quality = domain.QualityBluray1080p
		} else {
			result.Model.Quality = domain.QualityHDTV1080p
		}
		return result
	}

	if containsIgnoreCase(normalizedName, "bluray720p") {
		result.SourceDetectionSource = QualityDetectionName
		result.ResolutionDetectionSource = QualityDetectionName
		result.Model.Quality = domain.QualityBluray720p
		return result
	}

	if containsIgnoreCase(normalizedName, "bluray1080p") {
		result.SourceDetectionSource = QualityDetectionName
		result.ResolutionDetectionSource = QualityDetectionName
		result.Model.Quality = domain.QualityBluray1080p
		return result
	}

	if containsIgnoreCase(normalizedName, "bluray2160p") {
		result.SourceDetectionSource = QualityDetectionName
		result.ResolutionDetectionSource = QualityDetectionName
		result.Model.Quality = domain.QualityBluray2160p
		return result
	}

	if other := otherSourceMatch(normalizedName); other.ID != domain.QualityUnknown.ID {
		result.SourceDetectionSource = QualityDetectionName
		result.Model.Quality = other
	}

	return result
}

func parseResolution(name string) resolution {
	m := resolutionRegex.FindMatch(name)
	alt := alternativeResolutionRegex.FindMatch(name)

	if m == nil && alt == nil {
		return resUnknown
	}

	if _, ok := groupValue(m, "R360p"); ok {
		return res360p
	}
	if _, ok := groupValue(m, "R480p"); ok {
		return res480p
	}
	if _, ok := groupValue(m, "R540p"); ok {
		return res540p
	}
	if _, ok := groupValue(m, "R576p"); ok {
		return res576p
	}
	if _, ok := groupValue(m, "R720p"); ok {
		return res720p
	}
	if _, ok := groupValue(m, "R1080p"); ok {
		return res1080p
	}
	if _, ok := groupValue(m, "R2160p"); ok {
		return res2160p
	}
	if _, ok := groupValue(alt, "R2160p"); ok {
		return res2160p
	}
	return resUnknown
}

func otherSourceMatch(name string) domain.Quality {
	m := otherSourceRegex.FindMatch(name)
	if m == nil {
		return domain.QualityUnknown
	}
	if _, ok := groupValue(m, "sdtv"); ok {
		return domain.QualitySDTV
	}
	if _, ok := groupValue(m, "hdtv"); ok {
		return domain.QualityHDTV720p
	}
	return domain.QualityUnknown
}

func qualityForExtension(ext string) domain.Quality {
	if q, ok := mediaFileExtensions[strings.ToLower(ext)]; ok {
		return q
	}
	return domain.QualityUnknown
}

func standardPathExtension(p string) string {
	lastSlash := strings.LastIndexAny(p, `/\`)
	lastDot := strings.LastIndexByte(p, '.')
	if lastDot == -1 || lastDot <= lastSlash || lastDot == len(p)-1 {
		return ""
	}
	return p[lastDot:]
}

func lastDotExtension(p string) string {
	idx := strings.LastIndexByte(p, '.')
	if idx == -1 || idx == len(p)-1 {
		return ""
	}
	return p[idx:]
}

func containsIgnoreCase(s, substr string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(substr))
}

func hasAnyGroup(m *regexp2.Match, names ...string) bool {
	for _, n := range names {
		if _, ok := groupValue(m, n); ok {
			return true
		}
	}
	return false
}
