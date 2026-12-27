package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

func sampleMovie() *domain.Movie {
	return &domain.Movie{
		ID:     42,
		TMDBID: 27205,
		IMDbID: "tt1375666",
		Title:  "Inception",
		Year:   2010,
		Path:   "/media/movies/Inception (2010)",
		Genres: []string{"Action", "Sci-Fi"},
		Tags:   []int64{10, 20},
		Images: []domain.Image{
			{
				CoverType: domain.ImageTypePoster,
				URL:       "/MediaCover/42/poster.jpg",
				RemoteURL: "https://image.tmdb.org/t/p/original/inception.jpg",
			},
		},
	}
}

func sampleMovieFile() *domain.MovieFile {
	return &domain.MovieFile{
		ID:           99,
		MovieID:      42,
		RelativePath: "Inception (2010) Bluray-1080p.mkv",
		Path:         "/media/movies/Inception (2010)/Inception (2010) Bluray-1080p.mkv",
		Size:         12 << 30,
		DateAdded:    time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
		SceneName:    "Inception.2010.1080p.BluRay.x264-SPARKS",
		ReleaseGroup: "SPARKS",
		Quality:      domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()),
		Languages:    []domain.Language{domain.LanguageEnglish},
	}
}

func sampleRelease() *domain.ReleaseInfo {
	return &domain.ReleaseInfo{
		GUID:      "rel-1",
		Title:     "Inception.2010.1080p.BluRay.x264-SPARKS",
		Size:      12 << 30,
		Indexer:   "NZBgeek",
		Protocol:  domain.ProtocolUsenet,
		TMDBID:    27205,
		IMDbID:    "tt1375666",
		Languages: []domain.Language{domain.LanguageEnglish},
	}
}

func hostAndPortFromURL(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse server url %q: %v", rawURL, err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host/port %q: %v", u.Host, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse port %q: %v", portStr, err)
	}
	return host, port
}

