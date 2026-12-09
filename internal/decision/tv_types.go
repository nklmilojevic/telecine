package decision

import (
	"slices"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
)

// SeasonPackUpgradeType controls how season packs are evaluated against existing episode files.
type SeasonPackUpgradeType int

const (
	SeasonPackUpgradeAll       SeasonPackUpgradeType = 0
	SeasonPackUpgradeThreshold SeasonPackUpgradeType = 1
	SeasonPackUpgradeAny       SeasonPackUpgradeType = 2
)

// QualitySizeBounds overrides per-minute size limits (in MiB/min) for a quality or quality group.
type QualitySizeBounds struct {
	MinSize       float64  `json:"minSize"`
	MaxSize       *float64 `json:"maxSize,omitempty"`
	PreferredSize *float64 `json:"preferredSize,omitempty"`
}

// EpisodeHistoryRecord captures a past download/import event for an episode.
type EpisodeHistoryRecord struct {
	ID                   int64                   `json:"id"`
	SeriesID             int64                   `json:"seriesId"`
	EpisodeID            int64                   `json:"episodeId"`
	SourceTitle          string                  `json:"sourceTitle"`
	Quality              domain.QualityModel     `json:"quality"`
	Languages            []domain.Language       `json:"languages,omitempty"`
	EventType            domain.HistoryEventType `json:"eventType"`
	DownloadID           string                  `json:"downloadId,omitempty"`
	Date                 time.Time               `json:"date"`
	MatchedCustomFormats []domain.CustomFormat   `json:"matchedCustomFormats,omitempty"`
}

// EpisodeSearchKind classifies the search criteria mode used for TV release evaluation.
type EpisodeSearchKind string

const (
	EpisodeSearchUnknown EpisodeSearchKind = ""
	EpisodeSearchSeries  EpisodeSearchKind = "series"
	EpisodeSearchSeason  EpisodeSearchKind = "season"
	EpisodeSearchSingle  EpisodeSearchKind = "single"
	EpisodeSearchAnime   EpisodeSearchKind = "anime"
	EpisodeSearchDaily   EpisodeSearchKind = "daily"
)

// EpisodeSearchCriteria describes an active TV search context and its requested episodes.
type EpisodeSearchCriteria struct {
	Kind                  EpisodeSearchKind `json:"kind,omitempty"`
	SeriesID              int64             `json:"seriesId,omitempty"`
	SeasonNumber          int               `json:"seasonNumber,omitempty"`
	EpisodeNumber         int               `json:"episodeNumber,omitempty"`
	Episodes              []domain.Episode  `json:"episodes,omitempty"`
	EpisodeIDs            []int64           `json:"episodeIds,omitempty"`
	MonitoredEpisodesOnly bool              `json:"monitoredEpisodesOnly,omitempty"`
	IsSeasonSearch        bool              `json:"isSeasonSearch,omitempty"`
	UserInvokedSearch     bool              `json:"userInvokedSearch,omitempty"`
	InteractiveSearch     bool              `json:"interactiveSearch,omitempty"`
}

// RemoteEpisode holds a mapped TV release, its parsed episode info, and matched series/episodes.
type RemoteEpisode struct {
	Release                             domain.ReleaseInfo          `json:"release"`
	ParsedEpisodeInfo                   *domain.ParsedEpisodeInfo   `json:"parsedEpisodeInfo,omitempty"`
	Series                              *domain.Series              `json:"series,omitempty"`
	Episodes                            []domain.Episode            `json:"episodes,omitempty"`
	EpisodeFiles                        []domain.EpisodeFile        `json:"episodeFiles,omitempty"`
	CustomFormats                       []domain.CustomFormat       `json:"customFormats,omitempty"`
	CustomFormatScore                   int                         `json:"customFormatScore"`
	MappedFromSearch                    bool                        `json:"mappedFromSearch"`
	DownloadAllowed                     bool                        `json:"downloadAllowed"`
	Languages                           []domain.Language           `json:"languages,omitempty"`
	SeasonNumbers                       []int                       `json:"seasonNumbers,omitempty"`
	MappedSeasonNumber                  int                         `json:"mappedSeasonNumber,omitempty"`
	SeasonSearchMaximumSingleEpisodeAge int                         `json:"seasonSearchMaximumSingleEpisodeAge,omitempty"`
	ReleaseSource                       ReleaseSource               `json:"releaseSource,omitempty"`
	TrackedState                        domain.TrackedDownloadState `json:"trackedState,omitempty"`
	FailedPending                       bool                        `json:"failedPending,omitempty"`
	QueueSize                           int64                       `json:"queueSize,omitempty"`
	SceneMappingOrigin                  string                      `json:"sceneMappingOrigin,omitempty"`
	SceneMappingComment                 string                      `json:"sceneMappingComment,omitempty"`
	AmbiguousSeries                     []domain.Series             `json:"ambiguousSeries,omitempty"`
	MatchesAnotherSeriesTVDBID          *int                        `json:"matchesAnotherSeriesTvdbId,omitempty"`
}

