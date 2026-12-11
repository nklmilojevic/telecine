package prowlarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ProviderField matches the Prowlarr/*arr ThingiProvider field schema.
type ProviderField struct {
	Order         int    `json:"order"`
	Name          string `json:"name"`
	Label         string `json:"label"`
	Value         any    `json:"value,omitempty"`
	Type          string `json:"type"`
	Advanced      bool   `json:"advanced"`
	Privacy       string `json:"privacy,omitempty"`
	Hidden        string `json:"hidden,omitempty"`
	IsFloat       bool   `json:"isFloat,omitempty"`
	HelpText      string `json:"helpText,omitempty"`
	SelectOptions any    `json:"selectOptions,omitempty"`
}

// IndexerResource matches Prowlarr's /api/v1/indexer JSON representation.
type IndexerResource struct {
	ID                      int64           `json:"id"`
	Name                    string          `json:"name"`
	Implementation          string          `json:"implementation"`
	ImplementationName      string          `json:"implementationName,omitempty"`
	ConfigContract          string          `json:"configContract,omitempty"`
	Protocol                string          `json:"protocol"`
	Privacy                 string          `json:"privacy,omitempty"`
	SupportsRss             bool            `json:"supportsRss"`
	SupportsSearch          bool            `json:"supportsSearch"`
	Enable                  bool            `json:"enable"`
	Redirect                bool            `json:"redirect"`
	EnableRss               bool            `json:"enableRss"`
	EnableAutomaticSearch   bool            `json:"enableAutomaticSearch"`
	EnableInteractiveSearch bool            `json:"enableInteractiveSearch"`
	Priority                int             `json:"priority"`
	AppProfileID            int64           `json:"appProfileId,omitempty"`
	Tags                    []int64         `json:"tags"`
	Fields                  []ProviderField `json:"fields"`
}

func (s *Server) registerIndexerRoutes() {
	s.mux.HandleFunc("GET /api/v1/indexer", s.handleListIndexers)
	s.mux.HandleFunc("POST /api/v1/indexer", s.handleCreateIndexer)
	s.mux.HandleFunc("GET /api/v1/indexer/schema", s.handleIndexerSchema)
	s.mux.HandleFunc("POST /api/v1/indexer/test", s.handleTestIndexer)
	s.mux.HandleFunc("GET /api/v1/indexer/{id}", s.handleGetIndexer)
	s.mux.HandleFunc("PUT /api/v1/indexer/{id}", s.handleUpdateIndexer)
	s.mux.HandleFunc("DELETE /api/v1/indexer/{id}", s.handleDeleteIndexer)
}

func (s *Server) handleListIndexers(w http.ResponseWriter, r *http.Request) {
	cfgs, err := s.loadIndexers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]IndexerResource, 0, len(cfgs))
	for _, cfg := range cfgs {
		out = append(out, indexerToResource(cfg, true))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetIndexer(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	cfg, err := s.getIndexer(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, indexerToResource(cfg, true))
}

func (s *Server) handleCreateIndexer(w http.ResponseWriter, r *http.Request) {
	var req IndexerResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	req.ID = 0

	cfg, failures := indexerFromResource(req, nil)
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	settingsJSON, tagsJSON, err := marshalIndexerPayloads(cfg.Settings, cfg.Tags)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	row, err := s.store.WriteQueries().CreateIndexer(r.Context(), sqlc.CreateIndexerParams{
		Kind:                    string(cfg.Kind),
		Name:                    cfg.Name,
		Enabled:                 boolToInt64(cfg.Enabled),
		EnableRss:               boolToInt64(cfg.EnableRSS),
		EnableAutomaticSearch:   boolToInt64(cfg.EnableAutomaticSearch),
		EnableInteractiveSearch: boolToInt64(cfg.EnableInteractiveSearch),
		Priority:                int64(cfg.Priority),
		SettingsJson:            settingsJSON,
		TagsJson:                tagsJSON,
	})
	if err != nil {
		if isUniqueConstraintErr(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "name",
				ErrorMessage:   "Should be unique",
				AttemptedValue: cfg.Name,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	s.registerIndexerSecrets(cfg)

	created, err := indexerFromSQLC(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, indexerToResource(created, true))
}

func (s *Server) handleUpdateIndexer(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	existing, err := s.getIndexer(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var req IndexerResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	req.ID = id

	cfg, failures := indexerFromResource(req, &existing)
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	settingsJSON, tagsJSON, err := marshalIndexerPayloads(cfg.Settings, cfg.Tags)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	row, err := s.store.WriteQueries().UpdateIndexer(r.Context(), sqlc.UpdateIndexerParams{
		ID:                      id,
		Kind:                    string(cfg.Kind),
		Name:                    cfg.Name,
		Enabled:                 boolToInt64(cfg.Enabled),
		EnableRss:               boolToInt64(cfg.EnableRSS),
		EnableAutomaticSearch:   boolToInt64(cfg.EnableAutomaticSearch),
		EnableInteractiveSearch: boolToInt64(cfg.EnableInteractiveSearch),
		Priority:                int64(cfg.Priority),
		SettingsJson:            settingsJSON,
		TagsJson:                tagsJSON,
	})
	if err != nil {
		if isUniqueConstraintErr(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "name",
				ErrorMessage:   "Should be unique",
				AttemptedValue: cfg.Name,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	s.registerIndexerSecrets(cfg)

	updated, err := indexerFromSQLC(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, indexerToResource(updated, true))
}

func (s *Server) handleDeleteIndexer(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetIndexer(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Indexer not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteIndexer(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleTestIndexer(w http.ResponseWriter, r *http.Request) {
	var req IndexerResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	var existing *domain.IndexerConfig
	if req.ID > 0 {
		if ex, err := s.getIndexer(r.Context(), req.ID); err == nil {
			existing = &ex
		} else if !errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}

	cfg, failures := indexerFromResource(req, existing)
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	proxies, err := s.loadProxies(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	proxy := matchIndexerProxy(cfg, proxies)
	client, err := s.indexerClientFactory(cfg, proxy)
	if err != nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			ErrorMessage: err.Error(),
		}}, s.redactor)
		return
	}
	if _, err := client.Test(r.Context()); err != nil {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			ErrorMessage: err.Error(),
		}}, s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleIndexerSchema(w http.ResponseWriter, _ *http.Request) {
	schemas := []IndexerResource{
		indexerToResource(domain.IndexerConfig{
			Kind:                    domain.IndexerKindTorznab,
			Name:                    "Torznab",
			Enabled:                 true,
			EnableRSS:               true,
			EnableAutomaticSearch:   true,
			EnableInteractiveSearch: true,
			Priority:                25,
			Settings: domain.TorznabSettings{
				APIPath:        "/api",
				Categories:     []int{2000, 5000},
				MinimumSeeders: 1,
			},
		}, false),
		indexerToResource(domain.IndexerConfig{
			Kind:                    domain.IndexerKindNewznab,
			Name:                    "Newznab",
			Enabled:                 true,
			EnableRSS:               true,
			EnableAutomaticSearch:   true,
			EnableInteractiveSearch: true,
			Priority:                25,
			Settings: domain.NewznabSettings{
				APIPath:    "/api",
				Categories: []int{2000, 5000},
			},
		}, false),
	}
	writeJSON(w, http.StatusOK, schemas)
}

func (s *Server) loadIndexers(ctx context.Context) ([]domain.IndexerConfig, error) {
	rows, err := s.store.ReadQueries().ListIndexers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list indexers: %w", err)
	}
	out := make([]domain.IndexerConfig, 0, len(rows))
	for _, row := range rows {
		cfg, err := indexerFromSQLC(row)
		if err != nil {
			return nil, err
		}
		out = append(out, cfg)
	}
	return out, nil
}

func (s *Server) getIndexer(ctx context.Context, id int64) (domain.IndexerConfig, error) {
	row, err := s.store.ReadQueries().GetIndexer(ctx, id)
	if err != nil {
		return domain.IndexerConfig{}, err
	}
	return indexerFromSQLC(row)
}

func indexerFromSQLC(row sqlc.Indexer) (domain.IndexerConfig, error) {
	kind := domain.IndexerKind(row.Kind)
	settings, err := domain.UnmarshalIndexerSettings(kind, []byte(row.SettingsJson))
	if err != nil {
		return domain.IndexerConfig{}, fmt.Errorf("unmarshal indexer %d settings: %w", row.ID, err)
	}
	var tags []int64
	if row.TagsJson != "" && row.TagsJson != "[]" {
		if err := json.Unmarshal([]byte(row.TagsJson), &tags); err != nil {
			return domain.IndexerConfig{}, fmt.Errorf("unmarshal indexer %d tags: %w", row.ID, err)
		}
	}
	return domain.IndexerConfig{
		ID:                      row.ID,
		Kind:                    kind,
		Name:                    row.Name,
		Enabled:                 row.Enabled != 0,
		EnableRSS:               row.EnableRss != 0,
		EnableAutomaticSearch:   row.EnableAutomaticSearch != 0,
		EnableInteractiveSearch: row.EnableInteractiveSearch != 0,
		Priority:                int(row.Priority),
		Tags:                    tags,
		Settings:                settings,
	}, nil
}

func indexerToResource(cfg domain.IndexerConfig, mask bool) IndexerResource {
	tags := make([]int64, len(cfg.Tags))
	copy(tags, cfg.Tags)

	proto := "torrent"
	impl := "Torznab"
	implName := "Torznab"
	contract := "TorznabSettings"
	if cfg.Kind == domain.IndexerKindNewznab {
		proto = "usenet"
		impl = "Newznab"
		implName = "Newznab"
		contract = "NewznabSettings"
	}

	priority := cfg.Priority
	if priority <= 0 {
		priority = 25
	}

	return IndexerResource{
		ID:                      cfg.ID,
		Name:                    cfg.Name,
		Implementation:          impl,
		ImplementationName:      implName,
		ConfigContract:          contract,
		Protocol:                proto,
		Privacy:                 "private",
		SupportsRss:             true,
		SupportsSearch:          true,
		Enable:                  cfg.Enabled,
		EnableRss:               cfg.EnableRSS,
		EnableAutomaticSearch:   cfg.EnableAutomaticSearch,
		EnableInteractiveSearch: cfg.EnableInteractiveSearch,
		Priority:                priority,
		AppProfileID:            1,
		Tags:                    tags,
		Fields:                  indexerFields(cfg, mask),
	}
}

func indexerFields(cfg domain.IndexerConfig, mask bool) []ProviderField {
	switch st := cfg.Settings.(type) {
	case domain.TorznabSettings:
		return torznabFields(st.BaseURL, st.APIPath, st.APIKey, st.Categories, st.MinimumSeeders, st.SeedRatio, st.SeedTimeMinutes, mask)
	case *domain.TorznabSettings:
		if st != nil {
			return torznabFields(st.BaseURL, st.APIPath, st.APIKey, st.Categories, st.MinimumSeeders, st.SeedRatio, st.SeedTimeMinutes, mask)
		}
	case domain.NewznabSettings:
		return newznabFields(st.BaseURL, st.APIPath, st.APIKey, st.Categories, mask)
	case *domain.NewznabSettings:
		if st != nil {
			return newznabFields(st.BaseURL, st.APIPath, st.APIKey, st.Categories, mask)
		}
	}
	return []ProviderField{}
}

func torznabFields(baseURL, apiPath, apiKey string, cats []int, minSeeders int, ratio *float64, seedTime *int, mask bool) []ProviderField {
	var ratioVal any
	if ratio != nil {
		ratioVal = *ratio
	}
	var seedTimeVal any
	if seedTime != nil {
		seedTimeVal = *seedTime
	}
	return []ProviderField{
		{Order: 0, Name: "baseUrl", Label: "Website URL", Value: baseURL, Type: "textbox"},
		{Order: 1, Name: "apiPath", Label: "API Path", Value: apiPath, Type: "textbox", Advanced: true},
		{Order: 2, Name: "apiKey", Label: "API Key", Value: maskString(apiKey, mask), Type: "password", Privacy: "apiKey"},
		{Order: 3, Name: "categories", Label: "Categories", Value: nonNilInts(cats), Type: "select"},
		{Order: 4, Name: "minimumSeeders", Label: "Minimum Seeders", Value: minSeeders, Type: "number", Advanced: true},
		{Order: 5, Name: "seedCriteria.seedRatio", Label: "Seed Ratio", Value: ratioVal, Type: "number", Advanced: true, IsFloat: true},
		{Order: 6, Name: "seedCriteria.seedTime", Label: "Seed Time", Value: seedTimeVal, Type: "number", Advanced: true},
	}
}

func newznabFields(baseURL, apiPath, apiKey string, cats []int, mask bool) []ProviderField {
	return []ProviderField{
		{Order: 0, Name: "baseUrl", Label: "Website URL", Value: baseURL, Type: "textbox"},
		{Order: 1, Name: "apiPath", Label: "API Path", Value: apiPath, Type: "textbox", Advanced: true},
		{Order: 2, Name: "apiKey", Label: "API Key", Value: maskString(apiKey, mask), Type: "password", Privacy: "apiKey"},
		{Order: 3, Name: "categories", Label: "Categories", Value: nonNilInts(cats), Type: "select"},
	}
}

func indexerFromResource(req IndexerResource, existing *domain.IndexerConfig) (domain.IndexerConfig, []ValidationFailure) {
	var failures []ValidationFailure
	name := strings.TrimSpace(req.Name)
	if name == "" {
		failures = append(failures, ValidationFailure{
			PropertyName: "name",
			ErrorMessage: "Name is required",
		})
	}

	kind, ok := parseIndexerKind(req.Implementation, req.ConfigContract, req.Protocol)
	if !ok {
		failures = append(failures, ValidationFailure{
			PropertyName:   "implementation",
			ErrorMessage:   fmt.Sprintf("Unsupported indexer implementation %q", req.Implementation),
			AttemptedValue: req.Implementation,
		})
		return domain.IndexerConfig{}, failures
	}

	fields := fieldMap(req.Fields)
	baseURL := fieldString(fields, "baseUrl")
	if baseURL == "" {
		if urls := fieldStringSlice(fields, "indexerUrls"); len(urls) > 0 {
			baseURL = urls[0]
		}
	}
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		failures = append(failures, ValidationFailure{
			PropertyName: "fields.baseUrl",
			ErrorMessage: "Base URL is required",
		})
	} else if u, err := url.Parse(baseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		failures = append(failures, ValidationFailure{
			PropertyName: "fields.baseUrl",
			ErrorMessage: "Base URL must be a valid http or https URL",
		})
	}

	apiPath := strings.TrimSpace(fieldString(fields, "apiPath"))
	if apiPath == "" {
		apiPath = "/api"
	}

	apiKey := fieldString(fields, "apiKey")
	if apiKey == "" {
		apiKey = fieldString(fields, "apikey")
	}

	var prevAPIKey string
	if existing != nil {
		switch st := existing.Settings.(type) {
		case domain.TorznabSettings:
			prevAPIKey = st.APIKey
		case *domain.TorznabSettings:
			if st != nil {
				prevAPIKey = st.APIKey
			}
		case domain.NewznabSettings:
			prevAPIKey = st.APIKey
		case *domain.NewznabSettings:
			if st != nil {
				prevAPIKey = st.APIKey
			}
		}
	}
	apiKey = preserveMaskedSecret(apiKey, prevAPIKey)

	cats := fieldIntSlice(fields, "categories")
	if len(cats) == 0 {
		cats = []int{2000, 5000}
	}

	var settings domain.IndexerSettings
	if kind == domain.IndexerKindTorznab {
		var st domain.TorznabSettings
		if existing != nil && existing.Kind == kind {
			switch ex := existing.Settings.(type) {
			case domain.TorznabSettings:
				st = ex
			case *domain.TorznabSettings:
				if ex != nil {
					st = *ex
				}
			}
		}
		minSeeders, _ := fieldInt(fields, "minimumSeeders")
		var ratioPtr *float64
		if ratio, ok := fieldFloat(fields, "seedCriteria.seedRatio"); ok {
			ratioPtr = &ratio
		}
		var seedTimePtr *int
		if seedTime, ok := fieldInt(fields, "seedCriteria.seedTime"); ok {
			seedTimePtr = &seedTime
		}
		st.BaseURL = baseURL
		st.APIPath = apiPath
		st.APIKey = apiKey
		st.Categories = cats
		st.MinimumSeeders = minSeeders
		st.SeedRatio = ratioPtr
		st.SeedTimeMinutes = seedTimePtr
		settings = st
	} else {
		var st domain.NewznabSettings
		if existing != nil && existing.Kind == kind {
			switch ex := existing.Settings.(type) {
			case domain.NewznabSettings:
				st = ex
			case *domain.NewznabSettings:
				if ex != nil {
					st = *ex
				}
			}
		}
		st.BaseURL = baseURL
		st.APIPath = apiPath
		st.APIKey = apiKey
		st.Categories = cats
		settings = st
	}

	priority := req.Priority
	if priority <= 0 {
		priority = 25
	}
	enabled := req.Enable
	if !enabled && (req.EnableRss || req.EnableAutomaticSearch || req.EnableInteractiveSearch) {
		enabled = true
	}

	cfg := domain.IndexerConfig{
		ID:                      req.ID,
		Kind:                    kind,
		Name:                    name,
		Enabled:                 enabled,
		EnableRSS:               req.EnableRss,
		EnableAutomaticSearch:   req.EnableAutomaticSearch,
		EnableInteractiveSearch: req.EnableInteractiveSearch,
		Priority:                priority,
		Tags:                    nonNilInt64s(req.Tags),
		Settings:                settings,
	}
	if err := cfg.Validate(); err != nil && len(failures) == 0 {
		failures = append(failures, ValidationFailure{ErrorMessage: err.Error()})
	}
	return cfg, failures
}

func parseIndexerKind(impl, contract, proto string) (domain.IndexerKind, bool) {
	switch strings.ToLower(strings.TrimSpace(impl)) {
	case "torznab", "jackett":
		return domain.IndexerKindTorznab, true
	case "newznab":
		return domain.IndexerKindNewznab, true
	}
	switch strings.ToLower(strings.TrimSpace(contract)) {
	case "torznabsettings":
		return domain.IndexerKindTorznab, true
	case "newznabsettings":
		return domain.IndexerKindNewznab, true
	}
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "torrent":
		return domain.IndexerKindTorznab, true
	case "usenet":
		return domain.IndexerKindNewznab, true
	}
	return "", false
}

func (s *Server) registerIndexerSecrets(cfg domain.IndexerConfig) {
	if s.redactor == nil {
		return
	}
	switch st := cfg.Settings.(type) {
	case domain.TorznabSettings:
		s.redactor.AddSecrets(st.APIKey)
	case *domain.TorznabSettings:
		if st != nil {
			s.redactor.AddSecrets(st.APIKey)
		}
	case domain.NewznabSettings:
		s.redactor.AddSecrets(st.APIKey)
	case *domain.NewznabSettings:
		if st != nil {
			s.redactor.AddSecrets(st.APIKey)
		}
	}
}

func marshalIndexerPayloads(settings any, tags []int64) (string, string, error) {
	sb, err := json.Marshal(settings)
	if err != nil {
		return "", "", fmt.Errorf("marshal settings: %w", err)
	}
	tb, err := json.Marshal(nonNilInt64s(tags))
	if err != nil {
		return "", "", fmt.Errorf("marshal tags: %w", err)
	}
	return string(sb), string(tb), nil
}

func maskString(val string, mask bool) string {
	if mask && val != "" {
		return maskedSecretValue
	}
	return val
}

func preserveMaskedSecret(submitted, previous string) string {
	if submitted == maskedSecretValue {
		return previous
	}
	return submitted
}

func boolToInt64(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

func nonNilInts(in []int) []int {
	if in == nil {
		return []int{}
	}
	return in
}

func nonNilInt64s(in []int64) []int64 {
	if in == nil {
		return []int64{}
	}
	return in
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}

func fieldMap(fields []ProviderField) map[string]any {
	m := make(map[string]any, len(fields))
	for _, f := range fields {
		m[f.Name] = f.Value
	}
	return m
}

func fieldString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func fieldStringSlice(m map[string]any, key string) []string {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		if strings.TrimSpace(x) == "" {
			return nil
		}
		return []string{strings.TrimSpace(x)}
	default:
		return nil
	}
}

func fieldInt(m map[string]any, key string) (int, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func fieldFloat(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func fieldIntSlice(m map[string]any, key string) []int {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	switch x := v.(type) {
	case []int:
		return x
	case []int64:
		out := make([]int, len(x))
		for i, n := range x {
			out[i] = int(n)
		}
		return out
	case []any:
		out := make([]int, 0, len(x))
		for _, item := range x {
			switch n := item.(type) {
			case float64:
				out = append(out, int(n))
			case int:
				out = append(out, n)
			case string:
				if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
					out = append(out, parsed)
				}
			}
		}
		return out
	default:
		return nil
	}
}

// matchIndexerProxy picks the first proxy matching any tag on the indexer, or a tagless proxy if present.
func matchIndexerProxy(cfg domain.IndexerConfig, proxies []domain.IndexerProxyConfig) *domain.IndexerProxyConfig {
	return indexer.ResolveProxy(cfg.Tags, proxies)
}
