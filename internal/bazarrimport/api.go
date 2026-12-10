package bazarrimport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	maxBazarrAPIResponseBytes int64 = 16 << 20 // 16 MiB per page
	bazarrAPIPageSize               = 500
	maxBazarrAPIPages               = 500 // 250,000 rows max per collection
	maxBazarrAPIRedirects           = 10
)

func extractFromLiveAPI(ctx context.Context, baseURL, apiKey string, includeHistory bool, baseClient *http.Client) (*Snapshot, error) {
	rawBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if rawBase == "" {
		return nil, fmt.Errorf("%w: bazarr URL is required", ErrInvalidInput)
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("%w: bazarr API key is required", ErrInvalidInput)
	}

	parsedBase, err := url.Parse(rawBase)
	if err != nil || (parsedBase.Scheme != "http" && parsedBase.Scheme != "https") || parsedBase.Host == "" {
		return nil, fmt.Errorf("%w: invalid bazarr URL", ErrInvalidInput)
	}
	if parsedBase.RawQuery != "" || parsedBase.ForceQuery || parsedBase.Fragment != "" {
		return nil, fmt.Errorf("%w: bazarr base URL must not include a query string or fragment", ErrInvalidInput)
	}

	client := newSameOriginClient(baseClient, parsedBase)

	snap := &Snapshot{
		Source:             "api:" + sanitizeDisplayURL(parsedBase),
		SkippedProviders:   []SkippedProvider{},
		MaskedSecretFields: []MaskedCredentialProvider{},
		Warnings:           []string{},
	}

	// 1. Settings -> decode JSON strictly and map via applyBazarrYAML.
	settingsRaw, err := bazarrAPIGet(ctx, client, rawBase+"/api/system/settings", apiKey)
	if err != nil {
		return nil, fmt.Errorf("fetch bazarr /api/system/settings: %w", err)
	}
	var generic map[string]any
	if err := json.Unmarshal(settingsRaw, &generic); err != nil {
		return nil, fmt.Errorf("decode bazarr /api/system/settings JSON: %w", err)
	}
	yamlBytes, err := yaml.Marshal(generic)
	if err != nil {
		return nil, fmt.Errorf("convert bazarr settings: %w", err)
	}
	recognized, err := applyBazarrYAML(snap, yamlBytes)
	if err != nil {
		return nil, fmt.Errorf("parse bazarr settings: %w", err)
	}
	if !recognized {
		return nil, fmt.Errorf("bazarr /api/system/settings returned no recognized Bazarr configuration")
	}

	// 2. Language profiles
	profRaw, err := bazarrAPIGet(ctx, client, rawBase+"/api/system/languages/profiles", apiKey)
	if err != nil {
		return nil, fmt.Errorf("fetch bazarr /api/system/languages/profiles: %w", err)
	}
	var rawProfiles []struct {
		ProfileID      int64                  `json:"profileId"`
		Name           string                 `json:"name"`
		Cutoff         *int64                 `json:"cutoff"`
		Items          []rawBazarrProfileItem `json:"items"`
		MustContain    []string               `json:"mustContain"`
		MustNotContain []string               `json:"mustNotContain"`
	}
	if err := json.Unmarshal(profRaw, &rawProfiles); err != nil {
		return nil, fmt.Errorf("decode bazarr /api/system/languages/profiles JSON: %w", err)
	}
	if rawProfiles == nil {
		return nil, fmt.Errorf("decode bazarr /api/system/languages/profiles JSON: null response")
	}
	for _, rp := range rawProfiles {
		itemsBytes, _ := json.Marshal(rp.Items)
		items, cutoffCode2, itemWarnings := parseBazarrProfileItems(rp.Name, string(itemsBytes), rp.Cutoff)
		snap.Warnings = append(snap.Warnings, itemWarnings...)
		if len(items) == 0 {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("Skipped Bazarr language profile %q (no recognized languages)", rp.Name))
			continue
		}
		snap.Profiles = append(snap.Profiles, BazarrProfile{
			BazarrID:       rp.ProfileID,
			Name:           strings.TrimSpace(rp.Name),
			Items:          items,
			CutoffCode2:    cutoffCode2,
			MustContain:    trimNonEmpty(rp.MustContain),
			MustNotContain: trimNonEmpty(rp.MustNotContain),
		})
	}

	// 3. Paginated movie profile assignments
	if err := fetchBazarrMoviesPaginated(ctx, client, rawBase, apiKey, snap); err != nil {
		return nil, err
	}

	// 4. Paginated series profile assignments
	if err := fetchBazarrSeriesPaginated(ctx, client, rawBase, apiKey, snap); err != nil {
		return nil, err
	}

	if includeHistory {
		snap.Warnings = append(snap.Warnings, "Live Bazarr API migration imports settings, providers, language profiles, and movie/series assignments; upload a Bazarr backup ZIP containing bazarr.db to also import full subtitle history and blocklist (config-only backups lack those records).")
	}
	return snap, nil
}

