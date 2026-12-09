package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func sampleSeries() *domain.Series {
	return &domain.Series{
		ID:         7,
		TVDBID:     81189,
		TMDBID:     1396,
		IMDbID:     "tt0903747",
		Title:      "Breaking Bad",
		TitleSlug:  "breaking-bad",
		Year:       2008,
		SeriesType: domain.SeriesTypeStandard,
		Path:       "/media/tv/Breaking Bad",
		Genres:     []string{"Crime", "Drama"},
		Tags:       []int64{10, 30},
		Images: []domain.Image{
			{
				CoverType: domain.ImageTypePoster,
				URL:       "/MediaCover/7/poster.jpg",
				RemoteURL: "https://artworks.thetvdb.com/banners/posters/81189-10.jpg",
			},
		},
	}
}

func sampleEpisodes() []domain.Episode {
	airUTC := time.Date(2008, 1, 27, 2, 0, 0, 0, time.UTC)
	return []domain.Episode{
		{
			ID:            102,
			SeriesID:      7,
			TVDBID:        349233,
			SeasonNumber:  1,
			EpisodeNumber: 2,
			Title:         "Cat's in the Bag...",
			AirDate:       "2008-01-27",
			AirDateUTC:    &airUTC,
		},
	}
}

func sampleEpisodeFile() *domain.EpisodeFile {
	return &domain.EpisodeFile{
		ID:           501,
		SeriesID:     7,
		SeasonNumber: 1,
		RelativePath: "Season 01/Breaking Bad - S01E02 - Cat's in the Bag... Bluray-1080p.mkv",
		Path:         "/media/tv/Breaking Bad/Season 01/Breaking Bad - S01E02 - Cat's in the Bag... Bluray-1080p.mkv",
		Size:         3 << 30,
		DateAdded:    time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC),
		SceneName:    "Breaking.Bad.S01E02.1080p.BluRay.x264-REWARD",
		ReleaseGroup: "REWARD",
		Quality:      domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()),
		Languages:    []domain.Language{domain.LanguageEnglish},
	}
}

func sampleTVRelease() *domain.ReleaseInfo {
	return &domain.ReleaseInfo{
		GUID:      "tv-rel-1",
		Title:     "Breaking.Bad.S01E02.1080p.BluRay.x264-REWARD",
		Size:      3 << 30,
		Indexer:   "NZBgeek",
		Protocol:  domain.ProtocolUsenet,
		Languages: []domain.Language{domain.LanguageEnglish},
	}
}

func TestTVEventTypesAndDispatcher(t *testing.T) {
	tvEvents := []struct {
		evType     EventType
		wantSonarr string
	}{
		{EventSeriesAdd, "SeriesAdd"},
		{EventSeriesDelete, "SeriesDelete"},
		{EventEpisodeFileDelete, "EpisodeFileDelete"},
		{EventEpisodeFileDeleteForUpgrade, "EpisodeFileDelete"},
		{EventApplicationUpdate, "ApplicationUpdate"},
	}

	for _, tc := range tvEvents {
		if !tc.evType.Valid() {
			t.Errorf("%q.Valid() = false, want true", tc.evType)
		}
		if got := tc.evType.SonarrEventType(); got != tc.wantSonarr {
			t.Errorf("%q.SonarrEventType() = %q, want %q", tc.evType, got, tc.wantSonarr)
		}
	}

	cfg := domain.NotificationConfig{
		ID:      1,
		Kind:    domain.NotificationKindWebhook,
		Name:    "TVHook",
		Enabled: true,
		Tags:    []int64{30},
		Triggers: domain.NotificationTriggers{
			OnGrab:                      true,
			OnDownload:                  true,
			OnUpgrade:                   true,
			OnRename:                    true,
			OnMovieAdded:                true,
			OnMovieDelete:               true,
			OnMovieFileDelete:           true,
			OnMovieFileDeleteForUpgrade: true,
			OnApplicationUpdate:         true,
		},
	}

	for _, evType := range []EventType{
		EventGrab,
		EventDownload,
		EventUpgrade,
		EventRename,
		EventSeriesAdd,
		EventSeriesDelete,
		EventEpisodeFileDelete,
		EventEpisodeFileDeleteForUpgrade,
	} {
		ev := Event{Type: evType, Series: sampleSeries()}
		if !ShouldNotify(cfg, ev) {
			t.Errorf("ShouldNotify(%q) with matching series tag = false, want true", evType)
		}

		noMatchSeries := sampleSeries()
		noMatchSeries.Tags = []int64{999}
		if ShouldNotify(cfg, Event{Type: evType, Series: noMatchSeries}) {
			t.Errorf("ShouldNotify(%q) with non-matching series tag = true, want false", evType)
		}
	}

	if !ShouldNotify(cfg, Event{Type: EventApplicationUpdate}) {
		t.Errorf("ShouldNotify(EventApplicationUpdate) = false, want true")
	}
}

