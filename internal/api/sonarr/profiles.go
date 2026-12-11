package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	qualityDefinitionLimitMin = 0
	qualityDefinitionLimitMax = 2000
	defaultQualityGroupIDBase = 1000
)

func (s *Server) registerProfileRoutes() {
	s.mux.HandleFunc("GET /api/v3/customformat", s.handleListCustomFormats)
	s.mux.HandleFunc("POST /api/v3/customformat", s.handleCreateCustomFormat)
	s.mux.HandleFunc("GET /api/v3/customformat/schema", s.handleCustomFormatSchema)
	s.mux.HandleFunc("PUT /api/v3/customformat/bulk", s.handleBulkUpdateCustomFormats)
	s.mux.HandleFunc("DELETE /api/v3/customformat/bulk", s.handleBulkDeleteCustomFormats)
	s.mux.HandleFunc("GET /api/v3/customformat/{id}", s.handleGetCustomFormat)
	s.mux.HandleFunc("PUT /api/v3/customformat/{id}", s.handleUpdateCustomFormat)
	s.mux.HandleFunc("DELETE /api/v3/customformat/{id}", s.handleDeleteCustomFormat)

	s.mux.HandleFunc("GET /api/v3/qualityprofile", s.handleListQualityProfiles)
	s.mux.HandleFunc("POST /api/v3/qualityprofile", s.handleCreateQualityProfile)
	s.mux.HandleFunc("GET /api/v3/qualityprofile/schema", s.handleQualityProfileSchema)
	s.mux.HandleFunc("GET /api/v3/qualityprofile/{id}", s.handleGetQualityProfile)
	s.mux.HandleFunc("PUT /api/v3/qualityprofile/{id}", s.handleUpdateQualityProfile)
	s.mux.HandleFunc("DELETE /api/v3/qualityprofile/{id}", s.handleDeleteQualityProfile)

	s.mux.HandleFunc("GET /api/v3/qualitydefinition", s.handleListQualityDefinitions)
	s.mux.HandleFunc("GET /api/v3/qualitydefinition/limits", s.handleQualityDefinitionLimits)
	s.mux.HandleFunc("PUT /api/v3/qualitydefinition/update", s.handleUpdateQualityDefinitionsBulk)
	s.mux.HandleFunc("GET /api/v3/qualitydefinition/{id}", s.handleGetQualityDefinition)
	s.mux.HandleFunc("PUT /api/v3/qualitydefinition/{id}", s.handleUpdateQualityDefinition)

	// Sonarr v4 compatibility shim for Overseerr/Jellyseerr/Bazarr clients querying legacy language profiles.
	s.mux.HandleFunc("GET /api/v3/languageprofile", s.handleListLanguageProfiles)
	s.mux.HandleFunc("GET /api/v3/languageprofile/{id}", s.handleGetLanguageProfile)
}

type languageProfileItemResource struct {
	Language LanguageDTO `json:"language"`
	Allowed  bool        `json:"allowed"`
}

type languageProfileResource struct {
	ID             int64                         `json:"id"`
	Name           string                        `json:"name"`
	UpgradeAllowed bool                          `json:"upgradeAllowed"`
	Cutoff         LanguageDTO                   `json:"cutoff"`
	Languages      []languageProfileItemResource `json:"languages"`
}

func defaultLanguageProfileResource() languageProfileResource {
	langs := domain.AllLanguages()
	items := make([]languageProfileItemResource, 0, len(langs))
	for _, l := range langs {
		items = append(items, languageProfileItemResource{
			Language: languageToDTO(l),
			Allowed:  l.ID == domain.LanguageEnglish.ID,
		})
	}
	return languageProfileResource{
		ID:             1,
		Name:           "English",
		UpgradeAllowed: false,
		Cutoff:         languageToDTO(domain.LanguageEnglish),
		Languages:      items,
	}
}

func (s *Server) handleListLanguageProfiles(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []languageProfileResource{defaultLanguageProfileResource()})
}

func (s *Server) handleGetLanguageProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if id != 1 {
		writeError(w, http.StatusNotFound, "Language profile not found", s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, defaultLanguageProfileResource())
}

type customFormatBulkRequest struct {
	IDs                             []int64 `json:"ids"`
	IncludeCustomFormatWhenRenaming *bool   `json:"includeCustomFormatWhenRenaming,omitempty"`
}

// --- Custom Formats ---

