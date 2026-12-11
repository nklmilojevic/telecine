package v3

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

//nolint:unused // wired by Server.registerRoutes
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
	if !strings.EqualFold(row.MediaType, string(domain.MediaTypeMovie)) {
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

	cf, failures := s.validateAndBuildCustomFormat(r.Context(), res)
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
			MediaType:                       string(domain.MediaTypeMovie),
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
	if !strings.EqualFold(existingRow.MediaType, string(domain.MediaTypeMovie)) {
		writeError(w, http.StatusNotFound, "Custom format not found", s.redactor)
		return
	}

	cf, failures := s.validateAndBuildCustomFormat(r.Context(), res)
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
	if !strings.EqualFold(existingRow.MediaType, string(domain.MediaTypeMovie)) {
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
			if !strings.EqualFold(row.MediaType, string(domain.MediaTypeMovie)) {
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
				if !strings.EqualFold(row.MediaType, string(domain.MediaTypeMovie)) {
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

func (s *Server) validateAndBuildCustomFormat(ctx context.Context, res CustomFormatResource) (domain.CustomFormat, []ValidationFailure) {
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
			MediaType: string(domain.MediaTypeMovie),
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

	specs := make([]domain.CustomFormatSpecification, 0, len(res.Specifications))
	for i, schema := range res.Specifications {
		if strings.TrimSpace(schema.Name) == "" {
			failures = append(failures, ValidationFailure{
				PropertyName: fmt.Sprintf("specifications[%d].name", i),
				ErrorMessage: "Condition name(s) cannot be empty or consist of only spaces",
			})
			continue
		}
		spec, err := customFormatSpecFromSchema(schema)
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

	return domain.CustomFormat{
		ID:                              res.ID,
		Name:                            name,
		IncludeCustomFormatWhenRenaming: res.IncludeCustomFormatWhenRenaming,
		Specifications:                  specs,
	}, nil
}

func syncProfilesCustomFormatAdded(ctx context.Context, q *sqlc.Queries, cfID int64) error {
	profiles, err := q.ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeMovie))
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
	profiles, err := q.ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeMovie))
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
	rows, err := s.store.ReadQueries().ListQualityProfilesByMediaType(r.Context(), string(domain.MediaTypeMovie))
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
	if !strings.EqualFold(row.MediaType, string(domain.MediaTypeMovie)) {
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
		MediaType:             string(domain.MediaTypeMovie),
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
	if !strings.EqualFold(existingRow.MediaType, string(domain.MediaTypeMovie)) {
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
	if !strings.EqualFold(existingRow.MediaType, string(domain.MediaTypeMovie)) {
		writeError(w, http.StatusNotFound, "Quality profile not found", s.redactor)
		return
	}

	movies, err := q.ListMovies(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	for _, m := range movies {
		if m.QualityProfileID == id {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "id",
				ErrorMessage:   "Quality profile is in use by a movie",
				AttemptedValue: id,
			}}, s.redactor)
			return
		}
	}

	importLists, err := q.ListImportLists(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	for _, il := range importLists {
		if il.QualityProfileID == id {
			writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
				PropertyName:   "id",
				ErrorMessage:   "Quality profile is in use by an import list",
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
		Cutoff:                domain.QualityUnknown.ID,
		Items:                 items,
		MinFormatScore:        0,
		CutoffFormatScore:     0,
		MinUpgradeFormatScore: 1,
		FormatItems:           formatItems,
		Language:              languageToDTO(domain.LanguageOriginal),
	}
}

func (s *Server) validateAndBuildQualityProfile(
	ctx context.Context,
	res QualityProfileResource,
) (domain.QualityProfile, map[int64]string, []ValidationFailure, error) {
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
			MediaType: string(domain.MediaTypeMovie),
		})
		if err == nil && existing.ID != res.ID {
			failures = append(failures, ValidationFailure{
				PropertyName:   "name",
				ErrorMessage:   "Must be unique.",
				AttemptedValue: name,
			})
		}
	}

	if res.MinUpgradeFormatScore < 1 {
		failures = append(failures, ValidationFailure{
			PropertyName:   "minUpgradeFormatScore",
			ErrorMessage:   "Must be greater than or equal to 1",
			AttemptedValue: res.MinUpgradeFormatScore,
		})
	}

	domainItems, itemFailures := validateAndConvertProfileItems(res.Items, res.Cutoff)
	failures = append(failures, itemFailures...)

	cfNames, err := s.loadCustomFormatNameMap(ctx)
	if err != nil {
		return domain.QualityProfile{}, nil, nil, err
	}
	domainFormatItems, formatFailures := validateAndConvertProfileFormatItems(res.FormatItems, cfNames, res.MinFormatScore)
	failures = append(failures, formatFailures...)

	lang := domain.LanguageOriginal
	if res.Language.ID != 0 || strings.TrimSpace(res.Language.Name) != "" {
		found, ok := domain.LanguageByID(res.Language.ID)
		if !ok {
			failures = append(failures, ValidationFailure{
				PropertyName:   "language",
				ErrorMessage:   fmt.Sprintf("Unknown language id %d", res.Language.ID),
				AttemptedValue: res.Language.ID,
			})
		} else {
			lang = found
		}
	}

	if len(failures) > 0 {
		return domain.QualityProfile{}, cfNames, failures, nil
	}

	return domain.QualityProfile{
		ID:                    res.ID,
		Name:                  name,
		UpgradeAllowed:        res.UpgradeAllowed,
		Cutoff:                res.Cutoff,
		Items:                 domainItems,
		MinFormatScore:        res.MinFormatScore,
		CutoffFormatScore:     res.CutoffFormatScore,
		MinUpgradeFormatScore: res.MinUpgradeFormatScore,
		FormatItems:           domainFormatItems,
		Language:              lang,
	}, cfNames, nil, nil
}