func TestWebhookNotifier(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []struct {
			Method  string
			Headers http.Header
			Body    map[string]any
		}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(bodyBytes, &decoded); err != nil {
			t.Fatalf("unmarshal webhook JSON: %v", err)
		}
		mu.Lock()
		requests = append(requests, struct {
			Method  string
			Headers http.Header
			Body    map[string]any
		}{
			Method:  r.Method,
			Headers: r.Header.Clone(),
			Body:    decoded,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := domain.NotificationConfig{
		ID:      1,
		Kind:    domain.NotificationKindWebhook,
		Name:    "RadarrHook",
		Enabled: true,
		Settings: domain.WebhookSettings{
			URL:      srv.URL + "/hook",
			Method:   "PUT",
			Username: "hookuser",
			Password: "hook-secret-password",
			Headers: []domain.WebhookHeader{
				{Key: "X-Custom-Header", Value: "telecine-v1"},
			},
		},
	}

	notifier, err := NewNotifier(cfg,
		WithInstanceName("MyTelecine"),
		WithApplicationURL("https://telecine.local"),
	)
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	ctx := context.Background()
	if err := notifier.Test(ctx); err != nil {
		t.Fatalf("Test: %v", err)
	}

	err = notifier.Notify(ctx, Event{
		Type:           EventUpgrade,
		Movie:          sampleMovie(),
		MovieFile:      sampleMovieFile(),
		Release:        sampleRelease(),
		DownloadClient: "qBittorrent",
		DownloadID:     "abc123",
		IsUpgrade:      true,
	})
	if err != nil {
		t.Fatalf("Notify upgrade: %v", err)
	}

	err = notifier.Notify(ctx, Event{
		Type:          EventHealthIssue,
		HealthLevel:   "warning",
		HealthMessage: "Indexer unreachable",
	})
	if err != nil {
		t.Fatalf("Notify health: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("got %d requests, want 3", len(requests))
	}

	// Verify Test request + auth + custom header
	req0 := requests[0]
	if req0.Method != http.MethodPut {
		t.Errorf("method = %q, want PUT", req0.Method)
	}
	user, pass, ok := (&http.Request{Header: req0.Headers}).BasicAuth()
	if !ok || user != "hookuser" || pass != "hook-secret-password" {
		t.Errorf("unexpected basic auth: ok=%v user=%q pass=%q", ok, user, pass)
	}
	if got := req0.Headers.Get("X-Custom-Header"); got != "telecine-v1" {
		t.Errorf("X-Custom-Header = %q, want telecine-v1", got)
	}
	if req0.Body["eventType"] != "Test" {
		t.Errorf("test eventType = %v, want Test", req0.Body["eventType"])
	}
	if req0.Body["instanceName"] != "MyTelecine" {
		t.Errorf("instanceName = %v, want MyTelecine", req0.Body["instanceName"])
	}
	if req0.Body["applicationUrl"] != "https://telecine.local" {
		t.Errorf("applicationUrl = %v, want https://telecine.local", req0.Body["applicationUrl"])
	}

	// Verify Upgrade payload follows Radarr's Download + isUpgrade=true contract
	req1 := requests[1]
	if req1.Body["eventType"] != "Download" {
		t.Errorf("upgrade eventType = %v, want Download", req1.Body["eventType"])
	}
	if req1.Body["isUpgrade"] != true {
		t.Errorf("isUpgrade = %v, want true", req1.Body["isUpgrade"])
	}
	if req1.Body["downloadClient"] != "qBittorrent" || req1.Body["downloadId"] != "abc123" {
		t.Errorf("download metadata mismatch: client=%v id=%v", req1.Body["downloadClient"], req1.Body["downloadId"])
	}
	movieObj, ok := req1.Body["movie"].(map[string]any)
	if !ok || movieObj["title"] != "Inception" || movieObj["imdbId"] != "tt1375666" {
		t.Errorf("unexpected movie payload: %#v", req1.Body["movie"])
	}
	if _, ok := req1.Body["remoteMovie"].(map[string]any); !ok {
		t.Errorf("expected remoteMovie in payload")
	}
	relObj, ok := req1.Body["release"].(map[string]any)
	if !ok || relObj["releaseTitle"] != "Inception.2010.1080p.BluRay.x264-SPARKS" {
		t.Errorf("unexpected release payload: %#v", req1.Body["release"])
	}
	mfObj, ok := req1.Body["movieFile"].(map[string]any)
	if !ok || mfObj["quality"] != "Bluray-1080p" || mfObj["releaseGroup"] != "SPARKS" {
		t.Errorf("unexpected movieFile payload: %#v", req1.Body["movieFile"])
	}

	// Verify Health eventType
	req2 := requests[2]
	if req2.Body["eventType"] != "Health" {
		t.Errorf("health eventType = %v, want Health", req2.Body["eventType"])
	}
	if req2.Body["level"] != "warning" || req2.Body["message"] != "Indexer unreachable" {
		t.Errorf("unexpected health payload: %#v", req2.Body)
	}
}

func TestDiscordNotifier(t *testing.T) {
	var received map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal discord payload: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := domain.NotificationConfig{
		ID:      2,
		Kind:    domain.NotificationKindDiscord,
		Name:    "DiscordAlerts",
		Enabled: true,
		Settings: domain.DiscordSettings{
			WebhookURL: srv.URL + "/api/webhooks/12345/super-secret-discord-token",
			Username:   "TelecineBot",
			Avatar:     "https://example.com/avatar.png",
			Author:     "Homelab",
		},
	}

	n, err := NewNotifier(cfg)
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	err = n.Notify(context.Background(), Event{
		Type:           EventDownload,
		Movie:          sampleMovie(),
		MovieFile:      sampleMovieFile(),
		Release:        sampleRelease(),
		DownloadClient: "SABnzbd",
	})
	if err != nil {
		t.Fatalf("Discord Notify: %v", err)
	}

	if received["username"] != "TelecineBot" || received["avatar_url"] != "https://example.com/avatar.png" {
		t.Errorf("unexpected top-level fields: %#v", received)
	}
	embeds, ok := received["embeds"].([]any)
	if !ok || len(embeds) != 1 {
		t.Fatalf("expected 1 embed, got %#v", received["embeds"])
	}
	embed, ok := embeds[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected embed type: %T", embeds[0])
	}
	titleVal, ok := embed["title"].(string)
	if !ok || !strings.Contains(titleVal, "Inception (2010)") {
		t.Errorf("embed title = %v, expected Inception (2010)", embed["title"])
	}
	colorVal, ok := embed["color"].(float64)
	if !ok || int(colorVal) != discordColorGreen {
		t.Errorf("embed color = %v, want %d", embed["color"], discordColorGreen)
	}
	thumb, ok := embed["thumbnail"].(map[string]any)
	if !ok || thumb["url"] != "https://image.tmdb.org/t/p/original/inception.jpg" {
		t.Errorf("unexpected thumbnail: %#v", embed["thumbnail"])
	}
	fields, ok := embed["fields"].([]any)
	if !ok || len(fields) < 3 {
		t.Fatalf("expected >= 3 fields (Quality, Release, Size), got %#v", embed["fields"])
	}
}

func TestAppriseNotifier(t *testing.T) {
	t.Run("stateful", func(t *testing.T) {
		var gotPath string
		var gotUser, gotPass string
		var gotBody map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotUser, gotPass, _ = r.BasicAuth()
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cfg := domain.NotificationConfig{
			ID:      3,
			Kind:    domain.NotificationKindApprise,
			Name:    "AppriseStateful",
			Enabled: true,
			Settings: domain.AppriseSettings{
				ServerURL:        srv.URL,
				ConfigurationKey: "my-config-key",
				NotificationType: "success",
				Tags:             []string{"movies", "4k"},
				IncludePoster:    true,
				AuthUsername:     "apprise-user",
				AuthPassword:     "apprise-secret-pass",
			},
		}

		n, err := NewNotifier(cfg)
		if err != nil {
			t.Fatalf("NewNotifier: %v", err)
		}
		if err := n.Notify(context.Background(), Event{
			Type:      EventDownload,
			Movie:     sampleMovie(),
			MovieFile: sampleMovieFile(),
		}); err != nil {
			t.Fatalf("Notify: %v", err)
		}

		if gotPath != "/notify/my-config-key" {
			t.Errorf("path = %q, want /notify/my-config-key", gotPath)
		}
		if gotUser != "apprise-user" || gotPass != "apprise-secret-pass" {
			t.Errorf("basic auth = (%q, %q)", gotUser, gotPass)
		}
		if gotBody["type"] != "success" || gotBody["tag"] != "movies,4k" {
			t.Errorf("unexpected payload: %#v", gotBody)
		}
		if _, hasURLs := gotBody["urls"]; hasURLs {
			t.Errorf("stateful payload should not include urls")
		}
		if attach, ok := gotBody["attach"].([]any); !ok || len(attach) != 1 {
			t.Errorf("expected poster attachment, got %#v", gotBody["attach"])
		}
	})

	t.Run("stateless", func(t *testing.T) {
		var gotPath string
		var gotBody map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cfg := domain.NotificationConfig{
			ID:      4,
			Kind:    domain.NotificationKindApprise,
			Name:    "AppriseStateless",
			Enabled: true,
			Settings: domain.AppriseSettings{
				ServerURL:     srv.URL,
				StatelessURLs: "ntfy://ntfy.sh/telecine-secret-topic",
			},
		}

		n, err := NewNotifier(cfg)
		if err != nil {
			t.Fatalf("NewNotifier: %v", err)
		}
		if err := n.Test(context.Background()); err != nil {
			t.Fatalf("Test: %v", err)
		}

		if gotPath != "/notify" {
			t.Errorf("path = %q, want /notify", gotPath)
		}
		if gotBody["urls"] != "ntfy://ntfy.sh/telecine-secret-topic" {
			t.Errorf("urls = %v", gotBody["urls"])
		}
		if gotBody["type"] != "info" {
			t.Errorf("type = %v, want info", gotBody["type"])
		}
	})
}

func TestPlexNotifier(t *testing.T) {
	var (
		mu             sync.Mutex
		refreshCalls   []string
		receivedTokens []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		receivedTokens = append(receivedTokens, r.Header.Get("X-Plex-Token"))
		mu.Unlock()

		switch r.URL.Path {
		case "/library/sections":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"MediaContainer": {
					"Directory": [
						{"key": "1", "title": "TV Shows", "type": "show", "Location": [{"path": "/plex/tv"}]},
						{"key": "2", "title": "Movies", "type": "movie", "Location": [{"path": "/plex/movies"}]},
						{"key": "3", "title": "4K Movies", "type": "movie", "Location": [{"path": "/plex/4k"}]}
					]
				}
			}`))
		case "/library/sections/2/refresh", "/library/sections/3/refresh":
			mu.Lock()
			refreshCalls = append(refreshCalls, r.URL.RequestURI())
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host, port := hostAndPortFromURL(t, srv.URL)
	cfg := domain.NotificationConfig{
		ID:      5,
		Kind:    domain.NotificationKindPlex,
		Name:    "LocalPlex",
		Enabled: true,
		Settings: domain.PlexSettings{
			Host:          host,
			Port:          port,
			AuthToken:     "plex-secret-token-xyz",
			UpdateLibrary: true,
			MapFrom:       "/media/movies",
			MapTo:         "/plex/movies",
		},
	}

	n, err := NewNotifier(cfg)
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	if err := n.Test(context.Background()); err != nil {
		t.Fatalf("Plex Test: %v", err)
	}

	// Grab should not refresh library
	if err := n.Notify(context.Background(), Event{
		Type:  EventGrab,
		Movie: sampleMovie(),
	}); err != nil {
		t.Fatalf("Plex Notify grab: %v", err)
	}

	// Download should discover section 2 and refresh with mapped path
	if err := n.Notify(context.Background(), Event{
		Type:      EventDownload,
		Movie:     sampleMovie(),
		MovieFile: sampleMovieFile(),
	}); err != nil {
		t.Fatalf("Plex Notify download: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(refreshCalls) != 1 {
		t.Fatalf("expected 1 refresh call, got %v", refreshCalls)
	}
	wantURI := "/library/sections/2/refresh?path=" + url.QueryEscape("/plex/movies/Inception (2010)")
	if refreshCalls[0] != wantURI {
		t.Errorf("refresh URI = %q, want %q", refreshCalls[0], wantURI)
	}
	for _, tok := range receivedTokens {
		if tok != "plex-secret-token-xyz" {
			t.Errorf("X-Plex-Token = %q, want plex-secret-token-xyz", tok)
		}
	}
}

func TestJellyfinNotifier(t *testing.T) {
	var (
		mu             sync.Mutex
		systemInfoHit  bool
		updatedPayload jellyfinMoviesUpdatedRequest
		refreshHit     bool
		gotTokens      []string
		gotAuth        []string
		return404      bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotTokens = append(gotTokens, r.Header.Get("X-Emby-Token"))
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		should404 := return404
		mu.Unlock()

		switch r.URL.Path {
		case "/System/Info":
			mu.Lock()
			systemInfoHit = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ServerName":"Jellyfin"}`))
		case "/Library/Media/Updated":
			if should404 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(raw, &updatedPayload)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/Library/Refresh":
			mu.Lock()
			refreshHit = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host, port := hostAndPortFromURL(t, srv.URL)
	cfg := domain.NotificationConfig{
		ID:      6,
		Kind:    domain.NotificationKindJellyfin,
		Name:    "LocalJellyfin",
		Enabled: true,
		Settings: domain.JellyfinSettings{
			Host:          host,
			Port:          port,
			APIKey:        "jellyfin-secret-api-key",
			UpdateLibrary: true,
			MapFrom:       "/media/movies",
			MapTo:         "/jellyfin/movies",
		},
	}

	n, err := NewNotifier(cfg)
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	if err := n.Test(context.Background()); err != nil {
		t.Fatalf("Jellyfin Test: %v", err)
	}
	if err := n.Notify(context.Background(), Event{
		Type:  EventDownload,
		Movie: sampleMovie(),
	}); err != nil {
		t.Fatalf("Jellyfin Notify: %v", err)
	}

	mu.Lock()
	if !systemInfoHit {
		t.Errorf("expected /System/Info to be queried")
	}
	if len(updatedPayload.Updates) != 1 ||
		updatedPayload.Updates[0].Path != "/jellyfin/movies/Inception (2010)" ||
		updatedPayload.Updates[0].UpdateType != "Created" {
		t.Errorf("unexpected updated payload: %#v", updatedPayload)
	}
	return404 = true
	mu.Unlock()

	// Verify /Library/Refresh fallback when /Library/Media/Updated returns 404
	if err := n.Notify(context.Background(), Event{
		Type:  EventMovieDelete,
		Movie: sampleMovie(),
	}); err != nil {
		t.Fatalf("Jellyfin fallback Notify: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !refreshHit {
		t.Errorf("expected /Library/Refresh fallback to be called")
	}
	for _, tok := range gotTokens {
		if tok != "jellyfin-secret-api-key" {
			t.Errorf("X-Emby-Token = %q, want jellyfin-secret-api-key", tok)
		}
	}
	for _, auth := range gotAuth {
		if want := `MediaBrowser Token="jellyfin-secret-api-key"`; auth != want {
			t.Errorf("Authorization = %q, want %q", auth, want)
		}
	}
}

func TestCustomScriptNotifier(t *testing.T) {
	t.Run("env vars and zero shell injection", func(t *testing.T) {
		tmpDir := t.TempDir()
		outFile := filepath.Join(tmpDir, "env.out")
		pwnedFile := filepath.Join(tmpDir, "pwned")
		scriptPath := filepath.Join(tmpDir, "notify.sh")

		scriptBody := "#!/bin/sh\n" +
			"set -eu\n" +
			"{\n" +
			"  printf 'radarr_eventtype=%s\\n' \"${radarr_eventtype:-}\"\n" +
			"  printf 'telecine_eventtype=%s\\n' \"${telecine_eventtype:-}\"\n" +
			"  printf 'radarr_movie_id=%s\\n' \"${radarr_movie_id:-}\"\n" +
			"  printf 'radarr_movie_title=%s\\n' \"${radarr_movie_title:-}\"\n" +
			"  printf 'telecine_movie_title=%s\\n' \"${telecine_movie_title:-}\"\n" +
			"  printf 'radarr_movie_year=%s\\n' \"${radarr_movie_year:-}\"\n" +
			"  printf 'radarr_movie_path=%s\\n' \"${radarr_movie_path:-}\"\n" +
			"  printf 'radarr_movie_tmdbid=%s\\n' \"${radarr_movie_tmdbid:-}\"\n" +
			"  printf 'radarr_movie_imdbid=%s\\n' \"${radarr_movie_imdbid:-}\"\n" +
			"  printf 'radarr_moviefile_path=%s\\n' \"${radarr_moviefile_path:-}\"\n" +
			"  printf 'radarr_moviefile_relativepath=%s\\n' \"${radarr_moviefile_relativepath:-}\"\n" +
			"  printf 'radarr_moviefile_quality=%s\\n' \"${radarr_moviefile_quality:-}\"\n" +
			"  printf 'radarr_moviefile_releasegroup=%s\\n' \"${radarr_moviefile_releasegroup:-}\"\n" +
			"  printf 'radarr_release_title=%s\\n' \"${radarr_release_title:-}\"\n" +
			"  printf 'radarr_download_id=%s\\n' \"${radarr_download_id:-}\"\n" +
			"  printf 'radarr_isupgrade=%s\\n' \"${radarr_isupgrade:-}\"\n" +
			"  printf 'telecine_isupgrade=%s\\n' \"${telecine_isupgrade:-}\"\n" +
			"} > " + outFile + "\n"

		if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}

		cfg := domain.NotificationConfig{
			ID:      7,
			Kind:    domain.NotificationKindCustomScript,
			Name:    "LocalScript",
			Enabled: true,
			Settings: domain.CustomScriptSettings{
				Path: scriptPath,
			},
		}
		n, err := NewNotifier(cfg)
		if err != nil {
			t.Fatalf("NewNotifier: %v", err)
		}

		// Malicious title with command substitution and shell metacharacters.
		maliciousTitle := "$(touch " + pwnedFile + "); `touch " + pwnedFile + "`; rm -rf /"
		movie := sampleMovie()
		movie.Title = maliciousTitle

		err = n.Notify(context.Background(), Event{
			Type:       EventDownload,
			Movie:      movie,
			MovieFile:  sampleMovieFile(),
			Release:    sampleRelease(),
			DownloadID: "dl-777",
			IsUpgrade:  true,
		})
		if err != nil {
			t.Fatalf("Notify: %v", err)
		}

		if _, statErr := os.Stat(pwnedFile); !os.IsNotExist(statErr) {
			t.Fatalf("shell injection occurred: %s exists", pwnedFile)
		}

		raw, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read output file: %v", err)
		}
		got := make(map[string]string)
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if ok {
				got[k] = v
			}
		}

		wantPairs := map[string]string{
			"radarr_eventtype":              "Download",
			"telecine_eventtype":            "Download",
			"radarr_movie_id":               "42",
			"radarr_movie_title":            maliciousTitle,
			"telecine_movie_title":          maliciousTitle,
			"radarr_movie_year":             "2010",
			"radarr_movie_path":             "/media/movies/Inception (2010)",
			"radarr_movie_tmdbid":           "27205",
			"radarr_movie_imdbid":           "tt1375666",
			"radarr_moviefile_path":         "/media/movies/Inception (2010)/Inception (2010) Bluray-1080p.mkv",
			"radarr_moviefile_relativepath": "Inception (2010) Bluray-1080p.mkv",
			"radarr_moviefile_quality":      "Bluray-1080p",
			"radarr_moviefile_releasegroup": "SPARKS",
			"radarr_release_title":          "Inception.2010.1080p.BluRay.x264-SPARKS",
			"radarr_download_id":            "dl-777",
			"radarr_isupgrade":              "true",
			"telecine_isupgrade":            "true",
		}
		for k, want := range wantPairs {
			if got[k] != want {
				t.Errorf("env %s = %q, want %q", k, got[k], want)
			}
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		tmpDir := t.TempDir()
		nonExec := filepath.Join(tmpDir, "not-exec.sh")
		if err := os.WriteFile(nonExec, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}

		for _, tc := range []struct {
			name string
			path string
		}{
			{name: "missing", path: filepath.Join(tmpDir, "missing.sh")},
			{name: "directory", path: tmpDir},
			{name: "not executable", path: nonExec},
		} {
			n, err := NewNotifier(domain.NotificationConfig{
				Kind:     domain.NotificationKindCustomScript,
				Name:     tc.name,
				Enabled:  true,
				Settings: domain.CustomScriptSettings{Path: tc.path},
			})
			if err != nil {
				t.Fatalf("%s NewNotifier: %v", tc.name, err)
			}
			err = n.Test(context.Background())
			if !errors.Is(err, ErrInvalidScript) {
				t.Errorf("%s Test err = %v, want ErrInvalidScript", tc.name, err)
			}
		}
	})

	t.Run("non-zero exit and timeout", func(t *testing.T) {
		tmpDir := t.TempDir()
		failScript := filepath.Join(tmpDir, "fail.sh")
		if err := os.WriteFile(failScript, []byte("#!/bin/sh\necho 'boom stderr' >&2\nexit 3\n"), 0o755); err != nil {
			t.Fatalf("write fail script: %v", err)
		}

		failNotifier, err := NewNotifier(domain.NotificationConfig{
			Kind:     domain.NotificationKindCustomScript,
			Name:     "FailScript",
			Enabled:  true,
			Settings: domain.CustomScriptSettings{Path: failScript},
		})
		if err != nil {
			t.Fatalf("NewNotifier fail: %v", err)
		}
		err = failNotifier.Test(context.Background())
		if err == nil || !strings.Contains(err.Error(), "boom stderr") {
			t.Fatalf("expected stderr in error, got %v", err)
		}

		slowScript := filepath.Join(tmpDir, "slow.sh")
		if err := os.WriteFile(slowScript, []byte("#!/bin/sh\nsleep 2\n"), 0o755); err != nil {
			t.Fatalf("write slow script: %v", err)
		}

		slowNotifier, err := NewNotifier(domain.NotificationConfig{
			Kind:     domain.NotificationKindCustomScript,
			Name:     "SlowScript",
			Enabled:  true,
			Settings: domain.CustomScriptSettings{Path: slowScript},
		}, WithTimeout(60*time.Millisecond))
		if err != nil {
			t.Fatalf("NewNotifier slow: %v", err)
		}
		start := time.Now()
		err = slowNotifier.Test(context.Background())
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if elapsed > 1500*time.Millisecond {
			t.Errorf("timeout took too long: %v", elapsed)
		}
	})

	t.Run("bounded output", func(t *testing.T) {
		tmpDir := t.TempDir()
		noisyScript := filepath.Join(tmpDir, "noisy.sh")
		// Emit >100 KiB to stdout and stderr without blocking.
		body := "#!/bin/sh\ndd if=/dev/zero bs=1024 count=120 2>/dev/null | tr '\\0' 'A'\ndd if=/dev/zero bs=1024 count=120 2>/dev/null | tr '\\0' 'B' >&2\nexit 1\n"
		if err := os.WriteFile(noisyScript, []byte(body), 0o755); err != nil {
			t.Fatalf("write noisy script: %v", err)
		}

		n, err := NewNotifier(domain.NotificationConfig{
			Kind:     domain.NotificationKindCustomScript,
			Name:     "NoisyScript",
			Enabled:  true,
			Settings: domain.CustomScriptSettings{Path: noisyScript},
		}, WithMaxOutputBytes(1024))
		if err != nil {
			t.Fatalf("NewNotifier: %v", err)
		}
		err = n.Test(context.Background())
		if err == nil {
			t.Fatal("expected non-zero exit error")
		}
		if len(err.Error()) > 4096 {
			t.Errorf("error length %d exceeded bounded capture", len(err.Error()))
		}
	})
}

type stubNotifier struct {
	cfg   domain.NotificationConfig
	fn    func(ctx context.Context, event Event) error
	calls atomic.Int32
}

func (s *stubNotifier) Config() domain.NotificationConfig { return s.cfg }
func (s *stubNotifier) Test(ctx context.Context) error    { return nil }
func (s *stubNotifier) Notify(ctx context.Context, event Event) error {
	s.calls.Add(1)
	if s.fn != nil {
		return s.fn(ctx, event)
	}
	return nil
}

func TestDispatcherTriggersTagsConcurrencyAndRedaction(t *testing.T) {
	t.Run("triggers and tags", func(t *testing.T) {
		disabled := &stubNotifier{cfg: domain.NotificationConfig{
			ID: 1, Name: "Disabled", Enabled: false,
			Triggers: domain.NotificationTriggers{OnGrab: true, OnDownload: true},
		}}
		grabOnly := &stubNotifier{cfg: domain.NotificationConfig{
			ID: 2, Name: "GrabTagged", Enabled: true,
			Tags:     []int64{10, 99},
			Triggers: domain.NotificationTriggers{OnGrab: true},
		}}
		downloadOnly := &stubNotifier{cfg: domain.NotificationConfig{
			ID: 3, Name: "DownloadUntagged", Enabled: true,
			Triggers: domain.NotificationTriggers{OnDownload: true},
		}}
		upgradeOnly := &stubNotifier{cfg: domain.NotificationConfig{
			ID: 4, Name: "UpgradeOtherTag", Enabled: true,
			Tags:     []int64{555},
			Triggers: domain.NotificationTriggers{OnUpgrade: true},
		}}
		healthIssueNoWarn := &stubNotifier{cfg: domain.NotificationConfig{
			ID: 5, Name: "HealthErrorsOnly", Enabled: true,
			Triggers: domain.NotificationTriggers{OnHealthIssue: true, IncludeHealthWarnings: false},
		}}
		healthWithWarn := &stubNotifier{cfg: domain.NotificationConfig{
			ID: 6, Name: "HealthAll", Enabled: true,
			Triggers: domain.NotificationTriggers{OnHealthIssue: true, IncludeHealthWarnings: true},
		}}

		d := NewDispatcher([]Notifier{disabled, grabOnly, downloadOnly, upgradeOnly, healthIssueNoWarn, healthWithWarn})
		ctx := context.Background()

		// Grab for movie with tag 10 -> only grabOnly fires
		if err := d.Dispatch(ctx, Event{Type: EventGrab, Movie: sampleMovie()}); err != nil {
			t.Fatalf("Dispatch grab: %v", err)
		}
		if disabled.calls.Load() != 0 || grabOnly.calls.Load() != 1 || downloadOnly.calls.Load() != 0 {
			t.Fatalf("unexpected grab counts: disabled=%d grab=%d download=%d",
				disabled.calls.Load(), grabOnly.calls.Load(), downloadOnly.calls.Load())
		}

		// Download with IsUpgrade=false -> downloadOnly fires
		if err := d.Dispatch(ctx, Event{Type: EventDownload, Movie: sampleMovie(), IsUpgrade: false}); err != nil {
			t.Fatalf("Dispatch download: %v", err)
		}
		if downloadOnly.calls.Load() != 1 {
			t.Fatalf("expected downloadOnly=1, got %d", downloadOnly.calls.Load())
		}

		// Download with IsUpgrade=true -> downloadOnly must NOT fire; upgradeOnly lacks tag 10/20 so must NOT fire
		if err := d.Dispatch(ctx, Event{Type: EventDownload, Movie: sampleMovie(), IsUpgrade: true}); err != nil {
			t.Fatalf("Dispatch upgrade: %v", err)
		}
		if downloadOnly.calls.Load() != 1 || upgradeOnly.calls.Load() != 0 {
			t.Fatalf("unexpected upgrade counts: downloadOnly=%d upgradeOnly=%d",
				downloadOnly.calls.Load(), upgradeOnly.calls.Load())
		}

		// Health warning -> only healthWithWarn fires
		if err := d.Dispatch(ctx, Event{Type: EventHealthIssue, HealthLevel: "warning", HealthMessage: "disk low"}); err != nil {
			t.Fatalf("Dispatch health warning: %v", err)
		}
		if healthIssueNoWarn.calls.Load() != 0 || healthWithWarn.calls.Load() != 1 {
			t.Fatalf("unexpected health warning counts: noWarn=%d withWarn=%d",
				healthIssueNoWarn.calls.Load(), healthWithWarn.calls.Load())
		}

		// Health error -> both fire
		if err := d.Dispatch(ctx, Event{Type: EventHealthIssue, HealthLevel: "error", HealthMessage: "db error"}); err != nil {
			t.Fatalf("Dispatch health error: %v", err)
		}
		if healthIssueNoWarn.calls.Load() != 1 || healthWithWarn.calls.Load() != 2 {
			t.Fatalf("unexpected health error counts: noWarn=%d withWarn=%d",
				healthIssueNoWarn.calls.Load(), healthWithWarn.calls.Load())
		}
	})

	t.Run("concurrent fan-out and error collection", func(t *testing.T) {
		var active atomic.Int32
		var maxSeen atomic.Int32

		recordConcurrency := func() {
			cur := active.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			active.Add(-1)
		}

		stubs := make([]*stubNotifier, 0, 6)
		notifiers := make([]Notifier, 0, 6)
		for i := range 6 {
			idx := i
			sn := &stubNotifier{
				cfg: domain.NotificationConfig{
					ID:       int64(idx + 1),
					Kind:     domain.NotificationKindWebhook,
					Name:     "N" + strconv.Itoa(idx),
					Enabled:  true,
					Triggers: domain.NotificationTriggers{OnGrab: true},
				},
				fn: func(ctx context.Context, event Event) error {
					recordConcurrency()
					if idx == 1 || idx == 4 {
						return errors.New("failed with secret-key-999")
					}
					return nil
				},
			}
			stubs = append(stubs, sn)
			notifiers = append(notifiers, sn)
		}

		redactor := config.NewRedactor("secret-key-999")
		d := NewDispatcher(notifiers, WithMaxConcurrency(2), WithDispatcherRedactor(redactor))

		err := d.Dispatch(context.Background(), Event{Type: EventGrab, Movie: sampleMovie()})
		if err == nil {
			t.Fatal("expected DispatchError")
		}
		var dispErr *DispatchError
		if !errors.As(err, &dispErr) {
			t.Fatalf("expected *DispatchError, got %T", err)
		}
		if len(dispErr.Errors) != 2 {
			t.Fatalf("got %d errors, want 2: %v", len(dispErr.Errors), dispErr)
		}
		if strings.Contains(err.Error(), "secret-key-999") {
			t.Errorf("secret leaked in dispatch error: %q", err.Error())
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Errorf("expected [REDACTED] in error: %q", err.Error())
		}
		for _, sn := range stubs {
			if sn.calls.Load() != 1 {
				t.Errorf("notifier %s calls = %d, want 1", sn.cfg.Name, sn.calls.Load())
			}
		}
		if maxSeen.Load() > 2 {
			t.Errorf("max concurrency = %d, exceeded limit 2", maxSeen.Load())
		}
	})
}

func TestHTTPNotifierSecretRedaction(t *testing.T) {
	// Closed port guarantees a transport error containing the URL or secret if not redacted.
	closedSrv := httptest.NewServer(http.NewServeMux())
	closedURL := closedSrv.URL
	closedSrv.Close()

	// Auth failure server (401 echoing secret to verify status body redaction too).
	authFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("invalid token: " + r.Header.Get("X-Plex-Token") + r.Header.Get("X-Emby-Token")))
	}))
	defer authFailSrv.Close()

	ctx := context.Background()

	// Discord error must redact webhook token
	discordSecret := "discord-ultra-secret-token"
	dn, err := NewNotifier(domain.NotificationConfig{
		Kind:    domain.NotificationKindDiscord,
		Name:    "DiscordErr",
		Enabled: true,
		Settings: domain.DiscordSettings{
			WebhookURL: closedURL + "/api/webhooks/1/" + discordSecret,
		},
	})
	if err != nil {
		t.Fatalf("NewNotifier discord: %v", err)
	}
	err = dn.Test(ctx)
	if err == nil || strings.Contains(err.Error(), discordSecret) {
		t.Errorf("discord secret leaked or nil err: %v", err)
	}

	// Plex error must redact AuthToken
	host, port := hostAndPortFromURL(t, authFailSrv.URL)
	plexSecret := "plex-ultra-secret-token"
	pn, err := NewNotifier(domain.NotificationConfig{
		Kind:    domain.NotificationKindPlex,
		Name:    "PlexErr",
		Enabled: true,
		Settings: domain.PlexSettings{
			Host:      host,
			Port:      port,
			AuthToken: plexSecret,
		},
	})
	if err != nil {
		t.Fatalf("NewNotifier plex: %v", err)
	}
	err = pn.Test(ctx)
	if err == nil || strings.Contains(err.Error(), plexSecret) {
		t.Errorf("plex secret leaked or nil err: %v", err)
	}

	// Jellyfin error must redact APIKey
	jfSecret := "jellyfin-ultra-secret-key"
	jn, err := NewNotifier(domain.NotificationConfig{
		Kind:    domain.NotificationKindJellyfin,
		Name:    "JellyfinErr",
		Enabled: true,
		Settings: domain.JellyfinSettings{
			Host:   host,
			Port:   port,
			APIKey: jfSecret,
		},
	})
	if err != nil {
		t.Fatalf("NewNotifier jellyfin: %v", err)
	}
	err = jn.Test(ctx)
	if err == nil || strings.Contains(err.Error(), jfSecret) {
		t.Errorf("jellyfin secret leaked or nil err: %v", err)
	}

	// Apprise error must redact ConfigurationKey and AuthPassword
	appriseKey := "apprise-secret-cfg-key"
	apprisePass := "apprise-secret-pass"
	an, err := NewNotifier(domain.NotificationConfig{
		Kind:    domain.NotificationKindApprise,
		Name:    "AppriseErr",
		Enabled: true,
		Settings: domain.AppriseSettings{
			ServerURL:        closedURL,
			ConfigurationKey: appriseKey,
			AuthUsername:     "user",
			AuthPassword:     apprisePass,
		},
	})
	if err != nil {
		t.Fatalf("NewNotifier apprise: %v", err)
	}
	err = an.Test(ctx)
	if err == nil || strings.Contains(err.Error(), appriseKey) || strings.Contains(err.Error(), apprisePass) {
		t.Errorf("apprise secret leaked or nil err: %v", err)
	}
}