func TestShouldNotifyMediaScope(t *testing.T) {
	triggers := domain.NotificationTriggers{
		OnGrab:              true,
		OnDownload:          true,
		OnMovieAdded:        true,
		OnHealthIssue:       true,
		OnHealthRestored:    true,
		OnApplicationUpdate: true,
	}
	movieEv := Event{Type: EventGrab, Movie: &domain.Movie{ID: 1, Title: "Dune"}}
	seriesEv := Event{Type: EventGrab, Series: sampleSeries()}
	systemEvents := []Event{
		{Type: EventTest},
		{Type: EventHealthIssue, HealthLevel: "error", HealthMessage: "disk full"},
		{Type: EventHealthRestored},
		{Type: EventApplicationUpdate},
	}

	allCfg := domain.NotificationConfig{ID: 1, Kind: domain.NotificationKindWebhook, Enabled: true, MediaScope: "", Triggers: triggers}
	movieCfg := domain.NotificationConfig{ID: 2, Kind: domain.NotificationKindWebhook, Enabled: true, MediaScope: domain.MediaTypeMovie, Triggers: triggers}
	seriesCfg := domain.NotificationConfig{ID: 3, Kind: domain.NotificationKindWebhook, Enabled: true, MediaScope: domain.MediaTypeSeries, Triggers: triggers}

	if !ShouldNotify(allCfg, movieEv) || !ShouldNotify(allCfg, seriesEv) {
		t.Fatalf("empty MediaScope must accept both movie and series events")
	}
	if !ShouldNotify(movieCfg, movieEv) {
		t.Fatalf("movie MediaScope must accept movie events")
	}
	if ShouldNotify(movieCfg, seriesEv) {
		t.Fatalf("movie MediaScope must reject TV series events")
	}
	if ShouldNotify(movieCfg, Event{Type: EventSeriesAdd}) {
		t.Fatalf("movie MediaScope must reject EventSeriesAdd")
	}
	if !ShouldNotify(seriesCfg, seriesEv) {
		t.Fatalf("series MediaScope must accept TV series events")
	}
	if ShouldNotify(seriesCfg, movieEv) {
		t.Fatalf("series MediaScope must reject movie events")
	}
	if ShouldNotify(seriesCfg, Event{Type: EventMovieAdded}) {
		t.Fatalf("series MediaScope must reject EventMovieAdded")
	}

	for _, cfg := range []domain.NotificationConfig{allCfg, movieCfg, seriesCfg} {
		for _, sysEv := range systemEvents {
			if sysEv.Type == EventTest {
				continue // EventTest is sent directly via Notifier.Test, not ShouldNotify trigger filter
			}
			if !ShouldNotify(cfg, sysEv) {
				t.Errorf("MediaScope %q must allow system event %q", cfg.MediaScope, sysEv.Type)
			}
		}
	}
}

