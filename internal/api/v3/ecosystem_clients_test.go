package v3

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func seedEcosystemBaseConfig(t *testing.T, h *apiTestHarness) (RootFolderResource, QualityProfileResource, TagResource) {
	t.Helper()

	rfRec := h.doAndValidate(t, http.MethodPost, "/api/v3/rootfolder", RootFolderResource{
		Path: h.rootDir,
	}, http.StatusCreated, "POST /api/v3/rootfolder")
	rf := decodeBody[RootFolderResource](t, rfRec)

	qpSchemaRec := h.doAndValidate(t, http.MethodGet, "/api/v3/qualityprofile/schema", nil, http.StatusOK, "GET /api/v3/qualityprofile/schema")
	qpSchema := decodeBody[QualityProfileResource](t, qpSchemaRec)
	for i := range qpSchema.Items {
		if qpSchema.Items[i].Quality != nil &&
			(qpSchema.Items[i].Quality.ID == domain.QualityBluray1080p.ID ||
				qpSchema.Items[i].Quality.ID == domain.QualityBluray2160p.ID) {
			qpSchema.Items[i].Allowed = true
		}
	}
	qpSchema.Name = "HD-1080p"
	qpSchema.UpgradeAllowed = true
	qpSchema.Cutoff = domain.QualityBluray1080p.ID
	qpSchema.Language = languageToDTO(domain.LanguageEnglish)

	qpRec := h.doAndValidate(t, http.MethodPost, "/api/v3/qualityprofile", qpSchema, http.StatusCreated, "POST /api/v3/qualityprofile")
	qp := decodeBody[QualityProfileResource](t, qpRec)

	tagRec := h.doAndValidate(t, http.MethodPost, "/api/v3/tag", TagResource{
		Label: "overseerr",
	}, http.StatusCreated, "POST /api/v3/tag")
	tag := decodeBody[TagResource](t, tagRec)

	return rf, qp, tag
}

