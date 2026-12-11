package sonarr

import (
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
)

const maskedSecret = "********"

// ProviderValidationError carries field-level ThingiProvider validation failures.
type ProviderValidationError struct {
	Failures []ValidationFailure
}

func (e *ProviderValidationError) Error() string {
	if len(e.Failures) == 0 {
		return "provider validation failed"
	}
	msgs := make([]string, 0, len(e.Failures))
	for _, f := range e.Failures {
		if f.PropertyName != "" {
			msgs = append(msgs, fmt.Sprintf("%s: %s", f.PropertyName, f.ErrorMessage))
		} else {
			msgs = append(msgs, f.ErrorMessage)
		}
	}
	return strings.Join(msgs, "; ")
}

func newValidationErr(prop, msg string, attempted any) error {
	return &ProviderValidationError{
		Failures: []ValidationFailure{{
			PropertyName:   prop,
			ErrorMessage:   msg,
			AttemptedValue: attempted,
			Severity:       "error",
		}},
	}
}

type fieldIndex map[string]any

func indexFields(fields []FieldResource) fieldIndex {
	m := make(fieldIndex, len(fields))
	for _, f := range fields {
		key := strings.ToLower(strings.TrimSpace(f.Name))
		if key != "" {
			m[key] = f.Value
		}
	}
	return m
}

func (fi fieldIndex) get(names ...string) (any, bool) {
	for _, name := range names {
		if v, ok := fi[strings.ToLower(name)]; ok {
			return v, true
		}
	}
	return nil, false
}

func (fi fieldIndex) str(def string, names ...string) string {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(x)
	}
}

func (fi fieldIndex) secret(existingVal string, names ...string) string {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return existingVal
	}
	s := strings.TrimSpace(fmt.Sprint(v))
	if s == maskedSecret && existingVal != "" {
		return existingVal
	}
	return fmt.Sprint(v)
}

func (fi fieldIndex) intVal(def int, names ...string) (int, error) {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return def, nil
	}
	return parseAnyInt(v)
}

func (fi fieldIndex) intPtr(def *int, names ...string) (*int, error) {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return def, nil
	}
	if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
		return nil, nil
	}
	n, err := parseAnyInt(v)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func (fi fieldIndex) floatVal(def float64, names ...string) (float64, error) {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return def, nil
	}
	return parseAnyFloat(v)
}

func (fi fieldIndex) floatPtr(def *float64, names ...string) (*float64, error) {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return def, nil
	}
	if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
		return nil, nil
	}
	f, err := parseAnyFloat(v)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func (fi fieldIndex) boolVal(def bool, names ...string) (bool, error) {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return def, nil
	}
	switch x := v.(type) {
	case bool:
		return x, nil
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		if err != nil {
			return false, err
		}
		return b, nil
	case float64:
		return x != 0, nil
	default:
		return false, fmt.Errorf("invalid boolean value %v", v)
	}
}

func (fi fieldIndex) intSlice(def []int, names ...string) ([]int, error) {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return def, nil
	}
	switch x := v.(type) {
	case []any:
		out := make([]int, 0, len(x))
		for _, elem := range x {
			n, err := parseAnyInt(elem)
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		}
		return out, nil
	case []int:
		return append([]int(nil), x...), nil
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return []int{}, nil
		}
		parts := strings.Split(trimmed, ",")
		out := make([]int, 0, len(parts))
		for _, p := range parts {
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("invalid integer array %T", v)
	}
}

func (fi fieldIndex) strSlice(def []string, names ...string) ([]string, error) {
	v, ok := fi.get(names...)
	if !ok || v == nil {
		return def, nil
	}
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, elem := range x {
			s := strings.TrimSpace(fmt.Sprint(elem))
			if s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	case []string:
		return append([]string(nil), x...), nil
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return []string{}, nil
		}
		parts := strings.Split(trimmed, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("invalid string array %T", v)
	}
}

func parseAnyInt(v any) (int, error) {
	switch x := v.(type) {
	case int:
		return x, nil
	case int64:
		return int(x), nil
	case float64:
		return int(x), nil
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return 0, nil
		}
		return strconv.Atoi(trimmed)
	default:
		return 0, fmt.Errorf("invalid integer value %v", v)
	}
}

func parseAnyFloat(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case int:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return 0, nil
		}
		return strconv.ParseFloat(trimmed, 64)
	default:
		return 0, fmt.Errorf("invalid float value %v", v)
	}
}

func renumberFields(fields []FieldResource) []FieldResource {
	for i := range fields {
		fields[i].Order = i
		if fields[i].Privacy == "" {
			fields[i].Privacy = "normal"
		}
	}
	return fields
}

func maskIfSecret(val, privacy string) string {
	if val != "" && (privacy == "password" || privacy == "apiKey") {
		return maskedSecret
	}
	return val
}

func validateHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func applyTagsUpdate(existing, incoming []int64, mode string) []int64 {
	set := make(map[int64]struct{})
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "replace":
		for _, id := range incoming {
			set[id] = struct{}{}
		}
	case "remove":
		for _, id := range existing {
			set[id] = struct{}{}
		}
		for _, id := range incoming {
			delete(set, id)
		}
	default: // add
		for _, id := range existing {
			set[id] = struct{}{}
		}
		for _, id := range incoming {
			set[id] = struct{}{}
		}
	}
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func languageSelectOptions(includeOriginal bool) []SelectOptionResource {
	langs := domain.AllLanguages()
	sort.Slice(langs, func(i, j int) bool {
		return langs[i].ID < langs[j].ID
	})
	opts := make([]SelectOptionResource, 0, len(langs))
	for _, l := range langs {
		if !includeOriginal && l.ID == domain.LanguageOriginal.ID {
			continue
		}
		opts = append(opts, SelectOptionResource{
			Value: l.ID,
			Name:  l.Name,
			Order: l.ID,
		})
	}
	return opts
}

func indexerFlagSelectOptions() []SelectOptionResource {
	return []SelectOptionResource{
		{Value: int(domain.IndexerFlagGFreeleech), Name: "G_Freeleech", Order: 1},
		{Value: int(domain.IndexerFlagGHalfleech), Name: "G_Halfleech", Order: 2},
		{Value: int(domain.IndexerFlagGDoubleUpload), Name: "G_DoubleUpload", Order: 3},
		{Value: int(domain.IndexerFlagGInternal), Name: "G_Internal", Order: 4},
		{Value: int(domain.IndexerFlagGScene), Name: "G_Scene", Order: 5},
		{Value: int(domain.IndexerFlagGFreeleech75), Name: "G_Freeleech75", Order: 6},
		{Value: int(domain.IndexerFlagGFreeleech25), Name: "G_Freeleech25", Order: 7},
		{Value: int(domain.IndexerFlagNuked), Name: "Nuked", Order: 8},
	}
}

func failDownloadsSelectOptions() []SelectOptionResource {
	return []SelectOptionResource{
		{Value: 0, Name: "Executables", Order: 0},
		{Value: 1, Name: "Potentially Dangerous", Order: 1},
	}
}

func qualitySourceSelectOptions() []SelectOptionResource {
	return []SelectOptionResource{
		{Value: 0, Name: "Unknown", Order: 0},
		{Value: 1, Name: "Television", Order: 1},
		{Value: 2, Name: "TelevisionRaw", Order: 2},
		{Value: 3, Name: "Web", Order: 3},
		{Value: 4, Name: "WebRip", Order: 4},
		{Value: 5, Name: "DVD", Order: 5},
		{Value: 6, Name: "Bluray", Order: 6},
		{Value: 7, Name: "BlurayRaw", Order: 7},
	}
}

func resolutionSelectOptions() []SelectOptionResource {
	return []SelectOptionResource{
		{Value: 0, Name: "Unknown", Order: 0},
		{Value: 480, Name: "480p", Order: 1},
		{Value: 576, Name: "576p", Order: 2},
		{Value: 720, Name: "720p", Order: 3},
		{Value: 1080, Name: "1080p", Order: 4},
		{Value: 2160, Name: "2160p", Order: 5},
	}
}

func qualityModifierSelectOptions() []SelectOptionResource {
	return []SelectOptionResource{
		{Value: 0, Name: "None", Order: 0},
		{Value: 1, Name: "Regional", Order: 1},
		{Value: 2, Name: "Screener", Order: 2},
		{Value: 3, Name: "RawHD", Order: 3},
		{Value: 4, Name: "BRDisk", Order: 4},
		{Value: 5, Name: "Remux", Order: 5},
	}
}

// --- Indexers ---

type indexerDescriptor struct {
	kind               domain.IndexerKind
	implementation     string
	implementationName string
	configContract     string
	protocol           domain.Protocol
	infoLink           string
}

var indexerRegistry = []indexerDescriptor{
	{
		kind:               domain.IndexerKindNewznab,
		implementation:     "Newznab",
		implementationName: "Newznab",
		configContract:     "NewznabSettings",
		protocol:           domain.ProtocolUsenet,
		infoLink:           "https://wiki.servarr.com/sonarr/supported#newznab",
	},
	{
		kind:               domain.IndexerKindTorznab,
		implementation:     "Torznab",
		implementationName: "Torznab",
		configContract:     "TorznabSettings",
		protocol:           domain.ProtocolTorrent,
		infoLink:           "https://wiki.servarr.com/sonarr/supported#torznab",
	},
}

func lookupIndexerDescriptor(impl, contract string, kind domain.IndexerKind) (indexerDescriptor, bool) {
	if impl != "" || contract != "" {
		for _, d := range indexerRegistry {
			if (impl != "" && strings.EqualFold(d.implementation, impl)) ||
				(contract != "" && strings.EqualFold(d.configContract, contract)) {
				return d, true
			}
		}
		return indexerDescriptor{}, false
	}
	for _, d := range indexerRegistry {
		if d.kind == kind {
			return d, true
		}
	}
	return indexerDescriptor{}, false
}

func indexerToResource(cfg domain.IndexerConfig) IndexerResource {
	desc, ok := lookupIndexerDescriptor("", "", cfg.Kind)
	if !ok {
		desc = indexerRegistry[1]
	}
	tags := slices.Clone(cfg.Tags)
	if tags == nil {
		tags = []int64{}
	}
	return IndexerResource{
		ID:                      cfg.ID,
		Name:                    cfg.Name,
		Fields:                  indexerSettingsToFields(cfg.Kind, cfg.Settings),
		ImplementationName:      desc.implementationName,
		Implementation:          desc.implementation,
		ConfigContract:          desc.configContract,
		InfoLink:                desc.infoLink,
		Tags:                    tags,
		EnableRss:               cfg.EnableRSS,
		EnableAutomaticSearch:   cfg.EnableAutomaticSearch,
		EnableInteractiveSearch: cfg.EnableInteractiveSearch,
		SupportsRss:             true,
		SupportsSearch:          true,
		Protocol:                string(desc.protocol),
		Priority:                cfg.Priority,
	}
}