func TestWebhookNotifierTVPayloads(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []map[string]any
		rawJSON  [][]byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal webhook JSON: %v", err)
		}
		mu.Lock()
		payloads = append(payloads, decoded)
		rawJSON = append(rawJSON, raw)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n, err := NewNotifier(domain.NotificationConfig{
		ID:       10,
		Kind:     domain.NotificationKindWebhook,
		Name:     "SonarrHook",
		Enabled:  true,
		Settings: domain.WebhookSettings{URL: srv.URL + "/hook"},
	}, WithInstanceName("TelecineTV"), WithApplicationURL("https://tv.local"))
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	ctx := context.Background()
	if err := n.Notify(ctx, Event{
		Type:           EventDownload,
		Series:         sampleSeries(),
		Episodes:       sampleEpisodes(),
		EpisodeFile:    sampleEpisodeFile(),
		Release:        sampleTVRelease(),
		DownloadClient: "qBittorrent",
		DownloadID:     "tv-hash-1",
		IsUpgrade:      true,
	}); err != nil {
		t.Fatalf("Notify download: %v", err)
	}

	oldFile := *sampleEpisodeFile()
	oldFile.ID = 400
	oldFile.RelativePath = "Season 01/Breaking Bad - S01E02 - HDTV-720p.mkv"
	if err := n.Notify(ctx, Event{
		Type:                EventEpisodeFileDeleteForUpgrade,
		Series:              sampleSeries(),
		Episodes:            sampleEpisodes(),
		DeletedEpisodeFiles: []domain.EpisodeFile{oldFile},
	}); err != nil {
		t.Fatalf("Notify delete for upgrade: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("got %d payloads, want 2", len(payloads))
	}

	if _, hasMovie := payloads[0]["movie"]; hasMovie {
		t.Errorf("unexpected movie key in TV webhook payload: %v", payloads[0]["movie"])
	}
	if _, hasRemoteMovie := payloads[0]["remoteMovie"]; hasRemoteMovie {
		t.Errorf("unexpected remoteMovie key in TV webhook payload: %v", payloads[0]["remoteMovie"])
	}

	var dl webhookPayload
	if err := json.Unmarshal(rawJSON[0], &dl); err != nil {
		t.Fatalf("unmarshal typed webhook download: %v", err)
	}
	if dl.EventType != "Download" {
		t.Errorf("eventType = %q, want Download", dl.EventType)
	}
	if dl.InstanceName != "TelecineTV" || dl.ApplicationURL != "https://tv.local" {
		t.Errorf("instance/app = %q / %q", dl.InstanceName, dl.ApplicationURL)
	}
	if dl.IsUpgrade == nil || !*dl.IsUpgrade {
		t.Errorf("isUpgrade = %v, want true", dl.IsUpgrade)
	}
	if dl.Series == nil || dl.Series.Title != "Breaking Bad" || dl.Series.TVDBID != 81189 {
		t.Fatalf("series = %+v", dl.Series)
	}
	if len(dl.Episodes) != 1 || dl.Episodes[0].SeasonNumber != 1 || dl.Episodes[0].EpisodeNumber != 2 || dl.Episodes[0].Title != "Cat's in the Bag..." {
		t.Fatalf("episodes = %+v", dl.Episodes)
	}
	if dl.EpisodeFile == nil || dl.EpisodeFile.Quality != "Bluray-1080p" || dl.EpisodeFile.ReleaseGroup != "REWARD" {
		t.Fatalf("episodeFile = %+v", dl.EpisodeFile)
	}
	if dl.Release == nil || dl.Release.ReleaseTitle != "Breaking.Bad.S01E02.1080p.BluRay.x264-REWARD" || dl.Release.Indexer != "NZBgeek" {
		t.Fatalf("release = %+v", dl.Release)
	}

	var del webhookPayload
	if err := json.Unmarshal(rawJSON[1], &del); err != nil {
		t.Fatalf("unmarshal typed webhook delete: %v", err)
	}
	if del.EventType != "EpisodeFileDelete" {
		t.Errorf("delete eventType = %q, want EpisodeFileDelete", del.EventType)
	}
	if len(del.DeletedFiles) != 1 {
		t.Fatalf("deletedFiles = %+v", del.DeletedFiles)
	}
}