func validateAndConvertProfileItems(items []QualityProfileQualityItemResource, cutoff int) ([]domain.QualityProfileItem, []ValidationFailure) {
	if len(items) == 0 {
		return nil, []ValidationFailure{{
			PropertyName: "items",
			ErrorMessage: "Items must not be empty",
		}}
	}

	var failures []ValidationFailure
	anyAllowed := false
	cutoffAllowed := false
	seenGroupIDs := make(map[int]struct{})
	seenQualityIDs := make(map[int]struct{})
	out := make([]domain.QualityProfileItem, 0, len(items))

	for idx, it := range items {
		if it.Allowed {
			anyAllowed = true
		}
		if it.Quality != nil {
			if strings.TrimSpace(it.Name) != "" {
				failures = append(failures, ValidationFailure{
					PropertyName:   fmt.Sprintf("items[%d].name", idx),
					ErrorMessage:   "Individual qualities should not be named",
					AttemptedValue: it.Name,
				})
			}
			q, ok := domain.QualityByID(it.Quality.ID)
			if !ok {
				failures = append(failures, ValidationFailure{
					PropertyName:   fmt.Sprintf("items[%d].quality", idx),
					ErrorMessage:   fmt.Sprintf("Unknown quality id %d", it.Quality.ID),
					AttemptedValue: it.Quality.ID,
				})
				continue
			}
			if _, dup := seenQualityIDs[q.ID]; dup {
				failures = append(failures, ValidationFailure{
					PropertyName:   fmt.Sprintf("items[%d].quality", idx),
					ErrorMessage:   "Qualities can only be used once",
					AttemptedValue: q.ID,
				})
			}
			seenQualityIDs[q.ID] = struct{}{}
			if q.ID == cutoff && it.Allowed {
				cutoffAllowed = true
			}
			qCopy := q
			out = append(out, domain.QualityProfileItem{
				Quality: &qCopy,
				Allowed: it.Allowed,
			})
			continue
		}

		// Group item
		groupName := strings.TrimSpace(it.Name)
		if groupName == "" {
			failures = append(failures, ValidationFailure{
				PropertyName: fmt.Sprintf("items[%d].name", idx),
				ErrorMessage: "Groups must have a name",
			})
		}
		if it.ID <= 0 {
			failures = append(failures, ValidationFailure{
				PropertyName:   fmt.Sprintf("items[%d].id", idx),
				ErrorMessage:   "Groups must have an ID",
				AttemptedValue: it.ID,
			})
		} else {
			if _, dup := seenGroupIDs[it.ID]; dup {
				failures = append(failures, ValidationFailure{
					PropertyName:   fmt.Sprintf("items[%d].id", idx),
					ErrorMessage:   "Groups must have a unique ID",
					AttemptedValue: it.ID,
				})
			}
			seenGroupIDs[it.ID] = struct{}{}
		}
		if len(it.Items) == 0 {
			failures = append(failures, ValidationFailure{
				PropertyName: fmt.Sprintf("items[%d].items", idx),
				ErrorMessage: "Groups must contain qualities",
			})
		}

		children := make([]domain.QualityProfileItem, 0, len(it.Items))
		for cIdx, child := range it.Items {
			if child.Quality == nil {
				failures = append(failures, ValidationFailure{
					PropertyName: fmt.Sprintf("items[%d].items[%d].quality", idx, cIdx),
					ErrorMessage: "Group item must specify a quality",
				})
				continue
			}
			q, ok := domain.QualityByID(child.Quality.ID)
			if !ok {
				failures = append(failures, ValidationFailure{
					PropertyName:   fmt.Sprintf("items[%d].items[%d].quality", idx, cIdx),
					ErrorMessage:   fmt.Sprintf("Unknown quality id %d", child.Quality.ID),
					AttemptedValue: child.Quality.ID,
				})
				continue
			}
			if _, dup := seenQualityIDs[q.ID]; dup {
				failures = append(failures, ValidationFailure{
					PropertyName:   fmt.Sprintf("items[%d].items[%d].quality", idx, cIdx),
					ErrorMessage:   "Qualities can only be used once",
					AttemptedValue: q.ID,
				})
			}
			seenQualityIDs[q.ID] = struct{}{}
			qCopy := q
			children = append(children, domain.QualityProfileItem{
				Quality: &qCopy,
				Allowed: it.Allowed,
			})
		}

		if it.ID > 0 && it.ID == cutoff && it.Allowed {
			cutoffAllowed = true
		}

		out = append(out, domain.QualityProfileItem{
			ID:      it.ID,
			Name:    groupName,
			Items:   children,
			Allowed: it.Allowed,
		})
	}

	if !anyAllowed {
		failures = append(failures, ValidationFailure{
			PropertyName: "items",
			ErrorMessage: "Must contain at least one allowed quality",
		})
	}
	if !cutoffAllowed {
		failures = append(failures, ValidationFailure{
			PropertyName:   "cutoff",
			ErrorMessage:   "Cutoff must be an allowed quality or group",
			AttemptedValue: cutoff,
		})
	}

	return out, failures
}