func fetchBazarrMoviesPaginated(ctx context.Context, client *http.Client, baseURL, apiKey string, snap *Snapshot) error {
	start := 0
	var prevRaw []byte
	for pageNum := 0; ; pageNum++ {
		if pageNum >= maxBazarrAPIPages {
			return fmt.Errorf("bazarr /api/movies pagination exceeded %d-page safety limit", maxBazarrAPIPages)
		}
		endpoint := fmt.Sprintf("%s/api/movies?start=%d&length=%d", baseURL, start, bazarrAPIPageSize)
		raw, err := bazarrAPIGet(ctx, client, endpoint, apiKey)
		if err != nil {
			return fmt.Errorf("fetch bazarr /api/movies (start=%d): %w", start, err)
		}
		if prevRaw != nil && bytes.Equal(raw, prevRaw) {
			return fmt.Errorf("bazarr /api/movies pagination repeated identical page at start=%d without progress", start)
		}
		prevRaw = raw
		var page struct {
			Data *[]struct {
				TMDBID    any    `json:"tmdbId"`
				IMDbID    string `json:"imdbId"`
				Title     string `json:"title"`
				ProfileID *int64 `json:"profileId"`
			} `json:"data"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("decode bazarr /api/movies JSON: %w", err)
		}
		if page.Data == nil {
			return fmt.Errorf("decode bazarr /api/movies JSON: missing \"data\" array")
		}
		rows := *page.Data
		for _, m := range rows {
			if m.ProfileID == nil || *m.ProfileID <= 0 {
				continue
			}
			tmdbID, _ := parseFlexInt64(m.TMDBID)
			snap.MovieAssignments = append(snap.MovieAssignments, BazarrMovieAssignment{
				TMDBID:          tmdbID,
				IMDbID:          strings.TrimSpace(m.IMDbID),
				Title:           strings.TrimSpace(m.Title),
				BazarrProfileID: *m.ProfileID,
			})
		}
		if len(rows) == 0 {
			break
		}
		start += len(rows)
		if page.Total > 0 && start >= page.Total {
			break
		}
		if len(rows) < bazarrAPIPageSize && page.Total == 0 {
			break
		}
	}
	return nil
}

func fetchBazarrSeriesPaginated(ctx context.Context, client *http.Client, baseURL, apiKey string, snap *Snapshot) error {
	start := 0
	var prevRaw []byte
	for pageNum := 0; ; pageNum++ {
		if pageNum >= maxBazarrAPIPages {
			return fmt.Errorf("bazarr /api/series pagination exceeded %d-page safety limit", maxBazarrAPIPages)
		}
		endpoint := fmt.Sprintf("%s/api/series?start=%d&length=%d", baseURL, start, bazarrAPIPageSize)
		raw, err := bazarrAPIGet(ctx, client, endpoint, apiKey)
		if err != nil {
			return fmt.Errorf("fetch bazarr /api/series (start=%d): %w", start, err)
		}
		if prevRaw != nil && bytes.Equal(raw, prevRaw) {
			return fmt.Errorf("bazarr /api/series pagination repeated identical page at start=%d without progress", start)
		}
		prevRaw = raw
		var page struct {
			Data *[]struct {
				TVDBID    any    `json:"tvdbId"`
				IMDbID    string `json:"imdbId"`
				Title     string `json:"title"`
				ProfileID *int64 `json:"profileId"`
			} `json:"data"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("decode bazarr /api/series JSON: %w", err)
		}
		if page.Data == nil {
			return fmt.Errorf("decode bazarr /api/series JSON: missing \"data\" array")
		}
		rows := *page.Data
		for _, s := range rows {
			if s.ProfileID == nil || *s.ProfileID <= 0 {
				continue
			}
			tvdbID, _ := parseFlexInt64(s.TVDBID)
			snap.SeriesAssignments = append(snap.SeriesAssignments, BazarrSeriesAssignment{
				TVDBID:          tvdbID,
				IMDbID:          strings.TrimSpace(s.IMDbID),
				Title:           strings.TrimSpace(s.Title),
				BazarrProfileID: *s.ProfileID,
			})
		}
		if len(rows) == 0 {
			break
		}
		start += len(rows)
		if page.Total > 0 && start >= page.Total {
			break
		}
		if len(rows) < bazarrAPIPageSize && page.Total == 0 {
			break
		}
	}
	return nil
}

func newSameOriginClient(baseClient *http.Client, origin *url.URL) *http.Client {
	c := &http.Client{Timeout: 30 * time.Second}
	if baseClient != nil {
		*c = *baseClient
	}
	origScheme := strings.ToLower(origin.Scheme)
	origHost := canonicalHostPort(origScheme, origin.Host)
	priorCheck := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxBazarrAPIRedirects {
			return fmt.Errorf("stopped after %d redirects", maxBazarrAPIRedirects)
		}
		nextScheme := strings.ToLower(req.URL.Scheme)
		nextHost := canonicalHostPort(nextScheme, req.URL.Host)
		if nextScheme != origScheme || !strings.EqualFold(nextHost, origHost) {
			return fmt.Errorf("refusing cross-origin redirect to %s", sanitizeDisplayURL(req.URL))
		}
		if priorCheck != nil {
			return priorCheck(req, via)
		}
		return nil
	}
	return c
}

func canonicalHostPort(scheme, host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if scheme == "http" && strings.HasSuffix(h, ":80") {
		return strings.TrimSuffix(h, ":80")
	}
	if scheme == "https" && strings.HasSuffix(h, ":443") {
		return strings.TrimSuffix(h, ":443")
	}
	return h
}

func sanitizeDisplayURL(u *url.URL) string {
	clean := *u
	clean.User = nil
	clean.RawQuery = ""
	clean.Fragment = ""
	return strings.TrimRight(clean.String(), "/")
}

func bazarrAPIGet(ctx context.Context, client *http.Client, endpoint, apiKey string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-KEY", strings.TrimSpace(apiKey))
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBazarrAPIResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBazarrAPIResponseBytes {
		return nil, fmt.Errorf("bazarr API response exceeds %d byte limit", maxBazarrAPIResponseBytes)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: bazarr authentication failed (HTTP %d)", ErrInvalidInput, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bazarr API returned HTTP %d", resp.StatusCode)
	}
	return body, nil
}