func indexerSchemaResources() []IndexerResource {
	defaultCats := []int{5000, 5030, 5040}
	return []IndexerResource{
		indexerToResource(domain.IndexerConfig{
			Kind:                    domain.IndexerKindNewznab,
			EnableRSS:               true,
			EnableAutomaticSearch:   true,
			EnableInteractiveSearch: true,
			Priority:                25,
			Settings: domain.NewznabSettings{
				APIPath:    "/api",
				Categories: slices.Clone(defaultCats),
			},
		}),
		indexerToResource(domain.IndexerConfig{
			Kind:                    domain.IndexerKindTorznab,
			EnableRSS:               true,
			EnableAutomaticSearch:   true,
			EnableInteractiveSearch: true,
			Priority:                25,
			Settings: domain.TorznabSettings{
				APIPath:        "/api",
				Categories:     slices.Clone(defaultCats),
				MinimumSeeders: 1,
			},
		}),
	}
}

func indexerSettingsToFields(kind domain.IndexerKind, settings domain.IndexerSettings) []FieldResource {
	var (
		baseURL    string
		apiPath    string
		apiKey     string
		cats       []int
		addParams  string
		multiLangs []int
		failDls    []int
		removeYear bool
	)
	switch s := settings.(type) {
	case domain.NewznabSettings:
		baseURL = s.BaseURL
		apiPath = s.APIPath
		apiKey = s.APIKey
		cats = slices.Clone(s.Categories)
		addParams = s.AdditionalParameters
		multiLangs = slices.Clone(s.MultiLanguages)
		failDls = slices.Clone(s.FailDownloads)
		removeYear = s.RemoveYear
	case domain.TorznabSettings:
		baseURL = s.BaseURL
		apiPath = s.APIPath
		apiKey = s.APIKey
		cats = slices.Clone(s.Categories)
		addParams = s.AdditionalParameters
		multiLangs = slices.Clone(s.MultiLanguages)
		failDls = slices.Clone(s.FailDownloads)
		removeYear = s.RemoveYear
	}
	if apiPath == "" {
		apiPath = "/api"
	}
	if cats == nil {
		cats = []int{}
	}
	if multiLangs == nil {
		multiLangs = []int{}
	}
	if failDls == nil {
		failDls = []int{}
	}

	fields := []FieldResource{
		{Name: "baseUrl", Label: "URL", Type: "textbox", Value: baseURL},
		{Name: "apiPath", Label: "API Path", Type: "textbox", Advanced: true, Value: apiPath},
		{Name: "apiKey", Label: "API Key", Type: "textbox", Privacy: "apiKey", Value: maskIfSecret(apiKey, "apiKey")},
		{Name: "categories", Label: "Categories", Type: "select", SelectOptionsProviderAction: "newznabCategories", Value: cats},
		{Name: "animeCategories", Label: "Anime Categories", Type: "select", SelectOptionsProviderAction: "newznabCategories", Value: []int{}},
		{Name: "animeStandardFormatSearch", Label: "Anime Standard Format Search", Type: "checkbox", Advanced: true, Value: false},
		{Name: "additionalParameters", Label: "Additional Parameters", Type: "textbox", Advanced: true, Value: addParams},
		{Name: "multiLanguages", Label: "Multi Languages", Type: "select", Advanced: true, SelectOptions: languageSelectOptions(false), Value: multiLangs},
		{Name: "failDownloads", Label: "Fail Downloads", Type: "select", Advanced: true, SelectOptions: failDownloadsSelectOptions(), Value: failDls},
		{Name: "removeYear", Label: "Remove year from search query", Type: "checkbox", Advanced: true, Value: removeYear},
	}

	if kind == domain.IndexerKindTorznab {
		var (
			minSeeders  = 1
			seedRatio   *float64
			seedTime    *int
			rejectBlock bool
			reqFlags    = []int{}
		)
		if ts, ok := settings.(domain.TorznabSettings); ok {
			minSeeders = ts.MinimumSeeders
			seedRatio = ts.SeedRatio
			seedTime = ts.SeedTimeMinutes
			rejectBlock = ts.RejectBlocklistedTorrentHashesOnGrab
			for _, f := range ts.RequiredFlags {
				reqFlags = append(reqFlags, int(f))
			}
		}
		var seedRatioVal, seedTimeVal any
		if seedRatio != nil {
			seedRatioVal = *seedRatio
		}
		if seedTime != nil {
			seedTimeVal = *seedTime
		}
		fields = append(fields,
			FieldResource{Name: "minimumSeeders", Label: "Minimum Seeders", Type: "number", Advanced: true, Value: minSeeders},
			FieldResource{Name: "seedCriteria.seedRatio", Label: "Seed Ratio", Type: "number", IsFloat: true, Value: seedRatioVal},
			FieldResource{Name: "seedCriteria.seedTime", Label: "Seed Time", Unit: "minutes", Type: "number", Advanced: true, Value: seedTimeVal},
			FieldResource{Name: "rejectBlocklistedTorrentHashesWhileGrabbing", Label: "Reject Blocklisted Torrent Hashes While Grabbing", Type: "checkbox", Advanced: true, Value: rejectBlock},
			FieldResource{Name: "requiredFlags", Label: "Required Flags", Type: "select", Advanced: true, SelectOptions: indexerFlagSelectOptions(), Value: reqFlags},
		)
	}
	return renumberFields(fields)
}

func indexerFromResource(res IndexerResource, existing *domain.IndexerConfig) (domain.IndexerConfig, error) {
	if strings.TrimSpace(res.Name) == "" {
		return domain.IndexerConfig{}, newValidationErr("name", "Name is required", res.Name)
	}
	desc, ok := lookupIndexerDescriptor(res.Implementation, res.ConfigContract, "")
	if !ok {
		return domain.IndexerConfig{}, newValidationErr("implementation", fmt.Sprintf("unsupported indexer implementation %q", res.Implementation), res.Implementation)
	}
	if existing != nil && existing.Kind != desc.kind {
		return domain.IndexerConfig{}, newValidationErr("implementation", fmt.Sprintf("cannot change indexer implementation from %q to %q", existing.Kind, desc.kind), res.Implementation)
	}

	fi := indexFields(res.Fields)
	var existingAPIKey string
	if existing != nil {
		switch s := existing.Settings.(type) {
		case domain.NewznabSettings:
			existingAPIKey = s.APIKey
		case domain.TorznabSettings:
			existingAPIKey = s.APIKey
		}
	}

	baseURL := strings.TrimSpace(fi.str("", "baseUrl"))
	if !validateHTTPURL(baseURL) {
		return domain.IndexerConfig{}, newValidationErr("baseUrl", "baseUrl must be a valid http or https URL", baseURL)
	}
	apiPath := strings.TrimSpace(fi.str("/api", "apiPath"))
	if apiPath == "" {
		apiPath = "/api"
	}
	apiKey := fi.secret(existingAPIKey, "apiKey")
	cats, err := fi.intSlice([]int{5000, 5030, 5040}, "categories")
	if err != nil {
		return domain.IndexerConfig{}, newValidationErr("categories", err.Error(), nil)
	}
	if len(cats) == 0 {
		return domain.IndexerConfig{}, newValidationErr("categories", "categories must not be empty", cats)
	}
	addParams := fi.str("", "additionalParameters")
	multiLangs, err := fi.intSlice(nil, "multiLanguages")
	if err != nil {
		return domain.IndexerConfig{}, newValidationErr("multiLanguages", err.Error(), nil)
	}
	failDls, err := fi.intSlice(nil, "failDownloads")
	if err != nil {
		return domain.IndexerConfig{}, newValidationErr("failDownloads", err.Error(), nil)
	}
	removeYear, err := fi.boolVal(false, "removeYear")
	if err != nil {
		return domain.IndexerConfig{}, newValidationErr("removeYear", err.Error(), nil)
	}

	var settings domain.IndexerSettings
	if desc.kind == domain.IndexerKindTorznab {
		minSeeders, serr := fi.intVal(1, "minimumSeeders")
		if serr != nil {
			return domain.IndexerConfig{}, newValidationErr("minimumSeeders", serr.Error(), nil)
		}
		seedRatio, serr := fi.floatPtr(nil, "seedCriteria.seedRatio", "seedRatio")
		if serr != nil {
			return domain.IndexerConfig{}, newValidationErr("seedCriteria.seedRatio", serr.Error(), nil)
		}
		seedTime, serr := fi.intPtr(nil, "seedCriteria.seedTime", "seedTimeMinutes", "seedTime")
		if serr != nil {
			return domain.IndexerConfig{}, newValidationErr("seedCriteria.seedTime", serr.Error(), nil)
		}
		rejectBlock, serr := fi.boolVal(false, "rejectBlocklistedTorrentHashesWhileGrabbing", "rejectBlocklistedTorrentHashesOnGrab")
		if serr != nil {
			return domain.IndexerConfig{}, newValidationErr("rejectBlocklistedTorrentHashesWhileGrabbing", serr.Error(), nil)
		}
		reqFlagInts, serr := fi.intSlice(nil, "requiredFlags")
		if serr != nil {
			return domain.IndexerConfig{}, newValidationErr("requiredFlags", serr.Error(), nil)
		}
		reqFlags := make([]domain.IndexerFlag, 0, len(reqFlagInts))
		for _, v := range reqFlagInts {
			reqFlags = append(reqFlags, domain.IndexerFlag(v))
		}
		settings = domain.TorznabSettings{
			BaseURL:                              baseURL,
			APIPath:                              apiPath,
			APIKey:                               apiKey,
			Categories:                           cats,
			AdditionalParameters:                 addParams,
			MultiLanguages:                       multiLangs,
			FailDownloads:                        failDls,
			RemoveYear:                           removeYear,
			MinimumSeeders:                       minSeeders,
			SeedRatio:                            seedRatio,
			SeedTimeMinutes:                      seedTime,
			RejectBlocklistedTorrentHashesOnGrab: rejectBlock,
			RequiredFlags:                        reqFlags,
		}
	} else {
		settings = domain.NewznabSettings{
			BaseURL:              baseURL,
			APIPath:              apiPath,
			APIKey:               apiKey,
			Categories:           cats,
			AdditionalParameters: addParams,
			MultiLanguages:       multiLangs,
			FailDownloads:        failDls,
			RemoveYear:           removeYear,
		}
	}

	priority := res.Priority
	if priority <= 0 {
		priority = 25
	}
	enabled := res.EnableRss || res.EnableAutomaticSearch || res.EnableInteractiveSearch

	return domain.IndexerConfig{
		ID:                      res.ID,
		Kind:                    desc.kind,
		Name:                    strings.TrimSpace(res.Name),
		Enabled:                 enabled,
		EnableRSS:               res.EnableRss,
		EnableAutomaticSearch:   res.EnableAutomaticSearch,
		EnableInteractiveSearch: res.EnableInteractiveSearch,
		Priority:                priority,
		Tags:                    slices.Clone(res.Tags),
		Settings:                settings,
	}, nil
}

