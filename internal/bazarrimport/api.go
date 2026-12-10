package bazarrimport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/subtitle"
	"gopkg.in/yaml.v3"
)

func extractFromLiveAPI(ctx context.Context, baseURL, apiKey string, includeHistory bool, client *http.Client) (*Snapshot, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("bazarr URL is required")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("bazarr API key is required")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	snap := &Snapshot{
		Source:             "api:" + base,
		SkippedProviders:   []SkippedProvider{},
		MaskedSecretFields: []MaskedCredentialProvider{},
		Warnings:           []string{},
	}

	// 1. Settings -> reuse YAML mapper via JSON->YAML roundtrip since Bazarr's /api/system/settings mirrors config.yaml!
	if settingsRaw, err := bazarrAPIGet(ctx, client, base+"/api/system/settings", apiKey); err == nil {
		var generic map[string]any
		if json.Unmarshal(settingsRaw, &generic) == nil {
			if yamlBytes, yerr := yaml.Marshal(generic); yerr == nil {
				if err := applyBazarrYAML(snap, yamlBytes); err != nil {
					snap.Warnings = append(snap.Warnings, fmt.Sprintf("Failed to parse Bazarr settings: %v", err))
				}
			}
		}
	} else {
		return nil, fmt.Errorf("fetch bazarr /api/system/settings: %w", err)
	}

	// 2. Language profiles
	if profRaw, err := bazarrAPIGet(ctx, client, base+"/api/system/languages/profiles", apiKey); err == nil {
		var rawProfiles []struct {
			ProfileID      int64                  `json:"profileId"`
			Name           string                 `json:"name"`
			Cutoff         *int64                 `json:"cutoff"`
			Items          []rawBazarrProfileItem `json:"items"`
			MustContain    []string               `json:"mustContain"`
			MustNotContain []string               `json:"mustNotContain"`
		}
		if err := json.Unmarshal(profRaw, &rawProfiles); err == nil {
			for _, rp := range rawProfiles {
				itemsBytes, _ := json.Marshal(rp.Items)
				items, cutoffCode2 := parseBazarrProfileItems(string(itemsBytes), rp.Cutoff)
				if len(items) == 0 {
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
		}
	}

	// 3. Movie profile assignments
	if moviesRaw, err := bazarrAPIGet(ctx, client, base+"/api/movies?start=0&length=-1", apiKey); err == nil {
		var parsed struct {
			Data []struct {
				TMDBID    any    `json:"tmdbId"`
				IMDbID    string `json:"imdbId"`
				Title     string `json:"title"`
				ProfileID *int64 `json:"profileId"`
			} `json:"data"`
		}
		if json.Unmarshal(moviesRaw, &parsed) == nil {
			for _, m := range parsed.Data {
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
		}
	}

	// 4. Series profile assignments
	if seriesRaw, err := bazarrAPIGet(ctx, client, base+"/api/series?start=0&length=-1", apiKey); err == nil {
		var parsed struct {
			Data []struct {
				TVDBID    any    `json:"tvdbId"`
				IMDbID    string `json:"imdbId"`
				Title     string `json:"title"`
				ProfileID *int64 `json:"profileId"`
			} `json:"data"`
		}
		if json.Unmarshal(seriesRaw, &parsed) == nil {
			for _, s := range parsed.Data {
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
		}
	}

	// Ensure providers have clean JSON if API didn't return them.
	for i := range snap.Providers {
		if len(snap.Providers[i].Settings) == 0 {
			snap.Providers[i].Settings = json.RawMessage(`{}`)
		}
		if !snap.Providers[i].Kind.Valid() {
			snap.Providers[i].Kind = subtitle.ProviderKindOpenSubtitles
		}
	}

	if includeHistory {
		snap.Warnings = append(snap.Warnings, "Live Bazarr API migration imports settings, providers, language profiles, and movie/series assignments; upload a Bazarr backup ZIP to also import full subtitle history and blocklist.")
	}
	return snap, nil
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

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("bazarr authentication failed (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bazarr API returned HTTP %d", resp.StatusCode)
	}
	return body, nil
}