func (s *Server) handleListCustomFormats(w http.ResponseWriter, r *http.Request) {
	cfs, err := s.loadCustomFormatsList(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]CustomFormatResource, 0, len(cfs))
	for _, cf := range cfs {
		out = append(out, customFormatToResource(cf))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetCustomFormat(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	row, err := s.store.ReadQueries().GetCustomFormat(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if !strings.EqualFold(row.MediaType, string(domain.MediaTypeSeries)) {
		writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
		return
	}
	cf, err := customFormatFromSQLC(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, customFormatToResource(cf))
}

func (s *Server) handleCreateCustomFormat(w http.ResponseWriter, r *http.Request) {
	var res CustomFormatResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res.ID = 0

	cf, failures := s.validateAndBuildCustomFormat(r.Context(), res, nil)
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	specsJSON, err := json.Marshal(cf.Specifications)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("marshal specifications: %v", err), s.redactor)
		return
	}

	var created sqlc.CustomFormat
	if err := s.store.WithTx(r.Context(), func(q *sqlc.Queries) error {
		var cerr error
		created, cerr = q.CreateCustomFormatWithMediaType(r.Context(), sqlc.CreateCustomFormatWithMediaTypeParams{
			Name:                            cf.Name,
			MediaType:                       string(domain.MediaTypeSeries),
			IncludeCustomFormatWhenRenaming: boolToInt64(cf.IncludeCustomFormatWhenRenaming),
			SpecificationsJson:              string(specsJSON),
		})
		if cerr != nil {
			return cerr
		}
		return syncProfilesCustomFormatAdded(r.Context(), q, created.ID)
	}); err != nil {
		if isUniqueConstraintError(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "name",
				ErrorMessage:   "Must be unique.",
				AttemptedValue: cf.Name,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	out, err := customFormatFromSQLC(created)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, customFormatToResource(out))
}

func (s *Server) handleUpdateCustomFormat(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var res CustomFormatResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if res.ID == 0 {
		res.ID = id
	} else if res.ID != id {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "id",
			ErrorMessage:   "ID in body does not match path ID",
			AttemptedValue: res.ID,
		}}, s.redactor)
		return
	}

	existingRow, err := s.store.ReadQueries().GetCustomFormat(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if !strings.EqualFold(existingRow.MediaType, string(domain.MediaTypeSeries)) {
		writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
		return
	}

	existing, err := customFormatFromSQLC(existingRow)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	cf, failures := s.validateAndBuildCustomFormat(r.Context(), res, existing.Specifications)
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	specsJSON, err := json.Marshal(cf.Specifications)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("marshal specifications: %v", err), s.redactor)
		return
	}

	updated, err := s.store.WriteQueries().UpdateCustomFormat(r.Context(), sqlc.UpdateCustomFormatParams{
		ID:                              id,
		Name:                            cf.Name,
		IncludeCustomFormatWhenRenaming: boolToInt64(cf.IncludeCustomFormatWhenRenaming),
		SpecificationsJson:              string(specsJSON),
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
			return
		}
		if isUniqueConstraintError(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "name",
				ErrorMessage:   "Must be unique.",
				AttemptedValue: cf.Name,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	out, err := customFormatFromSQLC(updated)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, customFormatToResource(out))
}