// --- Download Clients ---

type downloadClientDescriptor struct {
	kind               domain.DownloadClientKind
	implementation     string
	implementationName string
	configContract     string
	protocol           domain.Protocol
	infoLink           string
}

var downloadClientRegistry = []downloadClientDescriptor{
	{domain.DownloadClientKindQBittorrent, "QBittorrent", "qBittorrent", "QBittorrentSettings", domain.ProtocolTorrent, "https://wiki.servarr.com/sonarr/supported#qbittorrent"},
	{domain.DownloadClientKindTransmission, "Transmission", "Transmission", "TransmissionSettings", domain.ProtocolTorrent, "https://wiki.servarr.com/sonarr/supported#transmission"},
	{domain.DownloadClientKindSABnzbd, "Sabnzbd", "SABnzbd", "SabnzbdSettings", domain.ProtocolUsenet, "https://wiki.servarr.com/sonarr/supported#sabnzbd"},
	{domain.DownloadClientKindNZBGet, "Nzbget", "NZBGet", "NzbgetSettings", domain.ProtocolUsenet, "https://wiki.servarr.com/sonarr/supported#nzbget"},
	{domain.DownloadClientKindBlackhole, "TorrentBlackhole", "Torrent Blackhole", "TorrentBlackholeSettings", domain.ProtocolTorrent, "https://wiki.servarr.com/sonarr/supported#torrentblackhole"},
	{domain.DownloadClientKindBlackhole, "UsenetBlackhole", "Usenet Blackhole", "UsenetBlackholeSettings", domain.ProtocolUsenet, "https://wiki.servarr.com/sonarr/supported#usenetblackhole"},
}

func lookupDownloadClientDescriptor(impl, contract string, cfg *domain.DownloadClientConfig) (downloadClientDescriptor, bool) {
	if impl != "" || contract != "" {
		for _, d := range downloadClientRegistry {
			if (impl != "" && strings.EqualFold(d.implementation, impl)) ||
				(contract != "" && strings.EqualFold(d.configContract, contract)) {
				return d, true
			}
		}
		return downloadClientDescriptor{}, false
	}
	if cfg != nil {
		if cfg.Kind == domain.DownloadClientKindBlackhole {
			if bs, ok := cfg.Settings.(domain.BlackholeSettings); ok && bs.Protocol == domain.ProtocolUsenet {
				return downloadClientRegistry[5], true
			}
			return downloadClientRegistry[4], true
		}
		for _, d := range downloadClientRegistry {
			if d.kind == cfg.Kind {
				return d, true
			}
		}
	}
	return downloadClientDescriptor{}, false
}

func downloadClientProtocol(cfg domain.DownloadClientConfig) domain.Protocol {
	if desc, ok := lookupDownloadClientDescriptor("", "", &cfg); ok {
		return desc.protocol
	}
	return domain.ProtocolUnknown
}

func downloadClientToResource(cfg domain.DownloadClientConfig) DownloadClientResource {
	desc, ok := lookupDownloadClientDescriptor("", "", &cfg)
	if !ok {
		desc = downloadClientRegistry[0]
	}
	tags := slices.Clone(cfg.Tags)
	if tags == nil {
		tags = []int64{}
	}
	return DownloadClientResource{
		ID:                       cfg.ID,
		Name:                     cfg.Name,
		Fields:                   downloadClientSettingsToFields(desc.implementation, cfg.Settings),
		ImplementationName:       desc.implementationName,
		Implementation:           desc.implementation,
		ConfigContract:           desc.configContract,
		InfoLink:                 desc.infoLink,
		Tags:                     tags,
		Enable:                   cfg.Enabled,
		Protocol:                 string(desc.protocol),
		Priority:                 cfg.Priority,
		RemoveCompletedDownloads: cfg.RemoveCompletedDownloads,
		RemoveFailedDownloads:    cfg.RemoveFailedDownloads,
	}
}

func downloadClientSchemaResources() []DownloadClientResource {
	schemas := []domain.DownloadClientConfig{
		{
			Kind: domain.DownloadClientKindQBittorrent, Priority: 1, RemoveCompletedDownloads: true, RemoveFailedDownloads: true,
			Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "tv-sonarr"},
		},
		{
			Kind: domain.DownloadClientKindTransmission, Priority: 1, RemoveCompletedDownloads: true, RemoveFailedDownloads: true,
			Settings: domain.TransmissionSettings{Host: "localhost", Port: 9091, URLBase: "/transmission/", Category: "tv-sonarr"},
		},
		{
			Kind: domain.DownloadClientKindSABnzbd, Priority: 1, RemoveCompletedDownloads: true, RemoveFailedDownloads: true,
			Settings: domain.SABnzbdSettings{Host: "localhost", Port: 8080, Category: "tv", RecentPriority: -100, OlderPriority: -100},
		},
		{
			Kind: domain.DownloadClientKindNZBGet, Priority: 1, RemoveCompletedDownloads: true, RemoveFailedDownloads: true,
			Settings: domain.NZBGetSettings{Host: "localhost", Port: 6789, Username: "nzbget", Category: "Series"},
		},
		{
			Kind: domain.DownloadClientKindBlackhole, Priority: 1, RemoveCompletedDownloads: true, RemoveFailedDownloads: true,
			Settings: domain.BlackholeSettings{Protocol: domain.ProtocolTorrent, MagnetFileExtension: ".magnet", ReadOnly: true},
		},
		{
			Kind: domain.DownloadClientKindBlackhole, Priority: 1, RemoveCompletedDownloads: true, RemoveFailedDownloads: true,
			Settings: domain.BlackholeSettings{Protocol: domain.ProtocolUsenet},
		},
	}
	out := make([]DownloadClientResource, 0, len(schemas))
	for _, cfg := range schemas {
		res := downloadClientToResource(cfg)
		res.Enable = true
		out = append(out, res)
	}
	return out
}

func effectiveTVCategory(tvCat, fallbackCat string) string {
	if strings.TrimSpace(tvCat) != "" {
		return strings.TrimSpace(tvCat)
	}
	return strings.TrimSpace(fallbackCat)
}

func resolveSonarrMovieCategory(fi fieldIndex, prevCategory, prevTVCategory, tvCat string) string {
	if _, ok := fi.get("movieCategory"); ok {
		return fi.str(tvCat, "movieCategory")
	}
	if strings.TrimSpace(prevCategory) != "" && strings.TrimSpace(prevCategory) != strings.TrimSpace(prevTVCategory) {
		return prevCategory
	}
	return tvCat
}

