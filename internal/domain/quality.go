package domain

import (
	"fmt"
	"strings"
)

// QualitySource identifies the media capture or distribution source.
type QualitySource string

const (
	QualitySourceUnknown   QualitySource = "unknown"
	QualitySourceCAM       QualitySource = "cam"
	QualitySourceTelesync  QualitySource = "telesync"
	QualitySourceTelecine  QualitySource = "telecine"
	QualitySourceWorkprint QualitySource = "workprint"
	QualitySourceDVD       QualitySource = "dvd"
	QualitySourceTV        QualitySource = "tv"
	QualitySourceTVRaw     QualitySource = "tvraw"
	QualitySourceWEBDL     QualitySource = "webdl"
	QualitySourceWEBRip    QualitySource = "webrip"
	QualitySourceBluray    QualitySource = "bluray"
	QualitySourceBlurayRaw QualitySource = "blurayraw"
)

var validQualitySources = map[QualitySource]int{
	QualitySourceUnknown:   0,
	QualitySourceCAM:       1,
	QualitySourceTelesync:  2,
	QualitySourceTelecine:  3,
	QualitySourceWorkprint: 4,
	QualitySourceDVD:       5,
	QualitySourceTV:        6,
	QualitySourceWEBDL:     7,
	QualitySourceWEBRip:    8,
	QualitySourceBluray:    9,
}

var qualitySourceByRadarrID = map[int]QualitySource{
	0: QualitySourceUnknown,
	1: QualitySourceCAM,
	2: QualitySourceTelesync,
	3: QualitySourceTelecine,
	4: QualitySourceWorkprint,
	5: QualitySourceDVD,
	6: QualitySourceTV,
	7: QualitySourceWEBDL,
	8: QualitySourceWEBRip,
	9: QualitySourceBluray,
}

// Valid reports whether s is a recognized canonical Radarr QualitySource.
func (s QualitySource) Valid() bool {
	_, ok := validQualitySources[s]
	return ok
}

// ValidForCustomFormat reports whether s is a recognized QualitySource for custom format
// specifications, including Sonarr-only raw variants (tvraw, blurayraw).
func (s QualitySource) ValidForCustomFormat() bool {
	return s.Valid() || s == QualitySourceTVRaw || s == QualitySourceBlurayRaw
}

// RadarrID returns Radarr's numeric QualitySource enum value.
func (s QualitySource) RadarrID() (int, bool) {
	id, ok := validQualitySources[s]
	return id, ok
}

// QualitySourceFromRadarrID resolves Radarr's numeric QualitySource enum value.
func QualitySourceFromRadarrID(id int) (QualitySource, bool) {
	s, ok := qualitySourceByRadarrID[id]
	return s, ok
}

// SonarrID returns Sonarr's numeric QualitySource enum value, if one exists.
func (s QualitySource) SonarrID() (int, bool) {
	switch s {
	case QualitySourceUnknown:
		return 0, true
	case QualitySourceTV:
		return 1, true
	case QualitySourceTVRaw:
		return 2, true
	case QualitySourceWEBDL:
		return 3, true
	case QualitySourceWEBRip:
		return 4, true
	case QualitySourceDVD:
		return 5, true
	case QualitySourceBluray:
		return 6, true
	case QualitySourceBlurayRaw:
		return 7, true
	default:
		return 0, false
	}
}

// QualitySourceFromSonarrID resolves Sonarr's numeric QualitySource enum value (0..7).
func QualitySourceFromSonarrID(id int) (QualitySource, bool) {
	switch id {
	case 0:
		return QualitySourceUnknown, true
	case 1:
		return QualitySourceTV, true
	case 2:
		return QualitySourceTVRaw, true
	case 3:
		return QualitySourceWEBDL, true
	case 4:
		return QualitySourceWEBRip, true
	case 5:
		return QualitySourceDVD, true
	case 6:
		return QualitySourceBluray, true
	case 7:
		return QualitySourceBlurayRaw, true
	default:
		return "", false
	}
}