func (s *Server) handleDeleteCustomFormat(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	existingRow, err := s.store.ReadQueries().GetCustomFormat(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if !strings.EqualFold(existingRow.MediaType, string(domain.MediaTypeSeries)) {
		writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
		return
	}

	if err := s.store.WithTx(r.Context(), func(q *sqlc.Queries) error {
		if err := q.DeleteCustomFormat(r.Context(), id); err != nil {
			return err
		}
		return syncProfilesCustomFormatDeleted(r.Context(), q, []int64{id})
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleBulkUpdateCustomFormats(w http.ResponseWriter, r *http.Request) {
	var req customFormatBulkRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.IDs) == 0 {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "ids",
			ErrorMessage: "ids must be provided",
		}}, s.redactor)
		return
	}

	updated := make([]CustomFormatResource, 0, len(req.IDs))
	if err := s.store.WithTx(r.Context(), func(q *sqlc.Queries) error {
		for _, id := range req.IDs {
			row, err := q.GetCustomFormat(r.Context(), id)
			if err != nil {
				return err
			}
			if !strings.EqualFold(row.MediaType, string(domain.MediaTypeSeries)) {
				return sql.ErrNoRows
			}
			inc := row.IncludeCustomFormatWhenRenaming
			if req.IncludeCustomFormatWhenRenaming != nil {
				inc = boolToInt64(*req.IncludeCustomFormatWhenRenaming)
			}
			saved, err := q.UpdateCustomFormat(r.Context(), sqlc.UpdateCustomFormatParams{
				ID:                              row.ID,
				Name:                            row.Name,
				IncludeCustomFormatWhenRenaming: inc,
				SpecificationsJson:              row.SpecificationsJson,
			})
			if err != nil {
				return err
			}
			cf, err := customFormatFromSQLC(saved)
			if err != nil {
				return err
			}
			updated = append(updated, customFormatToResource(cf))
		}
		return nil
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleBulkDeleteCustomFormats(w http.ResponseWriter, r *http.Request) {
	var req customFormatBulkRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req.IDs) > 0 {
		if err := s.store.WithTx(r.Context(), func(q *sqlc.Queries) error {
			deletedIDs := make([]int64, 0, len(req.IDs))
			for _, id := range req.IDs {
				row, err := q.GetCustomFormat(r.Context(), id)
				if err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					return err
				}
				if !strings.EqualFold(row.MediaType, string(domain.MediaTypeSeries)) {
					continue
				}
				if err := q.DeleteCustomFormat(r.Context(), id); err != nil {
					return err
				}
				deletedIDs = append(deletedIDs, id)
			}
			if len(deletedIDs) == 0 {
				return nil
			}
			return syncProfilesCustomFormatDeleted(r.Context(), q, deletedIDs)
		}); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleCustomFormatSchema(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, customFormatSchemaResources())
}

func (s *Server) validateAndBuildCustomFormat(ctx context.Context, res CustomFormatResource, existingSpecs []domain.CustomFormatSpecification) (domain.CustomFormat, []ValidationFailure) {
	var failures []ValidationFailure
	name := strings.TrimSpace(res.Name)
	if name == "" {
		failures = append(failures, ValidationFailure{
			PropertyName:   "name",
			ErrorMessage:   "Name is required",
			AttemptedValue: res.Name,
		})
	} else {
		existing, err := s.store.ReadQueries().GetCustomFormatByNameAndMediaType(ctx, sqlc.GetCustomFormatByNameAndMediaTypeParams{
			Name:      name,
			MediaType: string(domain.MediaTypeSeries),
		})
		if err == nil && existing.ID != res.ID {
			failures = append(failures, ValidationFailure{
				PropertyName:   "name",
				ErrorMessage:   "Must be unique.",
				AttemptedValue: name,
			})
		}
	}

	if len(res.Specifications) == 0 {
		failures = append(failures, ValidationFailure{
			PropertyName: "specifications",
			ErrorMessage: "Must contain at least one Condition",
		})
	}

	// A stored condition may hold a movie-only source (imported from telecine
	// data). Editing the format may keep it on that condition but not add it.
	retained := make(map[retainedSource]bool)
	for _, spec := range existingSpecs {
		if source, ok := spec.Spec.(domain.SourceSpecification); ok {
			retained[retainedSource{source.Name, source.Source}] = true
		}
	}
	specs := make([]domain.CustomFormatSpecification, 0, len(res.Specifications))
	for i, schema := range res.Specifications {
		if strings.TrimSpace(schema.Name) == "" {
			failures = append(failures, ValidationFailure{
				PropertyName: fmt.Sprintf("specifications[%d].name", i),
				ErrorMessage: "Condition name(s) cannot be empty or consist of only spaces",
			})
			continue
		}
		spec, err := customFormatSpecFromSchema(schema, retained)
		if err != nil {
			var pve *ProviderValidationError
			if errors.As(err, &pve) {
				failures = append(failures, pve.Failures...)
			} else {
				failures = append(failures, ValidationFailure{
					PropertyName: fmt.Sprintf("specifications[%d]", i),
					ErrorMessage: err.Error(),
				})
			}
			continue
		}
		specs = append(specs, domain.CustomFormatSpecification{Spec: spec})
	}

	if len(failures) > 0 {
		return domain.CustomFormat{}, failures
	}
	preserveSourceMatching(specs, existingSpecs)

	inc := false
	if res.IncludeCustomFormatWhenRenaming != nil {
		inc = *res.IncludeCustomFormatWhenRenaming
	}

	return domain.CustomFormat{
		ID:                              res.ID,
		Name:                            name,
		IncludeCustomFormatWhenRenaming: inc,
		Specifications:                  specs,
	}, nil
}

type retainedSource struct {
	condition string
	source    domain.QualitySource
}

func preserveSourceMatching(specs, existing []domain.CustomFormatSpecification) {
	if len(existing) == 0 {
		return
	}
	type sourceCondition struct {
		name   string
		source domain.QualitySource
	}
	stored := make(map[sourceCondition][]bool)
	for _, spec := range existing {
		if source, ok := spec.Spec.(domain.SourceSpecification); ok {
			key := sourceCondition{source.Name, source.Source}
			stored[key] = append(stored[key], source.DistinguishRaw)
		}
	}
	for i, spec := range specs {
		if source, ok := spec.Spec.(domain.SourceSpecification); ok {
			key := sourceCondition{source.Name, source.Source}
			if matches := stored[key]; len(matches) > 0 {
				source.DistinguishRaw = matches[0]
				specs[i].Spec = source
				stored[key] = matches[1:]
			}
		}
	}
}

func syncProfilesCustomFormatAdded(ctx context.Context, q *sqlc.Queries, cfID int64) error {
	profiles, err := q.ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil {
		return fmt.Errorf("list quality profiles for cf add: %w", err)
	}
	for _, p := range profiles {
		items, err := decodeProfileFormatItems(p.FormatItemsJson)
		if err != nil {
			return err
		}
		exists := false
		for _, it := range items {
			if it.FormatID == cfID {
				exists = true
				break
			}
		}
		if exists {
			continue
		}
		items = append([]domain.ProfileFormatItem{{FormatID: cfID, Score: 0}}, items...)
		raw, err := json.Marshal(items)
		if err != nil {
			return fmt.Errorf("marshal format items: %w", err)
		}
		if _, err := q.UpdateQualityProfile(ctx, sqlc.UpdateQualityProfileParams{
			ID:                    p.ID,
			Name:                  p.Name,
			UpgradeAllowed:        p.UpgradeAllowed,
			Cutoff:                p.Cutoff,
			ItemsJson:             p.ItemsJson,
			MinFormatScore:        p.MinFormatScore,
			CutoffFormatScore:     p.CutoffFormatScore,
			MinUpgradeFormatScore: p.MinUpgradeFormatScore,
			FormatItemsJson:       string(raw),
			LanguageID:            p.LanguageID,
		}); err != nil {
			return fmt.Errorf("update quality profile %d format items: %w", p.ID, err)
		}
	}
	return nil
}

func syncProfilesCustomFormatDeleted(ctx context.Context, q *sqlc.Queries, deletedIDs []int64) error {
	if len(deletedIDs) == 0 {
		return nil
	}
	removed := make(map[int64]struct{}, len(deletedIDs))
	for _, id := range deletedIDs {
		removed[id] = struct{}{}
	}
	profiles, err := q.ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil {
		return fmt.Errorf("list quality profiles for cf delete: %w", err)
	}
	for _, p := range profiles {
		items, err := decodeProfileFormatItems(p.FormatItemsJson)
		if err != nil {
			return err
		}
		filtered := make([]domain.ProfileFormatItem, 0, len(items))
		changed := false
		for _, it := range items {
			if _, drop := removed[it.FormatID]; drop {
				changed = true
				continue
			}
			filtered = append(filtered, it)
		}
		if !changed {
			continue
		}
		minScore := p.MinFormatScore
		cutoffScore := p.CutoffFormatScore
		minUpgradeScore := p.MinUpgradeFormatScore
		if len(filtered) == 0 {
			minScore = 0
			cutoffScore = 0
			minUpgradeScore = 1
		}
		raw, err := json.Marshal(filtered)
		if err != nil {
			return fmt.Errorf("marshal format items: %w", err)
		}
		if _, err := q.UpdateQualityProfile(ctx, sqlc.UpdateQualityProfileParams{
			ID:                    p.ID,
			Name:                  p.Name,
			UpgradeAllowed:        p.UpgradeAllowed,
			Cutoff:                p.Cutoff,
			ItemsJson:             p.ItemsJson,
			MinFormatScore:        minScore,
			CutoffFormatScore:     cutoffScore,
			MinUpgradeFormatScore: minUpgradeScore,
			FormatItemsJson:       string(raw),
			LanguageID:            p.LanguageID,
		}); err != nil {
			return fmt.Errorf("update quality profile %d format items: %w", p.ID, err)
		}
	}
	return nil
}

// --- Quality Profiles ---

func (s *Server) handleListQualityProfiles(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ReadQueries().ListQualityProfilesByMediaType(r.Context(), string(domain.MediaTypeSeries))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	cfNames, err := s.loadCustomFormatNameMap(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]QualityProfileResource, 0, len(rows))
	for _, row := range rows {
		qp, err := qualityProfileFromSQLC(row)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		out = append(out, qualityProfileToResource(qp, cfNames))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetQualityProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	row, err := s.store.ReadQueries().GetQualityProfile(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality profile not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if !strings.EqualFold(row.MediaType, string(domain.MediaTypeSeries)) {
		writeError(w, http.StatusNotFound, "Quality profile not found", s.redactor)
		return
	}
	qp, err := qualityProfileFromSQLC(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	cfNames, err := s.loadCustomFormatNameMap(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, qualityProfileToResource(qp, cfNames))
}

func (s *Server) handleCreateQualityProfile(w http.ResponseWriter, r *http.Request) {
	var res QualityProfileResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	res.ID = 0

	qp, cfNames, failures, err := s.validateAndBuildQualityProfile(r.Context(), res)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	itemsJSON, formatItemsJSON, err := marshalQualityProfileJSON(qp)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	created, err := s.store.WriteQueries().CreateQualityProfileWithMediaType(r.Context(), sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  qp.Name,
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        boolToInt64(qp.UpgradeAllowed),
		Cutoff:                int64(qp.Cutoff),
		ItemsJson:             itemsJSON,
		MinFormatScore:        int64(qp.MinFormatScore),
		CutoffFormatScore:     int64(qp.CutoffFormatScore),
		MinUpgradeFormatScore: int64(qp.MinUpgradeFormatScore),
		FormatItemsJson:       formatItemsJSON,
		LanguageID:            int64(qp.Language.ID),
	})
	if err != nil {
		if isUniqueConstraintError(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "name",
				ErrorMessage:   "Must be unique.",
				AttemptedValue: qp.Name,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	saved, err := qualityProfileFromSQLC(created)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusCreated, qualityProfileToResource(saved, cfNames))
}

func (s *Server) handleUpdateQualityProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var res QualityProfileResource
	if err := decodeJSON(r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if res.ID == 0 {
		res.ID = id
	} else if res.ID != id {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "id",
			ErrorMessage:   "ID in body does not match path ID",
			AttemptedValue: res.ID,
		}}, s.redactor)
		return
	}

	existingRow, err := s.store.ReadQueries().GetQualityProfile(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality profile not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if !strings.EqualFold(existingRow.MediaType, string(domain.MediaTypeSeries)) {
		writeError(w, http.StatusNotFound, "Quality profile not found", s.redactor)
		return
	}

	qp, cfNames, failures, err := s.validateAndBuildQualityProfile(r.Context(), res)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	itemsJSON, formatItemsJSON, err := marshalQualityProfileJSON(qp)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	updated, err := s.store.WriteQueries().UpdateQualityProfile(r.Context(), sqlc.UpdateQualityProfileParams{
		ID:                    id,
		Name:                  qp.Name,
		UpgradeAllowed:        boolToInt64(qp.UpgradeAllowed),
		Cutoff:                int64(qp.Cutoff),
		ItemsJson:             itemsJSON,
		MinFormatScore:        int64(qp.MinFormatScore),
		CutoffFormatScore:     int64(qp.CutoffFormatScore),
		MinUpgradeFormatScore: int64(qp.MinUpgradeFormatScore),
		FormatItemsJson:       formatItemsJSON,
		LanguageID:            int64(qp.Language.ID),
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality profile not found", s.redactor)
			return
		}
		if isUniqueConstraintError(err) {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "name",
				ErrorMessage:   "Must be unique.",
				AttemptedValue: qp.Name,
			}}, s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	saved, err := qualityProfileFromSQLC(updated)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, qualityProfileToResource(saved, cfNames))
}

func (s *Server) handleDeleteQualityProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	q := s.store.ReadQueries()
	existingRow, err := q.GetQualityProfile(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality profile not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if !strings.EqualFold(existingRow.MediaType, string(domain.MediaTypeSeries)) {
		writeError(w, http.StatusNotFound, "Quality profile not found", s.redactor)
		return
	}

	seriesList, err := q.ListSeries(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	for _, ser := range seriesList {
		if ser.QualityProfileID == id {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "id",
				ErrorMessage:   "Quality profile is in use by a series",
				AttemptedValue: id,
			}}, s.redactor)
			return
		}
	}

	if err := s.store.WriteQueries().DeleteQualityProfile(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleQualityProfileSchema(w http.ResponseWriter, r *http.Request) {
	cfs, err := s.loadCustomFormatsList(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, buildQualityProfileSchema(cfs))
}

func buildQualityProfileSchema(cfs []domain.CustomFormat) QualityProfileResource {
	defs := domain.DefaultQualityDefinitions()
	items := make([]QualityProfileQualityItemResource, 0, len(defs))
	groupID := defaultQualityGroupIDBase

	for i := 0; i < len(defs); {
		w := defs[i].Weight
		j := i + 1
		for j < len(defs) && defs[j].Weight == w {
			j++
		}
		if j-i == 1 {
			q := qualityToResource(defs[i].Quality)
			items = append(items, QualityProfileQualityItemResource{
				Quality: &q,
				Items:   []QualityProfileQualityItemResource{},
				Allowed: false,
			})
		} else {
			children := make([]QualityProfileQualityItemResource, 0, j-i)
			for k := i; k < j; k++ {
				q := qualityToResource(defs[k].Quality)
				children = append(children, QualityProfileQualityItemResource{
					Quality: &q,
					Items:   []QualityProfileQualityItemResource{},
					Allowed: false,
				})
			}
			items = append(items, QualityProfileQualityItemResource{
				ID:      groupID,
				Name:    defs[i].GroupName,
				Quality: nil,
				Items:   children,
				Allowed: false,
			})
			groupID++
		}
		i = j
	}

	formatItems := make([]ProfileFormatItemResource, 0, len(cfs))
	for _, cf := range cfs {
		formatItems = append(formatItems, ProfileFormatItemResource{
			ID:     cf.ID,
			Format: cf.ID,
			Name:   cf.Name,
			Score:  0,
		})
	}

	return QualityProfileResource{
		ID:                    0,
		Name:                  "",
		UpgradeAllowed:        false,
		Cutoff:                0,
		Items:                 items,
		MinFormatScore:        0,
		CutoffFormatScore:     0,
		MinUpgradeFormatScore: 1,
		FormatItems:           formatItems,
	}
}

func (s *Server) validateAndBuildQualityProfile(ctx context.Context, res QualityProfileResource) (domain.QualityProfile, map[int64]string, []ValidationFailure, error) {
	var failures []ValidationFailure
	name := strings.TrimSpace(res.Name)
	if name == "" {
		failures = append(failures, ValidationFailure{
			PropertyName:   "name",
			ErrorMessage:   "Name is required",
			AttemptedValue: res.Name,
		})
	} else {
		existing, err := s.store.ReadQueries().GetQualityProfileByNameAndMediaType(ctx, sqlc.GetQualityProfileByNameAndMediaTypeParams{
			Name:      name,
			MediaType: string(domain.MediaTypeSeries),
		})
		if err == nil && existing.ID != res.ID {
			failures = append(failures, ValidationFailure{
				PropertyName:   "name",
				ErrorMessage:   "Must be unique.",
				AttemptedValue: name,
			})
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return domain.QualityProfile{}, nil, nil, fmt.Errorf("check quality profile name %q: %w", name, err)
		}
	}

	items := make([]domain.QualityProfileItem, 0, len(res.Items))
	allowedIDs := make(map[int]struct{})
	for i, it := range res.Items {
		conv, itemFails := convertProfileQualityItem(it, fmt.Sprintf("items[%d]", i), allowedIDs)
		failures = append(failures, itemFails...)
		items = append(items, conv)
	}
	if len(allowedIDs) == 0 {
		failures = append(failures, ValidationFailure{
			PropertyName: "items",
			ErrorMessage: "At least one quality must be allowed",
		})
	}

	cutoff := res.Cutoff
	if cutoff == 0 {
		for _, it := range items {
			if it.Allowed {
				if it.Quality != nil {
					cutoff = it.Quality.ID
				} else if it.ID > 0 {
					cutoff = it.ID
				}
				break
			}
		}
	}
	if cutoff == 0 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "cutoff",
			ErrorMessage:   "Cutoff must reference an allowed quality or group",
			AttemptedValue: res.Cutoff,
		})
	} else if _, ok := allowedIDs[cutoff]; !ok {
		failures = append(failures, ValidationFailure{
			PropertyName:   "cutoff",
			ErrorMessage:   "Cutoff must be an allowed quality or quality group",
			AttemptedValue: res.Cutoff,
		})
	}

	cfNames, err := s.loadCustomFormatNameMap(ctx)
	if err != nil {
		return domain.QualityProfile{}, nil, nil, err
	}

	formatItems := make([]domain.ProfileFormatItem, 0, max(len(res.FormatItems), len(cfNames)))
	seenCFs := make(map[int64]struct{}, len(res.FormatItems))
	for i, fi := range res.FormatItems {
		cfID := fi.Format
		if cfID <= 0 {
			cfID = fi.ID
		}
		if _, ok := cfNames[cfID]; !ok {
			failures = append(failures, ValidationFailure{
				PropertyName:   fmt.Sprintf("formatItems[%d].format", i),
				ErrorMessage:   fmt.Sprintf("Unknown custom format %d", cfID),
				AttemptedValue: cfID,
			})
			continue
		}
		if _, dup := seenCFs[cfID]; dup {
			continue
		}
		seenCFs[cfID] = struct{}{}
		formatItems = append(formatItems, domain.ProfileFormatItem{
			FormatID: cfID,
			Score:    fi.Score,
		})
	}
	for cfID := range cfNames {
		if _, seen := seenCFs[cfID]; !seen {
			formatItems = append(formatItems, domain.ProfileFormatItem{
				FormatID: cfID,
				Score:    0,
			})
		}
	}

	minUpgradeFormatScore := res.MinUpgradeFormatScore
	if minUpgradeFormatScore <= 0 {
		minUpgradeFormatScore = 1
	}

	if len(failures) > 0 {
		return domain.QualityProfile{}, cfNames, failures, nil
	}

	return domain.QualityProfile{
		ID:                    res.ID,
		Name:                  name,
		UpgradeAllowed:        res.UpgradeAllowed,
		Cutoff:                cutoff,
		Items:                 items,
		MinFormatScore:        res.MinFormatScore,
		CutoffFormatScore:     res.CutoffFormatScore,
		MinUpgradeFormatScore: minUpgradeFormatScore,
		FormatItems:           formatItems,
		Language:              domain.LanguageAny,
	}, cfNames, nil, nil
}

