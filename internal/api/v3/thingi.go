package v3

import (
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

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

// --- Shared field helpers ---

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
	if s == maskedSecret {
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
		return 0, fmt.Errorf("invalid number value %v", v)
	}
}

func maskIfSecret(val string, privacy string) any {
	if (privacy == "apiKey" || privacy == "password") && val != "" {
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

func renumberFields(fields []FieldResource) []FieldResource {
	for i := range fields {
		fields[i].Order = i
		if fields[i].Privacy == "" {
			fields[i].Privacy = "normal"
		}
	}
	return fields
}

// --- Shared SelectOptions builders ---

func languageSelectOptions(includeSpecial bool) []SelectOptionResource {
	all := domain.AllLanguages()
	var filtered []domain.Language
	for _, l := range all {
		if !includeSpecial && (l.ID == domain.LanguageUnknown.ID || l.ID == domain.LanguageAny.ID) {
			continue
		}
		filtered = append(filtered, l)
	}
	sort.Slice(filtered, func(i, j int) bool {
		iPos := filtered[i].ID > 0
		jPos := filtered[j].ID > 0
		if iPos != jPos {
			return !iPos
		}
		return filtered[i].Name < filtered[j].Name
	})
	dividerID := domain.LanguageUnknown.ID
	if !includeSpecial {
		dividerID = domain.LanguageOriginal.ID
	}
	out := make([]SelectOptionResource, 0, len(filtered))
	for i, l := range filtered {
		out = append(out, SelectOptionResource{
			Value:        l.ID,
			Name:         l.Name,
			Order:        i,
			DividerAfter: l.ID == dividerID,
		})
	}
	return out
}

func indexerFlagSelectOptions() []SelectOptionResource {
	type flagOpt struct {
		flag domain.IndexerFlag
		name string
	}
	opts := []flagOpt{
		{domain.IndexerFlagGFreeleech, "G Freeleech"},
		{domain.IndexerFlagGHalfleech, "G Halfleech"},
		{domain.IndexerFlagGDoubleUpload, "G DoubleUpload"},
		{domain.IndexerFlagPTPGolden, "PTP Golden"},
		{domain.IndexerFlagPTPApproved, "PTP Approved"},
		{domain.IndexerFlagGInternal, "G Internal"},
		{domain.IndexerFlagGScene, "G Scene"},
		{domain.IndexerFlagGFreeleech75, "G Freeleech75"},
		{domain.IndexerFlagGFreeleech25, "G Freeleech25"},
		{domain.IndexerFlagNuked, "Nuked"},
	}
	out := make([]SelectOptionResource, 0, len(opts))
	for _, o := range opts {
		out = append(out, SelectOptionResource{
			Value: int(o.flag),
			Name:  o.name,
			Order: int(o.flag),
		})
	}
	return out
}

func failDownloadsSelectOptions() []SelectOptionResource {
	return []SelectOptionResource{
		{Value: 0, Name: "Executables", Order: 0, Hint: "(0)"},
		{Value: 1, Name: "Potentially Dangerous", Order: 1, Hint: "(1)"},
	}
}

func qualitySourceSelectOptions() []SelectOptionResource {
	items := []struct {
		id   int
		name string
	}{
		{0, "UNKNOWN"},
		{1, "CAM"},
		{2, "TELESYNC"},
		{3, "TELECINE"},
		{4, "WORKPRINT"},
		{5, "DVD"},
		{6, "TV"},
		{7, "WEBDL"},
		{8, "WEBRIP"},
		{9, "BLURAY"},
	}
	out := make([]SelectOptionResource, 0, len(items))
	for _, it := range items {
		out = append(out, SelectOptionResource{Value: it.id, Name: it.name, Order: it.id})
	}
	return out
}

func resolutionSelectOptions() []SelectOptionResource {
	items := []struct {
		val  int
		name string
	}{
		{0, "Unknown"},
		{360, "R360p"},
		{480, "R480p"},
		{540, "R540p"},
		{576, "R576p"},
		{720, "R720p"},
		{1080, "R1080p"},
		{2160, "R2160p"},
	}
	out := make([]SelectOptionResource, 0, len(items))
	for _, it := range items {
		out = append(out, SelectOptionResource{Value: it.val, Name: it.name, Order: it.val})
	}
	return out
}

func qualityModifierSelectOptions() []SelectOptionResource {
	items := []struct {
		id   int
		name string
	}{
		{0, "NONE"},
		{1, "REGIONAL"},
		{2, "SCREENER"},
		{3, "RAWHD"},
		{4, "BRDISK"},
		{5, "REMUX"},
	}
	out := make([]SelectOptionResource, 0, len(items))
	for _, it := range items {
		out = append(out, SelectOptionResource{Value: it.id, Name: it.name, Order: it.id})
	}
	return out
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
		infoLink:           "https://wiki.servarr.com/radarr/supported#newznab",
	},
	{
		kind:               domain.IndexerKindTorznab,
		implementation:     "Torznab",
		implementationName: "Torznab",
		configContract:     "TorznabSettings",
		protocol:           domain.ProtocolTorrent,
		infoLink:           "https://wiki.servarr.com/radarr/supported#torznab",
	},
}

func lookupIndexerDescriptor(impl, contract string, kind domain.IndexerKind) (indexerDescriptor, bool) {
	for _, d := range indexerRegistry {
		if (kind != "" && d.kind == kind) ||
			(impl != "" && strings.EqualFold(d.implementation, impl)) ||
			(contract != "" && strings.EqualFold(d.configContract, contract)) {
			return d, true
		}
	}
	return indexerDescriptor{}, false
}

func indexerToResource(cfg domain.IndexerConfig) IndexerResource {
	desc, ok := lookupIndexerDescriptor("", "", cfg.Kind)
	if !ok {
		desc = indexerRegistry[0]
	}

	tags := make([]int64, len(cfg.Tags))
	copy(tags, cfg.Tags)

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
	out := make([]IndexerResource, 0, len(indexerRegistry))
	for _, d := range indexerRegistry {
		var defaults domain.IndexerSettings
		if d.kind == domain.IndexerKindTorznab {
			defaults = domain.TorznabSettings{
				APIPath:        "/api",
				Categories:     []int{2000, 2010, 2020, 2030, 2040, 2045, 2050, 2060},
				MinimumSeeders: 1,
			}
		} else {
			defaults = domain.NewznabSettings{
				APIPath:    "/api",
				Categories: []int{2000, 2010, 2020, 2030, 2040, 2045, 2050, 2060},
			}
		}
		out = append(out, indexerToResource(domain.IndexerConfig{
			Kind:                    d.kind,
			Enabled:                 true,
			EnableRSS:               true,
			EnableAutomaticSearch:   true,
			EnableInteractiveSearch: true,
			Priority:                25,
			Settings:                defaults,
		}))
	}
	return out
}

func indexerSettingsToFields(kind domain.IndexerKind, settings domain.IndexerSettings) []FieldResource {
	var (
		baseURL, apiPath, apiKey, addParams string
		cats, multiLangs, failDls           []int
		removeYear                          bool
	)

	switch s := settings.(type) {
	case domain.NewznabSettings:
		baseURL, apiPath, apiKey, addParams = s.BaseURL, s.APIPath, s.APIKey, s.AdditionalParameters
		cats, multiLangs, failDls, removeYear = s.Categories, s.MultiLanguages, s.FailDownloads, s.RemoveYear
	case domain.TorznabSettings:
		baseURL, apiPath, apiKey, addParams = s.BaseURL, s.APIPath, s.APIKey, s.AdditionalParameters
		cats, multiLangs, failDls, removeYear = s.Categories, s.MultiLanguages, s.FailDownloads, s.RemoveYear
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
		var seedRatioVal any
		if seedRatio != nil {
			seedRatioVal = *seedRatio
		}
		var seedTimeVal any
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
	cats, err := fi.intSlice([]int{2000, 2010, 2020, 2030, 2040, 2045, 2050, 2060}, "categories")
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
	{
		kind:               domain.DownloadClientKindQBittorrent,
		implementation:     "QBittorrent",
		implementationName: "qBittorrent",
		configContract:     "QBittorrentSettings",
		protocol:           domain.ProtocolTorrent,
		infoLink:           "https://wiki.servarr.com/radarr/supported#qbittorrent",
	},
	{
		kind:               domain.DownloadClientKindTransmission,
		implementation:     "Transmission",
		implementationName: "Transmission",
		configContract:     "TransmissionSettings",
		protocol:           domain.ProtocolTorrent,
		infoLink:           "https://wiki.servarr.com/radarr/supported#transmission",
	},
	{
		kind:               domain.DownloadClientKindSABnzbd,
		implementation:     "Sabnzbd",
		implementationName: "SABnzbd",
		configContract:     "SabnzbdSettings",
		protocol:           domain.ProtocolUsenet,
		infoLink:           "https://wiki.servarr.com/radarr/supported#sabnzbd",
	},
	{
		kind:               domain.DownloadClientKindNZBGet,
		implementation:     "Nzbget",
		implementationName: "NZBGet",
		configContract:     "NzbgetSettings",
		protocol:           domain.ProtocolUsenet,
		infoLink:           "https://wiki.servarr.com/radarr/supported#nzbget",
	},
	{
		kind:               domain.DownloadClientKindBlackhole,
		implementation:     "TorrentBlackhole",
		implementationName: "Torrent Blackhole",
		configContract:     "TorrentBlackholeSettings",
		protocol:           domain.ProtocolTorrent,
		infoLink:           "https://wiki.servarr.com/radarr/supported#torrentblackhole",
	},
	{
		kind:               domain.DownloadClientKindBlackhole,
		implementation:     "UsenetBlackhole",
		implementationName: "Usenet Blackhole",
		configContract:     "UsenetBlackholeSettings",
		protocol:           domain.ProtocolUsenet,
		infoLink:           "https://wiki.servarr.com/radarr/supported#usenetblackhole",
	},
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

func downloadClientToResource(cfg domain.DownloadClientConfig) DownloadClientResource {
	desc, ok := lookupDownloadClientDescriptor("", "", &cfg)
	if !ok {
		desc = downloadClientRegistry[0]
	}
	tags := make([]int64, len(cfg.Tags))
	copy(tags, cfg.Tags)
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
			Kind:                     domain.DownloadClientKindQBittorrent,
			Enabled:                  false,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
			Settings: domain.QBittorrentSettings{
				Host:     "localhost",
				Port:     8080,
				Category: "radarr",
			},
		},
		{
			Kind:                     domain.DownloadClientKindTransmission,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
			Settings: domain.TransmissionSettings{
				Host:     "localhost",
				Port:     9091,
				URLBase:  "/transmission/",
				Category: "radarr",
			},
		},
		{
			Kind:                     domain.DownloadClientKindSABnzbd,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
			Settings: domain.SABnzbdSettings{
				Host:           "localhost",
				Port:           8080,
				Category:       "movies",
				RecentPriority: -100,
				OlderPriority:  -100,
			},
		},
		{
			Kind:                     domain.DownloadClientKindNZBGet,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
			Settings: domain.NZBGetSettings{
				Host:     "localhost",
				Port:     6789,
				Username: "nzbget",
				Category: "Movies",
			},
		},
		{
			Kind:                     domain.DownloadClientKindBlackhole,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
			Settings: domain.BlackholeSettings{
				Protocol:            domain.ProtocolTorrent,
				MagnetFileExtension: ".magnet",
				ReadOnly:            true,
			},
		},
		{
			Kind:                     domain.DownloadClientKindBlackhole,
			Priority:                 1,
			RemoveCompletedDownloads: true,
			RemoveFailedDownloads:    true,
			Settings: domain.BlackholeSettings{
				Protocol: domain.ProtocolUsenet,
			},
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

func downloadClientSettingsToFields(impl string, settings domain.DownloadClientSettings) []FieldResource {
	qbitPrioOpts := []SelectOptionResource{
		{Value: 0, Name: "Last", Order: 0},
		{Value: 1, Name: "First", Order: 1},
	}
	qbitStateOpts := []SelectOptionResource{
		{Value: 0, Name: "Started", Order: 0, Hint: "(0)"},
		{Value: 1, Name: "Force Started", Order: 1, Hint: "(1)"},
		{Value: 2, Name: "Stopped", Order: 2, Hint: "(2)"},
	}
	qbitLayoutOpts := []SelectOptionResource{
		{Value: 0, Name: "Default", Order: 0},
		{Value: 1, Name: "Original", Order: 1},
		{Value: 2, Name: "Subfolder", Order: 2},
		{Value: 3, Name: "NoSubfolder", Order: 3},
	}
	sabPrioOpts := []SelectOptionResource{
		{Value: -100, Name: "Default", Order: -100},
		{Value: -2, Name: "Paused", Order: -2},
		{Value: -1, Name: "Low", Order: -1},
		{Value: 0, Name: "Normal", Order: 0},
		{Value: 1, Name: "High", Order: 1},
		{Value: 2, Name: "Force", Order: 2},
	}
	nzbgetPrioOpts := []SelectOptionResource{
		{Value: -100, Name: "VeryLow", Order: -100},
		{Value: -50, Name: "Low", Order: -50},
		{Value: 0, Name: "Normal", Order: 0},
		{Value: 50, Name: "High", Order: 50},
		{Value: 100, Name: "VeryHigh", Order: 100},
		{Value: 900, Name: "Force", Order: 900},
	}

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
			{Name: "movieCategory", Label: "Category", Type: "textbox", Value: s.Category},
			{Name: "tvCategory", Label: "TV Category", Type: "textbox", Value: s.TVCategory},
			{Name: "movieImportedCategory", Label: "Post-Import Category", Type: "textbox", Advanced: true, Value: s.PostImportCategory},
			{Name: "recentMoviePriority", Label: "Recent Priority", Type: "select", SelectOptions: qbitPrioOpts, Value: s.RecentPriority},
			{Name: "olderMoviePriority", Label: "Older Priority", Type: "select", SelectOptions: qbitPrioOpts, Value: s.OlderPriority},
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
			{Name: "movieCategory", Label: "Category", Type: "textbox", Value: s.Category},
			{Name: "tvCategory", Label: "TV Category", Type: "textbox", Value: s.TVCategory},
			{Name: "movieImportedCategory", Label: "Post-Import Category", Type: "textbox", Advanced: true, Value: s.PostImportCategory},
			{Name: "movieDirectory", Label: "Directory", Type: "textbox", Advanced: true, Value: s.Directory},
			{Name: "recentMoviePriority", Label: "Recent Priority", Type: "select", SelectOptions: qbitPrioOpts, Value: s.RecentPriority},
			{Name: "olderMoviePriority", Label: "Older Priority", Type: "select", SelectOptions: qbitPrioOpts, Value: s.OlderPriority},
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
			{Name: "movieCategory", Label: "Category", Type: "textbox", Value: s.Category},
			{Name: "tvCategory", Label: "TV Category", Type: "textbox", Value: s.TVCategory},
			{Name: "recentMoviePriority", Label: "Recent Priority", Type: "select", SelectOptions: sabPrioOpts, Value: s.RecentPriority},
			{Name: "olderMoviePriority", Label: "Older Priority", Type: "select", SelectOptions: sabPrioOpts, Value: s.OlderPriority},
		})
	case domain.NZBGetSettings:
		return renumberFields([]FieldResource{
			{Name: "host", Label: "Host", Type: "textbox", Value: s.Host},
			{Name: "port", Label: "Port", Type: "textbox", Value: s.Port},
			{Name: "useSsl", Label: "Use SSL", Type: "checkbox", Value: s.UseSSL},
			{Name: "urlBase", Label: "URL Base", Type: "textbox", Advanced: true, Value: s.URLBase},
			{Name: "username", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.Username},
			{Name: "password", Label: "Password", Type: "password", Privacy: "password", Value: maskIfSecret(s.Password, "password")},
			{Name: "movieCategory", Label: "Category", Type: "textbox", Value: s.Category},
			{Name: "tvCategory", Label: "TV Category", Type: "textbox", Value: s.TVCategory},
			{Name: "recentMoviePriority", Label: "Recent Priority", Type: "select", SelectOptions: nzbgetPrioOpts, Value: s.RecentPriority},
			{Name: "olderMoviePriority", Label: "Older Priority", Type: "select", SelectOptions: nzbgetPrioOpts, Value: s.OlderPriority},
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

	switch desc.implementation {
	case "QBittorrent":
		settings, err = parseQBittorrentFields(fi, existing)
	case "Transmission":
		settings, err = parseTransmissionFields(fi, existing)
	case "Sabnzbd":
		settings, err = parseSabnzbdFields(fi, existing)
	case "Nzbget":
		settings, err = parseNzbgetFields(fi, existing)
	case "TorrentBlackhole":
		settings, err = parseTorrentBlackholeFields(fi)
	case "UsenetBlackhole":
		settings, err = parseUsenetBlackholeFields(fi)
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

func parseQBittorrentFields(fi fieldIndex, existing *domain.DownloadClientConfig) (domain.QBittorrentSettings, error) {
	var prev domain.QBittorrentSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.QBittorrentSettings); ok {
			prev = s
		}
	}
	host := strings.TrimSpace(fi.str("localhost", "host"))
	if host == "" {
		return domain.QBittorrentSettings{}, newValidationErr("host", "Host is required", host)
	}
	port, err := fi.intVal(8080, "port")
	if err != nil || port < 1 || port > 65535 {
		return domain.QBittorrentSettings{}, newValidationErr("port", "Port must be between 1 and 65535", port)
	}
	useSSL, err := fi.boolVal(false, "useSsl")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("useSsl", err.Error(), nil)
	}
	recentPrio, err := fi.intVal(0, "recentMoviePriority", "recentPriority")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("recentMoviePriority", err.Error(), nil)
	}
	olderPrio, err := fi.intVal(0, "olderMoviePriority", "olderPriority")
	if err != nil {
		return domain.QBittorrentSettings{}, newValidationErr("olderMoviePriority", err.Error(), nil)
	}
	initState, err := fi.intVal(0, "initialState")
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
	return domain.QBittorrentSettings{
		Host:               host,
		Port:               port,
		UseSSL:             useSSL,
		URLBase:            strings.TrimSpace(fi.str("", "urlBase")),
		APIKey:             fi.secret(prev.APIKey, "apiKey"),
		Username:           fi.str("", "username"),
		Password:           fi.secret(prev.Password, "password"),
		Category:           fi.str("radarr", "movieCategory", "category"),
		TVCategory:         strings.TrimSpace(fi.str(prev.TVCategory, "tvCategory")),
		PostImportCategory: fi.str("", "movieImportedCategory", "postImportCategory"),
		RecentPriority:     recentPrio,
		OlderPriority:      olderPrio,
		InitialState:       initState,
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
	host := strings.TrimSpace(fi.str("localhost", "host"))
	if host == "" {
		return domain.TransmissionSettings{}, newValidationErr("host", "Host is required", host)
	}
	port, err := fi.intVal(9091, "port")
	if err != nil || port < 1 || port > 65535 {
		return domain.TransmissionSettings{}, newValidationErr("port", "Port must be between 1 and 65535", port)
	}
	useSSL, err := fi.boolVal(false, "useSsl")
	if err != nil {
		return domain.TransmissionSettings{}, newValidationErr("useSsl", err.Error(), nil)
	}
	recentPrio, err := fi.intVal(0, "recentMoviePriority", "recentPriority")
	if err != nil {
		return domain.TransmissionSettings{}, newValidationErr("recentMoviePriority", err.Error(), nil)
	}
	olderPrio, err := fi.intVal(0, "olderMoviePriority", "olderPriority")
	if err != nil {
		return domain.TransmissionSettings{}, newValidationErr("olderMoviePriority", err.Error(), nil)
	}
	addPaused, err := fi.boolVal(false, "addPaused")
	if err != nil {
		return domain.TransmissionSettings{}, newValidationErr("addPaused", err.Error(), nil)
	}
	return domain.TransmissionSettings{
		Host:               host,
		Port:               port,
		UseSSL:             useSSL,
		URLBase:            fi.str("/transmission/", "urlBase"),
		Username:           fi.str("", "username"),
		Password:           fi.secret(prev.Password, "password"),
		Category:           fi.str("radarr", "movieCategory", "category"),
		TVCategory:         strings.TrimSpace(fi.str(prev.TVCategory, "tvCategory")),
		PostImportCategory: fi.str("", "movieImportedCategory", "postImportCategory"),
		Directory:          fi.str("", "movieDirectory", "directory"),
		RecentPriority:     recentPrio,
		OlderPriority:      olderPrio,
		AddPaused:          addPaused,
	}, nil
}

func parseSabnzbdFields(fi fieldIndex, existing *domain.DownloadClientConfig) (domain.SABnzbdSettings, error) {
	var prev domain.SABnzbdSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.SABnzbdSettings); ok {
			prev = s
		}
	}
	host := strings.TrimSpace(fi.str("localhost", "host"))
	if host == "" {
		return domain.SABnzbdSettings{}, newValidationErr("host", "Host is required", host)
	}
	port, err := fi.intVal(8080, "port")
	if err != nil || port < 1 || port > 65535 {
		return domain.SABnzbdSettings{}, newValidationErr("port", "Port must be between 1 and 65535", port)
	}
	useSSL, err := fi.boolVal(false, "useSsl")
	if err != nil {
		return domain.SABnzbdSettings{}, newValidationErr("useSsl", err.Error(), nil)
	}
	apiKey := fi.secret(prev.APIKey, "apiKey")
	username := fi.str("", "username")
	password := fi.secret(prev.Password, "password")
	if strings.TrimSpace(apiKey) == "" && strings.TrimSpace(username) == "" {
		return domain.SABnzbdSettings{}, newValidationErr("apiKey", "API Key or Username/Password is required", nil)
	}
	recentPrio, err := fi.intVal(-100, "recentMoviePriority", "recentPriority")
	if err != nil {
		return domain.SABnzbdSettings{}, newValidationErr("recentMoviePriority", err.Error(), nil)
	}
	olderPrio, err := fi.intVal(-100, "olderMoviePriority", "olderPriority")
	if err != nil {
		return domain.SABnzbdSettings{}, newValidationErr("olderMoviePriority", err.Error(), nil)
	}
	return domain.SABnzbdSettings{
		Host:           host,
		Port:           port,
		UseSSL:         useSSL,
		URLBase:        strings.TrimSpace(fi.str("", "urlBase")),
		APIKey:         apiKey,
		Username:       username,
		Password:       password,
		Category:       fi.str("movies", "movieCategory", "category"),
		TVCategory:     strings.TrimSpace(fi.str(prev.TVCategory, "tvCategory")),
		RecentPriority: recentPrio,
		OlderPriority:  olderPrio,
	}, nil
}

func parseNzbgetFields(fi fieldIndex, existing *domain.DownloadClientConfig) (domain.NZBGetSettings, error) {
	var prev domain.NZBGetSettings
	if existing != nil {
		if s, ok := existing.Settings.(domain.NZBGetSettings); ok {
			prev = s
		}
	}
	host := strings.TrimSpace(fi.str("localhost", "host"))
	if host == "" {
		return domain.NZBGetSettings{}, newValidationErr("host", "Host is required", host)
	}
	port, err := fi.intVal(6789, "port")
	if err != nil || port < 1 || port > 65535 {
		return domain.NZBGetSettings{}, newValidationErr("port", "Port must be between 1 and 65535", port)
	}
	useSSL, err := fi.boolVal(false, "useSsl")
	if err != nil {
		return domain.NZBGetSettings{}, newValidationErr("useSsl", err.Error(), nil)
	}
	recentPrio, err := fi.intVal(0, "recentMoviePriority", "recentPriority")
	if err != nil {
		return domain.NZBGetSettings{}, newValidationErr("recentMoviePriority", err.Error(), nil)
	}
	olderPrio, err := fi.intVal(0, "olderMoviePriority", "olderPriority")
	if err != nil {
		return domain.NZBGetSettings{}, newValidationErr("olderMoviePriority", err.Error(), nil)
	}
	addPaused, err := fi.boolVal(false, "addPaused")
	if err != nil {
		return domain.NZBGetSettings{}, newValidationErr("addPaused", err.Error(), nil)
	}
	return domain.NZBGetSettings{
		Host:           host,
		Port:           port,
		UseSSL:         useSSL,
		URLBase:        strings.TrimSpace(fi.str("", "urlBase")),
		Username:       fi.str("nzbget", "username"),
		Password:       fi.secret(prev.Password, "password"),
		Category:       fi.str("Movies", "movieCategory", "category"),
		TVCategory:     strings.TrimSpace(fi.str(prev.TVCategory, "tvCategory")),
		RecentPriority: recentPrio,
		OlderPriority:  olderPrio,
		AddPaused:      addPaused,
	}, nil
}

func parseTorrentBlackholeFields(fi fieldIndex) (domain.BlackholeSettings, error) {
	folder := strings.TrimSpace(fi.str("", "torrentFolder", "folder"))
	if folder == "" {
		return domain.BlackholeSettings{}, newValidationErr("torrentFolder", "Torrent Folder is required", folder)
	}
	saveMagnets, err := fi.boolVal(false, "saveMagnetFiles")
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
		Protocol:            domain.ProtocolTorrent,
		Folder:              folder,
		WatchFolder:         strings.TrimSpace(fi.str("", "watchFolder")),
		SaveMagnetFiles:     saveMagnets,
		MagnetFileExtension: ext,
		ReadOnly:            readOnly,
	}, nil
}

