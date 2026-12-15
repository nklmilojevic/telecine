package decision

import (
	"slices"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
)

// SpecPriority controls evaluation grouping order in the decision engine.
// Lower priority groups execute first; if any specification in a group rejects,
// subsequent priority groups are skipped.
type SpecPriority int

const (
	PriorityDefault SpecPriority = 0
	PriorityDisk    SpecPriority = 1
)

// RejectionType classifies whether a rejection is permanent or temporary.
type RejectionType string

const (
	RejectionPermanent RejectionType = "permanent"
	RejectionTemporary RejectionType = "temporary"
)

// RejectionReason identifies the canonical Radarr rejection cause.
type RejectionReason string

const (
	RejectionUnknown                     RejectionReason = "unknown"
	RejectionUnknownMovie                RejectionReason = "unknown_movie"
	RejectionUnableToParse               RejectionReason = "unable_to_parse"
	RejectionError                       RejectionReason = "error"
	RejectionDecisionError               RejectionReason = "decision_error"
	RejectionAvailability                RejectionReason = "availability"
	RejectionMinimumAgeDelay             RejectionReason = "minimum_age_delay"
	RejectionMinimumAgeDelayPushed       RejectionReason = "minimum_age_delay_pushed"
	RejectionMovieNotMonitored           RejectionReason = "movie_not_monitored"
	RejectionHistoryRecentCutoffMet      RejectionReason = "history_recent_cutoff_met"
	RejectionHistoryCdhDisabledCutoffMet RejectionReason = "history_cdh_disabled_cutoff_met"
	RejectionHistoryHigherPreference     RejectionReason = "history_higher_preference"
	RejectionHistoryHigherRevision       RejectionReason = "history_higher_revision"
	RejectionHistoryCutoffMet            RejectionReason = "history_cutoff_met"
	RejectionHistoryCustomFormatCutoff   RejectionReason = "history_custom_format_cutoff_met"
	RejectionHistoryCustomFormatScore    RejectionReason = "history_custom_format_score"
	RejectionHistoryCustomFormatInc      RejectionReason = "history_custom_format_score_increment"
	RejectionHistoryUpgradesNotAllowed   RejectionReason = "history_upgrades_not_allowed"
	RejectionNoMatchingTag               RejectionReason = "no_matching_tag"
	RejectionPropersDisabled             RejectionReason = "propers_disabled"
	RejectionProperForOldFile            RejectionReason = "proper_for_old_file"
	RejectionWrongMovie                  RejectionReason = "wrong_movie"
	RejectionUnknownRuntime              RejectionReason = "unknown_runtime"
	RejectionBelowMinimumSize            RejectionReason = "below_minimum_size"
	RejectionAboveMaximumSize            RejectionReason = "above_maximum_size"
	RejectionAlreadyImportedSameHash     RejectionReason = "already_imported_same_hash"
	RejectionAlreadyImportedSameName     RejectionReason = "already_imported_same_name"
	RejectionIndexerDisabled             RejectionReason = "indexer_disabled"
	RejectionBlocklisted                 RejectionReason = "blocklisted"
	RejectionCustomFormatMinimumScore    RejectionReason = "custom_format_minimum_score"
	RejectionMinimumFreeSpace            RejectionReason = "minimum_free_space"
	RejectionHardcodeSubtitles           RejectionReason = "hardcode_subtitles"
	RejectionWantedLanguage              RejectionReason = "wanted_language"
	RejectionMaximumSizeExceeded         RejectionReason = "maximum_size_exceeded"
	RejectionMinimumAge                  RejectionReason = "minimum_age"
	RejectionMaximumAge                  RejectionReason = "maximum_age"
	RejectionSample                      RejectionReason = "sample"
	RejectionProtocolDisabled            RejectionReason = "protocol_disabled"
	RejectionQualityNotWanted            RejectionReason = "quality_not_wanted"
	RejectionQualityUpgradesDisabled     RejectionReason = "quality_upgrades_disabled"
	RejectionQueueHigherPreference       RejectionReason = "queue_higher_preference"
	RejectionQueueHigherRevision         RejectionReason = "queue_higher_revision"
	RejectionQueueCutoffMet              RejectionReason = "queue_cutoff_met"
	RejectionQueueCustomFormatCutoff     RejectionReason = "queue_custom_format_cutoff_met"
	RejectionQueueCustomFormatScore      RejectionReason = "queue_custom_format_score"
	RejectionQueueCustomFormatInc        RejectionReason = "queue_custom_format_score_increment"
	RejectionQueueUpgradesNotAllowed     RejectionReason = "queue_upgrades_not_allowed"
	RejectionQueuePropersDisabled        RejectionReason = "queue_propers_disabled"
	RejectionRaw                         RejectionReason = "raw"
	RejectionMustContainMissing          RejectionReason = "must_contain_missing"
	RejectionMustNotContainPresent       RejectionReason = "must_not_contain_present"
	RejectionRepackDisabled              RejectionReason = "repack_disabled"
	RejectionRepackUnknownReleaseGroup   RejectionReason = "repack_unknown_release_group"
	RejectionRepackReleaseGroupMismatch  RejectionReason = "repack_release_group_does_not_match"
	RejectionRequiredFlags               RejectionReason = "required_flags"
	RejectionMinimumSeeders              RejectionReason = "minimum_seeders"
	RejectionDiskHigherPreference        RejectionReason = "disk_higher_preference"
	RejectionDiskHigherRevision          RejectionReason = "disk_higher_revision"
	RejectionDiskCutoffMet               RejectionReason = "disk_cutoff_met"
	RejectionDiskCustomFormatCutoff      RejectionReason = "disk_custom_format_cutoff_met"
	RejectionDiskCustomFormatScore       RejectionReason = "disk_custom_format_score"
	RejectionDiskCustomFormatInc         RejectionReason = "disk_custom_format_score_increment"
	RejectionDiskUpgradesNotAllowed      RejectionReason = "disk_upgrades_not_allowed"

	RejectionUnknownSeries            RejectionReason = "unknown_series"
	RejectionUnknownEpisode           RejectionReason = "unknown_episode"
	RejectionMatchesAnotherSeries     RejectionReason = "matches_another_series"
	RejectionMultipleSeries           RejectionReason = "multiple_series"
	RejectionSeriesNotMonitored       RejectionReason = "series_not_monitored"
	RejectionEpisodeNotMonitored      RejectionReason = "episode_not_monitored"
	RejectionWrongEpisode             RejectionReason = "wrong_episode"
	RejectionWrongSeason              RejectionReason = "wrong_season"
	RejectionWrongSeries              RejectionReason = "wrong_series"
	RejectionFullSeason               RejectionReason = "full_season"
	RejectionFullSeasonNotAired       RejectionReason = "full_season_not_aired"
	RejectionMultiSeason              RejectionReason = "multi_season"
	RejectionUnknownReleaseGroup      RejectionReason = "unknown_release_group"
	RejectionReleaseGroupDoesNotMatch RejectionReason = "release_group_does_not_match"
	RejectionExistingFileHasMoreEps   RejectionReason = "existing_file_has_more_episodes"
	RejectionAmbiguousNumbering       RejectionReason = "ambiguous_numbering"
	RejectionNotSeasonPack            RejectionReason = "not_season_pack"
	RejectionSplitEpisode             RejectionReason = "split_episode"
	RejectionDiskNotUpgrade           RejectionReason = "disk_not_upgrade"
	RejectionBeforeAirDate            RejectionReason = "before_air_date"
)

