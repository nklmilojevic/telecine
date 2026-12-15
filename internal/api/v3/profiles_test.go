package v3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestMovieAPIReturnsNotFoundForSeriesProfilesAndCustomFormats(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	seriesSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{{
		Spec: domain.ReleaseTitleSpecification{Name: "Title", Pattern: "WEB"},
	}})
	seriesCF, err := h.store.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "SeriesOnlyCF",
		MediaType:          string(domain.MediaTypeSeries),
		SpecificationsJson: string(seriesSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormatWithMediaType series: %v", err)
	}
	movieSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{{
		Spec: domain.ReleaseTitleSpecification{Name: "Title", Pattern: "REMUX"},
	}})
	movieCF, err := h.store.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "MovieCF",
		MediaType:          string(domain.MediaTypeMovie),
		SpecificationsJson: string(movieSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormatWithMediaType movie: %v", err)
	}
	seriesQP, err := h.store.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "SeriesOnlyQP",
		MediaType:             string(domain.MediaTypeSeries),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType series: %v", err)
	}

	// Single-item CF GET/PUT/DELETE must return 404 for series CF.
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/customformat/%d", seriesCF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET series CF status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/customformat/%d", seriesCF.ID), map[string]any{
		"id":   seriesCF.ID,
		"name": "Hacked",
		"specifications": []map[string]any{{
			"name":           "S1",
			"implementation": "ReleaseTitleSpecification",
			"fields":         []map[string]any{{"name": "value", "value": "x265"}},
		}},
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT series CF status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/customformat/%d", seriesCF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE series CF status=%d, want 404", rec.Code)
	}

	// Bulk PUT with series CF returns 404 without mutating movie CF; bulk DELETE leaves series CF intact and deletes movie CF.
	tr := true
	if rec := h.doRaw(t, http.MethodPut, "/api/v3/customformat/bulk", customFormatBulkRequest{
		IDs:                             []int64{movieCF.ID, seriesCF.ID},
		IncludeCustomFormatWhenRenaming: &tr,
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT /customformat/bulk with series CF status=%d, want 404", rec.Code)
	}
	reloadedMovieCF, err := h.store.ReadQueries().GetCustomFormat(ctx, movieCF.ID)
	if err != nil {
		t.Fatalf("GetCustomFormat movieCF after rejected bulk PUT: %v", err)
	}
	if reloadedMovieCF.IncludeCustomFormatWhenRenaming != movieCF.IncludeCustomFormatWhenRenaming {
		t.Fatalf("movie CF was mutated by rejected mixed bulk PUT: got IncludeCustomFormatWhenRenaming=%d, want %d",
			reloadedMovieCF.IncludeCustomFormatWhenRenaming, movieCF.IncludeCustomFormatWhenRenaming)
	}
	if rec := h.doRaw(t, http.MethodDelete, "/api/v3/customformat/bulk", customFormatBulkRequest{
		IDs: []int64{movieCF.ID, seriesCF.ID},
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("DELETE /customformat/bulk status=%d, want 200", rec.Code)
	}
	if _, err := h.store.ReadQueries().GetCustomFormat(ctx, seriesCF.ID); err != nil {
		t.Fatalf("series CF was deleted via Radarr bulk delete: %v", err)
	}
	if _, err := h.store.ReadQueries().GetCustomFormat(ctx, movieCF.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("movie CF GetCustomFormat err = %v, want sql.ErrNoRows", err)
	}

	// Quality Profile GET/PUT/DELETE must return 404 for series QP.
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/qualityprofile/%d", seriesQP.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET series QP status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualityprofile/%d", seriesQP.ID), map[string]any{
		"id":   seriesQP.ID,
		"name": "Hacked",
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT series QP status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/qualityprofile/%d", seriesQP.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE series QP status=%d, want 404", rec.Code)
	}
	if _, err := h.store.ReadQueries().GetQualityProfile(ctx, seriesQP.ID); err != nil {
		t.Fatalf("series QP was deleted via Radarr API: %v", err)
	}
}