func TestDiscordNotifierTVEvents(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []discordPayload
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded discordPayload
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal discord JSON: %v", err)
		}
		mu.Lock()
		payloads = append(payloads, decoded)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	n, err := NewNotifier(domain.NotificationConfig{
		ID:      11,
		Kind:    domain.NotificationKindDiscord,
		Name:    "TVDiscord",
		Enabled: true,
		Settings: domain.DiscordSettings{
			WebhookURL: srv.URL + "/api/webhooks/1/secret",
			Username:   "Telecine",
		},
	})
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	ctx := context.Background()
	// Single episode download
	if err := n.Notify(ctx, Event{
		Type:           EventDownload,
		Series:         sampleSeries(),
		Episodes:       sampleEpisodes(),
		EpisodeFile:    sampleEpisodeFile(),
		Release:        sampleTVRelease(),
		DownloadClient: "qBittorrent",
	}); err != nil {
		t.Fatalf("Notify download: %v", err)
	}

	// Multi-episode grab
	ep1 := sampleEpisodes()[0]
	ep1.EpisodeNumber = 1
	ep1.Title = "Pilot"
	ep2 := sampleEpisodes()[0]
	if err := n.Notify(ctx, Event{
		Type:     EventGrab,
		Series:   sampleSeries(),
		Episodes: []domain.Episode{ep1, ep2},
		Release:  sampleTVRelease(),
	}); err != nil {
		t.Fatalf("Notify multi-ep grab: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 || len(payloads[0].Embeds) != 1 || len(payloads[1].Embeds) != 1 {
		t.Fatalf("got payloads = %+v, want 2 with 1 embed each", payloads)
	}

	embed0 := payloads[0].Embeds[0]
	wantTitle := "Episode Downloaded: Breaking Bad - S01E02 - Cat's in the Bag..."
	if embed0.Title != wantTitle {
		t.Errorf("embed0.title = %q, want %q", embed0.Title, wantTitle)
	}
	if embed0.URL != "https://thetvdb.com/?tab=series&id=81189" {
		t.Errorf("embed0.url = %q", embed0.URL)
	}
	if embed0.Thumbnail == nil || embed0.Thumbnail.URL != "https://artworks.thetvdb.com/banners/posters/81189-10.jpg" {
		t.Errorf("thumbnail = %+v", embed0.Thumbnail)
	}
	if embed0.Color != discordColorGreen {
		t.Errorf("embed0.color = %d, want %d", embed0.Color, discordColorGreen)
	}

	fieldMap := make(map[string]string, len(embed0.Fields))
	for _, f := range embed0.Fields {
		fieldMap[f.Name] = f.Value
	}
	if fieldMap["Quality"] != "Bluray-1080p" {
		t.Errorf("Quality field = %q, want Bluray-1080p", fieldMap["Quality"])
	}
	if fieldMap["Release Group"] != "REWARD" {
		t.Errorf("Release Group field = %q, want REWARD", fieldMap["Release Group"])
	}
	if fieldMap["Indexer"] != "NZBgeek" {
		t.Errorf("Indexer field = %q, want NZBgeek", fieldMap["Indexer"])
	}

	embed1 := payloads[1].Embeds[0]
	if embed1.Title != "Episode Grabbed: Breaking Bad - S01E01-02" {
		t.Errorf("embed1.title = %q", embed1.Title)
	}
	if embed1.Color != discordColorBlue {
		t.Errorf("embed1.color = %d, want %d", embed1.Color, discordColorBlue)
	}
}

func TestAppriseNotifierTVEvents(t *testing.T) {
	var got apprisePayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal apprise: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n, err := NewNotifier(domain.NotificationConfig{
		ID:      12,
		Kind:    domain.NotificationKindApprise,
		Name:    "TVApprise",
		Enabled: true,
		Settings: domain.AppriseSettings{
			ServerURL:        srv.URL,
			ConfigurationKey: "tv-key",
			IncludePoster:    true,
		},
	})
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	if err := n.Notify(context.Background(), Event{
		Type:        EventUpgrade,
		Series:      sampleSeries(),
		Episodes:    sampleEpisodes(),
		EpisodeFile: sampleEpisodeFile(),
	}); err != nil {
		t.Fatalf("Notify: %v", err)
	}

	if got.Title != "Episode Upgraded: Breaking Bad - S01E02 - Cat's in the Bag..." {
		t.Errorf("apprise Title = %q", got.Title)
	}
	if !strings.Contains(got.Body, "upgraded to Bluray-1080p") {
		t.Errorf("apprise Body = %q", got.Body)
	}
	if got.Type != "success" {
		t.Errorf("apprise Type = %q, want success", got.Type)
	}
	if len(got.Attach) != 1 || got.Attach[0] != "https://artworks.thetvdb.com/banners/posters/81189-10.jpg" {
		t.Errorf("apprise Attach = %v", got.Attach)
	}
}