// Rejection describes why a specification rejected a candidate release.
type Rejection struct {
	Code   RejectionReason `json:"code,omitempty"`
	Reason string          `json:"reason"`
	Type   RejectionType   `json:"type"`
}

func reject(code RejectionReason, reason string, typ RejectionType) *Rejection {
	return &Rejection{
		Code:   code,
		Reason: reason,
		Type:   typ,
	}
}

// UpgradeRejectReason identifies why a candidate cannot upgrade an existing quality.
type UpgradeRejectReason int

const (
	UpgradeRejectNone UpgradeRejectReason = iota
	UpgradeRejectBetterQuality
	UpgradeRejectBetterRevision
	UpgradeRejectQualityCutoff
	UpgradeRejectCustomFormatScore
	UpgradeRejectCustomFormatCutoff
	UpgradeRejectMinCustomFormatScore
	UpgradeRejectUpgradesNotAllowed
	// UpgradeRejectUnknownQuality: the candidate's quality could not be
	// identified, so nothing shows it is an upgrade.
	UpgradeRejectUnknownQuality
)

func (r UpgradeRejectReason) String() string {
	switch r {
	case UpgradeRejectNone:
		return "allowed"
	case UpgradeRejectBetterQuality:
		return "existing quality is higher"
	case UpgradeRejectBetterRevision:
		return "existing revision is equal or higher"
	case UpgradeRejectQualityCutoff:
		return "quality cutoff already met"
	case UpgradeRejectCustomFormatScore:
		return "custom format score is not an upgrade"
	case UpgradeRejectCustomFormatCutoff:
		return "custom format cutoff already met"
	case UpgradeRejectMinCustomFormatScore:
		return "custom format score below minimum upgrade threshold"
	case UpgradeRejectUpgradesNotAllowed:
		return "upgrades are not allowed by quality profile"
	case UpgradeRejectUnknownQuality:
		return "quality of the download is unknown"
	default:
		return "not an upgrade"
	}
}