func TestQualityDefinitionRejectsMaxSizeBelowEffectiveMinSize(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	defs, err := h.srv.ensureQualityDefinitions(ctx)
	if err != nil || len(defs) == 0 {
		t.Fatalf("ensureQualityDefinitions: %v", err)
	}
	target := defs[0]

	// First set a valid minSize=50, preferredSize=100, maxSize=200.
	min50 := 50.0
	pref100 := 100.0
	max200 := 200.0
	rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualitydefinition/%d", target.ID), QualityDefinitionResource{
		ID:            target.ID,
		Quality:       qualityToResource(target.Quality),
		Title:         target.Title,
		Weight:        target.Weight,
		MinSize:       &min50,
		PreferredSize: &pref100,
		MaxSize:       &max200,
	}, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("seed quality definition status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Case 1: maxSize < minSize when preferredSize == nil (both provided) -> must return 400.
	max10 := 10.0
	rec1 := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualitydefinition/%d", target.ID), QualityDefinitionResource{
		ID:            target.ID,
		Quality:       qualityToResource(target.Quality),
		Title:         target.Title,
		Weight:        target.Weight,
		MinSize:       &min50,
		PreferredSize: nil,
		MaxSize:       &max10,
	}, true)
	if rec1.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when maxSize(10) < minSize(50) with nil preferredSize, got %d (%s)", rec1.Code, rec1.Body.String())
	}

	// Case 2: minSize omitted (inherited effectiveMin=50) and maxSize=10 -> must return 400.
	rec2 := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualitydefinition/%d", target.ID), QualityDefinitionResource{
		ID:            target.ID,
		Quality:       qualityToResource(target.Quality),
		Title:         target.Title,
		Weight:        target.Weight,
		MinSize:       nil,
		PreferredSize: nil,
		MaxSize:       &max10,
	}, true)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when maxSize(10) < inherited effectiveMin(50), got %d (%s)", rec2.Code, rec2.Body.String())
	}

	// Case 3: Bulk update with inherited effectiveMin=50 and maxSize=10 -> must return 400.
	rec3 := h.doRaw(t, http.MethodPut, "/api/v3/qualitydefinition/update", []QualityDefinitionResource{{
		ID:            target.ID,
		Quality:       qualityToResource(target.Quality),
		Title:         target.Title,
		Weight:        target.Weight,
		MinSize:       nil,
		PreferredSize: nil,
		MaxSize:       &max10,
	}}, true)
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bulk update when maxSize(10) < inherited effectiveMin(50), got %d (%s)", rec3.Code, rec3.Body.String())
	}
}

func TestQualityDefinitionsBulkUpdateAppliesDuplicateEntriesInOrder(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)

	// Load existing quality definitions to pick one by ID and Quality.ID.
	getRec := h.doRaw(t, http.MethodGet, "/api/v3/qualitydefinition", nil, true)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/qualitydefinition status=%d", getRec.Code)
	}
	var defs []QualityDefinitionResource
	if err := json.Unmarshal(getRec.Body.Bytes(), &defs); err != nil {
		t.Fatalf("decode defs: %v", err)
	}
	if len(defs) == 0 {
		t.Fatalf("expected seeded quality definitions")
	}
	target := defs[0]
	newTitle := "Custom Title First"
	newWeight := target.Weight + 5

	// Item 1 updates Title by ID; Item 2 updates Weight-only resolved by Quality.ID.
	payload := []QualityDefinitionResource{
		{ID: target.ID, Title: newTitle},
		{Quality: target.Quality, Weight: newWeight},
	}
	putRec := h.doRaw(t, http.MethodPut, "/api/v3/qualitydefinition/update", payload, true)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v3/qualitydefinition/update status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var updated []QualityDefinitionResource
	if err := json.Unmarshal(putRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated defs: %v", err)
	}
	var found *QualityDefinitionResource
	for i := range updated {
		if updated[i].ID == target.ID {
			found = &updated[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("updated definition %d not returned", target.ID)
	}
	if found.Title != newTitle || found.Weight != newWeight {
		t.Fatalf("duplicate bulk update lost preceding change: got title=%q weight=%d, want title=%q weight=%d",
			found.Title, found.Weight, newTitle, newWeight)
	}
}
