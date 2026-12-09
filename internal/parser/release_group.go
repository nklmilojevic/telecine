package parser

import (
	"strconv"
	"strings"

	"github.com/dlclark/regexp2"
)

var (
	releaseGroupRegex = mustCompile(
		`-(?<releasegroup>[a-z0-9]+(?<part2>-[a-z0-9]+)?(?!.+?(?:480p|576p|720p|1080p|2160p)))(?<!(?:WEB-(DL|Rip)|Blu-Ray|480p|576p|720p|1080p|2160p|DTS-HD|DTS-X|DTS-MA|DTS-ES|-ES|-EN|-CAT|-ENG|-JAP|-GER|-FRA|-FRE|-ITA|-HDRip|\d{1,2}-bit|[ ._]\d{4}-\d{2}|-\d{2}|tmdb(id)?-(?<tmdbid>\d+)|(?<imdbid>tt\d{7,8}))(?:\k<part2>)?)(?:\b|[-._ ]|$)|[-._ ]\[(?<releasegroup>[a-z0-9]+)\]$`,
		regexp2.IgnoreCase,
	)

	invalidReleaseGroupRegex = mustCompile(`^([se]\d+|[0-9a-f]{8})$`, regexp2.IgnoreCase)

	animeReleaseGroupRegex = mustCompile(
		`^(?:\[(?<subgroup>(?!\s).+?(?<!\s))\](?:_|-|\s|\.)?)`,
		regexp2.IgnoreCase,
	)

	exceptionReleaseGroupRegexExact = mustCompile(
		`\b(?<releasegroup>KRaLiMaRKo|E\.N\.D|D\-Z0N3|Koten_Gars|BluDragon|ZØNEHD|HQMUX|VARYG|YIFY|YTS(.(MX|LT|AG))?|TMd|Eml HDTeam|LMain|DarQ|BEN THE MEN|TAoE|QxR|126811)\b`,
		regexp2.IgnoreCase,
	)

	exceptionReleaseGroupRegex = mustCompile(
		`(?<=[._ \[])(?<releasegroup>(Silence|afm72|Panda|Ghost|MONOLITH|Tigole|Joy|ImE|UTR|t3nzin|Anime Time|Project Angel|Hakata Ramen|HONE|GiLG|Vyndros|SEV|Garshasp|Kappa|Natty|RCVR|SAMPA|YOGI|r00t|EDGE2020|RZeroX|FreetheFish|Anna|Bandi|Qman|theincognito|HDO|DusIctv|DHD|CtrlHD|-ZR-|ADC|XZVN|RH|Kametsu|Celdra)(?=\]|\)))`,
		regexp2.IgnoreCase,
	)

	cleanReleaseGroupRegex = newRegexReplace(
		`(-(RP|1|NZBGeek|Obfuscated|Obfuscation|Scrambled|sample|Pre|postbot|xpost|Rakuv[a-z0-9]*|WhiteRev|BUYMORE|AsRequested|AlternativeToRequested|GEROV|Z0iDS3N|Chamele0n|4P|4Planet|AlteZachen|RePACKPOST))+$`,
		"",
		regexp2.IgnoreCase,
	)
)

// ParseReleaseGroup extracts the release group name from a release title or filename.
// Returns an empty string if no release group can be determined.
func ParseReleaseGroup(title string) string {
	title = strings.TrimSpace(title)
	title = removeFileExtension(title)
	title = websitePrefixRegex.Replace(title)
	title = cleanTorrentSuffixRegex.Replace(title)

	if m := animeReleaseGroupRegex.FindMatch(title); m != nil {
		if subgroup, ok := groupValue(m, "subgroup"); ok {
			return subgroup
		}
	}

	title = cleanReleaseGroupRegex.Replace(title)

	if matches := exceptionReleaseGroupRegexExact.FindAll(title); len(matches) > 0 {
		last := matches[len(matches)-1]
		if grp, ok := groupValue(last, "releasegroup"); ok {
			return grp
		}
	}

	if matches := exceptionReleaseGroupRegex.FindAll(title); len(matches) > 0 {
		last := matches[len(matches)-1]
		if grp, ok := groupValue(last, "releasegroup"); ok {
			return grp
		}
	}

	if matches := releaseGroupRegex.FindAll(title); len(matches) > 0 {
		last := matches[len(matches)-1]
		grp, ok := groupValue(last, "releasegroup")
		if !ok {
			return ""
		}
		if _, err := strconv.Atoi(grp); err == nil {
			return ""
		}
		if invalidReleaseGroupRegex.IsMatch(grp) {
			return ""
		}
		return grp
	}

	return ""
}