// QualitySourceFromSonarrName resolves Sonarr aliases and canonical source names used by imports.
func QualitySourceFromSonarrName(name string) (QualitySource, bool) {
	normalized := strings.ToLower(strings.TrimSpace(name))
	switch normalized {
	case "unknown":
		return QualitySourceUnknown, true
	case "television", "tv":
		return QualitySourceTV, true
	case "televisionraw", "tvraw":
		return QualitySourceTVRaw, true
	case "web", "webdl":
		return QualitySourceWEBDL, true
	case "webrip":
		return QualitySourceWEBRip, true
	case "dvd":
		return QualitySourceDVD, true
	case "bluray":
		return QualitySourceBluray, true
	case "blurayraw":
		return QualitySourceBlurayRaw, true
	default:
		if source := QualitySource(normalized); source.Valid() {
			return source, true
		}
		return "", false
	}
}

// QualityModifier identifies special release variants such as remux or screener.
type QualityModifier string

const (
	QualityModifierNone     QualityModifier = "none"
	QualityModifierRegional QualityModifier = "regional"
	QualityModifierScreener QualityModifier = "screener"
	QualityModifierRawHD    QualityModifier = "rawhd"
	QualityModifierBRDisk   QualityModifier = "brdisk"
	QualityModifierRemux    QualityModifier = "remux"
)

var validQualityModifiers = map[QualityModifier]int{
	QualityModifierNone:     0,
	QualityModifierRegional: 1,
	QualityModifierScreener: 2,
	QualityModifierRawHD:    3,
	QualityModifierBRDisk:   4,
	QualityModifierRemux:    5,
}

var qualityModifierByRadarrID = map[int]QualityModifier{
	0: QualityModifierNone,
	1: QualityModifierRegional,
	2: QualityModifierScreener,
	3: QualityModifierRawHD,
	4: QualityModifierBRDisk,
	5: QualityModifierRemux,
}

// Valid reports whether m is a recognized QualityModifier.
func (m QualityModifier) Valid() bool {
	_, ok := validQualityModifiers[m]
	return ok
}

// RadarrID returns Radarr's numeric Modifier enum value.
func (m QualityModifier) RadarrID() (int, bool) {
	id, ok := validQualityModifiers[m]
	return id, ok
}

// QualityModifierFromRadarrID resolves Radarr's numeric Modifier enum value.
func QualityModifierFromRadarrID(id int) (QualityModifier, bool) {
	m, ok := qualityModifierByRadarrID[id]
	return m, ok
}

// Revision represents release revision precedence (REAL > PROPER/version).
type Revision struct {
	Version  int  `json:"version"`
	Real     int  `json:"real"`
	IsRepack bool `json:"isRepack"`
}

// NewRevision returns a default v1 revision.
func NewRevision() Revision {
	return Revision{Version: 1}
}

// Compare compares two revisions according to Radarr precedence: Real first, then Version.
// Returns -1 if r < other, 0 if equal, 1 if r > other.
func (r Revision) Compare(other Revision) int {
	if r.Real != other.Real {
		if r.Real > other.Real {
			return 1
		}
		return -1
	}
	if r.Version != other.Version {
		if r.Version > other.Version {
			return 1
		}
		return -1
	}
	return 0
}

// String formats the revision concisely (e.g. "v1" or "v2 Real:1").
func (r Revision) String() string {
	if r.Real > 0 {
		return fmt.Sprintf("v%d Real:%d", r.Version, r.Real)
	}
	return fmt.Sprintf("v%d", r.Version)
}

// Quality represents a canonical Radarr quality entry.
type Quality struct {
	ID         int             `json:"id"`
	Name       string          `json:"name"`
	Source     QualitySource   `json:"source"`
	Resolution int             `json:"resolution"`
	Modifier   QualityModifier `json:"modifier"`
}

// QualityModel pairs a Quality with its Revision.
type QualityModel struct {
	Quality  Quality  `json:"quality"`
	Revision Revision `json:"revision"`
}

// NewQualityModel creates a QualityModel with a default v1 revision when zero.
func NewQualityModel(q Quality, rev Revision) QualityModel {
	if rev.Version == 0 && rev.Real == 0 && !rev.IsRepack {
		rev.Version = 1
	}
	return QualityModel{Quality: q, Revision: rev}
}

