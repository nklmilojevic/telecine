package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
)

// TestEcosystemClientsContracts boots the real unified Telecine server (main port + dedicated Sonarr port)
// and replays the real HTTP API workflows used by Overseerr/Jellyseerr, Bazarr, Recyclarr,
// Homepage/LunaSea/NZB360, and Prowlarr Torznab callers to catch real-world integration regressions.
func TestEcosystemClientsContracts(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "config")
	moviesRoot := filepath.Join(tmp, "media", "movies")
	tvRoot := filepath.Join(tmp, "media", "tv")
	for _, d := range []string{dataDir, moviesRoot, tvRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Local mock TMDB metadata server.
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/search/movie"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1,
				"results": []map[string]any{
					{
						"id":                693134,
						"title":             "Dune: Part Two",
						"original_title":    "Dune: Part Two",
						"overview":          "Paul Atreides unites with Chani and the Fremen.",
						"release_date":      "2024-02-27",
						"original_language": "en",
						"popularity":        120.5,
						"vote_average":      8.3,
						"vote_count":        5000,
					},
				},
				"total_pages":   1,
				"total_results": 1,
			})
		case strings.HasSuffix(r.URL.Path, "/movie/693134"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                693134,
				"imdb_id":           "tt15239678",
				"title":             "Dune: Part Two",
				"original_title":    "Dune: Part Two",
				"overview":          "Paul Atreides unites with Chani and the Fremen.",
				"release_date":      "2024-02-27",
				"runtime":           166,
				"status":            "Released",
				"original_language": "en",
				"genres":            []map[string]any{{"id": 878, "name": "Science Fiction"}},
				"popularity":        120.5,
				"vote_average":      8.3,
				"vote_count":        5000,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	// Local mock SkyHook TV metadata server.
	skyhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		showPayload := map[string]any{
			"tvdbId":     371980,
			"title":      "Severance",
			"slug":       "severance",
			"imdbId":     "tt11280740",
			"overview":   "Mark leads a team of office workers whose memories have been surgically divided.",
			"firstAired": "2022-02-18",
			"status":     "Continuing",
			"runtime":    50,
			"network":    "Apple TV+",
			"genres":     []string{"Drama", "Sci-Fi"},
			"seasons":    []map[string]any{{"seasonNumber": 1}},
			"episodes": []map[string]any{
				{
					"tvdbId":        8523911,
					"seasonNumber":  1,
					"episodeNumber": 1,
					"title":         "Good News About Hell",
					"airDate":       "2022-02-18",
					"airDateUtc":    "2022-02-18T05:00:00Z",
				},
				{
					"tvdbId":        8523912,
					"seasonNumber":  1,
					"episodeNumber": 2,
					"title":         "Half Loop",
					"airDate":       "2022-02-18",
					"airDateUtc":    "2022-02-18T05:00:00Z",
				},
			},
		}
		switch {
		case strings.Contains(r.URL.Path, "/search/en/"):
			_ = json.NewEncoder(w).Encode([]map[string]any{showPayload})
		case strings.Contains(r.URL.Path, "/shows/en/371980"):
			_ = json.NewEncoder(w).Encode(showPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer skyhookSrv.Close()

	// Local mock Torznab/Newznab upstream indexer for Prowlarr search & proxy verification.
	var idxSrv *httptest.Server
	idxSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch r.URL.Query().Get("t") {
		case "caps":
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><caps><server title="MockIndexer"/><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tvdbid,season,ep"/><movie-search available="yes" supportedParams="q,imdbid,tmdbid"/></searching><categories><category id="2000" name="Movies"/><category id="5000" name="TV"/></categories></caps>`)
		default:
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><title>MockIndexer</title><item><title>Dune.Part.Two.2024.2160p.WEB-DL.DDP5.1.Atmos.DV.H.265-GRP</title><guid>guid-dune-1</guid><pubDate>Thu, 10 Dec 2026 00:00:00 +0000</pubDate><enclosure url="%s/dl/dune.nzb" length="15000000000" type="application/x-nzb"/><newznab:attr name="category" value="2000"/><newznab:attr name="imdb" value="15239678"/><newznab:attr name="tmdbid" value="693134"/></item></channel></rss>`, idxSrv.URL)
		}
	}))
	defer idxSrv.Close()

	mainPort := allocateFreePort(t)
	sonarrPort := allocateFreePort(t)
	opts, err := parseServeOptions([]string{
		"--data-dir", dataDir,
		"--host", "127.0.0.1",
		"--port", fmt.Sprintf("%d", mainPort),
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parseServeOptions: %v", err)
	}

	env := map[string]string{
		"TELECINE_SONARR_PORT":      fmt.Sprintf("%d", sonarrPort),
		"TELECINE_TMDB_API_KEY":     "mock-tmdb-key",
		"TELECINE_TMDB_BASE_URL":    tmdbSrv.URL,
		"TELECINE_SKYHOOK_BASE_URL": skyhookSrv.URL,
		"TELECINE_APPLICATION_URL":  fmt.Sprintf("http://127.0.0.1:%d", mainPort),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logBuf syncBuffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(ctx, opts, &logBuf, func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			_ = err
		case <-time.After(5 * time.Second):
		}
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", mainPort)
	sonarrDirectURL := fmt.Sprintf("http://127.0.0.1:%d", sonarrPort)
	httpClient := &http.Client{Timeout: 5 * time.Second}

	// Wait for both main port and dedicated Sonarr port to be ready.
	for _, target := range []string{baseURL + "/ping", sonarrDirectURL + "/ping"} {
		deadline := time.Now().Add(10 * time.Second)
		ok := false
		for time.Now().Before(deadline) {
			resp, gerr := httpClient.Get(target)
			if gerr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ok = true
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !ok {
			t.Fatalf("server %s did not become ready; logs:\n%s", target, logBuf.String())
		}
	}

	cfg, err := config.Load(filepath.Join(dataDir, "config.yaml"))
	if err != nil {
		t.Fatalf("load generated config: %v", err)
	}
	apiKey := cfg.APIKey

	doJSON := func(t *testing.T, method, rawURL string, body any, wantStatus int, useQueryKey bool) []byte {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, merr := json.Marshal(body)
			if merr != nil {
				t.Fatalf("marshal body: %v", merr)
			}
			rdr = bytes.NewReader(b)
		}
		target := rawURL
		if useQueryKey {
			sep := "?"
			if strings.Contains(target, "?") {
				sep = "&"
			}
			target += sep + "apikey=" + apiKey
		}
		req, rerr := http.NewRequestWithContext(context.Background(), method, target, rdr)
		if rerr != nil {
			t.Fatalf("NewRequest %s %s: %v", method, target, rerr)
		}
		if !useQueryKey {
			req.Header.Set("X-Api-Key", apiKey)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, derr := httpClient.Do(req)
		if derr != nil {
			t.Fatalf("%s %s failed: %v", method, target, derr)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != wantStatus {
			t.Fatalf("%s %s status = %d, want %d; body=%s", method, target, resp.StatusCode, wantStatus, string(raw))
		}
		return raw
	}

	// ------------------------------------------------------------------
	// 1. Auth boundary & Forms cookie across Radarr, Sonarr, Prowlarr
	// ------------------------------------------------------------------
	t.Run("AuthAndFormsCookieIsolation", func(t *testing.T) {
		for _, ep := range []string{
			baseURL + "/api/v3/movie",
			baseURL + "/radarr/api/v3/movie",
			baseURL + "/sonarr/api/v3/series",
			sonarrDirectURL + "/api/v3/series",
			baseURL + "/prowlarr/api/v1/indexer",
		} {
			resp, err := httpClient.Get(ep)
			if err != nil {
				t.Fatalf("unauth GET %s: %v", ep, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauth GET %s = %d, want 401", ep, resp.StatusCode)
			}
		}

		// Setup first-run account + verify session cookie works across all 3 apps, then logout invalidates it.
		jar, _ := cookiejar.New(nil)
		browserClient := &http.Client{Jar: jar, Timeout: 5 * time.Second}
		setupBody := `{"username":"admin","password":"SuperSecretPassword123!"}`
		resp, err := browserClient.Post(baseURL+"/api/v3/auth/setup", "application/json", strings.NewReader(setupBody))
		if err != nil {
			t.Fatalf("auth setup: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			t.Fatalf("auth setup status = %d", resp.StatusCode)
		}

		for _, ep := range []string{
			baseURL + "/api/v3/system/status",
			baseURL + "/radarr/api/v3/system/status",
			baseURL + "/sonarr/api/v3/system/status",
			baseURL + "/prowlarr/api/v1/system/status",
		} {
			r, err := browserClient.Get(ep)
			if err != nil {
				t.Fatalf("cookie GET %s: %v", ep, err)
			}
			_ = r.Body.Close()
			if r.StatusCode != http.StatusOK {
				t.Fatalf("cookie GET %s = %d, want 200", ep, r.StatusCode)
			}
		}

		logoutResp, err := browserClient.Post(baseURL+"/api/v3/auth/logout", "application/json", nil)
		if err != nil {
			t.Fatalf("logout: %v", err)
		}
		_ = logoutResp.Body.Close()
		rAfter, err := browserClient.Get(baseURL + "/api/v3/movie")
		if err != nil {
			t.Fatalf("post-logout GET: %v", err)
		}
		_ = rAfter.Body.Close()
		if rAfter.StatusCode != http.StatusUnauthorized {
			t.Fatalf("post-logout GET /api/v3/movie = %d, want 401", rAfter.StatusCode)
		}
	})

	// ------------------------------------------------------------------
	// 2. Overseerr / Jellyseerr workflow (Radarr + Sonarr + dedicated :8989)
	// ------------------------------------------------------------------
	var movieRootID, tvRootID, profileID int64
	t.Run("OverseerrJellyseerrWorkflow", func(t *testing.T) {
		// Create root folders (movies + TV) and fetch quality profiles.
		rawRF := doJSON(t, http.MethodPost, baseURL+"/api/v3/rootfolder", map[string]any{"path": moviesRoot}, http.StatusCreated, false)
		var rf struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(rawRF, &rf)
		movieRootID = rf.ID

		rawTVRF := doJSON(t, http.MethodPost, baseURL+"/sonarr/api/v3/rootfolder", map[string]any{"path": tvRoot}, http.StatusCreated, false)
		var tvrf struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(rawTVRF, &tvrf)
		tvRootID = tvrf.ID
		if movieRootID == 0 || tvRootID == 0 {
			t.Fatalf("expected non-zero root folder IDs: movie=%d tv=%d", movieRootID, tvRootID)
		}

		rawProfs := doJSON(t, http.MethodGet, baseURL+"/radarr/api/v3/qualityprofile", nil, http.StatusOK, false)
		var profs []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		_ = json.Unmarshal(rawProfs, &profs)
		if len(profs) == 0 {
			t.Fatal("expected seeded default quality profile")
		}
		profileID = profs[0].ID

		// Overseerr creates a requester tag (Radarr enforces [a-z0-9-]).
		rawTag := doJSON(t, http.MethodPost, baseURL+"/api/v3/tag", map[string]any{"label": "1-overseerr"}, http.StatusCreated, false)
		var tag struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(rawTag, &tag)

		// Lookup movie by TMDB ID (Overseerr calls /api/v3/movie/lookup/tmdb?tmdbId=...).
		rawLookup := doJSON(t, http.MethodGet, baseURL+"/api/v3/movie/lookup/tmdb?tmdbId=693134", nil, http.StatusOK, false)
		var lookupMovie map[string]any
		if err := json.Unmarshal(rawLookup, &lookupMovie); err != nil {
			t.Fatalf("decode lookup movie: %v", err)
		}
		if lookupMovie["title"] != "Dune: Part Two" {
			t.Fatalf("lookup title = %v, want Dune: Part Two", lookupMovie["title"])
		}

		// Add movie via POST /api/v3/movie (Overseerr payload shape).
		rawAdded := doJSON(t, http.MethodPost, baseURL+"/api/v3/movie", map[string]any{
			"title":               "Dune: Part Two",
			"tmdbId":              693134,
			"year":                2024,
			"qualityProfileId":    profileID,
			"rootFolderPath":      moviesRoot,
			"monitored":           true,
			"minimumAvailability": "released",
			"tags":                []int64{tag.ID},
			"addOptions":          map[string]any{"searchForMovie": false},
		}, http.StatusCreated, false)
		var addedMovie struct {
			ID     int64   `json:"id"`
			TMDBID int     `json:"tmdbId"`
			Tags   []int64 `json:"tags"`
		}
		_ = json.Unmarshal(rawAdded, &addedMovie)
		if addedMovie.ID == 0 || addedMovie.TMDBID != 693134 || len(addedMovie.Tags) != 1 {
			t.Fatalf("unexpected added movie: %+v", addedMovie)
		}

		// Overseerr checks existence via GET /api/v3/movie?tmdbId=693134 (with ?apikey= query param!).
		rawByTMDB := doJSON(t, http.MethodGet, baseURL+"/api/v3/movie?tmdbId=693134", nil, http.StatusOK, true)
		var byTMDB []map[string]any
		_ = json.Unmarshal(rawByTMDB, &byTMDB)
		if len(byTMDB) != 1 {
			t.Fatalf("GET /api/v3/movie?tmdbId=693134 returned %d movies, want 1", len(byTMDB))
		}

		// Sonarr via dedicated port (:sonarrPort) — Overseerr looks up & adds Severance!
		rawSerLookup := doJSON(t, http.MethodGet, sonarrDirectURL+"/api/v3/series/lookup?term=tvdb:371980", nil, http.StatusOK, false)
		var serLookups []map[string]any
		_ = json.Unmarshal(rawSerLookup, &serLookups)
		if len(serLookups) == 0 || serLookups[0]["title"] != "Severance" {
			t.Fatalf("sonarr series lookup = %s", string(rawSerLookup))
		}

		rawAddedSer := doJSON(t, http.MethodPost, sonarrDirectURL+"/api/v3/series", map[string]any{
			"title":            "Severance",
			"tvdbId":           371980,
			"qualityProfileId": profileID,
			"rootFolderPath":   tvRoot,
			"monitored":        true,
			"seasonFolder":     true,
			"seriesType":       "standard",
			"tags":             []int64{tag.ID},
			"addOptions":       map[string]any{"monitor": "all", "searchForMissingEpisodes": false},
		}, http.StatusCreated, false)
		var addedSer struct {
			ID     int64 `json:"id"`
			TVDBID int   `json:"tvdbId"`
		}
		_ = json.Unmarshal(rawAddedSer, &addedSer)
		if addedSer.ID == 0 || addedSer.TVDBID != 371980 {
			t.Fatalf("unexpected added series: %+v", addedSer)
		}

		// Verify Bazarr-style episode listing & Overseerr episode monitor toggle.
		rawEps := doJSON(t, http.MethodGet, baseURL+fmt.Sprintf("/sonarr/api/v3/episode?seriesId=%d", addedSer.ID), nil, http.StatusOK, false)
		var eps []struct {
			ID        int64 `json:"id"`
			Monitored bool  `json:"monitored"`
		}
		_ = json.Unmarshal(rawEps, &eps)
		if len(eps) != 2 {
			t.Fatalf("expected 2 episodes for Severance, got %d (%s)", len(eps), string(rawEps))
		}
		doJSON(t, http.MethodPut, baseURL+"/sonarr/api/v3/episode/monitor", map[string]any{
			"episodeIds": []int64{eps[0].ID},
			"monitored":  false,
		}, http.StatusAccepted, false)

		// Delete movie with addImportExclusion=true and verify exclusion recorded.
		doJSON(t, http.MethodDelete, fmt.Sprintf("%s/api/v3/movie/%d?deleteFiles=true&addImportExclusion=true", baseURL, addedMovie.ID), nil, http.StatusOK, false)
		rawExcl := doJSON(t, http.MethodGet, baseURL+"/api/v3/exclusions", nil, http.StatusOK, false)
		if !strings.Contains(string(rawExcl), "693134") {
			t.Fatalf("expected tmdbId 693134 in /api/v3/exclusions, got %s", string(rawExcl))
		}
	})

	// ------------------------------------------------------------------
	// 3. Recyclarr workflow (Custom Formats, Quality Profiles, Quality Defs, Naming, MediaMgmt)
	// ------------------------------------------------------------------
	t.Run("RecyclarrSyncWorkflow", func(t *testing.T) {
		rawCF := doJSON(t, http.MethodPost, baseURL+"/api/v3/customformat", map[string]any{
			"name":                            "TRaSH-AMZN",
			"includeCustomFormatWhenRenaming": true,
			"specifications": []map[string]any{
				{
					"name":           "Amazon",
					"implementation": "ReleaseTitleSpecification",
					"negate":         false,
					"required":       true,
					"fields":         []map[string]any{{"name": "value", "value": `\b(amzn|amazon)\b`}},
				},
			},
		}, http.StatusCreated, false)
		var cf struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		_ = json.Unmarshal(rawCF, &cf)
		if cf.ID == 0 || cf.Name != "TRaSH-AMZN" {
			t.Fatalf("unexpected CF response: %s", string(rawCF))
		}

		// Recyclarr reads & updates naming config on both Radarr and Sonarr.
		rawNaming := doJSON(t, http.MethodGet, baseURL+"/api/v3/config/naming", nil, http.StatusOK, false)
		var naming map[string]any
		_ = json.Unmarshal(rawNaming, &naming)
		naming["renameMovies"] = true
		doJSON(t, http.MethodPut, baseURL+"/api/v3/config/naming", naming, http.StatusAccepted, false)

		rawTVNaming := doJSON(t, http.MethodGet, baseURL+"/sonarr/api/v3/config/naming", nil, http.StatusOK, false)
		var tvNaming map[string]any
		_ = json.Unmarshal(rawTVNaming, &tvNaming)
		tvNaming["renameEpisodes"] = true
		doJSON(t, http.MethodPut, baseURL+"/sonarr/api/v3/config/naming", tvNaming, http.StatusAccepted, false)

		// Recyclarr reads & updates MediaManagement on both Radarr and Sonarr.
		rawMM := doJSON(t, http.MethodGet, baseURL+"/api/v3/config/mediamanagement", nil, http.StatusOK, false)
		var mm map[string]any
		_ = json.Unmarshal(rawMM, &mm)
		mm["copyUsingHardlinks"] = true
		doJSON(t, http.MethodPut, baseURL+"/api/v3/config/mediamanagement", mm, http.StatusAccepted, false)

		// Recyclarr reads Quality Definitions and bulk updates sizes.
		rawQD := doJSON(t, http.MethodGet, baseURL+"/api/v3/qualitydefinition", nil, http.StatusOK, false)
		var qds []map[string]any
		_ = json.Unmarshal(rawQD, &qds)
		if len(qds) == 0 {
			t.Fatal("expected quality definitions")
		}
		qds[0]["minSize"] = 1.5
		doJSON(t, http.MethodPut, baseURL+"/api/v3/qualitydefinition/update", qds[:1], http.StatusOK, false)

		// Delete test CF cleanly.
		doJSON(t, http.MethodDelete, fmt.Sprintf("%s/api/v3/customformat/%d", baseURL, cf.ID), nil, http.StatusOK, false)
	})

	// ------------------------------------------------------------------
	// 4. Homepage / LunaSea / NZB360 / Bazarr read endpoints + Prowlarr Torznab proxy
	// ------------------------------------------------------------------
	t.Run("HomepageBazarrAndProwlarrProxy", func(t *testing.T) {
		readEndpoints := []string{
			baseURL + "/api/v3/system/status",
			baseURL + "/api/v3/health",
			baseURL + "/api/v3/diskspace",
			baseURL + "/api/v3/queue/status",
			baseURL + "/api/v3/queue?page=1&pageSize=20&includeMovie=true",
			baseURL + "/api/v3/calendar?start=2026-01-01T00:00:00Z&end=2026-12-31T23:59:59Z",
			baseURL + "/api/v3/wanted/missing?page=1&pageSize=20",
			baseURL + "/api/v3/wanted/cutoff?page=1&pageSize=20",
			baseURL + "/api/v3/history?page=1&pageSize=20",
			baseURL + "/sonarr/api/v3/system/status",
			baseURL + "/sonarr/api/v3/health",
			baseURL + "/sonarr/api/v3/diskspace",
			baseURL + "/sonarr/api/v3/queue/status",
			baseURL + "/sonarr/api/v3/queue?page=1&pageSize=20",
			baseURL + "/sonarr/api/v3/calendar?start=2026-01-01T00:00:00Z&end=2026-12-31T23:59:59Z",
			baseURL + "/sonarr/api/v3/wanted/missing?page=1&pageSize=20",
			baseURL + "/sonarr/api/v3/wanted/cutoff?page=1&pageSize=20",
			baseURL + "/sonarr/api/v3/history?page=1&pageSize=20",
			baseURL + "/prowlarr/api/v1/system/status",
			baseURL + "/prowlarr/api/v1/indexer",
			baseURL + "/prowlarr/api/v1/indexerstats",
		}
		for _, ep := range readEndpoints {
			doJSON(t, http.MethodGet, ep, nil, http.StatusOK, false)
		}

		// Create a Newznab indexer via Prowlarr API and verify /prowlarr/all/api Torznab XML proxy!
		doJSON(t, http.MethodPost, baseURL+"/prowlarr/api/v1/indexer", map[string]any{
			"name":           "MockNewznab",
			"implementation": "Newznab",
			"configContract": "NewznabSettings",
			"protocol":       "usenet",
			"enable":         true,
			"priority":       25,
			"fields": []map[string]any{
				{"name": "baseUrl", "value": idxSrv.URL},
				{"name": "apiPath", "value": "/api"},
				{"name": "apiKey", "value": "mock-key"},
				{"name": "categories", "value": []int{2000, 5000}},
			},
		}, http.StatusCreated, false)

		// Verify Prowlarr XML proxy caps & movie search using ?apikey=... (exact external *arr caller pattern!).
		capsBody := doJSON(t, http.MethodGet, baseURL+"/prowlarr/all/api?t=caps", nil, http.StatusOK, true)
		var capsXML struct {
			XMLName xml.Name `xml:"caps"`
		}
		if err := xml.Unmarshal(capsBody, &capsXML); err != nil {
			t.Fatalf("invalid XML from /prowlarr/all/api?t=caps: %v; body=%s", err, string(capsBody))
		}

		searchBody := doJSON(t, http.MethodGet, baseURL+"/prowlarr/all/api?t=movie&imdbid=15239678", nil, http.StatusOK, true)
		if !strings.Contains(string(searchBody), "Dune.Part.Two.2024.2160p.WEB-DL") {
			t.Fatalf("expected Dune release in /prowlarr/all/api movie search XML, got: %s", string(searchBody))
		}

		// Extended ecosystem probes (Bazarr, Jellyseerr, Maintainerr, Prowlarr search/schema).
		extraReadEndpoints := []string{
			baseURL + "/api/v3/config/host",
			baseURL + "/sonarr/api/v3/config/host",
			baseURL + "/api/v3/language",
			baseURL + "/sonarr/api/v3/languageprofile",
			baseURL + "/api/v3/blocklist?page=1&pageSize=20",
			baseURL + "/sonarr/api/v3/blocklist?page=1&pageSize=20",
			baseURL + "/prowlarr/api/v1/indexer/schema",
			baseURL + "/prowlarr/api/v1/tag",
			baseURL + "/prowlarr/api/v1/indexerproxy",
			baseURL + "/prowlarr/api/v1/search?query=Dune&type=search",
		}
		for _, ep := range extraReadEndpoints {
			doJSON(t, http.MethodGet, ep, nil, http.StatusOK, false)
		}

		// Verify Prowlarr TV Torznab XML proxy too.
		tvSearchBody := doJSON(t, http.MethodGet, baseURL+"/prowlarr/all/api?t=tvsearch&tvdbid=371980&season=1&ep=1", nil, http.StatusOK, true)
		if !strings.Contains(string(tvSearchBody), "<rss") {
			t.Fatalf("expected RSS XML from /prowlarr/all/api?t=tvsearch, got: %s", string(tvSearchBody))
		}
	})

	// ------------------------------------------------------------------
	// 5. Regression checks: root folder scoping, CF backfill, CF regex validation
	// ------------------------------------------------------------------
	t.Run("RootFolderScopingCustomFormatBackfillAndRegexValidation", func(t *testing.T) {
		// Movie root folders must NOT leak TV (media_type='series') root folders, and vice versa.
		var movieRoots []struct {
			Path string `json:"path"`
		}
		rawMovieRoots := doJSON(t, http.MethodGet, baseURL+"/api/v3/rootfolder", nil, http.StatusOK, false)
		if err := json.Unmarshal(rawMovieRoots, &movieRoots); err != nil {
			t.Fatalf("decode movie root folders: %v", err)
		}
		for _, rf := range movieRoots {
			if rf.Path == tvRoot {
				t.Fatalf("GET /api/v3/rootfolder leaked TV root folder %q", tvRoot)
			}
		}

		var tvRoots []struct {
			Path string `json:"path"`
		}
		rawTVRoots := doJSON(t, http.MethodGet, baseURL+"/sonarr/api/v3/rootfolder", nil, http.StatusOK, false)
		if err := json.Unmarshal(rawTVRoots, &tvRoots); err != nil {
			t.Fatalf("decode TV root folders: %v", err)
		}
		for _, rf := range tvRoots {
			if rf.Path == moviesRoot {
				t.Fatalf("GET /sonarr/api/v3/rootfolder leaked movie root folder %q", moviesRoot)
			}
		}

		// Invalid regex in Custom Format must be rejected with 400 Bad Request on both Radarr and Sonarr APIs.
		badCF := map[string]any{
			"name":                            "BadRegexCF",
			"includeCustomFormatWhenRenaming": false,
			"specifications": []map[string]any{
				{
					"name":           "BrokenRegex",
					"implementation": "ReleaseTitleSpecification",
					"negate":         false,
					"required":       true,
					"fields":         []map[string]any{{"name": "value", "value": "[unclosed("}},
				},
			},
		}
		doJSON(t, http.MethodPost, baseURL+"/api/v3/customformat", badCF, http.StatusBadRequest, false)
		doJSON(t, http.MethodPost, baseURL+"/sonarr/api/v3/customformat", badCF, http.StatusBadRequest, false)

		// Creating same-named CFs on Radarr and Sonarr must stay isolated and backfill cleanly per media_type.
		var createdMovieCF, createdTVCF struct {
			ID int64 `json:"id"`
		}
		cfPayload := map[string]any{
			"name":                            "BackfillCheckCF",
			"includeCustomFormatWhenRenaming": false,
			"specifications": []map[string]any{
				{
					"name":           "MatchHDR",
					"implementation": "ReleaseTitleSpecification",
					"negate":         false,
					"required":       true,
					"fields":         []map[string]any{{"name": "value", "value": `\bHDR\b`}},
				},
			},
		}
		rawMovieCF := doJSON(t, http.MethodPost, baseURL+"/api/v3/customformat", cfPayload, http.StatusCreated, false)
		_ = json.Unmarshal(rawMovieCF, &createdMovieCF)
		rawTVCF := doJSON(t, http.MethodPost, baseURL+"/sonarr/api/v3/customformat", cfPayload, http.StatusCreated, false)
		_ = json.Unmarshal(rawTVCF, &createdTVCF)
		if createdMovieCF.ID == 0 || createdTVCF.ID == 0 || createdMovieCF.ID == createdTVCF.ID {
			t.Fatalf("expected distinct movie/tv CF IDs for same name, got movie=%d tv=%d", createdMovieCF.ID, createdTVCF.ID)
		}

		// Discover seeded TV profile ID via Sonarr API.
		var tvProfs []struct {
			ID int64 `json:"id"`
		}
		rawTVProfs := doJSON(t, http.MethodGet, baseURL+"/sonarr/api/v3/qualityprofile", nil, http.StatusOK, false)
		_ = json.Unmarshal(rawTVProfs, &tvProfs)
		if len(tvProfs) == 0 {
			t.Fatal("expected seeded TV quality profile on /sonarr/api/v3/qualityprofile")
		}
		tvProfileID := tvProfs[0].ID

		// Clear format_items_json on both profiles directly in DB to simulate pre-CF profiles.
		db, derr := sql.Open("sqlite", filepath.Join(dataDir, "telecine.db"))
		if derr != nil {
			t.Fatalf("open sqlite db: %v", derr)
		}
		if _, err := db.ExecContext(ctx, `UPDATE quality_profiles SET format_items_json = '[]' WHERE id IN (?, ?)`, profileID, tvProfileID); err != nil {
			_ = db.Close()
			t.Fatalf("reset profile format_items_json: %v", err)
		}
		_ = db.Close()

		checks := []struct {
			ep       string
			wantCFID int64
			forbidID int64
		}{
			{fmt.Sprintf("%s/api/v3/qualityprofile/%d", baseURL, profileID), createdMovieCF.ID, createdTVCF.ID},
			{fmt.Sprintf("%s/sonarr/api/v3/qualityprofile/%d", baseURL, tvProfileID), createdTVCF.ID, createdMovieCF.ID},
		}
		for _, chk := range checks {
			rawProf := doJSON(t, http.MethodGet, chk.ep, nil, http.StatusOK, false)
			var prof struct {
				FormatItems []struct {
					Format int64  `json:"format"`
					Name   string `json:"name"`
					Score  int    `json:"score"`
				} `json:"formatItems"`
			}
			if err := json.Unmarshal(rawProf, &prof); err != nil {
				t.Fatalf("decode %s: %v", chk.ep, err)
			}
			found := false
			for _, fi := range prof.FormatItems {
				if fi.Format == chk.forbidID {
					t.Fatalf("%s leaked cross-media CF id=%d into formatItems", chk.ep, chk.forbidID)
				}
				if fi.Format == chk.wantCFID && fi.Name == "BackfillCheckCF" && fi.Score == 0 {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s did not backfill BackfillCheckCF (id=%d) with score=0: %+v", chk.ep, chk.wantCFID, prof.FormatItems)
			}
		}

		doJSON(t, http.MethodDelete, fmt.Sprintf("%s/api/v3/customformat/%d", baseURL, createdMovieCF.ID), nil, http.StatusOK, false)
		doJSON(t, http.MethodDelete, fmt.Sprintf("%s/sonarr/api/v3/customformat/%d", baseURL, createdTVCF.ID), nil, http.StatusOK, false)
	})
}