func parseUsenetBlackholeFields(fi fieldIndex) (domain.BlackholeSettings, error) {
	folder := strings.TrimSpace(fi.str("", "nzbFolder", "folder"))
	if folder == "" {
		return domain.BlackholeSettings{}, newValidationErr("nzbFolder", "Nzb Folder is required", folder)
	}
	watch := strings.TrimSpace(fi.str("", "watchFolder"))
	if watch == "" {
		return domain.BlackholeSettings{}, newValidationErr("watchFolder", "Watch Folder is required", watch)
	}
	return domain.BlackholeSettings{
		Protocol:    domain.ProtocolUsenet,
		Folder:      folder,
		WatchFolder: watch,
	}, nil
}

// --- Notifications ---

type notificationDescriptor struct {
	kind                                domain.NotificationKind
	implementation                      string
	implementationName                  string
	configContract                      string
	link                                string
	supportsOnGrab                      bool
	supportsOnDownload                  bool
	supportsOnUpgrade                   bool
	supportsOnRename                    bool
	supportsOnMovieAdded                bool
	supportsOnMovieDelete               bool
	supportsOnMovieFileDelete           bool
	supportsOnMovieFileDeleteForUpgrade bool
	supportsOnHealthIssue               bool
	supportsOnHealthRestored            bool
	supportsOnApplicationUpdate         bool
	supportsOnManualInteractionRequired bool
}