// ProperDownloadType controls how PROPER and REPACK releases are handled.
type ProperDownloadType string

const (
	ProperDownloadPreferAndUpgrade ProperDownloadType = "preferAndUpgrade"
	ProperDownloadDoNotUpgrade     ProperDownloadType = "doNotUpgrade"
	ProperDownloadDoNotPrefer      ProperDownloadType = "doNotPrefer"
)

func effectiveProperDownloadType(t ProperDownloadType) ProperDownloadType {
	if t == "" {
		return ProperDownloadPreferAndUpgrade
	}
	return t
}

// ReleaseSource identifies the origin of a candidate release.
type ReleaseSource string

const (
	ReleaseSourceUnknown           ReleaseSource = "unknown"
	ReleaseSourceRSS               ReleaseSource = "rss"
	ReleaseSourceSearch            ReleaseSource = "search"
	ReleaseSourceUserInvokedSearch ReleaseSource = "user_invoked_search"
	ReleaseSourceInteractiveSearch ReleaseSource = "interactive_search"
	ReleaseSourceReleasePush       ReleaseSource = "release_push"
)

// DelayProfile defines protocol enablement, protocol preference, and waiting delays.
type DelayProfile struct {
	ID                             int64           `json:"id"`
	EnableUsenet                   bool            `json:"enableUsenet"`
	EnableTorrent                  bool            `json:"enableTorrent"`
	PreferredProtocol              domain.Protocol `json:"preferredProtocol"`
	UsenetDelay                    int             `json:"usenetDelay"`
	TorrentDelay                   int             `json:"torrentDelay"`
	Order                          int             `json:"order"`
	BypassIfHighestQuality         bool            `json:"bypassIfHighestQuality"`
	BypassIfAboveCustomFormatScore bool            `json:"bypassIfAboveCustomFormatScore"`
	MinimumCustomFormatScore       int             `json:"minimumCustomFormatScore"`
	Tags                           []int64         `json:"tags,omitempty"`
}

// DefaultDelayProfile returns Radarr's default DelayProfile enabling both protocols with no delay.
func DefaultDelayProfile() DelayProfile {
	return DelayProfile{
		ID:                1,
		EnableUsenet:      true,
		EnableTorrent:     true,
		PreferredProtocol: domain.ProtocolUsenet,
	}
}

// ProtocolDelay returns the configured waiting period in minutes for protocol.
func (d DelayProfile) ProtocolDelay(protocol domain.Protocol) int {
	if protocol == domain.ProtocolTorrent {
		return d.TorrentDelay
	}
	return d.UsenetDelay
}

// BestDelayProfileForTags returns the lowest-Order DelayProfile matching any tag in movieTags
// (or having empty Tags), falling back to DefaultDelayProfile when profiles is empty.
func BestDelayProfileForTags(profiles []DelayProfile, movieTags []int64) DelayProfile {
	if len(profiles) == 0 {
		return DefaultDelayProfile()
	}

	bestFound := false
	var best DelayProfile
	for _, p := range profiles {
		if len(p.Tags) == 0 || hasTagOverlap(p.Tags, movieTags) {
			if !bestFound || p.Order < best.Order {
				best = p
				bestFound = true
			}
		}
	}
	if !bestFound {
		return profiles[0]
	}
	return best
}

// ReleaseProfile represents release-title required, ignored, and air-date/season-pack restrictions.
type ReleaseProfile struct {
	ID                                     int64    `json:"id"`
	Name                                   string   `json:"name"`
	Disabled                               bool     `json:"disabled"`
	Required                               []string `json:"required,omitempty"`
	Ignored                                []string `json:"ignored,omitempty"`
	IndexerID                              int64    `json:"indexerId"`
	Tags                                   []int64  `json:"tags,omitempty"`
	AirDateRestriction                     bool     `json:"airDateRestriction,omitempty"`
	AirDateGracePeriod                     int      `json:"airDateGracePeriod,omitempty"`
	AllowSeasonPackWithoutAllEpisodesAired bool     `json:"allowSeasonPackWithoutAllEpisodesAired,omitempty"`
}