func validateAndConvertProfileFormatItems(
	items []ProfileFormatItemResource,
	cfNames map[int64]string,
	minFormatScore int,
) ([]domain.ProfileFormatItem, []ValidationFailure) {
	var failures []ValidationFailure
	seen := make(map[int64]struct{}, len(items))
	out := make([]domain.ProfileFormatItem, 0, max(len(items), len(cfNames)))

	positiveSum := 0
	maxScore := 0
	hasAnyScore := false

	for i, it := range items {
		cfID := it.Format
		if cfID <= 0 {
			cfID = it.ID
		}
		if _, ok := cfNames[cfID]; !ok {
			failures = append(failures, ValidationFailure{
				PropertyName:   fmt.Sprintf("formatItems[%d].format", i),
				ErrorMessage:   fmt.Sprintf("Unknown custom format id %d", cfID),
				AttemptedValue: cfID,
			})
			continue
		}
		if _, dup := seen[cfID]; dup {
			failures = append(failures, ValidationFailure{
				PropertyName:   fmt.Sprintf("formatItems[%d].format", i),
				ErrorMessage:   fmt.Sprintf("Duplicate custom format id %d", cfID),
				AttemptedValue: cfID,
			})
			continue
		}
		seen[cfID] = struct{}{}
		if it.Score > 0 {
			positiveSum += it.Score
		}
		if !hasAnyScore || it.Score > maxScore {
			maxScore = it.Score
			hasAnyScore = true
		}
		out = append(out, domain.ProfileFormatItem{
			FormatID:   cfID,
			FormatName: cfNames[cfID],
			Score:      it.Score,
		})
	}

	// Append any existing custom formats omitted from the payload with score 0.
	var missingIDs []int64
	for cfID := range cfNames {
		if _, ok := seen[cfID]; !ok {
			missingIDs = append(missingIDs, cfID)
		}
	}
	slices.Sort(missingIDs)
	for _, cfID := range missingIDs {
		if !hasAnyScore || 0 > maxScore {
			maxScore = 0
			hasAnyScore = true
		}
		out = append(out, domain.ProfileFormatItem{
			FormatID:   cfID,
			FormatName: cfNames[cfID],
			Score:      0,
		})
	}

	if minFormatScore > 0 && (len(out) == 0 || (positiveSum < minFormatScore && maxScore < minFormatScore)) {
		failures = append(failures, ValidationFailure{
			PropertyName:   "minFormatScore",
			ErrorMessage:   "Minimum Custom Format Score can never be satisfied",
			AttemptedValue: minFormatScore,
		})
	}

	return out, failures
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
	var res QualityDefinitionResource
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

	if failures := validateQualityDefinitionResource(existing, res); len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	params := qualityDefinitionUpdateByIDParams(id, existing, res)
	updated, err := s.store.WriteQueries().UpdateQualityDefinitionByID(r.Context(), params)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality definition not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusAccepted, qualityDefinitionToResource(qualityDefinitionFromSQLC(updated)))
}