func TestPlexNotifier_LargeLibrarySectionsPayloadOver4KiB(t *testing.T) {
	type plexLoc struct {
		Path string `json:"path"`
	}
	type plexDir struct {
		Key      string    `json:"key"`
		Title    string    `json:"title"`
		Type     string    `json:"type"`
		Location []plexLoc `json:"Location"`
	}

	// Build a /library/sections JSON payload well over 4 KiB with the matching movie section at the end.
	dirs := make([]plexDir, 0, 51)
	for i := 1; i <= 50; i++ {
		dirs = append(dirs, plexDir{
			Key:      fmt.Sprintf("%d", i),
			Title:    fmt.Sprintf("Archive Library Section %02d With Descriptive Name", i),
			Type:     "show",
			Location: []plexLoc{{Path: fmt.Sprintf("/plex/archive/section-%02d/shows/library-root", i)}},
		})
	}
	dirs = append(dirs, plexDir{
		Key:      "99",
		Title:    "Movies",
		Type:     "movie",
		Location: []plexLoc{{Path: "/plex/movies"}},
	})

	payloadBytes, err := json.Marshal(map[string]any{
		"MediaContainer": map[string]any{
			"Directory": dirs,
		},
	})
	if err != nil {
		t.Fatalf("marshal sections: %v", err)
	}
	if len(payloadBytes) <= maxErrorBodyBytes {
		t.Fatalf("test fixture must exceed %d bytes, got %d", maxErrorBodyBytes, len(payloadBytes))
	}

	var refreshed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payloadBytes)
		case "/library/sections/99/refresh":
			refreshed = append(refreshed, r.URL.RequestURI())
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host, port := hostAndPortFromURL(t, srv.URL)
	n, err := NewNotifier(domain.NotificationConfig{
		ID:      10,
		Kind:    domain.NotificationKindPlex,
		Name:    "LargePlex",
		Enabled: true,
		Settings: domain.PlexSettings{
			Host:          host,
			Port:          port,
			AuthToken:     "plex-token",
			UpdateLibrary: true,
			MapFrom:       "/media/movies",
			MapTo:         "/plex/movies",
		},
	})
	if err != nil {
		t.Fatalf("NewNotifier: %v", err)
	}

	if err := n.Notify(context.Background(), Event{
		Type:  EventDownload,
		Movie: sampleMovie(),
	}); err != nil {
		t.Fatalf("Notify with >4KiB sections payload failed: %v", err)
	}
	if len(refreshed) != 1 || !strings.HasPrefix(refreshed[0], "/library/sections/99/refresh") {
		t.Fatalf("expected section 99 refresh, got %v", refreshed)
	}

	// Verify non-2xx error body remains capped at maxErrorBodyBytes even when caller opts into maxResponseBodyBytes.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("x", maxErrorBodyBytes*3)))
	}))
	defer errSrv.Close()

	status, body, err := doJSONRequestWithLimit(context.Background(), errSrv.Client(), http.MethodGet, errSrv.URL, nil, nil, "", "", maxResponseBodyBytes)
	if err != nil {
		t.Fatalf("doJSONRequestWithLimit error path: %v", err)
	}
	if status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", status)
	}
	if len(body) != maxErrorBodyBytes {
		t.Fatalf("error body length = %d, want %d", len(body), maxErrorBodyBytes)
	}

	// Verify default doJSONRequest caps large 2xx bodies at maxErrorBodyBytes instead of buffering 2 MiB.
	largeOKSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat("y", maxErrorBodyBytes*4)))
	}))
	defer largeOKSrv.Close()

	okStatus, okBody, err := doJSONRequest(context.Background(), largeOKSrv.Client(), http.MethodGet, largeOKSrv.URL, nil, nil, "", "")
	if err != nil {
		t.Fatalf("doJSONRequest 2xx path: %v", err)
	}
	if okStatus != http.StatusOK {
		t.Fatalf("status = %d, want 200", okStatus)
	}
	if len(okBody) != maxErrorBodyBytes {
		t.Fatalf("default 2xx body length = %d, want %d", len(okBody), maxErrorBodyBytes)
	}
}

