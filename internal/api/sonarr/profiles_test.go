package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestSonarrRejectsMovieProfilesCustomFormatsAndRootFolders(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	movieSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{{
		Spec: domain.ReleaseTitleSpecification{Name: "Title", Pattern: "REMUX"},
	}})
	movieCF, err := h.st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "MovieOnlyCF",
		MediaType:          string(domain.MediaTypeMovie),
		SpecificationsJson: string(movieSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormatWithMediaType movie: %v", err)
	}

	seriesSpecs, _ := json.Marshal([]domain.CustomFormatSpecification{{
		Spec: domain.ReleaseTitleSpecification{Name: "Title", Pattern: "WEB"},
	}})
	seriesCF, err := h.st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
		Name:               "SeriesCF",
		MediaType:          string(domain.MediaTypeSeries),
		SpecificationsJson: string(seriesSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormatWithMediaType series: %v", err)
	}

	movieQP, err := h.st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name:                  "MovieOnlyQP",
		MediaType:             string(domain.MediaTypeMovie),
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       `[]`,
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfileWithMediaType movie: %v", err)
	}

	movieDir := filepath.Join(t.TempDir(), "movies")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	movieRF, err := h.st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       movieDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeMovie),
		CreatedAt:  formatTimeUTC(h.now),
		UpdatedAt:  formatTimeUTC(h.now),
	})
	if err != nil {
		t.Fatalf("CreateRootFolderWithMediaType movie: %v", err)
	}

	// Single-item Custom Format GET/PUT/DELETE must return 404 for movie CF.
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/customformat/%d", movieCF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET movie CF status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/customformat/%d", movieCF.ID), map[string]any{
		"id":   movieCF.ID,
		"name": "Hacked",
		"specifications": []map[string]any{{
			"name":           "S1",
			"implementation": "ReleaseTitleSpecification",
			"fields":         []map[string]any{{"name": "value", "value": "x265"}},
		}},
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT movie CF status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/customformat/%d", movieCF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE movie CF status=%d, want 404", rec.Code)
	}

	// Bulk PUT with movie CF ID must return 404 and roll back.
	tr := true
	if rec := h.doRaw(t, http.MethodPut, "/api/v3/customformat/bulk", customFormatBulkRequest{
		IDs:                             []int64{seriesCF.ID, movieCF.ID},
		IncludeCustomFormatWhenRenaming: &tr,
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT /customformat/bulk with movie CF status=%d, want 404", rec.Code)
	}
	unchanged, err := h.st.ReadQueries().GetCustomFormat(ctx, seriesCF.ID)
	if err != nil || unchanged.IncludeCustomFormatWhenRenaming != seriesCF.IncludeCustomFormatWhenRenaming {
		t.Fatalf("bulk update did not preserve series format: row=%+v err=%v", unchanged, err)
	}
	// Bulk DELETE with movie CF + series CF must NOT delete movie CF, while deleting series CF.
	if rec := h.doRaw(t, http.MethodDelete, "/api/v3/customformat/bulk", customFormatBulkRequest{
		IDs: []int64{seriesCF.ID, movieCF.ID},
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("DELETE /customformat/bulk status=%d, want 200", rec.Code)
	}
	if _, err := h.st.ReadQueries().GetCustomFormat(ctx, movieCF.ID); err != nil {
		t.Fatalf("movie CF was deleted via Sonarr bulk delete: %v", err)
	}
	if _, err := h.st.ReadQueries().GetCustomFormat(ctx, seriesCF.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("series CF should have been deleted via Sonarr bulk delete, got err=%v (want sql.ErrNoRows)", err)
	}

	// Quality Profile GET/PUT/DELETE must return 404 for movie QP.
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/qualityprofile/%d", movieQP.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET movie QP status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/qualityprofile/%d", movieQP.ID), map[string]any{
		"id":   movieQP.ID,
		"name": "HackedQP",
	}, true); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT movie QP status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/qualityprofile/%d", movieQP.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE movie QP status=%d, want 404", rec.Code)
	}
	if _, err := h.st.ReadQueries().GetQualityProfile(ctx, movieQP.ID); err != nil {
		t.Fatalf("movie QP was deleted via Sonarr API: %v", err)
	}

	// Root Folder GET/DELETE must return 404 for movie root folder (finding #11).
	if rec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/rootfolder/%d", movieRF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("GET movie rootfolder status=%d, want 404", rec.Code)
	}
	if rec := h.doRaw(t, http.MethodDelete, fmt.Sprintf("/api/v3/rootfolder/%d", movieRF.ID), nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE movie rootfolder status=%d, want 404", rec.Code)
	}
	if _, err := h.st.ReadQueries().GetRootFolder(ctx, movieRF.ID); err != nil {
		t.Fatalf("movie rootfolder was deleted via Sonarr API: %v", err)
	}
}