func (s *Server) handleUpdateQualityDefinitionsBulk(w http.ResponseWriter, r *http.Request) {
	var items []QualityDefinitionResource
	if err := decodeJSON(r, &items); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.ensureQualityDefinitions(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var failures []ValidationFailure
	if err := s.store.WithTx(r.Context(), func(q *sqlc.Queries) error {
		for _, it := range items {
			var existing sqlc.QualityDefinition
			var err error
			if it.ID > 0 {
				existing, err = q.GetQualityDefinition(r.Context(), it.ID)
			} else {
				existing, err = q.GetQualityDefinitionByQualityID(r.Context(), int64(it.Quality.ID))
			}
			if err != nil {
				return err
			}
			if itemFailures := validateQualityDefinitionResource(existing, it); len(itemFailures) > 0 {
				failures = append(failures, itemFailures...)
				continue
			}
			params := qualityDefinitionUpdateByIDParams(existing.ID, existing, it)
			if _, err := q.UpdateQualityDefinitionByID(r.Context(), params); err != nil {
				return err
			}
		}
		if len(failures) > 0 {
			return errValidationFailed
		}
		return nil
	}); err != nil {
		if errors.Is(err, errValidationFailed) {
			writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Quality definition not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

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

func (s *Server) handleQualityDefinitionLimits(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, QualityDefinitionLimitsResource{
		Min: qualityDefinitionLimitMin,
		Max: qualityDefinitionLimitMax,
	})
}

var errValidationFailed = errors.New("validation failed")

func validateQualityDefinitionResource(existing sqlc.QualityDefinition, res QualityDefinitionResource) []ValidationFailure {
	var failures []ValidationFailure
	minLim := float64(qualityDefinitionLimitMin)
	maxLim := float64(qualityDefinitionLimitMax)

	effectiveMin := existing.MinSize
	if res.MinSize != nil {
		effectiveMin = *res.MinSize
	}

	if res.MinSize != nil {
		upper := maxLim
		if res.PreferredSize != nil && *res.PreferredSize < upper {
			upper = *res.PreferredSize
		}
		if res.MaxSize != nil && *res.MaxSize < upper {
			upper = *res.MaxSize
		}
		if effectiveMin < minLim || effectiveMin > upper {
			failures = append(failures, ValidationFailure{
				PropertyName:   "minSize",
				ErrorMessage:   fmt.Sprintf("MinSize must be between %v and %v", minLim, upper),
				AttemptedValue: effectiveMin,
			})
		}
	}
	if res.PreferredSize != nil {
		lower := max(minLim, effectiveMin)
		upper := maxLim
		if res.MaxSize != nil && *res.MaxSize != 0 {
			upper = *res.MaxSize
		}
		if *res.PreferredSize < lower || *res.PreferredSize > upper {
			failures = append(failures, ValidationFailure{
				PropertyName:   "preferredSize",
				ErrorMessage:   fmt.Sprintf("PreferredSize must be between %v and %v", lower, upper),
				AttemptedValue: *res.PreferredSize,
			})
		}
	}
	// Zero is the stored "unlimited" maximum, as in Radarr.
	if res.MaxSize != nil && *res.MaxSize != 0 {
		lower := max(minLim, effectiveMin)
		if res.PreferredSize != nil && *res.PreferredSize > lower {
			lower = *res.PreferredSize
		}
		if *res.MaxSize < lower || *res.MaxSize > maxLim {
			failures = append(failures, ValidationFailure{
				PropertyName:   "maxSize",
				ErrorMessage:   fmt.Sprintf("MaxSize must be between %v and %v", lower, maxLim),
				AttemptedValue: *res.MaxSize,
			})
		}
	}
	return failures
}

func qualityDefinitionUpdateByIDParams(id int64, existing sqlc.QualityDefinition, res QualityDefinitionResource) sqlc.UpdateQualityDefinitionByIDParams {
	title := strings.TrimSpace(res.Title)
	if title == "" {
		title = existing.Title
	}
	weight := existing.Weight
	if res.Weight > 0 {
		weight = int64(res.Weight)
	}
	minSize := existing.MinSize
	if res.MinSize != nil {
		minSize = *res.MinSize
	}
	var maxNull, prefNull sql.NullFloat64
	if res.MaxSize != nil {
		maxNull = sql.NullFloat64{Float64: *res.MaxSize, Valid: true}
	}
	if res.PreferredSize != nil {
		prefNull = sql.NullFloat64{Float64: *res.PreferredSize, Valid: true}
	}
	return sqlc.UpdateQualityDefinitionByIDParams{
		ID:            id,
		Title:         title,
		GroupName:     existing.GroupName,
		Weight:        weight,
		MinSize:       minSize,
		MaxSize:       maxNull,
		PreferredSize: prefNull,
	}
}

func qualityDefinitionToResource(d domain.QualityDefinition) QualityDefinitionResource {
	minCopy := d.MinSize
	return QualityDefinitionResource{
		ID:            d.ID,
		Quality:       qualityToResource(d.Quality),
		Title:         d.Title,
		Weight:        d.Weight,
		MinSize:       &minCopy,
		MaxSize:       d.MaxSize,
		PreferredSize: d.PreferredSize,
	}
}

// --- Shared Store Helpers ---

func (s *Server) loadCustomFormatsList(ctx context.Context) ([]domain.CustomFormat, error) {
	rows, err := s.store.ReadQueries().ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeMovie))
	if err != nil {
		return nil, fmt.Errorf("list custom formats: %w", err)
	}
	out := make([]domain.CustomFormat, 0, len(rows))
	for _, r := range rows {
		cf, cerr := customFormatFromSQLC(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, cf)
	}
	return out, nil
}

func (s *Server) loadCustomFormatNameMap(ctx context.Context) (map[int64]string, error) {
	rows, err := s.store.ReadQueries().ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeMovie))
	if err != nil {
		return nil, fmt.Errorf("list custom formats: %w", err)
	}
	names := make(map[int64]string, len(rows))
	for _, r := range rows {
		names[r.ID] = r.Name
	}
	return names, nil
}