func TestBuildBaseURLPreservesEscapedPathWithURLBase(t *testing.T) {
	gotEscaped, err := BuildBaseURL("https://server/a%2Fb", 0, true, "plex")
	if err != nil {
		t.Fatalf("BuildBaseURL escaped: %v", err)
	}
	if gotEscaped != "https://server/a%2Fb/plex" {
		t.Fatalf("BuildBaseURL escaped = %q, want %q", gotEscaped, "https://server/a%2Fb/plex")
	}

	gotUnescaped, err := BuildBaseURL("https://server/a/b", 0, true, "plex")
	if err != nil {
		t.Fatalf("BuildBaseURL unescaped: %v", err)
	}
	if gotUnescaped != "https://server/a/b/plex" {
		t.Fatalf("BuildBaseURL unescaped = %q, want %q", gotUnescaped, "https://server/a/b/plex")
	}
	if gotEscaped == gotUnescaped {
		t.Fatalf("expected escaped and unescaped host paths with URLBase to remain distinct")
	}

	gotSpacedBase, err := BuildBaseURL("https://server/a%2Fb/", 0, true, "/my plex/")
	if err != nil {
		t.Fatalf("BuildBaseURL spaced urlBase: %v", err)
	}
	if gotSpacedBase != "https://server/a%2Fb/my%20plex" {
		t.Fatalf("BuildBaseURL spaced urlBase = %q, want %q", gotSpacedBase, "https://server/a%2Fb/my%20plex")
	}
}