func downloadClientSettingsToFields(impl string, settings domain.DownloadClientSettings) []FieldResource {
	qbitPrioOpts := []SelectOptionResource{{Value: 0, Name: "Last", Order: 0}, {Value: 1, Name: "First", Order: 1}}
	qbitStateOpts := []SelectOptionResource{{Value: 0, Name: "Started", Order: 0, Hint: "(0)"}, {Value: 1, Name: "Force Started", Order: 1, Hint: "(1)"}, {Value: 2, Name: "Stopped", Order: 2, Hint: "(2)"}}
	qbitLayoutOpts := []SelectOptionResource{{Value: 0, Name: "Default", Order: 0}, {Value: 1, Name: "Original", Order: 1}, {Value: 2, Name: "Subfolder", Order: 2}, {Value: 3, Name: "NoSubfolder", Order: 3}}
	sabPrioOpts := []SelectOptionResource{{Value: -100, Name: "Default", Order: -100}, {Value: -2, Name: "Paused", Order: -2}, {Value: -1, Name: "Low", Order: -1}, {Value: 0, Name: "Normal", Order: 0}, {Value: 1, Name: "High", Order: 1}, {Value: 2, Name: "Force", Order: 2}}
	nzbgetPrioOpts := []SelectOptionResource{{Value: -100, Name: "VeryLow", Order: -100}, {Value: -50, Name: "Low", Order: -50}, {Value: 0, Name: "Normal", Order: 0}, {Value: 50, Name: "High", Order: 50}, {Value: 100, Name: "VeryHigh", Order: 100}, {Value: 900, Name: "Force", Order: 900}}

	switch s := settings.(type) {
	case domain.QBittorrentSettings:
		return renumberFields([]FieldResource{
			{Name: "host", Label: "Host", Type: "textbox", Value: s.Host},
			{Name: "port", Label: "Port", Type: "textbox", Value: s.Port},
			{Name: "useSsl", Label: "Use SSL", Type: "checkbox", Value: s.UseSSL},
			{Name: "urlBase", Label: "URL Base", Type: "textbox", Advanced: true, Value: s.URLBase},
			{Name: "apiKey", Label: "API Key", Type: "textbox", Privacy: "apiKey", Value: maskIfSecret(s.APIKey, "apiKey")},
			{Name: "username", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.Username},
			{Name: "password", Label: "Password", Type: "password", Privacy: "password", Value: maskIfSecret(s.Password, "password")},
			{Name: "tvCategory", Label: "Category", Type: "textbox", Value: effectiveTVCategory(s.TVCategory, s.Category)},
			{Name: "tvImportedCategory", Label: "Post-Import Category", Type: "textbox", Advanced: true, Value: s.PostImportCategory},
			{Name: "recentTvPriority", Label: "Recent Priority", Type: "select", SelectOptions: qbitPrioOpts, Value: s.RecentPriority},
			{Name: "olderTvPriority", Label: "Older Priority", Type: "select", SelectOptions: qbitPrioOpts, Value: s.OlderPriority},
			{Name: "initialState", Label: "Initial State", Type: "select", SelectOptions: qbitStateOpts, Value: s.InitialState},
			{Name: "sequentialOrder", Label: "Sequential Order", Type: "checkbox", Value: s.SequentialOrder},
			{Name: "firstAndLast", Label: "First and Last First", Type: "checkbox", Value: s.FirstAndLast},
			{Name: "contentLayout", Label: "Content Layout", Type: "select", SelectOptions: qbitLayoutOpts, Value: s.ContentLayout},
		})
	case domain.TransmissionSettings:
		return renumberFields([]FieldResource{
			{Name: "host", Label: "Host", Type: "textbox", Value: s.Host},
			{Name: "port", Label: "Port", Type: "textbox", Value: s.Port},
			{Name: "useSsl", Label: "Use SSL", Type: "checkbox", Value: s.UseSSL},
			{Name: "urlBase", Label: "URL Base", Type: "textbox", Advanced: true, Value: s.URLBase},
			{Name: "username", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.Username},
			{Name: "password", Label: "Password", Type: "password", Privacy: "password", Value: maskIfSecret(s.Password, "password")},
			{Name: "tvCategory", Label: "Category", Type: "textbox", Value: effectiveTVCategory(s.TVCategory, s.Category)},
			{Name: "tvImportedCategory", Label: "Post-Import Category", Type: "textbox", Advanced: true, Value: s.PostImportCategory},
			{Name: "tvDirectory", Label: "Directory", Type: "textbox", Advanced: true, Value: s.Directory},
			{Name: "recentTvPriority", Label: "Recent Priority", Type: "select", SelectOptions: qbitPrioOpts, Value: s.RecentPriority},
			{Name: "olderTvPriority", Label: "Older Priority", Type: "select", SelectOptions: qbitPrioOpts, Value: s.OlderPriority},
			{Name: "addPaused", Label: "Add Paused", Type: "checkbox", Value: s.AddPaused},
		})
	case domain.SABnzbdSettings:
		return renumberFields([]FieldResource{
			{Name: "host", Label: "Host", Type: "textbox", Value: s.Host},
			{Name: "port", Label: "Port", Type: "textbox", Value: s.Port},
			{Name: "useSsl", Label: "Use SSL", Type: "checkbox", Value: s.UseSSL},
			{Name: "urlBase", Label: "URL Base", Type: "textbox", Advanced: true, Value: s.URLBase},
			{Name: "apiKey", Label: "API Key", Type: "textbox", Privacy: "apiKey", Value: maskIfSecret(s.APIKey, "apiKey")},
			{Name: "username", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.Username},
			{Name: "password", Label: "Password", Type: "password", Privacy: "password", Value: maskIfSecret(s.Password, "password")},
			{Name: "tvCategory", Label: "Category", Type: "textbox", Value: effectiveTVCategory(s.TVCategory, s.Category)},
			{Name: "recentTvPriority", Label: "Recent Priority", Type: "select", SelectOptions: sabPrioOpts, Value: s.RecentPriority},
			{Name: "olderTvPriority", Label: "Older Priority", Type: "select", SelectOptions: sabPrioOpts, Value: s.OlderPriority},
		})
	case domain.NZBGetSettings:
		return renumberFields([]FieldResource{
			{Name: "host", Label: "Host", Type: "textbox", Value: s.Host},
			{Name: "port", Label: "Port", Type: "textbox", Value: s.Port},
			{Name: "useSsl", Label: "Use SSL", Type: "checkbox", Value: s.UseSSL},
			{Name: "urlBase", Label: "URL Base", Type: "textbox", Advanced: true, Value: s.URLBase},
			{Name: "username", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.Username},
			{Name: "password", Label: "Password", Type: "password", Privacy: "password", Value: maskIfSecret(s.Password, "password")},
			{Name: "tvCategory", Label: "Category", Type: "textbox", Value: effectiveTVCategory(s.TVCategory, s.Category)},
			{Name: "recentTvPriority", Label: "Recent Priority", Type: "select", SelectOptions: nzbgetPrioOpts, Value: s.RecentPriority},
			{Name: "olderTvPriority", Label: "Older Priority", Type: "select", SelectOptions: nzbgetPrioOpts, Value: s.OlderPriority},
			{Name: "addPaused", Label: "Add Paused", Type: "checkbox", Value: s.AddPaused},
		})
	case domain.BlackholeSettings:
		if strings.EqualFold(impl, "UsenetBlackhole") || s.Protocol == domain.ProtocolUsenet {
			return renumberFields([]FieldResource{
				{Name: "nzbFolder", Label: "Nzb Folder", Type: "path", Value: s.Folder},
				{Name: "watchFolder", Label: "Watch Folder", Type: "path", Value: s.WatchFolder},
			})
		}
		ext := s.MagnetFileExtension
		if ext == "" {
			ext = ".magnet"
		}
		return renumberFields([]FieldResource{
			{Name: "torrentFolder", Label: "Torrent Folder", Type: "path", Value: s.Folder},
			{Name: "watchFolder", Label: "Watch Folder", Type: "path", Value: s.WatchFolder},
			{Name: "saveMagnetFiles", Label: "Save Magnet Files", Type: "checkbox", Value: s.SaveMagnetFiles},
			{Name: "magnetFileExtension", Label: "Save Magnet Files Extension", Type: "textbox", Value: ext},
			{Name: "readOnly", Label: "Read Only", Type: "checkbox", Value: s.ReadOnly},
		})
	default:
		return []FieldResource{}
	}
}

func downloadClientFromResource(res DownloadClientResource, existing *domain.DownloadClientConfig) (domain.DownloadClientConfig, error) {
	if strings.TrimSpace(res.Name) == "" {
		return domain.DownloadClientConfig{}, newValidationErr("name", "Name is required", res.Name)
	}
	desc, ok := lookupDownloadClientDescriptor(res.Implementation, res.ConfigContract, nil)
	if !ok {
		return domain.DownloadClientConfig{}, newValidationErr("implementation", fmt.Sprintf("unsupported download client implementation %q", res.Implementation), res.Implementation)
	}
	if existing != nil && existing.Kind != desc.kind {
		return domain.DownloadClientConfig{}, newValidationErr("implementation", fmt.Sprintf("cannot change download client implementation from %q to %q", existing.Kind, desc.kind), res.Implementation)
	}

	fi := indexFields(res.Fields)
	var settings domain.DownloadClientSettings
	var err error

	switch desc.kind {
	case domain.DownloadClientKindQBittorrent:
		settings, err = parseQBittorrentFields(fi, existing)
	case domain.DownloadClientKindTransmission:
		settings, err = parseTransmissionFields(fi, existing)
	case domain.DownloadClientKindSABnzbd:
		settings, err = parseSABnzbdFields(fi, existing)
	case domain.DownloadClientKindNZBGet:
		settings, err = parseNZBGetFields(fi, existing)
	case domain.DownloadClientKindBlackhole:
		settings, err = parseBlackholeFields(fi, desc.protocol)
	}
	if err != nil {
		return domain.DownloadClientConfig{}, err
	}

	priority := res.Priority
	if priority <= 0 {
		priority = 1
	}

	return domain.DownloadClientConfig{
		ID:                       res.ID,
		Kind:                     desc.kind,
		Name:                     strings.TrimSpace(res.Name),
		Enabled:                  res.Enable,
		Priority:                 priority,
		RemoveCompletedDownloads: res.RemoveCompletedDownloads,
		RemoveFailedDownloads:    res.RemoveFailedDownloads,
		Tags:                     slices.Clone(res.Tags),
		Settings:                 settings,
	}, nil
}

func parseHostPortSSLBase(fi fieldIndex, defaultPort int) (host string, port int, useSSL bool, urlBase string, err error) {
	host = strings.TrimSpace(fi.str("", "host"))
	if host == "" {
		return "", 0, false, "", newValidationErr("host", "Host is required", host)
	}
	port, err = fi.intVal(defaultPort, "port")
	if err != nil || port < 1 || port > 65535 {
		return "", 0, false, "", newValidationErr("port", "Port must be between 1 and 65535", port)
	}
	useSSL, err = fi.boolVal(false, "useSsl")
	if err != nil {
		return "", 0, false, "", newValidationErr("useSsl", err.Error(), nil)
	}
	urlBase = strings.TrimSpace(fi.str("", "urlBase"))
	return host, port, useSSL, urlBase, nil
}

func parseQBittorrentFields(fi fieldIndex, existing *domain.DownloadClientConfig) (domain.QBittorrentSettings, error) {
	var prev domain.QBittorrentSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.QBittorrentSettings); ok {
			prev = s
		}
	}
	host, port, useSSL, urlBase, err := parseHostPortSSLBase(fi, 8080)
	if err != nil {
		return domain.QBittorrentSettings{}, err
	}
	recentPrio, err := fi.intVal(0, "recentTvPriority", "recentMoviePriority")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("recentTvPriority", err.Error(), nil)
	}
	olderPrio, err := fi.intVal(0, "olderTvPriority", "olderMoviePriority")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("olderTvPriority", err.Error(), nil)
	}
	initialState, err := fi.intVal(0, "initialState")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("initialState", err.Error(), nil)
	}
	seqOrder, err := fi.boolVal(false, "sequentialOrder")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("sequentialOrder", err.Error(), nil)
	}
	firstLast, err := fi.boolVal(false, "firstAndLast")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("firstAndLast", err.Error(), nil)
	}
	contentLayout, err := fi.intVal(0, "contentLayout")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("contentLayout", err.Error(), nil)
	}
	tvCat := fi.str("tv-sonarr", "tvCategory", "movieCategory", "category")
	return domain.QBittorrentSettings{
		Host:               host,
		Port:               port,
		UseSSL:             useSSL,
		URLBase:            urlBase,
		APIKey:             fi.secret(prev.APIKey, "apiKey"),
		Username:           fi.str("", "username"),
		Password:           fi.secret(prev.Password, "password"),
		Category:           resolveSonarrMovieCategory(fi, prev.Category, prev.TVCategory, tvCat),
		TVCategory:         tvCat,
		PostImportCategory: fi.str("", "tvImportedCategory", "movieImportedCategory", "postImportCategory"),
		RecentPriority:     recentPrio,
		OlderPriority:      olderPrio,
		InitialState:       initialState,
		SequentialOrder:    seqOrder,
		FirstAndLast:       firstLast,
		ContentLayout:      contentLayout,
	}, nil
}