// Canonical Radarr quality constants matching Quality.cs IDs 0..31.
var (
	QualityUnknown     = Quality{ID: 0, Name: "Unknown", Source: QualitySourceUnknown, Resolution: 0, Modifier: QualityModifierNone}
	QualitySDTV        = Quality{ID: 1, Name: "SDTV", Source: QualitySourceTV, Resolution: 480, Modifier: QualityModifierNone}
	QualityDVD         = Quality{ID: 2, Name: "DVD", Source: QualitySourceDVD, Resolution: 0, Modifier: QualityModifierNone}
	QualityWEBDL1080p  = Quality{ID: 3, Name: "WEBDL-1080p", Source: QualitySourceWEBDL, Resolution: 1080, Modifier: QualityModifierNone}
	QualityHDTV720p    = Quality{ID: 4, Name: "HDTV-720p", Source: QualitySourceTV, Resolution: 720, Modifier: QualityModifierNone}
	QualityWEBDL720p   = Quality{ID: 5, Name: "WEBDL-720p", Source: QualitySourceWEBDL, Resolution: 720, Modifier: QualityModifierNone}
	QualityBluray720p  = Quality{ID: 6, Name: "Bluray-720p", Source: QualitySourceBluray, Resolution: 720, Modifier: QualityModifierNone}
	QualityBluray1080p = Quality{ID: 7, Name: "Bluray-1080p", Source: QualitySourceBluray, Resolution: 1080, Modifier: QualityModifierNone}
	QualityWEBDL480p   = Quality{ID: 8, Name: "WEBDL-480p", Source: QualitySourceWEBDL, Resolution: 480, Modifier: QualityModifierNone}
	QualityHDTV1080p   = Quality{ID: 9, Name: "HDTV-1080p", Source: QualitySourceTV, Resolution: 1080, Modifier: QualityModifierNone}
	QualityRAWHD       = Quality{ID: 10, Name: "Raw-HD", Source: QualitySourceTV, Resolution: 1080, Modifier: QualityModifierRawHD}
	QualityWEBRip480p  = Quality{ID: 12, Name: "WEBRip-480p", Source: QualitySourceWEBRip, Resolution: 480, Modifier: QualityModifierNone}
	QualityWEBRip720p  = Quality{ID: 14, Name: "WEBRip-720p", Source: QualitySourceWEBRip, Resolution: 720, Modifier: QualityModifierNone}
	QualityWEBRip1080p = Quality{ID: 15, Name: "WEBRip-1080p", Source: QualitySourceWEBRip, Resolution: 1080, Modifier: QualityModifierNone}
	QualityHDTV2160p   = Quality{ID: 16, Name: "HDTV-2160p", Source: QualitySourceTV, Resolution: 2160, Modifier: QualityModifierNone}
	QualityWEBRip2160p = Quality{ID: 17, Name: "WEBRip-2160p", Source: QualitySourceWEBRip, Resolution: 2160, Modifier: QualityModifierNone}
	QualityWEBDL2160p  = Quality{ID: 18, Name: "WEBDL-2160p", Source: QualitySourceWEBDL, Resolution: 2160, Modifier: QualityModifierNone}
	QualityBluray2160p = Quality{ID: 19, Name: "Bluray-2160p", Source: QualitySourceBluray, Resolution: 2160, Modifier: QualityModifierNone}
	QualityBluray480p  = Quality{ID: 20, Name: "Bluray-480p", Source: QualitySourceBluray, Resolution: 480, Modifier: QualityModifierNone}
	QualityBluray576p  = Quality{ID: 21, Name: "Bluray-576p", Source: QualitySourceBluray, Resolution: 576, Modifier: QualityModifierNone}
	QualityBRDISK      = Quality{ID: 22, Name: "BR-DISK", Source: QualitySourceBluray, Resolution: 1080, Modifier: QualityModifierBRDisk}
	QualityDVDR        = Quality{ID: 23, Name: "DVD-R", Source: QualitySourceDVD, Resolution: 480, Modifier: QualityModifierRemux}
	QualityWorkprint   = Quality{ID: 24, Name: "WORKPRINT", Source: QualitySourceWorkprint, Resolution: 0, Modifier: QualityModifierNone}
	QualityCAM         = Quality{ID: 25, Name: "CAM", Source: QualitySourceCAM, Resolution: 0, Modifier: QualityModifierNone}
	QualityTelesync    = Quality{ID: 26, Name: "TELESYNC", Source: QualitySourceTelesync, Resolution: 0, Modifier: QualityModifierNone}
	QualityTelecine    = Quality{ID: 27, Name: "TELECINE", Source: QualitySourceTelecine, Resolution: 0, Modifier: QualityModifierNone}
	QualityDVDSCR      = Quality{ID: 28, Name: "DVDSCR", Source: QualitySourceDVD, Resolution: 480, Modifier: QualityModifierScreener}
	QualityRegional    = Quality{ID: 29, Name: "REGIONAL", Source: QualitySourceDVD, Resolution: 480, Modifier: QualityModifierRegional}
	QualityRemux1080p  = Quality{ID: 30, Name: "Remux-1080p", Source: QualitySourceBluray, Resolution: 1080, Modifier: QualityModifierRemux}
	QualityRemux2160p  = Quality{ID: 31, Name: "Remux-2160p", Source: QualitySourceBluray, Resolution: 2160, Modifier: QualityModifierRemux}
)