func TestEcosystemHandshake_OverseerrJellyseerr(t *testing.T) {
	h := newAPITestHarness(t)
	rf, qp, tag := seedEcosystemBaseConfig(t, h)

	// 1. GET /api/v3/system/status
	statusRec := h.doAndValidate(t, http.MethodGet, "/api/v3/system/status", nil, http.StatusOK, "GET /api/v3/system/status")
	status := decodeBody[SystemResource](t, statusRec)
	if status.AppName != "Radarr" || status.Version == "" {
		t.Fatalf("unexpected system/status for Overseerr: %+v", status)
	}
	if gotVer := statusRec.Header().Get("X-Application-Version"); gotVer != status.Version {
		t.Fatalf("X-Application-Version header = %q, want %q", gotVer, status.Version)
	}

	// 2. GET /api/v3/qualityprofile, /api/v3/rootfolder, /api/v3/tag
	qpListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/qualityprofile", nil, http.StatusOK, "GET /api/v3/qualityprofile")
	qps := decodeBody[[]QualityProfileResource](t, qpListRec)
	if len(qps) == 0 || qps[0].ID != qp.ID {
		t.Fatalf("expected seeded quality profile %d, got %+v", qp.ID, qps)
	}

	rfListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/rootfolder", nil, http.StatusOK, "GET /api/v3/rootfolder")
	rfs := decodeBody[[]RootFolderResource](t, rfListRec)
	if len(rfs) == 0 || rfs[0].Path != rf.Path {
		t.Fatalf("expected seeded root folder %q, got %+v", rf.Path, rfs)
	}

	tagListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/tag", nil, http.StatusOK, "GET /api/v3/tag")
	tags := decodeBody[[]TagResource](t, tagListRec)
	if len(tags) == 0 || tags[0].ID != tag.ID {
		t.Fatalf("expected seeded tag %d, got %+v", tag.ID, tags)
	}

	// 3. GET /api/v3/movie/lookup?term=tmdb:27205
	lookupRec := h.doAndValidate(t, http.MethodGet, "/api/v3/movie/lookup?term=tmdb:27205", nil, http.StatusOK, "GET /api/v3/movie/lookup")
	lookups := decodeBody[[]MovieResource](t, lookupRec)
	if len(lookups) != 1 || lookups[0].TMDBID != 27205 || lookups[0].Title != "Inception" {
		t.Fatalf("unexpected movie/lookup?term=tmdb:27205 result: %+v", lookups)
	}

	// 4. POST /api/v3/movie (with addOptions: {searchForMovie: true})
	addReq := map[string]any{
		"title":               lookups[0].Title,
		"tmdbId":              27205,
		"year":                lookups[0].Year,
		"titleSlug":           lookups[0].TitleSlug,
		"qualityProfileId":    qp.ID,
		"rootFolderPath":      rf.Path,
		"monitored":           true,
		"minimumAvailability": "released",
		"tags":                []int64{tag.ID},
		"addOptions": map[string]any{
			"searchForMovie": true,
		},
	}
	addRec := h.doAndValidate(t, http.MethodPost, "/api/v3/movie", addReq, http.StatusCreated, "POST /api/v3/movie")
	created := decodeBody[MovieResource](t, addRec)
	if created.ID <= 0 || created.TMDBID != 27205 || !created.Monitored || created.QualityProfileID != qp.ID {
		t.Fatalf("unexpected created movie: %+v", created)
	}
	if len(created.Tags) != 1 || created.Tags[0] != tag.ID {
		t.Fatalf("expected created movie tags [%d], got %+v", tag.ID, created.Tags)
	}

	// Verify addOptions.searchForMovie enqueued MoviesSearch.
	cmdsRec := h.doAndValidate(t, http.MethodGet, "/api/v3/command", nil, http.StatusOK, "GET /api/v3/command")
	cmds := decodeBody[[]CommandResource](t, cmdsRec)
	foundAutoSearch := false
	for _, c := range cmds {
		if c.Name == "MoviesSearch" {
			foundAutoSearch = true
			break
		}
	}
	if !foundAutoSearch {
		t.Fatalf("expected addOptions.searchForMovie=true to enqueue MoviesSearch command, got %+v", cmds)
	}

	// 5. GET /api/v3/movie?tmdbId=27205
	byTMDBRec := h.doAndValidate(t, http.MethodGet, "/api/v3/movie?tmdbId=27205", nil, http.StatusOK, "GET /api/v3/movie")
	byTMDB := decodeBody[[]MovieResource](t, byTMDBRec)
	if len(byTMDB) != 1 || byTMDB[0].ID != created.ID || byTMDB[0].TMDBID != 27205 {
		t.Fatalf("GET /api/v3/movie?tmdbId=27205 = %+v, want movie ID %d", byTMDB, created.ID)
	}

	// 6. GET /api/v3/queue & GET /api/v3/queue/details
	qRec := h.doAndValidate(t, http.MethodGet, "/api/v3/queue?page=1&pageSize=20&includeUnknownMovieItems=false&includeMovie=true", nil, http.StatusOK, "GET /api/v3/queue")
	qPage := decodeBody[PagingResource[QueueResource]](t, qRec)
	if qPage.Records == nil {
		t.Fatalf("expected non-nil records slice in /api/v3/queue")
	}

	qdRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/queue/details?movieId=%d&includeMovie=true", created.ID), nil, http.StatusOK, "GET /api/v3/queue/details")
	qdItems := decodeBody[[]QueueResource](t, qdRec)
	if qdItems == nil {
		t.Fatalf("expected non-nil array in /api/v3/queue/details")
	}

	// 7. POST /api/v3/command ({"name":"MoviesSearch","movieIds":[...]})
	cmdRec := h.doAndValidate(t, http.MethodPost, "/api/v3/command", map[string]any{
		"name":     "MoviesSearch",
		"movieIds": []int64{created.ID},
	}, http.StatusCreated, "POST /api/v3/command")
	cmd := decodeBody[CommandResource](t, cmdRec)
	if cmd.ID <= 0 || cmd.Name != "MoviesSearch" {
		t.Fatalf("unexpected command response: %+v", cmd)
	}
}