// EffectiveParsed returns ParsedEpisodeInfo or an empty value when nil.
func (r RemoteEpisode) EffectiveParsed() domain.ParsedEpisodeInfo {
	if r.ParsedEpisodeInfo == nil {
		return domain.ParsedEpisodeInfo{}
	}
	return *r.ParsedEpisodeInfo
}

// EffectiveLanguages returns Languages, falling back to ParsedEpisodeInfo.Languages and Release.Languages.
func (r RemoteEpisode) EffectiveLanguages() []domain.Language {
	if len(r.Languages) > 0 {
		return r.Languages
	}
	if r.ParsedEpisodeInfo != nil && len(r.ParsedEpisodeInfo.Languages) > 0 {
		return r.ParsedEpisodeInfo.Languages
	}
	return r.Release.Languages
}

// EffectiveSeasonNumbers returns the explicit SeasonNumbers slice or falls back to ParsedEpisodeInfo.SeasonNumber.
func (r RemoteEpisode) EffectiveSeasonNumbers() []int {
	if len(r.SeasonNumbers) > 0 {
		return r.SeasonNumbers
	}
	if r.ParsedEpisodeInfo != nil && (r.ParsedEpisodeInfo.SeasonNumber > 0 || r.ParsedEpisodeInfo.Special || r.ParsedEpisodeInfo.FullSeason) {
		return []int{r.ParsedEpisodeInfo.SeasonNumber}
	}
	return nil
}

// ExistingEpisodeFiles returns the EpisodeFiles belonging to matched Episodes that currently have a file on disk.
func (r RemoteEpisode) ExistingEpisodeFiles() []domain.EpisodeFile {
	if len(r.EpisodeFiles) == 0 || len(r.Episodes) == 0 {
		return nil
	}

	byID := make(map[int64]domain.EpisodeFile, len(r.EpisodeFiles))
	var unkeyed []domain.EpisodeFile
	for _, f := range r.EpisodeFiles {
		if f.ID > 0 {
			byID[f.ID] = f
		} else {
			unkeyed = append(unkeyed, f)
		}
	}

	var files []domain.EpisodeFile
	unkeyedIdx := 0
	for _, ep := range r.Episodes {
		if !ep.HasFile() {
			continue
		}
		if f, ok := byID[*ep.EpisodeFileID]; ok {
			files = append(files, f)
			continue
		}
		if unkeyedIdx < len(unkeyed) {
			files = append(files, unkeyed[unkeyedIdx])
			unkeyedIdx++
		}
	}
	return files
}

// EpisodeDecisionContext is the read-only snapshot passed to TV episode decision specifications and ranking.
type EpisodeDecisionContext struct {
	Profile                              domain.QualityProfile
	Profiles                             map[int64]domain.QualityProfile
	QualityDefinitions                   map[int]domain.QualityDefinition
	QualityProfileItemSizes              map[int]QualitySizeBounds
	CustomFormats                        []domain.CustomFormat
	FormatEvaluator                      *customformat.Evaluator
	DelayProfiles                        []DelayProfile
	DelayProfile                         *DelayProfile
	ReleaseProfiles                      []ReleaseProfile
	Indexer                              *domain.IndexerConfig
	Indexers                             map[int64]domain.IndexerConfig
	BlockedIndexers                      map[int64]time.Time
	Blocklist                            []domain.BlocklistItem
	Queue                                []RemoteEpisode
	Pending                              []RemoteEpisode
	History                              []EpisodeHistoryRecord
	HistoryCustomFormats                 map[int64][]domain.CustomFormat
	EpisodeFileCustomFormats             map[int64][]domain.CustomFormat
	SeriesList                           []domain.Series
	EpisodesBySeries                     map[int64][]domain.Episode
	SeasonEpisodes                       map[int][]domain.Episode
	EpisodesByFileID                     map[int64][]domain.Episode
	MissingEpisodeFileIDs                map[int64]bool
	ExistingFilePaths                    map[string]bool
	FreeSpaceBytes                       *int64
	MinimumFreeSpaceBytes                int64
	SkipFreeSpaceCheck                   bool
	RetentionDays                        int
	MaximumSizeMB                        int64
	MinimumAgeMinutes                    int
	PropersAndRepacksMode                ProperDownloadType
	SkipRedownload                       bool
	AutoUnmonitorPreviouslyDownloadedEps bool
	EnableCompletedDownloadHandling      bool
	SeasonPackUpgrade                    SeasonPackUpgradeType
	SeasonPackUpgradeThreshold           float64
	IsPushedRelease                      bool
	SearchCriteria                       *EpisodeSearchCriteria
	Now                                  time.Time
}

// DefaultEpisodeDecisionContext returns an EpisodeDecisionContext initialized with Sonarr defaults.
func DefaultEpisodeDecisionContext() EpisodeDecisionContext {
	return EpisodeDecisionContext{
		EnableCompletedDownloadHandling: true,
		PropersAndRepacksMode:           ProperDownloadPreferAndUpgrade,
		SeasonPackUpgrade:               SeasonPackUpgradeAll,
		SeasonPackUpgradeThreshold:      100.0,
		MinimumFreeSpaceBytes:           100 * bytesPerMiB,
		Now:                             time.Now().UTC(),
	}
}