var allQualities = []Quality{
	QualityUnknown,
	QualityWorkprint,
	QualityCAM,
	QualityTelesync,
	QualityTelecine,
	QualityDVDSCR,
	QualityRegional,
	QualitySDTV,
	QualityDVD,
	QualityDVDR,
	QualityHDTV720p,
	QualityHDTV1080p,
	QualityHDTV2160p,
	QualityWEBDL480p,
	QualityWEBDL720p,
	QualityWEBDL1080p,
	QualityWEBDL2160p,
	QualityWEBRip480p,
	QualityWEBRip720p,
	QualityWEBRip1080p,
	QualityWEBRip2160p,
	QualityBluray480p,
	QualityBluray576p,
	QualityBluray720p,
	QualityBluray1080p,
	QualityBluray2160p,
	QualityRemux1080p,
	QualityRemux2160p,
	QualityBRDISK,
	QualityRAWHD,
}

type qualityKey struct {
	source     QualitySource
	resolution int
	modifier   QualityModifier
}

var (
	qualitiesByID  map[int]Quality
	qualitiesByKey map[qualityKey]Quality
)

func init() {
	qualitiesByID = make(map[int]Quality, len(allQualities))
	qualitiesByKey = make(map[qualityKey]Quality, len(allQualities))
	for _, q := range allQualities {
		qualitiesByID[q.ID] = q
		qualitiesByKey[qualityKey{
			source:     q.Source,
			resolution: q.Resolution,
			modifier:   q.Modifier,
		}] = q
	}
}

// AllQualities returns a copy of all canonical Radarr qualities.
func AllQualities() []Quality {
	out := make([]Quality, len(allQualities))
	copy(out, allQualities)
	return out
}

// QualityByID looks up a canonical quality by its Radarr numeric ID.
func QualityByID(id int) (Quality, bool) {
	q, ok := qualitiesByID[id]
	return q, ok
}

// FindQuality looks up a canonical quality by source, resolution, and modifier.
func FindQuality(source QualitySource, resolution int, modifier QualityModifier) (Quality, bool) {
	if modifier == "" {
		modifier = QualityModifierNone
	}
	q, ok := qualitiesByKey[qualityKey{
		source:     source,
		resolution: resolution,
		modifier:   modifier,
	}]
	return q, ok
}

// QualityDefinition specifies allowed size bounds (in MB per minute) for a Quality.
type QualityDefinition struct {
	ID            int64    `json:"id"`
	Quality       Quality  `json:"quality"`
	Title         string   `json:"title"`
	GroupName     string   `json:"groupName,omitempty"`
	Weight        int      `json:"weight"`
	MinSize       float64  `json:"minSize"`
	MaxSize       *float64 `json:"maxSize"`
	PreferredSize *float64 `json:"preferredSize"`
}