func TestEcosystemHandshake_Bazarr(t *testing.T) {
	h := newAPITestHarness(t)
	rf, qp, tag := seedEcosystemBaseConfig(t, h)

	// Add movie Inception (tmdb:27205) and import a movie file so Bazarr sees hasFile, movieFile, and history.
	addRec := h.doAndValidate(t, http.MethodPost, "/api/v3/movie", map[string]any{
		"tmdbId":              27205,
		"qualityProfileId":    qp.ID,
		"rootFolderPath":      rf.Path,
		"monitored":           true,
		"minimumAvailability": "released",
		"tags":                []int64{tag.ID},
	}, http.StatusCreated, "POST /api/v3/movie")
	movie := decodeBody[MovieResource](t, addRec)

	srcDir := filepath.Join(h.downloadsDir, "Inception.2010.1080p.BluRay.x264-GROUP")
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatalf("mkdir srcDir: %v", err)
	}
	srcFile := filepath.Join(srcDir, "Inception.2010.1080p.BluRay.x264-GROUP.mkv")
	if err := os.WriteFile(srcFile, make([]byte, 4096), 0o640); err != nil {
		t.Fatalf("write srcFile: %v", err)
	}
	past := h.now.Add(-5 * time.Minute)
	_ = os.Chtimes(srcFile, past, past)

	miGetRec := h.doAndValidate(t, http.MethodGet, "/api/v3/manualimport?folder="+srcDir, nil, http.StatusOK, "GET /api/v3/manualimport")
	miItems := decodeBody[[]ManualImportResource](t, miGetRec)
	if len(miItems) != 1 {
		t.Fatalf("expected 1 manualimport candidate, got %d", len(miItems))
	}
	miPostRec := h.doAndValidate(t, http.MethodPost, "/api/v3/manualimport", []ManualImportReprocessResource{{
		ID:      miItems[0].ID,
		Path:    srcFile,
		MovieID: movie.ID,
		Quality: miItems[0].Quality,
	}}, http.StatusOK, "POST /api/v3/manualimport")
	miRes := decodeBody[[]ManualImportReprocessResource](t, miPostRec)
	if len(miRes) != 1 || len(miRes[0].Rejections) != 0 {
		t.Fatalf("expected clean manual import, got %+v", miRes)
	}

	// 1. GET /api/v3/system/status
	statusRec := h.doAndValidate(t, http.MethodGet, "/api/v3/system/status", nil, http.StatusOK, "GET /api/v3/system/status")
	status := decodeBody[SystemResource](t, statusRec)
	if status.AppName != "Radarr" || status.Version == "" {
		t.Fatalf("unexpected system/status for Bazarr: %+v", status)
	}

	// 2. GET /api/v3/movie
	moviesRec := h.doAndValidate(t, http.MethodGet, "/api/v3/movie", nil, http.StatusOK, "GET /api/v3/movie")
	movies := decodeBody[[]MovieResource](t, moviesRec)
	if len(movies) != 1 || movies[0].ID != movie.ID || !movies[0].HasFile || movies[0].MovieFileID <= 0 || movies[0].MovieFile == nil {
		t.Fatalf("expected 1 movie with hydrated movieFile in GET /api/v3/movie, got %+v", movies)
	}

	// 3. GET /api/v3/movie/{id}
	movieOneRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/movie/%d", movie.ID), nil, http.StatusOK, "GET /api/v3/movie/{id}")
	movieOne := decodeBody[MovieResource](t, movieOneRec)
	if movieOne.ID != movie.ID || !movieOne.HasFile || movieOne.MovieFile == nil {
		t.Fatalf("unexpected GET /api/v3/movie/{id} response: %+v", movieOne)
	}

	// 4. GET /api/v3/moviefile?movieId=...
	mfRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/moviefile?movieId=%d", movie.ID), nil, http.StatusOK, "GET /api/v3/moviefile")
	mfs := decodeBody[[]MovieFileResource](t, mfRec)
	if len(mfs) != 1 || mfs[0].MovieID != movie.ID || mfs[0].MediaInfo == nil || len(mfs[0].Languages) == 0 {
		t.Fatalf("unexpected GET /api/v3/moviefile?movieId=%d response: %+v", movie.ID, mfs)
	}

	// 5. GET /api/v3/language
	langRec := h.doAndValidate(t, http.MethodGet, "/api/v3/language", nil, http.StatusOK, "GET /api/v3/language")
	langs := decodeBody[[]LanguageDTO](t, langRec)
	if len(langs) == 0 {
		t.Fatalf("expected non-empty language list")
	}

	// 6. GET /api/v3/qualityprofile
	qpListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/qualityprofile", nil, http.StatusOK, "GET /api/v3/qualityprofile")
	qps := decodeBody[[]QualityProfileResource](t, qpListRec)
	if len(qps) == 0 || qps[0].ID != qp.ID {
		t.Fatalf("expected quality profile %d, got %+v", qp.ID, qps)
	}

	// 7. GET /api/v3/tag
	tagListRec := h.doAndValidate(t, http.MethodGet, "/api/v3/tag", nil, http.StatusOK, "GET /api/v3/tag")
	tags := decodeBody[[]TagResource](t, tagListRec)
	if len(tags) == 0 || tags[0].ID != tag.ID {
		t.Fatalf("expected tag %d, got %+v", tag.ID, tags)
	}

	// 8. GET /api/v3/history/movie?movieId=...
	histRec := h.doAndValidate(t, http.MethodGet, fmt.Sprintf("/api/v3/history/movie?movieId=%d", movie.ID), nil, http.StatusOK, "GET /api/v3/history/movie")
	hist := decodeBody[[]HistoryResource](t, histRec)
	if len(hist) == 0 || hist[0].MovieID != movie.ID {
		t.Fatalf("expected >= 1 movie history event for movie %d, got %+v", movie.ID, hist)
	}
}