func parseTransmissionFields(fi fieldIndex, existing *domain.DownloadClientConfig) (domain.TransmissionSettings, error) {
	var prev domain.TransmissionSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.TransmissionSettings); ok {
			prev = s
		}
	}
	host, port, useSSL, urlBase, err := parseHostPortSSLBase(fi, 9091)
	if err != nil {
		return domain.TransmissionSettings{}, err
	}
	if urlBase == "" {
		urlBase = "/transmission/"
	}
	recentPrio, err := fi.intVal(0, "recentTvPriority", "recentMoviePriority")
	if err != nil {
		return domain.TransmissionSettings{}, newValidationErr("recentTvPriority", err.Error(), nil)
	}
	olderPrio, err := fi.intVal(0, "olderTvPriority", "olderMoviePriority")
	if err != nil {
		return domain.TransmissionSettings{}, newValidationErr("olderTvPriority", err.Error(), nil)
	}
	addPaused, err := fi.boolVal(false, "addPaused")
	if err != nil {
		return domain.TransmissionSettings{}, newValidationErr("addPaused", err.Error(), nil)
	}
	tvCat := fi.str("tv-sonarr", "tvCategory", "movieCategory", "category")
	return domain.TransmissionSettings{
		Host:               host,
		Port:               port,
		UseSSL:             useSSL,
		URLBase:            urlBase,
		Username:           fi.str("", "username"),
		Password:           fi.secret(prev.Password, "password"),
		Category:           resolveSonarrMovieCategory(fi, prev.Category, prev.TVCategory, tvCat),
		TVCategory:         tvCat,
		PostImportCategory: fi.str("", "tvImportedCategory", "movieImportedCategory", "postImportCategory"),
		Directory:          fi.str("", "tvDirectory", "movieDirectory", "directory"),
		RecentPriority:     recentPrio,
		OlderPriority:      olderPrio,
		AddPaused:          addPaused,
	}, nil
}

func parseSABnzbdFields(fi fieldIndex, existing *domain.DownloadClientConfig) (domain.SABnzbdSettings, error) {
	var prev domain.SABnzbdSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.SABnzbdSettings); ok {
			prev = s
		}
	}
	host, port, useSSL, urlBase, err := parseHostPortSSLBase(fi, 8080)
	if err != nil {
		return domain.SABnzbdSettings{}, err
	}
	apiKey := strings.TrimSpace(fi.secret(prev.APIKey, "apiKey"))
	if apiKey == "" {
		return domain.SABnzbdSettings{}, newValidationErr("apiKey", "API Key is required", nil)
	}
	recentPrio, err := fi.intVal(-100, "recentTvPriority", "recentMoviePriority")
	if err != nil {
		return domain.SABnzbdSettings{}, newValidationErr("recentTvPriority", err.Error(), nil)
	}
	olderPrio, err := fi.intVal(-100, "olderTvPriority", "olderMoviePriority")
	if err != nil {
		return domain.SABnzbdSettings{}, newValidationErr("olderTvPriority", err.Error(), nil)
	}
	tvCat := fi.str("tv", "tvCategory", "movieCategory", "category")
	return domain.SABnzbdSettings{
		Host:           host,
		Port:           port,
		UseSSL:         useSSL,
		URLBase:        urlBase,
		APIKey:         apiKey,
		Username:       fi.str("", "username"),
		Password:       fi.secret(prev.Password, "password"),
		Category:       resolveSonarrMovieCategory(fi, prev.Category, prev.TVCategory, tvCat),
		TVCategory:     tvCat,
		RecentPriority: recentPrio,
		OlderPriority:  olderPrio,
	}, nil
}

func parseNZBGetFields(fi fieldIndex, existing *domain.DownloadClientConfig) (domain.NZBGetSettings, error) {
	var prev domain.NZBGetSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.NZBGetSettings); ok {
			prev = s
		}
	}
	host, port, useSSL, urlBase, err := parseHostPortSSLBase(fi, 6789)
	if err != nil {
		return domain.NZBGetSettings{}, err
	}
	recentPrio, err := fi.intVal(0, "recentTvPriority", "recentMoviePriority")
	if err != nil {
		return domain.NZBGetSettings{}, newValidationErr("recentTvPriority", err.Error(), nil)
	}
	olderPrio, err := fi.intVal(0, "olderTvPriority", "olderMoviePriority")
	if err != nil {
		return domain.NZBGetSettings{}, newValidationErr("olderTvPriority", err.Error(), nil)
	}
	addPaused, err := fi.boolVal(false, "addPaused")
	if err != nil {
		return domain.NZBGetSettings{}, newValidationErr("addPaused", err.Error(), nil)
	}
	tvCat := fi.str("Series", "tvCategory", "movieCategory", "category")
	return domain.NZBGetSettings{
		Host:           host,
		Port:           port,
		UseSSL:         useSSL,
		URLBase:        urlBase,
		Username:       fi.str("", "username"),
		Password:       fi.secret(prev.Password, "password"),
		Category:       resolveSonarrMovieCategory(fi, prev.Category, prev.TVCategory, tvCat),
		TVCategory:     tvCat,
		RecentPriority: recentPrio,
		OlderPriority:  olderPrio,
		AddPaused:      addPaused,
	}, nil
}

func parseBlackholeFields(fi fieldIndex, proto domain.Protocol) (domain.BlackholeSettings, error) {
	var folder string
	if proto == domain.ProtocolUsenet {
		folder = strings.TrimSpace(fi.str("", "nzbFolder", "folder"))
		if folder == "" {
			return domain.BlackholeSettings{}, newValidationErr("nzbFolder", "Nzb Folder is required", folder)
		}
	} else {
		folder = strings.TrimSpace(fi.str("", "torrentFolder", "folder"))
		if folder == "" {
			return domain.BlackholeSettings{}, newValidationErr("torrentFolder", "Torrent Folder is required", folder)
		}
	}
	saveMagnet, err := fi.boolVal(false, "saveMagnetFiles")
	if err != nil {
		return domain.BlackholeSettings{}, newValidationErr("saveMagnetFiles", err.Error(), nil)
	}
	readOnly, err := fi.boolVal(true, "readOnly")
	if err != nil {
		return domain.BlackholeSettings{}, newValidationErr("readOnly", err.Error(), nil)
	}
	ext := strings.TrimSpace(fi.str(".magnet", "magnetFileExtension"))
	if ext == "" {
		ext = ".magnet"
	}
	return domain.BlackholeSettings{
		Protocol:            proto,
		Folder:              folder,
		WatchFolder:         strings.TrimSpace(fi.str("", "watchFolder")),
		SaveMagnetFiles:     saveMagnet,
		MagnetFileExtension: ext,
		ReadOnly:            readOnly,
	}, nil
}

// --- Notifications ---

type notificationDescriptor struct {
	kind                                domain.NotificationKind
	implementation                      string
	implementationName                  string
	configContract                      string
	link                                string
	infoLink                            string
	supportsOnGrab                      bool
	supportsOnDownload                  bool
	supportsOnUpgrade                   bool
	supportsOnRename                    bool
	supportsOnSeriesAdd                 bool
	supportsOnSeriesDelete              bool
	supportsOnEpisodeFileDelete         bool
	supportsOnEpisodeFileDeleteUpgrade  bool
	supportsOnHealthIssue               bool
	supportsOnHealthRestored            bool
	supportsOnApplicationUpdate         bool
	supportsOnManualInteractionRequired bool
}

var notificationRegistry = []notificationDescriptor{
	{domain.NotificationKindWebhook, "Webhook", "Webhook", "WebhookSettings", "https://wiki.servarr.com/sonarr/supported#webhook", "https://wiki.servarr.com/sonarr/supported#webhook", true, true, true, true, true, true, true, true, true, true, true, true},
	{domain.NotificationKindDiscord, "Discord", "Discord", "DiscordSettings", "https://discord.com/", "https://wiki.servarr.com/sonarr/supported#discord", true, true, true, true, true, true, true, true, true, true, true, true},
	{domain.NotificationKindApprise, "Apprise", "Apprise", "AppriseSettings", "https://github.com/caronc/apprise", "https://wiki.servarr.com/sonarr/supported#apprise", true, true, true, false, true, true, true, true, true, true, true, true},
	{domain.NotificationKindPlex, "PlexServer", "Plex Media Server", "PlexServerSettings", "https://www.plex.tv/", "https://wiki.servarr.com/sonarr/supported#plexserver", false, true, true, true, false, true, true, true, false, false, false, false},
	{domain.NotificationKindJellyfin, "MediaBrowser", "Emby / Jellyfin", "MediaBrowserSettings", "https://jellyfin.org/", "https://wiki.servarr.com/sonarr/supported#mediabrowser", false, true, true, true, false, true, true, true, false, false, false, false},
	{domain.NotificationKindCustomScript, "CustomScript", "Custom Script", "CustomScriptSettings", "https://wiki.servarr.com/sonarr/supported#customscript", "https://wiki.servarr.com/sonarr/supported#customscript", true, true, true, true, true, true, true, true, true, true, true, true},
}

func lookupNotificationDescriptor(impl, contract string, kind domain.NotificationKind) (notificationDescriptor, bool) {
	if impl != "" || contract != "" {
		for _, d := range notificationRegistry {
			if (impl != "" && strings.EqualFold(d.implementation, impl)) ||
				(contract != "" && strings.EqualFold(d.configContract, contract)) {
				return d, true
			}
		}
		return notificationDescriptor{}, false
	}
	for _, d := range notificationRegistry {
		if d.kind == kind {
			return d, true
		}
	}
	return notificationDescriptor{}, false
}

func notificationToResource(cfg domain.NotificationConfig) NotificationResource {
	desc, ok := lookupNotificationDescriptor("", "", cfg.Kind)
	if !ok {
		desc = notificationRegistry[0]
	}
	tags := slices.Clone(cfg.Tags)
	if tags == nil {
		tags = []int64{}
	}
	return NotificationResource{
		ID:                                    cfg.ID,
		Name:                                  cfg.Name,
		Fields:                                notificationSettingsToFields(cfg.Settings, cfg.MediaScope),
		ImplementationName:                    desc.implementationName,
		Implementation:                        desc.implementation,
		ConfigContract:                        desc.configContract,
		InfoLink:                              desc.infoLink,
		Link:                                  desc.link,
		Tags:                                  tags,
		OnGrab:                                cfg.Triggers.OnGrab,
		OnDownload:                            cfg.Triggers.OnDownload,
		OnUpgrade:                             cfg.Triggers.OnUpgrade,
		OnImportComplete:                      cfg.Triggers.OnDownload,
		OnRename:                              cfg.Triggers.OnRename,
		OnSeriesAdd:                           cfg.Triggers.OnMovieAdded,
		OnSeriesDelete:                        cfg.Triggers.OnMovieDelete,
		OnEpisodeFileDelete:                   cfg.Triggers.OnMovieFileDelete,
		OnEpisodeFileDeleteForUpgrade:         cfg.Triggers.OnMovieFileDeleteForUpgrade,
		OnHealthIssue:                         cfg.Triggers.OnHealthIssue,
		IncludeHealthWarnings:                 cfg.Triggers.IncludeHealthWarnings,
		OnHealthRestored:                      cfg.Triggers.OnHealthRestored,
		OnApplicationUpdate:                   cfg.Triggers.OnApplicationUpdate,
		OnManualInteractionRequired:           cfg.Triggers.OnManualInteractionRequired,
		SupportsOnGrab:                        desc.supportsOnGrab,
		SupportsOnDownload:                    desc.supportsOnDownload,
		SupportsOnUpgrade:                     desc.supportsOnUpgrade,
		SupportsOnImportComplete:              desc.supportsOnDownload,
		SupportsOnRename:                      desc.supportsOnRename,
		SupportsOnSeriesAdd:                   desc.supportsOnSeriesAdd,
		SupportsOnSeriesDelete:                desc.supportsOnSeriesDelete,
		SupportsOnEpisodeFileDelete:           desc.supportsOnEpisodeFileDelete,
		SupportsOnEpisodeFileDeleteForUpgrade: desc.supportsOnEpisodeFileDeleteUpgrade,
		SupportsOnHealthIssue:                 desc.supportsOnHealthIssue,
		SupportsOnHealthRestored:              desc.supportsOnHealthRestored,
		SupportsOnApplicationUpdate:           desc.supportsOnApplicationUpdate,
		SupportsOnManualInteractionRequired:   desc.supportsOnManualInteractionRequired,
	}
}