func f64Ptr(v float64) *float64 {
	return &v
}

// DefaultQualityDefinitions returns Radarr's default QualityDefinitions in canonical weight order.
func DefaultQualityDefinitions() []QualityDefinition {
	return []QualityDefinition{
		{Quality: QualityUnknown, Title: QualityUnknown.Name, Weight: 1, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityWorkprint, Title: QualityWorkprint.Name, Weight: 2, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityCAM, Title: QualityCAM.Name, Weight: 3, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityTelesync, Title: QualityTelesync.Name, Weight: 4, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityTelecine, Title: QualityTelecine.Name, Weight: 5, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityRegional, Title: QualityRegional.Name, Weight: 6, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityDVDSCR, Title: QualityDVDSCR.Name, Weight: 7, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualitySDTV, Title: QualitySDTV.Name, Weight: 8, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityDVD, Title: QualityDVD.Name, Weight: 9, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityDVDR, Title: QualityDVDR.Name, Weight: 10, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityWEBDL480p, Title: QualityWEBDL480p.Name, GroupName: "WEB 480p", Weight: 11, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityWEBRip480p, Title: QualityWEBRip480p.Name, GroupName: "WEB 480p", Weight: 11, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityBluray480p, Title: QualityBluray480p.Name, Weight: 12, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityBluray576p, Title: QualityBluray576p.Name, Weight: 13, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityHDTV720p, Title: QualityHDTV720p.Name, Weight: 14, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityWEBDL720p, Title: QualityWEBDL720p.Name, GroupName: "WEB 720p", Weight: 15, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityWEBRip720p, Title: QualityWEBRip720p.Name, GroupName: "WEB 720p", Weight: 15, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityBluray720p, Title: QualityBluray720p.Name, Weight: 16, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityHDTV1080p, Title: QualityHDTV1080p.Name, Weight: 17, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityWEBDL1080p, Title: QualityWEBDL1080p.Name, GroupName: "WEB 1080p", Weight: 18, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityWEBRip1080p, Title: QualityWEBRip1080p.Name, GroupName: "WEB 1080p", Weight: 18, MinSize: 0, MaxSize: f64Ptr(100), PreferredSize: f64Ptr(95)},
		{Quality: QualityBluray1080p, Title: QualityBluray1080p.Name, Weight: 19, MinSize: 0, MaxSize: nil, PreferredSize: nil},
		{Quality: QualityRemux1080p, Title: QualityRemux1080p.Name, Weight: 20, MinSize: 0, MaxSize: nil, PreferredSize: nil},
		{Quality: QualityHDTV2160p, Title: QualityHDTV2160p.Name, Weight: 21, MinSize: 0, MaxSize: nil, PreferredSize: nil},
		{Quality: QualityWEBDL2160p, Title: QualityWEBDL2160p.Name, GroupName: "WEB 2160p", Weight: 22, MinSize: 0, MaxSize: nil, PreferredSize: nil},
		{Quality: QualityWEBRip2160p, Title: QualityWEBRip2160p.Name, GroupName: "WEB 2160p", Weight: 22, MinSize: 0, MaxSize: nil, PreferredSize: nil},
		{Quality: QualityBluray2160p, Title: QualityBluray2160p.Name, Weight: 23, MinSize: 0, MaxSize: nil, PreferredSize: nil},
		{Quality: QualityRemux2160p, Title: QualityRemux2160p.Name, Weight: 24, MinSize: 0, MaxSize: nil, PreferredSize: nil},
		{Quality: QualityBRDISK, Title: QualityBRDISK.Name, Weight: 25, MinSize: 0, MaxSize: nil, PreferredSize: nil},
		{Quality: QualityRAWHD, Title: QualityRAWHD.Name, Weight: 26, MinSize: 0, MaxSize: nil, PreferredSize: nil},
	}
}