func convertProfileQualityItem(
	it QualityProfileQualityItemResource,
	pathPrefix string,
	allowedIDs map[int]struct{},
) (domain.QualityProfileItem, []ValidationFailure) {
	var failures []ValidationFailure
	if len(it.Items) > 0 {
		children := make([]domain.QualityProfileItem, 0, len(it.Items))
		for j, child := range it.Items {
			c, childFails := convertProfileQualityItem(child, fmt.Sprintf("%s.items[%d]", pathPrefix, j), allowedIDs)
			failures = append(failures, childFails...)
			if it.Allowed && c.Quality != nil {
				allowedIDs[c.Quality.ID] = struct{}{}
			}
			children = append(children, c)
		}
		if it.Allowed && it.ID > 0 {
			allowedIDs[it.ID] = struct{}{}
		}
		return domain.QualityProfileItem{
			ID:      it.ID,
			Name:    strings.TrimSpace(it.Name),
			Items:   children,
			Allowed: it.Allowed,
		}, failures
	}

	if it.Quality == nil {
		failures = append(failures, ValidationFailure{
			PropertyName: pathPrefix + ".quality",
			ErrorMessage: "Quality is required for leaf profile items",
		})
		return domain.QualityProfileItem{}, failures
	}
	q, ok := domain.QualityByID(it.Quality.ID)
	if !ok {
		failures = append(failures, ValidationFailure{
			PropertyName:   pathPrefix + ".quality.id",
			ErrorMessage:   fmt.Sprintf("Unknown quality ID %d", it.Quality.ID),
			AttemptedValue: it.Quality.ID,
		})
		return domain.QualityProfileItem{}, failures
	}
	if it.Allowed {
		allowedIDs[q.ID] = struct{}{}
	}
	return domain.QualityProfileItem{
		ID:      it.ID,
		Name:    it.Name,
		Quality: &q,
		Allowed: it.Allowed,
	}, failures
}