func TestCustomFormatSourceSpecUsesSonarrNumericSourceIDs(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")

	// Check /api/v3/customformat/schema has Sonarr source IDs 0..7.
	schemaRec := h.doRaw(t, http.MethodGet, "/api/v3/customformat/schema", nil, true)
	if schemaRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/customformat/schema status=%d", schemaRec.Code)
	}
	var schemas []CustomFormatSpecificationSchema
	if err := json.Unmarshal(schemaRec.Body.Bytes(), &schemas); err != nil {
		t.Fatalf("decode schemas: %v", err)
	}
	var srcSchema *CustomFormatSpecificationSchema
	for i := range schemas {
		if schemas[i].Implementation == string(domain.CustomFormatSpecSource) {
			srcSchema = &schemas[i]
			break
		}
	}
	if srcSchema == nil || len(srcSchema.Fields) == 0 {
		t.Fatalf("SourceSpecification schema not found")
	}
	defaultSrc, ok := srcSchema.Fields[0].Value.(float64)
	if !ok || defaultSrc != 6 {
		t.Fatalf("expected default Bluray source value=6 (Sonarr ID), got %v (%T)", srcSchema.Fields[0].Value, srcSchema.Fields[0].Value)
	}
	wantOptions := []SelectOptionResource{
		{Value: float64(0), Name: "Unknown", Order: 0},
		{Value: float64(1), Name: "Television", Order: 1},
		{Value: float64(2), Name: "TelevisionRaw", Order: 2},
		{Value: float64(3), Name: "Web", Order: 3},
		{Value: float64(4), Name: "WebRip", Order: 4},
		{Value: float64(5), Name: "DVD", Order: 5},
		{Value: float64(6), Name: "Bluray", Order: 6},
		{Value: float64(7), Name: "BlurayRaw", Order: 7},
	}
	if !reflect.DeepEqual(srcSchema.Fields[0].SelectOptions, wantOptions) {
		t.Fatalf("SourceSpecification SelectOptions = %#v, want %#v", srcSchema.Fields[0].SelectOptions, wantOptions)
	}

	// Round-trip POST/GET with Sonarr numeric IDs: 1=Television, 2=TelevisionRaw, 3=Web, 4=WebRip, 5=DVD, 6=Bluray, 7=BlurayRaw
	cases := []struct {
		id         int
		wantSource domain.QualitySource
		wantOutID  int
	}{
		{id: 1, wantSource: domain.QualitySourceTV, wantOutID: 1},
		{id: 2, wantSource: domain.QualitySourceTVRaw, wantOutID: 2},
		{id: 3, wantSource: domain.QualitySourceWEBDL, wantOutID: 3},
		{id: 4, wantSource: domain.QualitySourceWEBRip, wantOutID: 4},
		{id: 5, wantSource: domain.QualitySourceDVD, wantOutID: 5},
		{id: 6, wantSource: domain.QualitySourceBluray, wantOutID: 6},
		{id: 7, wantSource: domain.QualitySourceBlurayRaw, wantOutID: 7},
	}

	var storedSpecs = make(map[int]domain.SourceSpecification)
	for _, tc := range cases {
		rec := h.doRaw(t, http.MethodPost, "/api/v3/customformat", map[string]any{
			"name": fmt.Sprintf("SrcCF-%d", tc.id),
			"specifications": []map[string]any{{
				"name":           "Source",
				"implementation": "SourceSpecification",
				"fields":         []map[string]any{{"name": "value", "value": tc.id}},
			}},
		}, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST CF source id=%d status=%d body=%s", tc.id, rec.Code, rec.Body.String())
		}
		var created CustomFormatResource
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatalf("decode CF: %v", err)
		}
		rawVal, ok := created.Specifications[0].Fields[0].Value.(float64)
		if !ok {
			t.Fatalf("source id=%d returned non-numeric value %T (%v)", tc.id, created.Specifications[0].Fields[0].Value, created.Specifications[0].Fields[0].Value)
		}
		if rawVal != float64(tc.wantOutID) {
			t.Fatalf("source id=%d returned value=%v, want %d", tc.id, rawVal, tc.wantOutID)
		}
		// Verify stored domain spec has the exact expected QualitySource.
		row, err := h.st.ReadQueries().GetCustomFormat(context.Background(), created.ID)
		if err != nil {
			t.Fatalf("GetCustomFormat: %v", err)
		}
		cf, err := customFormatFromSQLC(row)
		if err != nil {
			t.Fatalf("customFormatFromSQLC: %v", err)
		}
		spec, ok := cf.Specifications[0].Spec.(domain.SourceSpecification)
		if !ok {
			t.Fatalf("expected SourceSpecification, got %T", cf.Specifications[0].Spec)
		}
		if spec.Source != tc.wantSource {
			t.Fatalf("source id=%d stored domain source=%q, want %q", tc.id, spec.Source, tc.wantSource)
		}
		storedSpecs[tc.id] = spec
	}

	// Verify string aliases televisionRaw / blurayRaw round-trip to 2 and 7.
	for _, tc := range []struct {
		rawName string
		wantID  int
	}{
		{rawName: "televisionRaw", wantID: 2},
		{rawName: "blurayRaw", wantID: 7},
	} {
		rec := h.doRaw(t, http.MethodPost, "/api/v3/customformat", map[string]any{
			"name": "Str-" + tc.rawName,
			"specifications": []map[string]any{{
				"name":           "Source",
				"implementation": "SourceSpecification",
				"fields":         []map[string]any{{"name": "value", "value": tc.rawName}},
			}},
		}, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST CF source %q status=%d body=%s", tc.rawName, rec.Code, rec.Body.String())
		}
		var created CustomFormatResource
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatalf("decode CF: %v", err)
		}
		rawVal, ok := created.Specifications[0].Fields[0].Value.(float64)
		if !ok || rawVal != float64(tc.wantID) {
			t.Fatalf("string source %q returned value=%v (%T), want %d", tc.rawName, created.Specifications[0].Fields[0].Value, created.Specifications[0].Fields[0].Value, tc.wantID)
		}
	}

	// Verify evaluator distinguishes raw vs non-raw TV and Blu-ray releases.
	eval := customformat.NewEvaluator()
	hdtvIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityHDTV1080p}}
	rawHDIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityRAWHD}}
	blurayIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityBluray1080p}}
	remuxIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityRemux1080p}}
	brdiskIn := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityBRDISK}}

	evalChecks := []struct {
		name  string
		spec  domain.SourceSpecification
		input customformat.Input
		want  bool
	}{
		{"Television matches HDTV", storedSpecs[1], hdtvIn, true},
		{"Television does not match RawHD", storedSpecs[1], rawHDIn, false},
		{"TelevisionRaw matches RawHD", storedSpecs[2], rawHDIn, true},
		{"TelevisionRaw does not match HDTV", storedSpecs[2], hdtvIn, false},
		{"Bluray matches Bluray", storedSpecs[6], blurayIn, true},
		{"Bluray does not match Remux", storedSpecs[6], remuxIn, false},
		{"Bluray does not match BRDisk", storedSpecs[6], brdiskIn, false},
		{"BlurayRaw matches Remux", storedSpecs[7], remuxIn, true},
		{"BlurayRaw matches BRDisk", storedSpecs[7], brdiskIn, true},
		{"BlurayRaw does not match Bluray", storedSpecs[7], blurayIn, false},
	}
	for _, ec := range evalChecks {
		got, err := eval.EvaluateSpec(ec.spec, ec.input)
		if err != nil {
			t.Fatalf("%s: EvaluateSpec error: %v", ec.name, err)
		}
		if got != ec.want {
			t.Fatalf("%s: EvaluateSpec() = %v, want %v", ec.name, got, ec.want)
		}
	}

	// Radarr-only numeric IDs and movie-only source names must be rejected in Sonarr.
	for _, badVal := range []any{9, "cam", "telesync", "telecine", "workprint"} {
		badRec := h.doRaw(t, http.MethodPost, "/api/v3/customformat", map[string]any{
			"name": fmt.Sprintf("BadRadarrSrc-%v", badVal),
			"specifications": []map[string]any{{
				"name":           "Source",
				"implementation": "SourceSpecification",
				"fields":         []map[string]any{{"name": "value", "value": badVal}},
			}},
		}, true)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for non-Sonarr source %v, got %d (%s)", badVal, badRec.Code, badRec.Body.String())
		}
	}
}