func notificationSchemaResources() []NotificationResource {
	defaults := []domain.NotificationConfig{
		{Kind: domain.NotificationKindWebhook, Settings: domain.WebhookSettings{Method: "POST"}},
		{Kind: domain.NotificationKindDiscord, Settings: domain.DiscordSettings{
			GrabFields:              []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13},
			ImportFields:            []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13},
			ManualInteractionFields: []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
		}},
		{Kind: domain.NotificationKindApprise, Settings: domain.AppriseSettings{NotificationType: "info"}},
		{Kind: domain.NotificationKindPlex, Settings: domain.PlexSettings{Port: 32400, UpdateLibrary: true}},
		{Kind: domain.NotificationKindJellyfin, Settings: domain.JellyfinSettings{Port: 8096, UpdateLibrary: true}},
		{Kind: domain.NotificationKindCustomScript, Settings: domain.CustomScriptSettings{}},
	}
	out := make([]NotificationResource, 0, len(defaults))
	for _, cfg := range defaults {
		out = append(out, notificationToResource(cfg))
	}
	return out
}

func withMediaScopeField(fields []FieldResource, mediaScope domain.MediaType) []FieldResource {
	return renumberFields(append(fields, FieldResource{
		Name:  "mediaScope",
		Label: "Media Scope",
		Type:  "select",
		SelectOptions: []SelectOptionResource{
			{Value: "", Name: "All media", Order: 0},
			{Value: string(domain.MediaTypeMovie), Name: "Movies only", Order: 1},
			{Value: string(domain.MediaTypeSeries), Name: "TV series only", Order: 2},
		},
		Value: string(mediaScope),
	}))
}

func notificationSettingsToFields(settings domain.NotificationSettings, mediaScope domain.MediaType) []FieldResource {
	webhookMethods := []SelectOptionResource{{Value: 1, Name: "POST", Order: 1}, {Value: 2, Name: "PUT", Order: 2}}
	appriseTypes := []SelectOptionResource{{Value: 0, Name: "Info", Order: 0}, {Value: 1, Name: "Success", Order: 1}, {Value: 2, Name: "Warning", Order: 2}, {Value: 3, Name: "Failure", Order: 3}}

	switch s := settings.(type) {
	case domain.WebhookSettings:
		methodVal := 1
		if strings.EqualFold(s.Method, "PUT") {
			methodVal = 2
		}
		headers := make([]domain.WebhookHeader, len(s.Headers))
		copy(headers, s.Headers)
		return withMediaScopeField([]FieldResource{
			{Name: "url", Label: "Webhook URL", Type: "url", Value: s.URL},
			{Name: "method", Label: "Method", Type: "select", SelectOptions: webhookMethods, Value: methodVal},
			{Name: "username", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.Username},
			{Name: "password", Label: "Password", Type: "password", Privacy: "password", Value: maskIfSecret(s.Password, "password")},
			{Name: "headers", Label: "Headers", Type: "keyValueList", Advanced: true, Value: headers},
		}, mediaScope)
	case domain.DiscordSettings:
		return withMediaScopeField([]FieldResource{
			{Name: "webHookUrl", Label: "Webhook URL", Type: "textbox", Value: s.WebhookURL},
			{Name: "username", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.Username},
			{Name: "avatar", Label: "Avatar", Type: "textbox", Value: s.Avatar},
			{Name: "author", Label: "Author", Type: "textbox", Advanced: true, Value: s.Author},
			{Name: "grabFields", Label: "On Grab Fields", Type: "select", Advanced: true, Value: slices.Clone(s.GrabFields)},
			{Name: "importFields", Label: "On Import Fields", Type: "select", Advanced: true, Value: slices.Clone(s.ImportFields)},
			{Name: "manualInteractionFields", Label: "On Manual Interaction Fields", Type: "select", Advanced: true, Value: slices.Clone(s.ManualInteractionFields)},
		}, mediaScope)
	case domain.AppriseSettings:
		notifVal := 0
		switch strings.ToLower(s.NotificationType) {
		case "success":
			notifVal = 1
		case "warning":
			notifVal = 2
		case "failure":
			notifVal = 3
		}
		tags := slices.Clone(s.Tags)
		if tags == nil {
			tags = []string{}
		}
		return withMediaScopeField([]FieldResource{
			{Name: "serverUrl", Label: "Apprise Server URL", Type: "url", Placeholder: "http://localhost:8000", Value: s.ServerURL},
			{Name: "configurationKey", Label: "Apprise Configuration Key", Type: "textbox", Value: s.ConfigurationKey},
			{Name: "statelessUrls", Label: "Apprise Stateless URLs", Type: "textbox", Value: s.StatelessURLs},
			{Name: "notificationType", Label: "Apprise Notification Type", Type: "select", SelectOptions: appriseTypes, Value: notifVal},
			{Name: "tags", Label: "Apprise Tags", Type: "tag", Value: tags},
			{Name: "includePoster", Label: "Include Poster", Type: "checkbox", Value: s.IncludePoster},
			{Name: "authUsername", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.AuthUsername},
			{Name: "authPassword", Label: "Password", Type: "password", Privacy: "password", Value: maskIfSecret(s.AuthPassword, "password")},
		}, mediaScope)
	case domain.PlexSettings:
		return withMediaScopeField([]FieldResource{
			{Name: "host", Label: "Host", Type: "textbox", Value: s.Host},
			{Name: "port", Label: "Port", Type: "textbox", Value: s.Port},
			{Name: "useSsl", Label: "Use SSL", Type: "checkbox", Value: s.UseSSL},
			{Name: "urlBase", Label: "URL Base", Type: "textbox", Advanced: true, Value: s.URLBase},
			{Name: "authToken", Label: "Auth Token", Type: "textbox", Privacy: "apiKey", Advanced: true, Value: maskIfSecret(s.AuthToken, "apiKey")},
			{Name: "updateLibrary", Label: "Update Library", Type: "checkbox", Value: s.UpdateLibrary},
			{Name: "mapFrom", Label: "Map Paths From", Type: "textbox", Advanced: true, Value: s.MapFrom},
			{Name: "mapTo", Label: "Map Paths To", Type: "textbox", Advanced: true, Value: s.MapTo},
		}, mediaScope)
	case domain.JellyfinSettings:
		return withMediaScopeField([]FieldResource{
			{Name: "host", Label: "Host", Type: "textbox", Value: s.Host},
			{Name: "port", Label: "Port", Type: "textbox", Value: s.Port},
			{Name: "useSsl", Label: "Use SSL", Type: "checkbox", Value: s.UseSSL},
			{Name: "urlBase", Label: "URL Base", Type: "textbox", Advanced: true, Value: s.URLBase},
			{Name: "apiKey", Label: "API Key", Type: "textbox", Privacy: "apiKey", Value: maskIfSecret(s.APIKey, "apiKey")},
			{Name: "notify", Label: "Send Notifications", Type: "checkbox", Value: s.Notify},
			{Name: "updateLibrary", Label: "Update Library", Type: "checkbox", Value: s.UpdateLibrary},
			{Name: "mapFrom", Label: "Map Paths From", Type: "textbox", Advanced: true, Value: s.MapFrom},
			{Name: "mapTo", Label: "Map Paths To", Type: "textbox", Advanced: true, Value: s.MapTo},
		}, mediaScope)
	case domain.CustomScriptSettings:
		return withMediaScopeField([]FieldResource{
			{Name: "path", Label: "Path", Type: "filePath", Value: s.Path},
		}, mediaScope)
	default:
		return []FieldResource{}
	}
}