func (ctx EpisodeDecisionContext) effectiveNow() time.Time {
	if ctx.Now.IsZero() {
		return time.Now().UTC()
	}
	return ctx.Now.UTC()
}

func (ctx EpisodeDecisionContext) effectiveProfile(remote RemoteEpisode) domain.QualityProfile {
	if remote.Series != nil && remote.Series.QualityProfileID != 0 && len(ctx.Profiles) > 0 {
		if p, ok := ctx.Profiles[remote.Series.QualityProfileID]; ok {
			return p
		}
	}
	return ctx.Profile
}

func (ctx EpisodeDecisionContext) effectiveDelayProfile(tags []int64) DelayProfile {
	if len(ctx.DelayProfiles) > 0 {
		return BestDelayProfileForTags(ctx.DelayProfiles, tags)
	}
	if ctx.DelayProfile != nil {
		return *ctx.DelayProfile
	}
	return DefaultDelayProfile()
}

func (ctx EpisodeDecisionContext) effectiveIndexer(indexerID int64) (domain.IndexerConfig, bool) {
	if indexerID == 0 {
		return domain.IndexerConfig{}, false
	}
	if len(ctx.Indexers) > 0 {
		if idx, ok := ctx.Indexers[indexerID]; ok {
			return idx, true
		}
		return domain.IndexerConfig{}, false
	}
	if ctx.Indexer != nil && (ctx.Indexer.ID == 0 || ctx.Indexer.ID == indexerID) {
		return *ctx.Indexer, true
	}
	return domain.IndexerConfig{}, false
}

func (ctx EpisodeDecisionContext) effectiveQualityBounds(profile domain.QualityProfile, qualityID int) (QualitySizeBounds, bool) {
	if len(ctx.QualityProfileItemSizes) > 0 {
		if b, ok := ctx.QualityProfileItemSizes[qualityID]; ok {
			return b, true
		}
		idx, _ := ProfileQualityIndex(profile, qualityID, false)
		if idx >= 0 && idx < len(profile.Items) && profile.Items[idx].ID > 0 {
			if b, ok := ctx.QualityProfileItemSizes[profile.Items[idx].ID]; ok {
				return b, true
			}
		}
	}
	if len(ctx.QualityDefinitions) > 0 {
		if qd, ok := ctx.QualityDefinitions[qualityID]; ok {
			return QualitySizeBounds{MinSize: qd.MinSize, MaxSize: qd.MaxSize, PreferredSize: qd.PreferredSize}, true
		}
	}
	for _, qd := range domain.DefaultQualityDefinitions() {
		if qd.Quality.ID == qualityID {
			return QualitySizeBounds{MinSize: qd.MinSize, MaxSize: qd.MaxSize, PreferredSize: qd.PreferredSize}, true
		}
	}
	return QualitySizeBounds{}, false
}

func (ctx EpisodeDecisionContext) formatEvaluator() *customformat.Evaluator {
	if ctx.FormatEvaluator != nil {
		return ctx.FormatEvaluator
	}
	return customformat.NewEvaluator()
}

func (ctx EpisodeDecisionContext) isSearch() bool {
	return ctx.SearchCriteria != nil
}

func (ctx EpisodeDecisionContext) isUserInvokedSearch(remote RemoteEpisode) bool {
	if ctx.SearchCriteria != nil && ctx.SearchCriteria.UserInvokedSearch {
		return true
	}
	return remote.ReleaseSource == ReleaseSourceUserInvokedSearch
}

// EpisodeDecision represents the outcome of evaluating a RemoteEpisode against decision specifications.
type EpisodeDecision struct {
	RemoteEpisode       RemoteEpisode `json:"remoteEpisode"`
	Approved            bool          `json:"approved"`
	TemporarilyRejected bool          `json:"temporarilyRejected"`
	Rejections          []Rejection   `json:"rejections"`
}

func newEpisodeDecision(remote RemoteEpisode, rejections []Rejection) EpisodeDecision {
	approved := len(rejections) == 0
	tempRejected := false
	if len(rejections) > 0 {
		tempRejected = true
		for _, r := range rejections {
			if r.Type != RejectionTemporary {
				tempRejected = false
				break
			}
		}
	}
	if rejections == nil {
		rejections = []Rejection{}
	}
	return EpisodeDecision{
		RemoteEpisode:       remote,
		Approved:            approved,
		TemporarilyRejected: tempRejected,
		Rejections:          rejections,
	}
}

// EpisodeSpecification evaluates a single Sonarr download decision rule against a RemoteEpisode.
type EpisodeSpecification interface {
	Name() string
	Priority() SpecPriority
	IsSatisfiedBy(remote RemoteEpisode, ctx EpisodeDecisionContext) *Rejection
}

func episodeIDsIntersect(a, b []domain.Episode) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	ids := make([]int64, 0, len(a))
	for _, ep := range a {
		ids = append(ids, ep.ID)
	}
	for _, ep := range b {
		if slices.Contains(ids, ep.ID) {
			return true
		}
	}
	return false
}