// --- Quality Definitions ---

func (s *Server) handleListQualityDefinitions(w http.ResponseWriter, r *http.Request) {
	defs, err := s.ensureQualityDefinitions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	out := make([]QualityDefinitionResource, 0, len(defs))
	for _, d := range defs {
		out = append(out, qualityDefinitionToResource(d))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetQualityDefinition(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.ensureQualityDefinitions(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	row, err := s.store.ReadQueries().GetQualityDefinition(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality definition not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, qualityDefinitionToResource(qualityDefinitionFromSQLC(row)))
}

func (s *Server) handleUpdateQualityDefinition(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var req QualityDefinitionResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if req.ID == 0 {
		req.ID = id
	} else if req.ID != id {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName:   "id",
			ErrorMessage:   "ID in body does not match path ID",
			AttemptedValue: req.ID,
		}}, s.redactor)
		return
	}

	if _, err := s.ensureQualityDefinitions(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	existing, err := s.store.ReadQueries().GetQualityDefinition(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality definition not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	params, failures := buildQualityDefinitionUpdateParams(existing, req, "")
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	updated, err := s.store.WriteQueries().UpdateQualityDefinitionByID(r.Context(), params)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, qualityDefinitionToResource(qualityDefinitionFromSQLC(updated)))
}

func (s *Server) handleUpdateQualityDefinitionsBulk(w http.ResponseWriter, r *http.Request) {
	var reqs []QualityDefinitionResource
	if err := decodeJSON(r, &reqs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.ensureQualityDefinitions(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var updated []QualityDefinitionResource
	var allFailures []ValidationFailure
	if err := s.store.WithTx(r.Context(), func(q *sqlc.Queries) error {
		for i, req := range reqs {
			existing, err := q.GetQualityDefinition(r.Context(), req.ID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) && req.Quality != nil && req.Quality.ID > 0 {
					existing, err = q.GetQualityDefinitionByQualityID(r.Context(), int64(req.Quality.ID))
				}
				if err != nil {
					return err
				}
			}
			params, failures := buildQualityDefinitionUpdateParams(existing, req, fmt.Sprintf("[%d].", i))
			if len(failures) > 0 {
				allFailures = append(allFailures, failures...)
				continue
			}
			saved, err := q.UpdateQualityDefinitionByID(r.Context(), params)
			if err != nil {
				return err
			}
			updated = append(updated, qualityDefinitionToResource(qualityDefinitionFromSQLC(saved)))
		}
		if len(allFailures) > 0 {
			return errors.New("validation failed")
		}
		return nil
	}); err != nil {
		if len(allFailures) > 0 {
			writeValidationErrors(w, http.StatusBadRequest, allFailures, s.redactor)
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality definition not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	if updated == nil {
		updated = []QualityDefinitionResource{}
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleQualityDefinitionLimits(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]int{
		"min": qualityDefinitionLimitMin,
		"max": qualityDefinitionLimitMax,
	})
}

func buildQualityDefinitionUpdateParams(
	existing sqlc.QualityDefinition,
	req QualityDefinitionResource,
	prefix string,
) (sqlc.UpdateQualityDefinitionByIDParams, []ValidationFailure) {
	var failures []ValidationFailure
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = existing.Title
	}
	minSize := 0.0
	if req.MinSize != nil {
		minSize = *req.MinSize
	}
	if minSize < qualityDefinitionLimitMin {
		failures = append(failures, ValidationFailure{
			PropertyName:   prefix + "minSize",
			ErrorMessage:   fmt.Sprintf("MinSize must be >= %d", qualityDefinitionLimitMin),
			AttemptedValue: minSize,
		})
	}
	if req.MaxSize != nil {
		if *req.MaxSize < minSize || *req.MaxSize > qualityDefinitionLimitMax {
			failures = append(failures, ValidationFailure{
				PropertyName:   prefix + "maxSize",
				ErrorMessage:   fmt.Sprintf("MaxSize must be between minSize and %d", qualityDefinitionLimitMax),
				AttemptedValue: *req.MaxSize,
			})
		}
	}
	if req.PreferredSize != nil {
		if *req.PreferredSize < minSize || (req.MaxSize != nil && *req.PreferredSize > *req.MaxSize) {
			failures = append(failures, ValidationFailure{
				PropertyName:   prefix + "preferredSize",
				ErrorMessage:   "PreferredSize must be between minSize and maxSize",
				AttemptedValue: *req.PreferredSize,
			})
		}
	}

	var maxNull, prefNull sql.NullFloat64
	if req.MaxSize != nil {
		maxNull = sql.NullFloat64{Float64: *req.MaxSize, Valid: true}
	}
	if req.PreferredSize != nil {
		prefNull = sql.NullFloat64{Float64: *req.PreferredSize, Valid: true}
	}

	return sqlc.UpdateQualityDefinitionByIDParams{
		ID:            existing.ID,
		Title:         title,
		MinSize:       minSize,
		MaxSize:       maxNull,
		PreferredSize: prefNull,
	}, failures
}

// --- Helpers ---

func qualityDefinitionToResource(d domain.QualityDefinition) QualityDefinitionResource {
	q := qualityToResource(d.Quality)
	minSz := d.MinSize
	title := sonarrQualityName(d.Title)
	return QualityDefinitionResource{
		ID:            d.ID,
		Quality:       &q,
		Title:         title,
		Weight:        d.Weight,
		MinSize:       &minSz,
		MaxSize:       d.MaxSize,
		PreferredSize: d.PreferredSize,
	}
}

func qualityProfileToResource(qp domain.QualityProfile, cfNames map[int64]string) QualityProfileResource {
	items := make([]QualityProfileQualityItemResource, 0, len(qp.Items))
	for _, it := range qp.Items {
		items = append(items, qualityProfileItemToResource(it))
	}
	formatItems := make([]ProfileFormatItemResource, 0, max(len(qp.FormatItems), len(cfNames)))
	seen := make(map[int64]struct{}, len(qp.FormatItems))
	for _, fi := range qp.FormatItems {
		name := cfNames[fi.FormatID]
		if name == "" {
			name = fi.FormatName
		}
		seen[fi.FormatID] = struct{}{}
		formatItems = append(formatItems, ProfileFormatItemResource{
			ID:     fi.FormatID,
			Format: fi.FormatID,
			Name:   name,
			Score:  fi.Score,
		})
	}
	if len(cfNames) > 0 {
		var missingIDs []int64
		for cfID := range cfNames {
			if _, ok := seen[cfID]; !ok {
				missingIDs = append(missingIDs, cfID)
			}
		}
		slices.Sort(missingIDs)
		for _, cfID := range missingIDs {
			formatItems = append(formatItems, ProfileFormatItemResource{
				ID:     cfID,
				Format: cfID,
				Name:   cfNames[cfID],
				Score:  0,
			})
		}
	}
	return QualityProfileResource{
		ID:                    qp.ID,
		Name:                  qp.Name,
		UpgradeAllowed:        qp.UpgradeAllowed,
		Cutoff:                qp.Cutoff,
		Items:                 items,
		MinFormatScore:        qp.MinFormatScore,
		CutoffFormatScore:     qp.CutoffFormatScore,
		MinUpgradeFormatScore: qp.MinUpgradeFormatScore,
		FormatItems:           formatItems,
	}
}

func qualityProfileItemToResource(it domain.QualityProfileItem) QualityProfileQualityItemResource {
	children := make([]QualityProfileQualityItemResource, 0, len(it.Items))
	for _, c := range it.Items {
		children = append(children, qualityProfileItemToResource(c))
	}
	var qRes *QualityResource
	if it.Quality != nil {
		q := qualityToResource(*it.Quality)
		qRes = &q
	}
	return QualityProfileQualityItemResource{
		ID:      it.ID,
		Name:    it.Name,
		Quality: qRes,
		Items:   children,
		Allowed: it.Allowed,
	}
}

func customFormatToResource(cf domain.CustomFormat) CustomFormatResource {
	specs := make([]CustomFormatSpecificationSchema, 0, len(cf.Specifications))
	for _, s := range cf.Specifications {
		if s.Spec != nil {
			specs = append(specs, customFormatSpecToSchema(s.Spec))
		}
	}
	inc := cf.IncludeCustomFormatWhenRenaming
	return CustomFormatResource{
		ID:                              cf.ID,
		Name:                            cf.Name,
		IncludeCustomFormatWhenRenaming: &inc,
		Specifications:                  specs,
	}
}

func customFormatFromSQLC(r sqlc.CustomFormat) (domain.CustomFormat, error) {
	var specs []domain.CustomFormatSpecification
	if strings.TrimSpace(r.SpecificationsJson) != "" {
		if err := json.Unmarshal([]byte(r.SpecificationsJson), &specs); err != nil {
			return domain.CustomFormat{}, fmt.Errorf("unmarshal custom format %d specs: %w", r.ID, err)
		}
	}
	return domain.CustomFormat{
		ID:                              r.ID,
		Name:                            r.Name,
		IncludeCustomFormatWhenRenaming: r.IncludeCustomFormatWhenRenaming != 0,
		Specifications:                  specs,
	}, nil
}

func qualityProfileFromSQLC(r sqlc.QualityProfile) (domain.QualityProfile, error) {
	var items []domain.QualityProfileItem
	if strings.TrimSpace(r.ItemsJson) != "" {
		if err := json.Unmarshal([]byte(r.ItemsJson), &items); err != nil {
			return domain.QualityProfile{}, fmt.Errorf("unmarshal quality profile %d items: %w", r.ID, err)
		}
	}
	formatItems, err := decodeProfileFormatItems(r.FormatItemsJson)
	if err != nil {
		return domain.QualityProfile{}, fmt.Errorf("unmarshal quality profile %d format_items: %w", r.ID, err)
	}
	lang, ok := domain.LanguageByID(int(r.LanguageID))
	if !ok {
		lang = domain.LanguageAny
	}
	return domain.QualityProfile{
		ID:                    r.ID,
		Name:                  r.Name,
		UpgradeAllowed:        r.UpgradeAllowed != 0,
		Cutoff:                int(r.Cutoff),
		Items:                 items,
		MinFormatScore:        int(r.MinFormatScore),
		CutoffFormatScore:     int(r.CutoffFormatScore),
		MinUpgradeFormatScore: int(r.MinUpgradeFormatScore),
		FormatItems:           formatItems,
		Language:              lang,
	}, nil
}

func decodeProfileFormatItems(raw string) ([]domain.ProfileFormatItem, error) {
	if strings.TrimSpace(raw) == "" {
		return []domain.ProfileFormatItem{}, nil
	}
	var items []domain.ProfileFormatItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, err
	}
	if items == nil {
		items = []domain.ProfileFormatItem{}
	}
	return items, nil
}

func marshalQualityProfileJSON(qp domain.QualityProfile) (itemsJSON, formatItemsJSON string, err error) {
	ib, err := json.Marshal(qp.Items)
	if err != nil {
		return "", "", fmt.Errorf("marshal quality profile items: %w", err)
	}
	fb, err := json.Marshal(qp.FormatItems)
	if err != nil {
		return "", "", fmt.Errorf("marshal quality profile format items: %w", err)
	}
	return string(ib), string(fb), nil
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint failed")
}