var notificationRegistry = []notificationDescriptor{
	{
		kind:                                domain.NotificationKindWebhook,
		implementation:                      "Webhook",
		implementationName:                  "Webhook",
		configContract:                      "WebhookSettings",
		link:                                "https://wiki.servarr.com/radarr/settings#connect",
		supportsOnGrab:                      true,
		supportsOnDownload:                  true,
		supportsOnUpgrade:                   true,
		supportsOnRename:                    true,
		supportsOnMovieAdded:                true,
		supportsOnMovieDelete:               true,
		supportsOnMovieFileDelete:           true,
		supportsOnMovieFileDeleteForUpgrade: true,
		supportsOnHealthIssue:               true,
		supportsOnHealthRestored:            true,
		supportsOnApplicationUpdate:         true,
		supportsOnManualInteractionRequired: true,
	},
	{
		kind:                                domain.NotificationKindDiscord,
		implementation:                      "Discord",
		implementationName:                  "Discord",
		configContract:                      "DiscordSettings",
		link:                                "https://support.discordapp.com/hc/en-us/articles/228383668-Intro-to-Webhooks",
		supportsOnGrab:                      true,
		supportsOnDownload:                  true,
		supportsOnUpgrade:                   true,
		supportsOnRename:                    true,
		supportsOnMovieAdded:                true,
		supportsOnMovieDelete:               true,
		supportsOnMovieFileDelete:           true,
		supportsOnMovieFileDeleteForUpgrade: true,
		supportsOnHealthIssue:               true,
		supportsOnHealthRestored:            true,
		supportsOnApplicationUpdate:         true,
		supportsOnManualInteractionRequired: true,
	},
	{
		kind:                                domain.NotificationKindApprise,
		implementation:                      "Apprise",
		implementationName:                  "Apprise",
		configContract:                      "AppriseSettings",
		link:                                "https://github.com/caronc/apprise",
		supportsOnGrab:                      true,
		supportsOnDownload:                  true,
		supportsOnUpgrade:                   true,
		supportsOnRename:                    false,
		supportsOnMovieAdded:                true,
		supportsOnMovieDelete:               true,
		supportsOnMovieFileDelete:           true,
		supportsOnMovieFileDeleteForUpgrade: true,
		supportsOnHealthIssue:               true,
		supportsOnHealthRestored:            true,
		supportsOnApplicationUpdate:         true,
		supportsOnManualInteractionRequired: true,
	},
	{
		kind:                                domain.NotificationKindPlex,
		implementation:                      "PlexServer",
		implementationName:                  "Plex Media Server",
		configContract:                      "PlexServerSettings",
		link:                                "https://www.plex.tv/",
		supportsOnDownload:                  true,
		supportsOnUpgrade:                   true,
		supportsOnRename:                    true,
		supportsOnMovieDelete:               true,
		supportsOnMovieFileDelete:           true,
		supportsOnMovieFileDeleteForUpgrade: true,
	},
	{
		kind:                                domain.NotificationKindJellyfin,
		implementation:                      "MediaBrowser",
		implementationName:                  "Emby / Jellyfin",
		configContract:                      "MediaBrowserSettings",
		link:                                "https://emby.media/",
		supportsOnGrab:                      true,
		supportsOnDownload:                  true,
		supportsOnUpgrade:                   true,
		supportsOnRename:                    true,
		supportsOnMovieDelete:               true,
		supportsOnMovieFileDelete:           true,
		supportsOnMovieFileDeleteForUpgrade: true,
		supportsOnHealthIssue:               true,
		supportsOnHealthRestored:            true,
		supportsOnApplicationUpdate:         true,
	},
	{
		kind:                                domain.NotificationKindCustomScript,
		implementation:                      "CustomScript",
		implementationName:                  "Custom Script",
		configContract:                      "CustomScriptSettings",
		link:                                "https://wiki.servarr.com/radarr/settings#connections",
		supportsOnGrab:                      true,
		supportsOnDownload:                  true,
		supportsOnUpgrade:                   true,
		supportsOnRename:                    true,
		supportsOnMovieAdded:                true,
		supportsOnMovieDelete:               true,
		supportsOnMovieFileDelete:           true,
		supportsOnMovieFileDeleteForUpgrade: true,
		supportsOnHealthIssue:               true,
		supportsOnHealthRestored:            true,
		supportsOnApplicationUpdate:         true,
		supportsOnManualInteractionRequired: true,
	},
}