// QueuedRelease represents an active release in the download queue.
type QueuedRelease struct {
	Movie                *domain.Movie               `json:"movie,omitempty"`
	Parsed               domain.ParsedMovieInfo      `json:"parsed"`
	Release              domain.ReleaseInfo          `json:"release"`
	Size                 int64                       `json:"size"`
	State                domain.TrackedDownloadState `json:"state"`
	FailedPending        bool                        `json:"failedPending"`
	MatchedCustomFormats []domain.CustomFormat       `json:"matchedCustomFormats,omitempty"`
	CustomFormatScore    int                         `json:"customFormatScore"`
}

// PendingRelease represents a release currently delayed in the pending queue.
type PendingRelease struct {
	MovieID     int64     `json:"movieId"`
	Title       string    `json:"title"`
	PublishDate time.Time `json:"publishDate"`
}

// MediaManagementConfig contains pure decision-relevant configuration values.
type MediaManagementConfig struct {
	AutoUnmonitorPreviouslyDownloadedMovies bool               `json:"autoUnmonitorPreviouslyDownloadedMovies"`
	SkipFreeSpaceCheckWhenImporting         bool               `json:"skipFreeSpaceCheckWhenImporting"`
	MinimumFreeSpaceWhenImporting           int64              `json:"minimumFreeSpaceWhenImporting"`
	EnableCompletedDownloadHandling         bool               `json:"enableCompletedDownloadHandling"`
	DownloadPropersAndRepacks               ProperDownloadType `json:"downloadPropersAndRepacks"`
	PreferIndexerFlags                      bool               `json:"preferIndexerFlags"`
	MaximumSize                             int                `json:"maximumSize"`
	MinimumAge                              int                `json:"minimumAge"`
	Retention                               int                `json:"retention"`
	AvailabilityDelay                       int                `json:"availabilityDelay"`
	AllowHardcodedSubs                      bool               `json:"allowHardcodedSubs"`
	WhitelistedHardcodedSubs                []string           `json:"whitelistedHardcodedSubs,omitempty"`
}

// DefaultMediaManagementConfig returns Radarr's default config values.
func DefaultMediaManagementConfig() MediaManagementConfig {
	return MediaManagementConfig{
		MinimumFreeSpaceWhenImporting:   100,
		EnableCompletedDownloadHandling: true,
		DownloadPropersAndRepacks:       ProperDownloadPreferAndUpgrade,
	}
}

// Candidate holds a mapped movie release and its parsed metadata for decision evaluation.
type Candidate struct {
	Movie                *domain.Movie          `json:"movie,omitempty"`
	Release              domain.ReleaseInfo     `json:"release"`
	Parsed               domain.ParsedMovieInfo `json:"parsed"`
	MatchedCustomFormats []domain.CustomFormat  `json:"matchedCustomFormats,omitempty"`
	CustomFormatScore    int                    `json:"customFormatScore"`
	Languages            []domain.Language      `json:"languages,omitempty"`
	ReleaseSource        ReleaseSource          `json:"releaseSource,omitempty"`
	MappingReason        string                 `json:"mappingReason,omitempty"`
	DownloadAllowed      bool                   `json:"downloadAllowed"`
}

// EffectiveLanguages returns Candidate.Languages when populated, otherwise Parsed.Languages.
func (c Candidate) EffectiveLanguages() []domain.Language {
	if len(c.Languages) > 0 {
		return c.Languages
	}
	if len(c.Parsed.Languages) > 0 {
		return c.Parsed.Languages
	}
	return c.Release.Languages
}

// Decision represents the outcome of evaluating a Candidate against decision specifications.
type Decision struct {
	Candidate           Candidate   `json:"candidate"`
	Approved            bool        `json:"approved"`
	TemporarilyRejected bool        `json:"temporarilyRejected"`
	Rejections          []Rejection `json:"rejections"`
}

func newDecision(c Candidate, rejections []Rejection) Decision {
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
	return Decision{
		Candidate:           c,
		Approved:            approved,
		TemporarilyRejected: tempRejected,
		Rejections:          rejections,
	}
}