func (s *Server) loadQualityProfilesMap(ctx context.Context) (map[int64]domain.QualityProfile, error) {
	rows, err := s.store.ReadQueries().ListQualityProfiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list quality profiles: %w", err)
	}
	out := make(map[int64]domain.QualityProfile, len(rows))
	for _, r := range rows {
		qp, cerr := qualityProfileFromSQLC(r)
		if cerr != nil {
			return nil, cerr
		}
		out[qp.ID] = qp
	}
	return out, nil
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
		lang = domain.LanguageOriginal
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
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return []domain.ProfileFormatItem{}, nil
	}
	var items []domain.ProfileFormatItem
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, err
	}
	if items == nil {
		items = []domain.ProfileFormatItem{}
	}
	return items, nil
}

func marshalQualityProfileJSON(qp domain.QualityProfile) (string, string, error) {
	items := qp.Items
	if items == nil {
		items = []domain.QualityProfileItem{}
	}
	itemsBytes, err := json.Marshal(items)
	if err != nil {
		return "", "", fmt.Errorf("marshal quality profile items: %w", err)
	}
	formatItems := qp.FormatItems
	if formatItems == nil {
		formatItems = []domain.ProfileFormatItem{}
	}
	formatBytes, err := json.Marshal(formatItems)
	if err != nil {
		return "", "", fmt.Errorf("marshal quality profile format items: %w", err)
	}
	return string(itemsBytes), string(formatBytes), nil
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed")
}