func lookupNotificationDescriptor(impl, contract string, kind domain.NotificationKind) (notificationDescriptor, bool) {
	for _, d := range notificationRegistry {
		if (kind != "" && d.kind == kind) ||
			(impl != "" && strings.EqualFold(d.implementation, impl)) ||
			(contract != "" && strings.EqualFold(d.configContract, contract)) {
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
	tags := make([]int64, len(cfg.Tags))
	copy(tags, cfg.Tags)
	return NotificationResource{
		ID:                                  cfg.ID,
		Name:                                cfg.Name,
		Fields:                              notificationSettingsToFields(cfg.Settings, cfg.MediaScope),
		ImplementationName:                  desc.implementationName,
		Implementation:                      desc.implementation,
		ConfigContract:                      desc.configContract,
		InfoLink:                            desc.link,
		Link:                                desc.link,
		Tags:                                tags,
		OnGrab:                              cfg.Triggers.OnGrab,
		OnDownload:                          cfg.Triggers.OnDownload,
		OnUpgrade:                           cfg.Triggers.OnUpgrade,
		OnRename:                            cfg.Triggers.OnRename,
		OnMovieAdded:                        cfg.Triggers.OnMovieAdded,
		OnMovieDelete:                       cfg.Triggers.OnMovieDelete,
		OnMovieFileDelete:                   cfg.Triggers.OnMovieFileDelete,
		OnMovieFileDeleteForUpgrade:         cfg.Triggers.OnMovieFileDeleteForUpgrade,
		OnHealthIssue:                       cfg.Triggers.OnHealthIssue,
		IncludeHealthWarnings:               cfg.Triggers.IncludeHealthWarnings,
		OnHealthRestored:                    cfg.Triggers.OnHealthRestored,
		OnApplicationUpdate:                 cfg.Triggers.OnApplicationUpdate,
		OnManualInteractionRequired:         cfg.Triggers.OnManualInteractionRequired,
		SupportsOnGrab:                      desc.supportsOnGrab,
		SupportsOnDownload:                  desc.supportsOnDownload,
		SupportsOnUpgrade:                   desc.supportsOnUpgrade,
		SupportsOnRename:                    desc.supportsOnRename,
		SupportsOnMovieAdded:                desc.supportsOnMovieAdded,
		SupportsOnMovieDelete:               desc.supportsOnMovieDelete,
		SupportsOnMovieFileDelete:           desc.supportsOnMovieFileDelete,
		SupportsOnMovieFileDeleteForUpgrade: desc.supportsOnMovieFileDeleteForUpgrade,
		SupportsOnHealthIssue:               desc.supportsOnHealthIssue,
		SupportsOnHealthRestored:            desc.supportsOnHealthRestored,
		SupportsOnApplicationUpdate:         desc.supportsOnApplicationUpdate,
		SupportsOnManualInteractionRequired: desc.supportsOnManualInteractionRequired,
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
	webhookMethods := []SelectOptionResource{
		{Value: 1, Name: "POST", Order: 1},
		{Value: 2, Name: "PUT", Order: 2},
	}
	appriseTypes := []SelectOptionResource{
		{Value: 0, Name: "Info", Order: 0},
		{Value: 1, Name: "Success", Order: 1},
		{Value: 2, Name: "Warning", Order: 2},
		{Value: 3, Name: "Failure", Order: 3},
	}
	discordGrabOpts := []SelectOptionResource{
		{Value: 0, Name: "Overview", Order: 0},
		{Value: 1, Name: "Rating", Order: 1},
		{Value: 2, Name: "Genres", Order: 2},
		{Value: 3, Name: "Quality", Order: 3},
		{Value: 4, Name: "Group", Order: 4},
		{Value: 5, Name: "Size", Order: 5},
		{Value: 6, Name: "Links", Order: 6},
		{Value: 7, Name: "Release", Order: 7},
		{Value: 8, Name: "Poster", Order: 8},
		{Value: 9, Name: "Fanart", Order: 9},
		{Value: 10, Name: "Indexer", Order: 10},
		{Value: 11, Name: "CustomFormats", Order: 11},
		{Value: 12, Name: "CustomFormatScore", Order: 12},
		{Value: 13, Name: "Tags", Order: 13},
	}
	discordImportOpts := []SelectOptionResource{
		{Value: 0, Name: "Overview", Order: 0},
		{Value: 1, Name: "Rating", Order: 1},
		{Value: 2, Name: "Genres", Order: 2},
		{Value: 3, Name: "Quality", Order: 3},
		{Value: 4, Name: "Codecs", Order: 4},
		{Value: 5, Name: "Group", Order: 5},
		{Value: 6, Name: "Size", Order: 6},
		{Value: 7, Name: "Languages", Order: 7},
		{Value: 8, Name: "Subtitles", Order: 8},
		{Value: 9, Name: "Links", Order: 9},
		{Value: 10, Name: "Release", Order: 10},
		{Value: 11, Name: "Poster", Order: 11},
		{Value: 12, Name: "Fanart", Order: 12},
		{Value: 13, Name: "Tags", Order: 13},
		{Value: 14, Name: "CustomFormats", Order: 14},
		{Value: 15, Name: "CustomFormatScore", Order: 15},
	}
	discordManualOpts := []SelectOptionResource{
		{Value: 0, Name: "Overview", Order: 0},
		{Value: 1, Name: "Rating", Order: 1},
		{Value: 2, Name: "Genres", Order: 2},
		{Value: 3, Name: "Quality", Order: 3},
		{Value: 4, Name: "Group", Order: 4},
		{Value: 5, Name: "Size", Order: 5},
		{Value: 6, Name: "Links", Order: 6},
		{Value: 7, Name: "DownloadTitle", Order: 7},
		{Value: 8, Name: "Poster", Order: 8},
		{Value: 9, Name: "Fanart", Order: 9},
		{Value: 10, Name: "Tags", Order: 10},
	}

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
		grab := slices.Clone(s.GrabFields)
		if grab == nil {
			grab = []int{}
		}
		imp := slices.Clone(s.ImportFields)
		if imp == nil {
			imp = []int{}
		}
		manual := slices.Clone(s.ManualInteractionFields)
		if manual == nil {
			manual = []int{}
		}
		return withMediaScopeField([]FieldResource{
			{Name: "webHookUrl", Label: "Webhook URL", Type: "textbox", Value: s.WebhookURL},
			{Name: "username", Label: "Username", Type: "textbox", Privacy: "userName", Value: s.Username},
			{Name: "avatar", Label: "Avatar", Type: "textbox", Value: s.Avatar},
			{Name: "author", Label: "Author", Type: "textbox", Advanced: true, Value: s.Author},
			{Name: "grabFields", Label: "On Grab Fields", Type: "select", Advanced: true, SelectOptions: discordGrabOpts, Value: grab},
			{Name: "importFields", Label: "On Import Fields", Type: "select", Advanced: true, SelectOptions: discordImportOpts, Value: imp},
			{Name: "manualInteractionFields", Label: "On Manual Interaction Fields", Type: "select", Advanced: true, SelectOptions: discordManualOpts, Value: manual},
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
			{Name: "server", Label: "Server", Type: "select", SelectOptionsProviderAction: "servers", Value: nil},
			{Name: "host", Label: "Host", Type: "textbox", Value: s.Host},
			{Name: "port", Label: "Port", Type: "textbox", Value: s.Port},
			{Name: "useSsl", Label: "Use SSL", Type: "checkbox", Value: s.UseSSL},
			{Name: "urlBase", Label: "URL Base", Type: "textbox", Advanced: true, Value: s.URLBase},
			{Name: "authToken", Label: "Auth Token", Type: "textbox", Privacy: "apiKey", Advanced: true, Value: maskIfSecret(s.AuthToken, "apiKey")},
			{Name: "signIn", Label: "Authenticate with Plex.tv", Type: "oAuth", Value: "startOAuth"},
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
			{Name: "arguments", Label: "Arguments", Type: "textbox", Hidden: "hiddenIfNotSet", Value: ""},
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
		settings, err = parseCustomScriptFields(fi)
	}
	if err != nil {
		return domain.NotificationConfig{}, err
	}

	triggers := domain.NotificationTriggers{
		OnGrab:                      res.OnGrab,
		OnDownload:                  res.OnDownload,
		OnUpgrade:                   res.OnUpgrade,
		OnRename:                    res.OnRename,
		OnMovieAdded:                res.OnMovieAdded,
		OnMovieDelete:               res.OnMovieDelete,
		OnMovieFileDelete:           res.OnMovieFileDelete,
		OnMovieFileDeleteForUpgrade: res.OnMovieFileDeleteForUpgrade,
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
					rawKey, keyOK := m["key"]
					if !keyOK || rawKey == nil {
						continue
					}
					k := strings.TrimSpace(fmt.Sprint(rawKey))
					if k == "" {
						continue
					}
					val := ""
					if rawVal, valOK := m["value"]; valOK && rawVal != nil {
						val = fmt.Sprint(rawVal)
					}
					headers = append(headers, domain.WebhookHeader{Key: k, Value: val})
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
			case "0", "info":
				notifType = "info"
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

func parseCustomScriptFields(fi fieldIndex) (domain.CustomScriptSettings, error) {
	p := strings.TrimSpace(fi.str("", "path"))
	if p == "" {
		return domain.CustomScriptSettings{}, newValidationErr("path", "Path is required", p)
	}
	return domain.CustomScriptSettings{Path: p}, nil
}

// --- Custom Format Specifications ---

const customFormatInfoLink = "https://wiki.servarr.com/radarr/settings#custom-formats-2"

func customFormatSchemaResources() []CustomFormatSpecificationSchema {
	defaults := []domain.CustomFormatSpec{
		domain.ReleaseTitleSpecification{},
		domain.EditionSpecification{},
		domain.LanguageSpecification{LanguageID: domain.LanguageEnglish.ID},
		domain.IndexerFlagSpecification{Flag: domain.IndexerFlagGFreeleech},
		domain.SourceSpecification{Source: domain.QualitySourceBluray},
		domain.ResolutionSpecification{Resolution: 1080},
		domain.QualityModifierSpecification{Modifier: domain.QualityModifierRemux},
		domain.SizeSpecification{Min: 0, Max: 10},
		domain.ReleaseGroupSpecification{},
		domain.YearSpecification{Min: 1900, Max: 2050},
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
		fields = []FieldResource{
			{Name: "value", Label: "Flag", Type: "select", SelectOptions: indexerFlagSelectOptions(), Value: int(s.Flag)},
		}
	case domain.SourceSpecification:
		implName = "Source"
		srcID, _ := s.Source.RadarrID()
		fields = []FieldResource{
			{Name: "value", Label: "Source", Type: "select", SelectOptions: qualitySourceSelectOptions(), Value: srcID},
		}
	case domain.ResolutionSpecification:
		implName = "Resolution"
		fields = []FieldResource{
			{Name: "value", Label: "Resolution", Type: "select", SelectOptions: resolutionSelectOptions(), Value: s.Resolution},
		}
	case domain.QualityModifierSpecification:
		implName = "Quality Modifier"
		modID, _ := s.Modifier.RadarrID()
		fields = []FieldResource{
			{Name: "value", Label: "Quality Modifier", Type: "select", SelectOptions: qualityModifierSelectOptions(), Value: modID},
		}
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

func customFormatSpecFromSchema(schema CustomFormatSpecificationSchema) (domain.CustomFormatSpec, error) {
	fi := indexFields(schema.Fields)
	impl := strings.TrimSpace(schema.Implementation)

	var spec domain.CustomFormatSpec
	switch domain.CustomFormatSpecType(impl) {
	case domain.CustomFormatSpecReleaseTitle:
		pattern := fi.str("", "value")
		if err := customformat.ValidatePattern(pattern); err != nil {
			return nil, newValidationErr("value", err.Error(), pattern)
		}
		spec = domain.ReleaseTitleSpecification{
			Name:     schema.Name,
			Negate:   schema.Negate,
			Required: schema.Required,
			Pattern:  pattern,
		}
	case domain.CustomFormatSpecEdition:
		pattern := fi.str("", "value")
		if err := customformat.ValidatePattern(pattern); err != nil {
			return nil, newValidationErr("value", err.Error(), pattern)
		}
		spec = domain.EditionSpecification{
			Name:     schema.Name,
			Negate:   schema.Negate,
			Required: schema.Required,
			Pattern:  pattern,
		}
	case domain.CustomFormatSpecReleaseGroup:
		pattern := fi.str("", "value")
		if err := customformat.ValidatePattern(pattern); err != nil {
			return nil, newValidationErr("value", err.Error(), pattern)
		}
		spec = domain.ReleaseGroupSpecification{
			Name:     schema.Name,
			Negate:   schema.Negate,
			Required: schema.Required,
			Pattern:  pattern,
		}
	case domain.CustomFormatSpecLanguage:
		langID, err := fi.intVal(0, "value")
		if err != nil {
			return nil, newValidationErr("value", err.Error(), nil)
		}
		exceptLang, err := fi.boolVal(false, "exceptLanguage")
		if err != nil {
			return nil, newValidationErr("exceptLanguage", err.Error(), nil)
		}
		spec = domain.LanguageSpecification{
			Name:           schema.Name,
			Negate:         schema.Negate,
			Required:       schema.Required,
			LanguageID:     langID,
			ExceptLanguage: exceptLang,
		}
	case domain.CustomFormatSpecIndexerFlag:
		flagInt, err := fi.intVal(0, "value")
		if err != nil {
			return nil, newValidationErr("value", err.Error(), nil)
		}
		spec = domain.IndexerFlagSpecification{
			Name:     schema.Name,
			Negate:   schema.Negate,
			Required: schema.Required,
			Flag:     domain.IndexerFlag(flagInt),
		}
	case domain.CustomFormatSpecSource:
		src, err := parseSourceField(fi)
		if err != nil {
			return nil, err
		}
		spec = domain.SourceSpecification{
			Name:     schema.Name,
			Negate:   schema.Negate,
			Required: schema.Required,
			Source:   src,
		}
	case domain.CustomFormatSpecResolution:
		resVal, err := fi.intVal(0, "value")
		if err != nil {
			return nil, newValidationErr("value", err.Error(), nil)
		}
		spec = domain.ResolutionSpecification{
			Name:       schema.Name,
			Negate:     schema.Negate,
			Required:   schema.Required,
			Resolution: resVal,
		}
	case domain.CustomFormatSpecQualityModifier:
		mod, err := parseModifierField(fi)
		if err != nil {
			return nil, err
		}
		spec = domain.QualityModifierSpecification{
			Name:     schema.Name,
			Negate:   schema.Negate,
			Required: schema.Required,
			Modifier: mod,
		}
	case domain.CustomFormatSpecSize:
		minSz, err := fi.floatVal(0, "min")
		if err != nil {
			return nil, newValidationErr("min", err.Error(), nil)
		}
		maxSz, err := fi.floatVal(0, "max")
		if err != nil {
			return nil, newValidationErr("max", err.Error(), nil)
		}
		spec = domain.SizeSpecification{
			Name:     schema.Name,
			Negate:   schema.Negate,
			Required: schema.Required,
			Min:      minSz,
			Max:      maxSz,
		}
	case domain.CustomFormatSpecYear:
		minYr, err := fi.intVal(0, "min")
		if err != nil {
			return nil, newValidationErr("min", err.Error(), nil)
		}
		maxYr, err := fi.intVal(0, "max")
		if err != nil {
			return nil, newValidationErr("max", err.Error(), nil)
		}
		spec = domain.YearSpecification{
			Name:     schema.Name,
			Negate:   schema.Negate,
			Required: schema.Required,
			Min:      minYr,
			Max:      maxYr,
		}
	default:
		return nil, newValidationErr("implementation", fmt.Sprintf("unknown custom format specification %q", impl), impl)
	}

	if err := spec.Validate(); err != nil {
		return nil, newValidationErr("fields", err.Error(), nil)
	}
	return spec, nil
}

func parseSourceField(fi fieldIndex) (domain.QualitySource, error) {
	v, ok := fi.get("value")
	if !ok || v == nil {
		return domain.QualitySourceUnknown, nil
	}
	if s, isStr := v.(string); isStr {
		if id, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			if src, valid := domain.QualitySourceFromRadarrID(id); valid {
				return src, nil
			}
			return "", newValidationErr("value", fmt.Sprintf("invalid quality source %d", id), v)
		}
		norm := domain.QualitySource(strings.ToLower(strings.TrimSpace(s)))
		if norm.Valid() {
			return norm, nil
		}
		return "", newValidationErr("value", fmt.Sprintf("invalid quality source %q", s), v)
	}
	id, err := parseAnyInt(v)
	if err != nil {
		return "", newValidationErr("value", err.Error(), v)
	}
	src, valid := domain.QualitySourceFromRadarrID(id)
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