func notificationFromResource(res NotificationResource, existing *domain.NotificationConfig) (domain.NotificationConfig, error) {
	if strings.TrimSpace(res.Name) == "" {
		return domain.NotificationConfig{}, newValidationErr("name", "Name is required", res.Name)
	}
	desc, ok := lookupNotificationDescriptor(res.Implementation, res.ConfigContract, "")
	if !ok {
		return domain.NotificationConfig{}, newValidationErr("implementation", fmt.Sprintf("unsupported notification implementation %q", res.Implementation), res.Implementation)
	}
	if existing != nil && existing.Kind != desc.kind {
		return domain.NotificationConfig{}, newValidationErr("implementation", fmt.Sprintf("cannot change notification implementation from %q to %q", existing.Kind, desc.kind), res.Implementation)
	}

	fi := indexFields(res.Fields)
	var settings domain.NotificationSettings
	var err error

	switch desc.kind {
	case domain.NotificationKindWebhook:
		settings, err = parseWebhookFields(fi, existing)
	case domain.NotificationKindDiscord:
		settings, err = parseDiscordFields(fi)
	case domain.NotificationKindApprise:
		settings, err = parseAppriseFields(fi, existing)
	case domain.NotificationKindPlex:
		settings, err = parsePlexFields(fi, existing)
	case domain.NotificationKindJellyfin:
		settings, err = parseJellyfinFields(fi, existing)
	case domain.NotificationKindCustomScript:
		p := strings.TrimSpace(fi.str("", "path"))
		if p == "" {
			err = newValidationErr("path", "Path is required", p)
		} else {
			settings = domain.CustomScriptSettings{Path: p}
		}
	}
	if err != nil {
		return domain.NotificationConfig{}, err
	}

	triggers := domain.NotificationTriggers{
		OnGrab:                      res.OnGrab,
		OnDownload:                  res.OnDownload || res.OnImportComplete,
		OnUpgrade:                   res.OnUpgrade,
		OnRename:                    res.OnRename,
		OnMovieAdded:                res.OnSeriesAdd,
		OnMovieDelete:               res.OnSeriesDelete,
		OnMovieFileDelete:           res.OnEpisodeFileDelete,
		OnMovieFileDeleteForUpgrade: res.OnEpisodeFileDeleteForUpgrade,
		OnHealthIssue:               res.OnHealthIssue,
		OnHealthRestored:            res.OnHealthRestored,
		OnApplicationUpdate:         res.OnApplicationUpdate,
		OnManualInteractionRequired: res.OnManualInteractionRequired,
		IncludeHealthWarnings:       res.IncludeHealthWarnings,
	}
	enabled := triggers.OnGrab || triggers.OnDownload || triggers.OnUpgrade || triggers.OnRename ||
		triggers.OnMovieAdded || triggers.OnMovieDelete || triggers.OnMovieFileDelete ||
		triggers.OnMovieFileDeleteForUpgrade || triggers.OnHealthIssue || triggers.OnHealthRestored ||
		triggers.OnApplicationUpdate || triggers.OnManualInteractionRequired

	var mediaScope domain.MediaType
	if existing != nil {
		mediaScope = existing.MediaScope
	}
	if rawVal, hasScope := fi.get("mediaScope"); hasScope {
		rawScope := ""
		if rawVal != nil {
			rawScope = strings.TrimSpace(strings.ToLower(fmt.Sprint(rawVal)))
		}
		switch rawScope {
		case "", string(domain.MediaTypeMovie), string(domain.MediaTypeSeries):
			mediaScope = domain.MediaType(rawScope)
		default:
			return domain.NotificationConfig{}, newValidationErr("mediaScope", fmt.Sprintf("invalid mediaScope %q: must be empty, movie, or series", rawScope), rawScope)
		}
	}

	return domain.NotificationConfig{
		ID:         res.ID,
		Kind:       desc.kind,
		Name:       strings.TrimSpace(res.Name),
		Enabled:    enabled,
		MediaScope: mediaScope,
		Triggers:   triggers,
		Tags:       slices.Clone(res.Tags),
		Settings:   settings,
	}, nil
}

func parseWebhookFields(fi fieldIndex, existing *domain.NotificationConfig) (domain.WebhookSettings, error) {
	var prev domain.WebhookSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.WebhookSettings); ok {
			prev = s
		}
	}
	rawURL := strings.TrimSpace(fi.str("", "url"))
	if !validateHTTPURL(rawURL) {
		return domain.WebhookSettings{}, newValidationErr("url", "url must be a valid http or https URL", rawURL)
	}
	methodStr := "POST"
	if v, ok := fi.get("method"); ok && v != nil {
		switch x := v.(type) {
		case string:
			if strings.EqualFold(strings.TrimSpace(x), "PUT") || strings.TrimSpace(x) == "2" {
				methodStr = "PUT"
			}
		default:
			if n, err := parseAnyInt(v); err == nil && n == 2 {
				methodStr = "PUT"
			}
		}
	}
	var headers []domain.WebhookHeader
	if v, ok := fi.get("headers"); ok && v != nil {
		if arr, ok := v.([]any); ok {
			for _, elem := range arr {
				if m, ok := elem.(map[string]any); ok {
					k := strings.TrimSpace(fmt.Sprint(m["key"]))
					val := fmt.Sprint(m["value"])
					if k != "" {
						headers = append(headers, domain.WebhookHeader{Key: k, Value: val})
					}
				}
			}
		}
	}
	return domain.WebhookSettings{
		URL:      rawURL,
		Method:   methodStr,
		Username: fi.str("", "username"),
		Password: fi.secret(prev.Password, "password"),
		Headers:  headers,
	}, nil
}

func parseDiscordFields(fi fieldIndex) (domain.DiscordSettings, error) {
	rawURL := strings.TrimSpace(fi.str("", "webHookUrl", "webhookUrl"))
	if !validateHTTPURL(rawURL) {
		return domain.DiscordSettings{}, newValidationErr("webHookUrl", "webHookUrl must be a valid http or https URL", rawURL)
	}
	grab, err := fi.intSlice(nil, "grabFields")
	if err != nil {
		return domain.DiscordSettings{}, newValidationErr("grabFields", err.Error(), nil)
	}
	imp, err := fi.intSlice(nil, "importFields")
	if err != nil {
		return domain.DiscordSettings{}, newValidationErr("importFields", err.Error(), nil)
	}
	manual, err := fi.intSlice(nil, "manualInteractionFields")
	if err != nil {
		return domain.DiscordSettings{}, newValidationErr("manualInteractionFields", err.Error(), nil)
	}
	return domain.DiscordSettings{
		WebhookURL:              rawURL,
		Username:                fi.str("", "username"),
		Avatar:                  fi.str("", "avatar"),
		Author:                  fi.str("", "author"),
		GrabFields:              grab,
		ImportFields:            imp,
		ManualInteractionFields: manual,
	}, nil
}

func parseAppriseFields(fi fieldIndex, existing *domain.NotificationConfig) (domain.AppriseSettings, error) {
	var prev domain.AppriseSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.AppriseSettings); ok {
			prev = s
		}
	}
	serverURL := strings.TrimSpace(fi.str("", "serverUrl"))
	if !validateHTTPURL(serverURL) {
		return domain.AppriseSettings{}, newValidationErr("serverUrl", "serverUrl must be a valid http or https URL", serverURL)
	}
	configKey := strings.TrimSpace(fi.str("", "configurationKey"))
	stateless := strings.TrimSpace(fi.str("", "statelessUrls"))
	if configKey == "" && stateless == "" {
		return domain.AppriseSettings{}, newValidationErr("configurationKey", "Use either Configuration Key or Stateless URLs", nil)
	}
	notifType := "info"
	if v, ok := fi.get("notificationType"); ok && v != nil {
		if s, ok := v.(string); ok {
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "1", "success":
				notifType = "success"
			case "2", "warning":
				notifType = "warning"
			case "3", "failure":
				notifType = "failure"
			}
		} else if n, err := parseAnyInt(v); err == nil {
			switch n {
			case 1:
				notifType = "success"
			case 2:
				notifType = "warning"
			case 3:
				notifType = "failure"
			}
		}
	}
	tags, err := fi.strSlice(nil, "tags")
	if err != nil {
		return domain.AppriseSettings{}, newValidationErr("tags", err.Error(), nil)
	}
	incPoster, err := fi.boolVal(false, "includePoster")
	if err != nil {
		return domain.AppriseSettings{}, newValidationErr("includePoster", err.Error(), nil)
	}
	return domain.AppriseSettings{
		ServerURL:        serverURL,
		ConfigurationKey: configKey,
		StatelessURLs:    stateless,
		NotificationType: notifType,
		Tags:             tags,
		IncludePoster:    incPoster,
		AuthUsername:     fi.str("", "authUsername"),
		AuthPassword:     fi.secret(prev.AuthPassword, "authPassword"),
	}, nil
}

func parsePlexFields(fi fieldIndex, existing *domain.NotificationConfig) (domain.PlexSettings, error) {
	var prev domain.PlexSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.PlexSettings); ok {
			prev = s
		}
	}
	host := strings.TrimSpace(fi.str("", "host"))
	if host == "" {
		return domain.PlexSettings{}, newValidationErr("host", "Host is required", host)
	}
	port, err := fi.intVal(32400, "port")
	if err != nil || port < 1 || port > 65535 {
		return domain.PlexSettings{}, newValidationErr("port", "Port must be between 1 and 65535", port)
	}
	useSSL, err := fi.boolVal(false, "useSsl")
	if err != nil {
		return domain.PlexSettings{}, newValidationErr("useSsl", err.Error(), nil)
	}
	updateLib, err := fi.boolVal(true, "updateLibrary")
	if err != nil {
		return domain.PlexSettings{}, newValidationErr("updateLibrary", err.Error(), nil)
	}
	return domain.PlexSettings{
		Host:          host,
		Port:          port,
		UseSSL:        useSSL,
		URLBase:       strings.TrimSpace(fi.str("", "urlBase")),
		AuthToken:     fi.secret(prev.AuthToken, "authToken"),
		UpdateLibrary: updateLib,
		MapFrom:       fi.str("", "mapFrom"),
		MapTo:         fi.str("", "mapTo"),
	}, nil
}

func parseJellyfinFields(fi fieldIndex, existing *domain.NotificationConfig) (domain.JellyfinSettings, error) {
	var prev domain.JellyfinSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.JellyfinSettings); ok {
			prev = s
		}
	}
	host := strings.TrimSpace(fi.str("", "host"))
	if host == "" {
		return domain.JellyfinSettings{}, newValidationErr("host", "Host is required", host)
	}
	port, err := fi.intVal(8096, "port")
	if err != nil || port < 1 || port > 65535 {
		return domain.JellyfinSettings{}, newValidationErr("port", "Port must be between 1 and 65535", port)
	}
	apiKey := strings.TrimSpace(fi.secret(prev.APIKey, "apiKey"))
	if apiKey == "" {
		return domain.JellyfinSettings{}, newValidationErr("apiKey", "API Key is required", nil)
	}
	useSSL, err := fi.boolVal(false, "useSsl")
	if err != nil {
		return domain.JellyfinSettings{}, newValidationErr("useSsl", err.Error(), nil)
	}
	notifyFlag, err := fi.boolVal(false, "notify")
	if err != nil {
		return domain.JellyfinSettings{}, newValidationErr("notify", err.Error(), nil)
	}
	updateLib, err := fi.boolVal(true, "updateLibrary")
	if err != nil {
		return domain.JellyfinSettings{}, newValidationErr("updateLibrary", err.Error(), nil)
	}
	return domain.JellyfinSettings{
		Host:          host,
		Port:          port,
		UseSSL:        useSSL,
		URLBase:       strings.TrimSpace(fi.str("", "urlBase")),
		APIKey:        apiKey,
		Notify:        notifyFlag,
		UpdateLibrary: updateLib,
		MapFrom:       fi.str("", "mapFrom"),
		MapTo:         fi.str("", "mapTo"),
	}, nil
}

// --- Custom Format Specifications ---

const customFormatInfoLink = "https://wiki.servarr.com/sonarr/settings#custom-formats-2"