func TestPlexAndJellyfinTVLibraryRefresh(t *testing.T) {
	t.Run("plex refreshes show section", func(t *testing.T) {
		var refreshURIs []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/library/sections":
				_, _ = w.Write([]byte(`{
					"MediaContainer": {
						"Directory": [
							{"key": "1", "title": "TV Shows", "type": "show", "Location": [{"path": "/plex/tv"}]},
							{"key": "2", "title": "Movies", "type": "movie", "Location": [{"path": "/plex/movies"}]}
						]
					}
				}`))
			case "/library/sections/1/refresh":
				refreshURIs = append(refreshURIs, r.URL.RequestURI())
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		host, port := hostAndPortFromURL(t, srv.URL)
		n, err := NewNotifier(domain.NotificationConfig{
			ID:      13,
			Kind:    domain.NotificationKindPlex,
			Name:    "TVPlex",
			Enabled: true,
			Settings: domain.PlexSettings{
				Host:          host,
				Port:          port,
				AuthToken:     "tok",
				UpdateLibrary: true,
				MapFrom:       "/media/tv",
				MapTo:         "/plex/tv",
			},
		})
		if err != nil {
			t.Fatalf("NewNotifier: %v", err)
		}

		ctx := context.Background()
		// Grab should not refresh
		if err := n.Notify(ctx, Event{Type: EventGrab, Series: sampleSeries(), Episodes: sampleEpisodes()}); err != nil {
			t.Fatalf("Notify grab: %v", err)
		}
		// Download, EpisodeFileDelete, and Rename should refresh section 1 ("show")
		for _, evType := range []EventType{EventDownload, EventEpisodeFileDeleteForUpgrade, EventRename} {
			if err := n.Notify(ctx, Event{Type: evType, Series: sampleSeries(), EpisodeFile: sampleEpisodeFile()}); err != nil {
				t.Fatalf("Notify %s: %v", evType, err)
			}
		}

		if len(refreshURIs) != 3 {
			t.Fatalf("got %d refresh calls (%v), want 3", len(refreshURIs), refreshURIs)
		}
		wantURI := "/library/sections/1/refresh?path=" + url.QueryEscape("/plex/tv/Breaking Bad")
		for _, gotURI := range refreshURIs {
			if gotURI != wantURI {
				t.Errorf("refresh URI = %q, want %q", gotURI, wantURI)
			}
		}
	})

	t.Run("jellyfin sends /Library/Media/Updated for TV", func(t *testing.T) {
		var (
			hitPaths []string
			updates  []jellyfinMovieUpdate
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitPaths = append(hitPaths, r.URL.Path)
			switch r.URL.Path {
			case "/Library/Media/Updated":
				var req jellyfinMoviesUpdatedRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				updates = append(updates, req.Updates...)
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		host, port := hostAndPortFromURL(t, srv.URL)
		n, err := NewNotifier(domain.NotificationConfig{
			ID:      14,
			Kind:    domain.NotificationKindJellyfin,
			Name:    "TVJellyfin",
			Enabled: true,
			Settings: domain.JellyfinSettings{
				Host:          host,
				Port:          port,
				APIKey:        "jf-key",
				UpdateLibrary: true,
				MapFrom:       "/media/tv",
				MapTo:         "/jellyfin/tv",
			},
		})
		if err != nil {
			t.Fatalf("NewNotifier: %v", err)
		}

		ctx := context.Background()
		if err := n.Notify(ctx, Event{Type: EventDownload, Series: sampleSeries(), EpisodeFile: sampleEpisodeFile()}); err != nil {
			t.Fatalf("Notify download: %v", err)
		}
		if err := n.Notify(ctx, Event{Type: EventEpisodeFileDelete, Series: sampleSeries()}); err != nil {
			t.Fatalf("Notify delete: %v", err)
		}

		if len(hitPaths) != 2 || hitPaths[0] != "/Library/Media/Updated" || hitPaths[1] != "/Library/Media/Updated" {
			t.Fatalf("hitPaths = %v", hitPaths)
		}
		if len(updates) != 2 ||
			updates[0].Path != "/jellyfin/tv/Breaking Bad" || updates[0].UpdateType != "Created" ||
			updates[1].Path != "/jellyfin/tv/Breaking Bad" || updates[1].UpdateType != "Deleted" {
			t.Fatalf("updates = %+v", updates)
		}
	})
}

func TestCustomScriptNotifierTVEnvVars(t *testing.T) {
	tmpDir := t.TempDir()
	outFile := filepath.Join(tmpDir, "tv_env.out")
	pwnedFile := filepath.Join(tmpDir, "pwned")
	scriptPath := filepath.Join(tmpDir, "tv_notify.sh")

	scriptBody := "#!/bin/sh\n" +
		"set -eu\n" +
		"env > " + outFile + "\n"
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	n, err := NewNotifier(domain.NotificationConfig{
		ID:       15,
		Kind:     domain.NotificationKindCustomScript,
		Name:     "TVScript",
		Enabled:  true,
		Settings: domain.CustomScriptSettings{Path: scriptPath},
	})
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	series := sampleSeries()
	maliciousTitle := "$(touch " + pwnedFile + "); `touch " + pwnedFile + "`"
	series.Title = maliciousTitle

	if err := n.Notify(context.Background(), Event{
		Type:           EventDownload,
		Series:         series,
		Episodes:       sampleEpisodes(),
		EpisodeFile:    sampleEpisodeFile(),
		Release:        sampleTVRelease(),
		DownloadClient: "SABnzbd",
		DownloadID:     "nzo-99",
		IsUpgrade:      true,
	}); err != nil {
		t.Fatalf("Notify: %v", err)
	}

	if _, statErr := os.Stat(pwnedFile); !os.IsNotExist(statErr) {
		t.Fatalf("shell injection occurred: %s exists", pwnedFile)
	}

	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read env output: %v", err)
	}
	got := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			got[k] = v
		}
	}

	wantPairs := map[string]string{
		"sonarr_eventtype":                     "Download",
		"telecine_eventtype":                   "Download",
		"sonarr_series_id":                     "7",
		"telecine_series_id":                   "7",
		"sonarr_series_title":                  maliciousTitle,
		"telecine_series_title":                maliciousTitle,
		"sonarr_series_path":                   "/media/tv/Breaking Bad",
		"telecine_series_path":                 "/media/tv/Breaking Bad",
		"sonarr_series_tvdbid":                 "81189",
		"telecine_series_tvdbid":               "81189",
		"sonarr_series_imdbid":                 "tt0903747",
		"telecine_series_imdbid":               "tt0903747",
		"sonarr_series_type":                   "standard",
		"telecine_series_type":                 "standard",
		"sonarr_episodefile_id":                "501",
		"telecine_episodefile_id":              "501",
		"sonarr_episodefile_path":              "/media/tv/Breaking Bad/Season 01/Breaking Bad - S01E02 - Cat's in the Bag... Bluray-1080p.mkv",
		"telecine_episodefile_path":            "/media/tv/Breaking Bad/Season 01/Breaking Bad - S01E02 - Cat's in the Bag... Bluray-1080p.mkv",
		"sonarr_episodefile_relativepath":      "Season 01/Breaking Bad - S01E02 - Cat's in the Bag... Bluray-1080p.mkv",
		"telecine_episodefile_relativepath":    "Season 01/Breaking Bad - S01E02 - Cat's in the Bag... Bluray-1080p.mkv",
		"sonarr_episodefile_seasonnumber":      "1",
		"telecine_episodefile_seasonnumber":    "1",
		"sonarr_episodefile_episodenumbers":    "2",
		"telecine_episodefile_episodenumbers":  "2",
		"sonarr_episodefile_episodeairdates":   "2008-01-27",
		"telecine_episodefile_episodeairdates": "2008-01-27",
		"sonarr_episodefile_episodetitles":     "Cat's in the Bag...",
		"telecine_episodefile_episodetitles":   "Cat's in the Bag...",
		"sonarr_episodefile_quality":           "Bluray-1080p",
		"telecine_episodefile_quality":         "Bluray-1080p",
		"sonarr_episodefile_releasegroup":      "REWARD",
		"telecine_episodefile_releasegroup":    "REWARD",
		"sonarr_release_title":                 "Breaking.Bad.S01E02.1080p.BluRay.x264-REWARD",
		"telecine_release_title":               "Breaking.Bad.S01E02.1080p.BluRay.x264-REWARD",
		"sonarr_release_indexer":               "NZBgeek",
		"telecine_release_indexer":             "NZBgeek",
		"sonarr_isupgrade":                     "true",
		"telecine_isupgrade":                   "true",
	}
	for k, want := range wantPairs {
		if got[k] != want {
			t.Errorf("env %s = %q, want %q", k, got[k], want)
		}
	}
	if _, hasRadarr := got["radarr_eventtype"]; hasRadarr {
		t.Errorf("unexpected radarr_eventtype in TV script env: %q", got["radarr_eventtype"])
	}
}