// EvalContext is the pure read-only snapshot passed to decision specifications and ranking.
type EvalContext struct {
	QualityProfile                domain.QualityProfile
	QualityProfiles               map[int64]domain.QualityProfile
	QualityDefinitions            map[int]domain.QualityDefinition
	CustomFormats                 []domain.CustomFormat
	FormatEvaluator               *customformat.Evaluator
	Movie                         *domain.Movie
	Movies                        []domain.Movie
	ExistingFile                  *domain.MovieFile
	ExistingFileCustomFormats     []domain.CustomFormat
	ExistingFileCustomFormatScore int
	ExistingFileLanguages         []domain.Language
	ExistingFileExists            *bool
	History                       []domain.HistoryEvent
	HistoryCustomFormats          map[int64][]domain.CustomFormat
	Queue                         []QueuedRelease
	Pending                       []PendingRelease
	Blocklist                     []domain.BlocklistItem
	DelayProfile                  DelayProfile
	DelayProfiles                 []DelayProfile
	HasDelayProfile               bool
	ReleaseRestrictions           []ReleaseProfile
	Indexer                       *domain.IndexerConfig
	Indexers                      map[int64]domain.IndexerConfig
	BlockedIndexers               map[int64]time.Time
	FreeSpaceBytes                *int64
	Now                           time.Time
	IsSearch                      bool
	IsUserInvokedSearch           bool
	IsInteractive                 bool
	IsPushedRelease               bool
	SearchMovieID                 int64
	MediaManagement               MediaManagementConfig
}

// DefaultEvalContext returns an EvalContext initialized with Radarr defaults.
func DefaultEvalContext() EvalContext {
	return EvalContext{
		DelayProfile:    DefaultDelayProfile(),
		HasDelayProfile: true,
		MediaManagement: DefaultMediaManagementConfig(),
		Now:             time.Now().UTC(),
	}
}

func (ctx EvalContext) effectiveNow() time.Time {
	if ctx.Now.IsZero() {
		return time.Now().UTC()
	}
	return ctx.Now.UTC()
}

func (ctx EvalContext) effectiveProfile(c Candidate) domain.QualityProfile {
	if c.Movie != nil && c.Movie.QualityProfileID != 0 && len(ctx.QualityProfiles) > 0 {
		if p, ok := ctx.QualityProfiles[c.Movie.QualityProfileID]; ok {
			return p
		}
	}
	return ctx.QualityProfile
}

func (ctx EvalContext) effectiveExistingFile(c Candidate) *domain.MovieFile {
	if c.Movie != nil && c.Movie.MovieFileID != nil && *c.Movie.MovieFileID == 0 {
		return nil
	}
	return ctx.ExistingFile
}

func (ctx EvalContext) effectiveDelayProfile(tags []int64) DelayProfile {
	if len(ctx.DelayProfiles) > 0 {
		return BestDelayProfileForTags(ctx.DelayProfiles, tags)
	}
	if ctx.HasDelayProfile || ctx.DelayProfile.ID != 0 || ctx.DelayProfile.EnableUsenet || ctx.DelayProfile.EnableTorrent || ctx.DelayProfile.PreferredProtocol != "" || ctx.DelayProfile.UsenetDelay != 0 || ctx.DelayProfile.TorrentDelay != 0 || ctx.DelayProfile.BypassIfHighestQuality || ctx.DelayProfile.BypassIfAboveCustomFormatScore {
		return ctx.DelayProfile
	}
	return DefaultDelayProfile()
}

func (ctx EvalContext) effectiveQualityDefinition(qualityID int) (domain.QualityDefinition, bool) {
	if len(ctx.QualityDefinitions) > 0 {
		if qd, ok := ctx.QualityDefinitions[qualityID]; ok {
			return qd, true
		}
	}
	for _, qd := range domain.DefaultQualityDefinitions() {
		if qd.Quality.ID == qualityID {
			return qd, true
		}
	}
	return domain.QualityDefinition{}, false
}

func (ctx EvalContext) effectiveIndexer(indexerID int64) (domain.IndexerConfig, bool) {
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

func (ctx EvalContext) formatEvaluator() *customformat.Evaluator {
	if ctx.FormatEvaluator != nil {
		return ctx.FormatEvaluator
	}
	return customformat.NewEvaluator()
}

func hasTagOverlap(a, b []int64) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

// Specification evaluates a single download decision rule against a Candidate.
type Specification interface {
	Name() string
	Priority() SpecPriority
	IsSatisfiedBy(c Candidate, ctx EvalContext) *Rejection
}