func customFormatSchemaResources() []CustomFormatSpecificationSchema {
	defaults := []domain.CustomFormatSpec{
		domain.ReleaseTitleSpecification{},
		domain.ReleaseGroupSpecification{},
		domain.LanguageSpecification{LanguageID: domain.LanguageEnglish.ID},
		domain.IndexerFlagSpecification{Flag: domain.IndexerFlagGFreeleech},
		domain.SourceSpecification{Source: domain.QualitySourceBluray},
		domain.ResolutionSpecification{Resolution: 1080},
		domain.QualityModifierSpecification{Modifier: domain.QualityModifierRemux},
		domain.SizeSpecification{Min: 0, Max: 10},
		domain.YearSpecification{Min: 1900, Max: 2050},
		domain.EditionSpecification{},
	}
	out := make([]CustomFormatSpecificationSchema, 0, len(defaults))
	for _, spec := range defaults {
		out = append(out, customFormatSpecToSchema(spec))
	}
	return out
}

func customFormatSpecToSchema(spec domain.CustomFormatSpec) CustomFormatSpecificationSchema {
	meta := spec.Meta()
	implName := string(meta.Implementation)
	var fields []FieldResource

	switch s := spec.(type) {
	case domain.ReleaseTitleSpecification:
		implName = "Release Title"
		fields = []FieldResource{{Name: "value", Label: "Regular Expression", Type: "textbox", Value: s.Pattern}}
	case domain.EditionSpecification:
		implName = "Edition"
		fields = []FieldResource{{Name: "value", Label: "Regular Expression", Type: "textbox", Value: s.Pattern}}
	case domain.ReleaseGroupSpecification:
		implName = "Release Group"
		fields = []FieldResource{{Name: "value", Label: "Regular Expression", Type: "textbox", Value: s.Pattern}}
	case domain.LanguageSpecification:
		implName = "Language"
		fields = []FieldResource{
			{Name: "value", Label: "Language", Type: "select", SelectOptions: languageSelectOptions(true), Value: s.LanguageID},
			{Name: "exceptLanguage", Label: "Except Language", Type: "checkbox", Value: s.ExceptLanguage},
		}
	case domain.IndexerFlagSpecification:
		implName = "Indexer Flag"
		fields = []FieldResource{{Name: "value", Label: "Flag", Type: "select", SelectOptions: indexerFlagSelectOptions(), Value: int(s.Flag)}}
	case domain.SourceSpecification:
		implName = "Source"
		value := FieldResource{Name: "value", Label: "Source", Type: "textbox", Value: string(s.Source)}
		if id, ok := s.Source.SonarrID(); ok {
			value.Type, value.SelectOptions, value.Value = "select", qualitySourceSelectOptions(), id
		}
		fields = []FieldResource{value}
	case domain.ResolutionSpecification:
		implName = "Resolution"
		fields = []FieldResource{{Name: "value", Label: "Resolution", Type: "select", SelectOptions: resolutionSelectOptions(), Value: s.Resolution}}
	case domain.QualityModifierSpecification:
		implName = "Quality Modifier"
		modID, _ := s.Modifier.RadarrID()
		fields = []FieldResource{{Name: "value", Label: "Quality Modifier", Type: "select", SelectOptions: qualityModifierSelectOptions(), Value: modID}}
	case domain.SizeSpecification:
		implName = "Size"
		fields = []FieldResource{
			{Name: "min", Label: "Minimum Size", Unit: "GB", Type: "number", IsFloat: true, Value: s.Min},
			{Name: "max", Label: "Maximum Size", Unit: "GB", Type: "number", IsFloat: true, Value: s.Max},
		}
	case domain.YearSpecification:
		implName = "Year"
		fields = []FieldResource{
			{Name: "min", Label: "Minimum Year", Type: "number", Value: s.Min},
			{Name: "max", Label: "Maximum Year", Type: "number", Value: s.Max},
		}
	}

	return CustomFormatSpecificationSchema{
		Name:               meta.Name,
		Implementation:     string(meta.Implementation),
		ImplementationName: implName,
		InfoLink:           customFormatInfoLink,
		Negate:             meta.Negate,
		Required:           meta.Required,
		Fields:             renumberFields(fields),
	}
}

func customFormatSpecFromSchema(schema CustomFormatSpecificationSchema, retained map[retainedSource]bool) (domain.CustomFormatSpec, error) {
	fi := indexFields(schema.Fields)
	impl := strings.TrimSpace(schema.Implementation)

	var spec domain.CustomFormatSpec
	switch domain.CustomFormatSpecType(impl) {
	case domain.CustomFormatSpecReleaseTitle:
		pattern := fi.str("", "value")
		if err := customformat.ValidatePattern(pattern); err != nil {
			return nil, newValidationErr("value", err.Error(), pattern)
		}
		spec = domain.ReleaseTitleSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, Pattern: pattern}
	case domain.CustomFormatSpecEdition:
		pattern := fi.str("", "value")
		if err := customformat.ValidatePattern(pattern); err != nil {
			return nil, newValidationErr("value", err.Error(), pattern)
		}
		spec = domain.EditionSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, Pattern: pattern}
	case domain.CustomFormatSpecReleaseGroup:
		pattern := fi.str("", "value")
		if err := customformat.ValidatePattern(pattern); err != nil {
			return nil, newValidationErr("value", err.Error(), pattern)
		}
		spec = domain.ReleaseGroupSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, Pattern: pattern}
	case domain.CustomFormatSpecLanguage:
		langID, err := fi.intVal(0, "value")
		if err != nil {
			return nil, newValidationErr("value", err.Error(), nil)
		}
		exceptLang, err := fi.boolVal(false, "exceptLanguage")
		if err != nil {
			return nil, newValidationErr("exceptLanguage", err.Error(), nil)
		}
		spec = domain.LanguageSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, LanguageID: langID, ExceptLanguage: exceptLang}
	case domain.CustomFormatSpecIndexerFlag:
		flagInt, err := fi.intVal(0, "value")
		if err != nil {
			return nil, newValidationErr("value", err.Error(), nil)
		}
		spec = domain.IndexerFlagSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, Flag: domain.IndexerFlag(flagInt)}
	case domain.CustomFormatSpecSource:
		src, err := parseSourceField(fi, func(src domain.QualitySource) bool {
			return retained[retainedSource{schema.Name, src}]
		})
		if err != nil {
			return nil, err
		}
		spec = domain.NewSonarrSourceSpecification(schema.Name, schema.Negate, schema.Required, src)
	case domain.CustomFormatSpecResolution:
		resVal, err := fi.intVal(0, "value")
		if err != nil {
			return nil, newValidationErr("value", err.Error(), nil)
		}
		spec = domain.ResolutionSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, Resolution: resVal}
	case domain.CustomFormatSpecQualityModifier:
		mod, err := parseModifierField(fi)
		if err != nil {
			return nil, err
		}
		spec = domain.QualityModifierSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, Modifier: mod}
	case domain.CustomFormatSpecSize:
		minSz, err := fi.floatVal(0, "min")
		if err != nil {
			return nil, newValidationErr("min", err.Error(), nil)
		}
		maxSz, err := fi.floatVal(0, "max")
		if err != nil {
			return nil, newValidationErr("max", err.Error(), nil)
		}
		spec = domain.SizeSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, Min: minSz, Max: maxSz}
	case domain.CustomFormatSpecYear:
		minYr, err := fi.intVal(0, "min")
		if err != nil {
			return nil, newValidationErr("min", err.Error(), nil)
		}
		maxYr, err := fi.intVal(0, "max")
		if err != nil {
			return nil, newValidationErr("max", err.Error(), nil)
		}
		spec = domain.YearSpecification{Name: schema.Name, Negate: schema.Negate, Required: schema.Required, Min: minYr, Max: maxYr}
	default:
		return nil, newValidationErr("implementation", fmt.Sprintf("unknown custom format specification %q", impl), impl)
	}

	if err := spec.Validate(); err != nil {
		return nil, newValidationErr("fields", err.Error(), nil)
	}
	return spec, nil
}

func parseSourceField(fi fieldIndex, keepsStored func(domain.QualitySource) bool) (domain.QualitySource, error) {
	v, ok := fi.get("value")
	if !ok || v == nil {
		return domain.QualitySourceUnknown, nil
	}
	if s, isStr := v.(string); isStr {
		trimmed := strings.TrimSpace(s)
		if id, err := strconv.Atoi(trimmed); err == nil {
			if src, valid := domain.QualitySourceFromSonarrID(id); valid {
				return src, nil
			}
			return "", newValidationErr("value", fmt.Sprintf("invalid quality source %d", id), v)
		}
		// The API accepts only sources Sonarr defines, except a movie-only
		// source an imported condition already stores and the edit keeps.
		if src, valid := domain.QualitySourceFromSonarrName(trimmed); valid {
			if _, sonarr := src.SonarrID(); sonarr || keepsStored(src) {
				return src, nil
			}
		}
		return "", newValidationErr("value", fmt.Sprintf("invalid quality source %q", s), v)
	}
	id, err := parseAnyInt(v)
	if err != nil {
		return "", newValidationErr("value", err.Error(), v)
	}
	src, valid := domain.QualitySourceFromSonarrID(id)
	if !valid {
		return "", newValidationErr("value", fmt.Sprintf("invalid quality source %d", id), v)
	}
	return src, nil
}

func parseModifierField(fi fieldIndex) (domain.QualityModifier, error) {
	v, ok := fi.get("value")
	if !ok || v == nil {
		return domain.QualityModifierNone, nil
	}
	if s, isStr := v.(string); isStr {
		if id, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			if mod, valid := domain.QualityModifierFromRadarrID(id); valid {
				return mod, nil
			}
			return "", newValidationErr("value", fmt.Sprintf("invalid quality modifier %d", id), v)
		}
		norm := domain.QualityModifier(strings.ToLower(strings.TrimSpace(s)))
		if norm.Valid() {
			return norm, nil
		}
		return "", newValidationErr("value", fmt.Sprintf("invalid quality modifier %q", s), v)
	}
	id, err := parseAnyInt(v)
	if err != nil {
		return "", newValidationErr("value", err.Error(), v)
	}
	mod, valid := domain.QualityModifierFromRadarrID(id)
	if !valid {
		return "", newValidationErr("value", fmt.Sprintf("invalid quality modifier %d", id), v)
	}
	return mod, nil
}

func redactSafeError(err error, redactor *config.Redactor) string {
	if err == nil {
		return ""
	}
	if redactor != nil {
		return redactor.RedactString(err.Error())
	}
	return err.Error()
}