func TestSonarrCustomFormatSourceRoundTripAndEvaluation(t *testing.T) {
	t.Parallel()

	h := newSonarrTestHarness(t, "")
	ctx := context.Background()

	cases := []struct {
		name           string
		inputValue     any
		wantSonarrID   int
		wantSource     domain.QualitySource
		distinguishRaw bool
		matchQuality   domain.Quality
		rejectQuality  domain.Quality
	}{
		{
			name:           "CF-TV-ID1",
			inputValue:     1,
			wantSonarrID:   1,
			wantSource:     domain.QualitySourceTV,
			distinguishRaw: true,
			matchQuality:   domain.QualityHDTV1080p,
			rejectQuality:  domain.QualityRAWHD,
		},
		{
			name:           "CF-TVRaw-ID2",
			inputValue:     2,
			wantSonarrID:   2,
			wantSource:     domain.QualitySourceTVRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityRAWHD,
			rejectQuality:  domain.QualityHDTV1080p,
		},
		{
			name:           "CF-Bluray-ID6",
			inputValue:     6,
			wantSonarrID:   6,
			wantSource:     domain.QualitySourceBluray,
			distinguishRaw: true,
			matchQuality:   domain.QualityBluray1080p,
			rejectQuality:  domain.QualityBRDISK,
		},
		{
			name:           "CF-BlurayRaw-ID7",
			inputValue:     7,
			wantSonarrID:   7,
			wantSource:     domain.QualitySourceBlurayRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityBRDISK,
			rejectQuality:  domain.QualityBluray1080p,
		},
		{
			name:           "CF-TVRaw-Alias-TelevisionRaw",
			inputValue:     "televisionraw",
			wantSonarrID:   2,
			wantSource:     domain.QualitySourceTVRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityRAWHD,
			rejectQuality:  domain.QualityHDTV1080p,
		},
		{
			name:           "CF-TVRaw-Alias-TVRaw",
			inputValue:     "tvraw",
			wantSonarrID:   2,
			wantSource:     domain.QualitySourceTVRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityRAWHD,
			rejectQuality:  domain.QualityHDTV1080p,
		},
		{
			name:           "CF-BlurayRaw-Alias",
			inputValue:     "blurayraw",
			wantSonarrID:   7,
			wantSource:     domain.QualitySourceBlurayRaw,
			distinguishRaw: false,
			matchQuality:   domain.QualityBRDISK,
			rejectQuality:  domain.QualityBluray1080p,
		},
	}

	eval := customformat.NewEvaluator()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"name":                            tc.name,
				"includeCustomFormatWhenRenaming": false,
				"specifications": []map[string]any{
					{
						"name":           "Source",
						"implementation": "SourceSpecification",
						"negate":         false,
						"required":       true,
						"fields": []map[string]any{
							{"name": "value", "value": tc.inputValue},
						},
					},
				},
			}
			createRec := h.doRaw(t, http.MethodPost, "/api/v3/customformat", payload, true)
			if createRec.Code != http.StatusCreated {
				t.Fatalf("POST /api/v3/customformat status=%d body=%s", createRec.Code, createRec.Body.String())
			}
			var created CustomFormatResource
			if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
				t.Fatalf("decode created CF: %v", err)
			}

			// GET and PUT round-trip must preserve the exact Sonarr integer source ID.
			getRec := h.doRaw(t, http.MethodGet, fmt.Sprintf("/api/v3/customformat/%d", created.ID), nil, true)
			if getRec.Code != http.StatusOK {
				t.Fatalf("GET /api/v3/customformat/%d status=%d body=%s", created.ID, getRec.Code, getRec.Body.String())
			}
			var fetched CustomFormatResource
			if err := json.Unmarshal(getRec.Body.Bytes(), &fetched); err != nil {
				t.Fatalf("decode fetched CF: %v", err)
			}
			if len(fetched.Specifications) != 1 || len(fetched.Specifications[0].Fields) != 1 {
				t.Fatalf("unexpected specifications in GET response: %+v", fetched.Specifications)
			}
			if got := fetched.Specifications[0].Fields[0].Value; got != float64(tc.wantSonarrID) {
				t.Fatalf("GET source value = %v (%T), want numeric ID %d", got, got, tc.wantSonarrID)
			}

			// Overwrite the stored source with a distinct sentinel before PUT so a no-op PUT cannot pass.
			sentinelSpecs, err := json.Marshal([]domain.CustomFormatSpecification{{
				Spec: domain.SourceSpecification{
					Name:     "Source",
					Negate:   false,
					Required: true,
					Source:   domain.QualitySourceDVD,
				},
			}})
			if err != nil {
				t.Fatalf("marshal sentinel specs: %v", err)
			}
			if _, err := h.st.WriteQueries().UpdateCustomFormat(ctx, sqlc.UpdateCustomFormatParams{
				ID:                              created.ID,
				Name:                            tc.name,
				IncludeCustomFormatWhenRenaming: 0,
				SpecificationsJson:              string(sentinelSpecs),
			}); err != nil {
				t.Fatalf("seed sentinel source: %v", err)
			}

			putRec := h.doRaw(t, http.MethodPut, fmt.Sprintf("/api/v3/customformat/%d", created.ID), fetched, true)
			if putRec.Code != http.StatusAccepted {
				t.Fatalf("PUT /api/v3/customformat/%d status=%d body=%s", created.ID, putRec.Code, putRec.Body.String())
			}
			var updated CustomFormatResource
			if err := json.Unmarshal(putRec.Body.Bytes(), &updated); err != nil {
				t.Fatalf("decode PUT CF response: %v", err)
			}
			if len(updated.Specifications) != 1 || len(updated.Specifications[0].Fields) != 1 {
				t.Fatalf("unexpected specifications in PUT response: %+v", updated.Specifications)
			}
			if got := updated.Specifications[0].Fields[0].Value; got != float64(tc.wantSonarrID) {
				t.Fatalf("PUT response source value = %v (%T), want numeric ID %d", got, got, tc.wantSonarrID)
			}

			// Verify persisted specification and runtime evaluation.
			row, err := h.st.ReadQueries().GetCustomFormat(ctx, created.ID)
			if err != nil {
				t.Fatalf("GetCustomFormat: %v", err)
			}
			var specs []domain.CustomFormatSpecification
			if err := json.Unmarshal([]byte(row.SpecificationsJson), &specs); err != nil {
				t.Fatalf("unmarshal specifications: %v", err)
			}
			if len(specs) != 1 {
				t.Fatalf("expected 1 spec, got %d", len(specs))
			}
			ss, ok := specs[0].Spec.(domain.SourceSpecification)
			if !ok {
				t.Fatalf("expected SourceSpecification, got %T", specs[0].Spec)
			}
			if ss.Source != tc.wantSource || ss.DistinguishRaw != tc.distinguishRaw {
				t.Fatalf("stored spec = {Source:%q DistinguishRaw:%v}, want {Source:%q DistinguishRaw:%v}",
					ss.Source, ss.DistinguishRaw, tc.wantSource, tc.distinguishRaw)
			}

			cf := domain.CustomFormat{
				ID:             row.ID,
				Name:           row.Name,
				Specifications: []domain.CustomFormatSpecification{{Spec: ss}},
			}
			matched, err := eval.Calculate([]domain.CustomFormat{cf}, customformat.Input{
				Quality: domain.QualityModel{Quality: tc.matchQuality},
			})
			if err != nil {
				t.Fatalf("Calculate match: %v", err)
			}
			if len(matched) != 1 {
				t.Fatalf("expected %s to match quality %s, got %+v", tc.name, tc.matchQuality.Name, matched)
			}
			rejected, err := eval.Calculate([]domain.CustomFormat{cf}, customformat.Input{
				Quality: domain.QualityModel{Quality: tc.rejectQuality},
			})
			if err != nil {
				t.Fatalf("Calculate reject: %v", err)
			}
			if len(rejected) != 0 {
				t.Fatalf("expected %s NOT to match quality %s, got %+v", tc.name, tc.rejectQuality.Name, rejected)
			}
		})
	}
}
