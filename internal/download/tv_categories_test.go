package download

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestExtractCategories(t *testing.T) {
	cases := []struct {
		name      string
		settings  map[string]any
		wantMovie string
		wantTV    string
	}{
		{
			name:      "nil settings",
			settings:  nil,
			wantMovie: "",
			wantTV:    "",
		},
		{
			name:      "radarr and sonarr keys",
			settings:  map[string]any{"movieCategory": "radarr", "tvCategory": "tv-sonarr"},
			wantMovie: "radarr",
			wantTV:    "tv-sonarr",
		},
		{
			name:      "generic category applies to both",
			settings:  map[string]any{"category": "downloads"},
			wantMovie: "downloads",
			wantTV:    "downloads",
		},
		{
			name:      "specific overrides generic",
			settings:  map[string]any{"movieCategory": "movies-4k", "tvCategory": "sonarr", "category": "fallback"},
			wantMovie: "movies-4k",
			wantTV:    "sonarr",
		},
		{
			name:      "tv overrides generic while movie inherits generic",
			settings:  map[string]any{"tvCategory": "tv-hd", "category": "movies"},
			wantMovie: "movies",
			wantTV:    "tv-hd",
		},
		{
			name:      "case insensitive keys and whitespace trimmed",
			settings:  map[string]any{"MovieCategory": " radarr ", "TVCategory": " sonarr ", "ignored": 123},
			wantMovie: "radarr",
			wantTV:    "sonarr",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMovie, gotTV := ExtractCategories(tc.settings)
			if gotMovie != tc.wantMovie || gotTV != tc.wantTV {
				t.Fatalf("ExtractCategories() = (%q, %q), want (%q, %q)", gotMovie, gotTV, tc.wantMovie, tc.wantTV)
			}
		})
	}
}

func TestCategoryForMediaAndCompatibility(t *testing.T) {
	// Single legacy Category field remains compatible for both movies and TV.
	legacyClient, err := NewClient(domain.DownloadClientConfig{
		Kind:     domain.DownloadClientKindQBittorrent,
		Name:     "LegacyQBit",
		Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "radarr"},
	})
	if err != nil {
		t.Fatalf("NewClient legacy: %v", err)
	}
	if got := CategoryForMedia(legacyClient, domain.MediaTypeMovie); got != "radarr" {
		t.Errorf("legacy movie category = %q, want radarr", got)
	}
	if got := CategoryForMedia(legacyClient, domain.MediaTypeSeries); got != "radarr" {
		t.Errorf("legacy series category = %q, want radarr", got)
	}

	// Unified client with separate movie and TV categories.
	dualClient, err := NewClient(domain.DownloadClientConfig{
		Kind:     domain.DownloadClientKindQBittorrent,
		Name:     "DualQBit",
		Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "radarr"},
	}, WithTVCategory("tv-sonarr"))
	if err != nil {
		t.Fatalf("NewClient dual: %v", err)
	}
	if got := CategoryForMedia(dualClient, domain.MediaTypeMovie); got != "radarr" {
		t.Errorf("dual movie category = %q, want radarr", got)
	}
	if got := CategoryForMedia(dualClient, domain.MediaTypeSeries); got != "tv-sonarr" {
		t.Errorf("dual series category = %q, want tv-sonarr", got)
	}

	// WithCategories overrides both cleanly.
	overrideClient, err := NewClient(domain.DownloadClientConfig{
		Kind:     domain.DownloadClientKindTransmission,
		Name:     "OverrideTrans",
		Settings: domain.TransmissionSettings{Host: "localhost", Port: 9091, URLBase: "/transmission/", Category: "old"},
	}, WithCategories("movies-uhd", "tv-anime"))
	if err != nil {
		t.Fatalf("NewClient override: %v", err)
	}
	if got := CategoryForMedia(overrideClient, domain.MediaTypeMovie); got != "movies-uhd" {
		t.Errorf("override movie category = %q, want movies-uhd", got)
	}
	if got := CategoryForMedia(overrideClient, domain.MediaTypeSeries); got != "tv-anime" {
		t.Errorf("override series category = %q, want tv-anime", got)
	}
}

func TestQBittorrentTVCategoriesAndMultiCategoryListing(t *testing.T) {
	var (
		mu             sync.Mutex
		addCategories  []string
		infoCatQueries []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/add":
			_ = r.ParseMultipartForm(4 << 20)
			cat := r.FormValue("category")
			if cat == "" {
				_ = r.ParseForm()
				cat = r.Form.Get("category")
			}
			mu.Lock()
			addCategories = append(addCategories, cat)
			mu.Unlock()
			_, _ = io.WriteString(w, "Ok.")

		case "/api/v2/torrents/info":
			qCat := r.URL.Query().Get("category")
			mu.Lock()
			infoCatQueries = append(infoCatQueries, qCat)
			mu.Unlock()
			all := []map[string]any{
				{"hash": "1111", "name": "Movie.A", "category": "radarr", "size": 1000, "state": "uploading"},
				{"hash": "2222", "name": "Show.S01E01", "category": "tv-sonarr", "size": 500, "state": "downloading"},
				{"hash": "3333", "name": "Anime.01", "category": "tv-anime", "size": 400, "state": "uploading"},
				{"hash": "4444", "name": "Unrelated", "category": "music", "size": 200, "state": "uploading"},
			}
			if qCat != "" {
				var filtered []map[string]any
				for _, item := range all {
					if item["category"] == qCat {
						filtered = append(filtered, item)
					}
				}
				_ = json.NewEncoder(w).Encode(filtered)
				return
			}
			_ = json.NewEncoder(w).Encode(all)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindQBittorrent,
		Name: "DualQBit",
		Settings: domain.QBittorrentSettings{
			Host:     host,
			Port:     port,
			Category: "radarr",
		},
	}, WithTVCategory("tv-sonarr"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	// Add using MediaTypeSeries
	if _, err := client.Add(ctx, AddRequest{
		DownloadURL: "magnet:?xt=urn:btih:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		MediaType:   domain.MediaTypeSeries,
	}); err != nil {
		t.Fatalf("Add series: %v", err)
	}
	// Add using explicit Category override
	if _, err := client.Add(ctx, AddRequest{
		DownloadURL: "magnet:?xt=urn:btih:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
		MediaType:   domain.MediaTypeSeries,
		Category:    "tv-anime",
	}); err != nil {
		t.Fatalf("Add explicit category: %v", err)
	}
	// Add using MediaTypeMovie
	if _, err := client.Add(ctx, AddRequest{
		DownloadURL: "magnet:?xt=urn:btih:CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
		MediaType:   domain.MediaTypeMovie,
	}); err != nil {
		t.Fatalf("Add movie: %v", err)
	}

	// Default GetItems sees both configured categories (radarr + tv-sonarr)
	items, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("GetItems got %d items (%+v), want 2", len(items), items)
	}

	// Single TV category filter uses ?category=tv-sonarr
	tvItems, err := ListForCategories(ctx, client, []string{"tv-sonarr"})
	if err != nil {
		t.Fatalf("ListForCategories(tv): %v", err)
	}
	if len(tvItems) != 1 || tvItems[0].Title != "Show.S01E01" {
		t.Fatalf("tvItems = %+v, want [Show.S01E01]", tvItems)
	}

	// Multiple categories via List(ListOptions)
	multiItems, err := List(ctx, client, ListOptions{Categories: []string{"tv-sonarr", "tv-anime"}})
	if err != nil {
		t.Fatalf("List(multi): %v", err)
	}
	if len(multiItems) != 2 {
		t.Fatalf("multiItems = %+v, want 2 items", multiItems)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(addCategories, []string{"tv-sonarr", "tv-anime", "radarr"}) {
		t.Errorf("addCategories = %v, want [tv-sonarr tv-anime radarr]", addCategories)
	}
	// Single-category query sent ?category=tv-sonarr, while multi-category sent empty query
	if !slices.Contains(infoCatQueries, "tv-sonarr") || !slices.Contains(infoCatQueries, "") {
		t.Errorf("infoCatQueries = %v, expected both 'tv-sonarr' and ''", infoCatQueries)
	}
}

func TestTransmissionTVCategoriesAndListing(t *testing.T) {
	var (
		mu        sync.Mutex
		gotLabels [][]string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(transmissionSessionHeader) != "sid-1" {
			w.Header().Set(transmissionSessionHeader, "sid-1")
			w.WriteHeader(http.StatusConflict)
			return
		}
		var rpcReq struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)

		switch rpcReq.Method {
		case "torrent-add":
			rawLabels, _ := rpcReq.Arguments["labels"].([]any)
			labels := make([]string, 0, len(rawLabels))
			for _, l := range rawLabels {
				if s, ok := l.(string); ok {
					labels = append(labels, s)
				}
			}
			mu.Lock()
			gotLabels = append(gotLabels, labels)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrent-added": map[string]any{"id": 1, "hashString": "abcd"},
				},
			})

		case "torrent-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{"id": 1, "hashString": "11", "name": "Movie.One", "labels": []string{"radarr"}, "status": 6},
						{"id": 2, "hashString": "22", "name": "Series.S01E02", "labels": []string{"tv-sonarr"}, "status": 4},
						{"id": 3, "hashString": "33", "name": "Anime.03", "labels": []string{"anime"}, "status": 6},
					},
				},
			})
		}
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind:     domain.DownloadClientKindTransmission,
		Name:     "Trans",
		Settings: domain.TransmissionSettings{Host: host, Port: port, URLBase: "/transmission/", Category: "radarr"},
	}, WithTVCategory("tv-sonarr"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	if _, err := client.Add(ctx, AddRequest{DownloadURL: "magnet:?xt=urn:btih:1111111111111111111111111111111111111111", MediaType: domain.MediaTypeSeries}); err != nil {
		t.Fatalf("Add series: %v", err)
	}
	if _, err := client.Add(ctx, AddRequest{DownloadURL: "magnet:?xt=urn:btih:2222222222222222222222222222222222222222", Category: "anime"}); err != nil {
		t.Fatalf("Add explicit: %v", err)
	}

	tvItems, err := ListForCategories(ctx, client, []string{"tv-sonarr"})
	if err != nil {
		t.Fatalf("ListForCategories(tv-sonarr): %v", err)
	}
	if len(tvItems) != 1 || tvItems[0].Title != "Series.S01E02" || tvItems[0].Category != "tv-sonarr" {
		t.Fatalf("tvItems = %+v", tvItems)
	}

	allItems, err := ListForCategories(ctx, client, []string{"radarr", "anime"})
	if err != nil {
		t.Fatalf("ListForCategories(radarr, anime): %v", err)
	}
	if len(allItems) != 2 {
		t.Fatalf("allItems = %+v, want 2", allItems)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotLabels) != 2 || !slices.Equal(gotLabels[0], []string{"tv-sonarr"}) || !slices.Equal(gotLabels[1], []string{"anime"}) {
		t.Errorf("gotLabels = %v", gotLabels)
	}
}

func TestSABnzbdAndNZBGetTVCategories(t *testing.T) {
	t.Run("sabnzbd", func(t *testing.T) {
		var gotCats []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch q.Get("mode") {
			case "version":
				_ = json.NewEncoder(w).Encode(map[string]any{"version": "4.3.2"})
			case "get_config":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"config": map[string]any{
						"misc": map[string]any{"complete_dir": "/downloads/complete"},
						"categories": []map[string]any{
							{"name": "radarr", "dir": "movies"},
							{"name": "tv-sonarr", "dir": "tv"},
							{"name": "other", "dir": "other"},
						},
					},
				})
			case "addurl":
				gotCats = append(gotCats, q.Get("cat"))
				_ = json.NewEncoder(w).Encode(map[string]any{"status": true, "nzo_ids": []string{"nzo_1"}})
			case "queue":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"queue": map[string]any{
						"slots": []map[string]any{
							{"nzo_id": "q1", "filename": "Movie.NZB", "cat": "radarr", "status": "Downloading"},
							{"nzo_id": "q2", "filename": "Show.S02E01", "cat": "tv-sonarr", "status": "Queued"},
							{"nzo_id": "q3", "filename": "Ignore.Me", "cat": "other", "status": "Queued"},
						},
					},
				})
			case "history":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"history": map[string]any{
						"slots": []map[string]any{
							{"nzo_id": "h1", "name": "Show.S01E05", "category": "tv-sonarr", "status": "Completed"},
						},
					},
				})
			}
		}))
		defer srv.Close()

		host, port := parseServerHostPort(t, srv.URL)
		client, err := NewClient(domain.DownloadClientConfig{
			Kind:     domain.DownloadClientKindSABnzbd,
			Name:     "SAB",
			Settings: domain.SABnzbdSettings{Host: host, Port: port, APIKey: "k", Category: "radarr"},
		}, WithTVCategory("tv-sonarr"))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		ctx := context.Background()
		info, err := client.Test(ctx)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		if !slices.Contains(info.OutputRoots, "/downloads/complete/movies") || !slices.Contains(info.OutputRoots, "/downloads/complete/tv") {
			t.Fatalf("OutputRoots = %v, want movies and tv roots", info.OutputRoots)
		}

		if _, err := client.Add(ctx, AddRequest{DownloadURL: "https://nzb.example/tv.nzb", MediaType: domain.MediaTypeSeries}); err != nil {
			t.Fatalf("Add series: %v", err)
		}
		if len(gotCats) != 1 || gotCats[0] != "tv-sonarr" {
			t.Fatalf("gotCats = %v, want [tv-sonarr]", gotCats)
		}

		tvOnly, err := ListForCategories(ctx, client, []string{"tv-sonarr"})
		if err != nil {
			t.Fatalf("ListForCategories(tv): %v", err)
		}
		if len(tvOnly) != 2 {
			t.Fatalf("tvOnly = %+v, want 2 items", tvOnly)
		}

		both, err := client.GetItems(ctx)
		if err != nil {
			t.Fatalf("GetItems: %v", err)
		}
		if len(both) != 3 {
			t.Fatalf("GetItems = %+v, want 3 items (radarr + tv-sonarr)", both)
		}
	})

	t.Run("nzbget", func(t *testing.T) {
		var appendCats []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string `json:"method"`
				Params []any  `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "version":
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "21.1"})
			case "status":
				_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"ServerStandBy": false}})
			case "config":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": []map[string]string{
						{"Name": "MainDir", "Value": "/downloads"},
						{"Name": "DestDir", "Value": "${MainDir}/complete"},
						{"Name": "Category1.Name", "Value": "radarr"},
						{"Name": "Category1.DestDir", "Value": "${MainDir}/complete/radarr"},
						{"Name": "Category2.Name", "Value": "tv-sonarr"},
						{"Name": "Category2.DestDir", "Value": "${MainDir}/complete/tv-sonarr"},
					},
				})
			case "append":
				cat, _ := req.Params[2].(string)
				appendCats = append(appendCats, cat)
				_ = json.NewEncoder(w).Encode(map[string]any{"result": 501})
			case "listgroups":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": []map[string]any{
						{"NZBID": 1, "NZBName": "Movie.1", "Category": "radarr", "Status": "DOWNLOADING"},
						{"NZBID": 2, "NZBName": "TV.S01E01", "Category": "tv-sonarr", "Status": "QUEUED"},
					},
				})
			case "history":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": []map[string]any{
						{"NZBID": 3, "Name": "TV.S01E02", "Category": "tv-sonarr", "Status": "SUCCESS/ALL"},
						{"NZBID": 4, "Name": "Other.1", "Category": "other", "Status": "SUCCESS/ALL"},
					},
				})
			}
		}))
		defer srv.Close()

		host, port := parseServerHostPort(t, srv.URL)
		client, err := NewClient(domain.DownloadClientConfig{
			Kind:     domain.DownloadClientKindNZBGet,
			Name:     "NZBGet",
			Settings: domain.NZBGetSettings{Host: host, Port: port, Category: "radarr"},
		}, WithTVCategory("tv-sonarr"))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		ctx := context.Background()
		info, err := client.Test(ctx)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		if !slices.Contains(info.OutputRoots, "/downloads/complete/tv-sonarr") {
			t.Fatalf("OutputRoots = %v, missing tv-sonarr root", info.OutputRoots)
		}

		if _, err := client.Add(ctx, AddRequest{Data: []byte("<nzb/>"), MediaType: domain.MediaTypeSeries}); err != nil {
			t.Fatalf("Add series: %v", err)
		}
		if len(appendCats) != 1 || appendCats[0] != "tv-sonarr" {
			t.Fatalf("appendCats = %v, want [tv-sonarr]", appendCats)
		}

		tvOnly, err := ListForCategories(ctx, client, []string{"tv-sonarr"})
		if err != nil {
			t.Fatalf("ListForCategories(tv): %v", err)
		}
		if len(tvOnly) != 2 {
			t.Fatalf("tvOnly = %+v, want 2 items", tvOnly)
		}
	})
}

func TestBlackholeTVCategoriesAndFiltering(t *testing.T) {
	dropDir := t.TempDir()
	watchDir := t.TempDir()

	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindBlackhole,
		Name: "BlackholeDual",
		Settings: domain.BlackholeSettings{
			Protocol:    domain.ProtocolTorrent,
			Folder:      dropDir,
			WatchFolder: watchDir,
		},
	}, WithCategories("radarr", "tv-sonarr"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	if _, err := client.Add(ctx, AddRequest{
		Filename:  "Show.S01E01.torrent",
		Data:      []byte("tv-torrent"),
		MediaType: domain.MediaTypeSeries,
	}); err != nil {
		t.Fatalf("Add TV: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dropDir, "tv-sonarr", "Show.S01E01.torrent")); err != nil {
		t.Fatalf("expected TV torrent in category subfolder: %v", err)
	}

	if _, err := client.Add(ctx, AddRequest{
		Filename:  "Movie.2024.torrent",
		Data:      []byte("movie-torrent"),
		MediaType: domain.MediaTypeMovie,
	}); err != nil {
		t.Fatalf("Add Movie: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dropDir, "radarr", "Movie.2024.torrent")); err != nil {
		t.Fatalf("expected Movie torrent in category subfolder: %v", err)
	}

	// Reject category traversal
	if _, err := client.Add(ctx, AddRequest{
		Filename: "x.torrent",
		Data:     []byte("x"),
		Category: "../escape",
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for category traversal, got %v", err)
	}

	// Populate watch folders for movie, tv, and unrelated category
	tvWatchDir := filepath.Join(watchDir, "tv-sonarr", "Show.S01E01")
	movieWatchDir := filepath.Join(watchDir, "radarr", "Movie.2024")
	otherWatchDir := filepath.Join(watchDir, "other", "Ignore.Me")
	for _, d := range []string{tvWatchDir, movieWatchDir, otherWatchDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "video.mkv"), []byte("12345"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	tvItems, err := ListForCategories(ctx, client, []string{"tv-sonarr"})
	if err != nil {
		t.Fatalf("ListForCategories(tv): %v", err)
	}
	if len(tvItems) != 1 || tvItems[0].Title != "Show.S01E01" || tvItems[0].Category != "tv-sonarr" {
		t.Fatalf("tvItems = %+v", tvItems)
	}

	allConfigured, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems: %v", err)
	}
	if len(allConfigured) != 2 {
		t.Fatalf("GetItems = %+v, want 2 items (radarr + tv-sonarr)", allConfigured)
	}

	if err := client.RemoveItem(ctx, tvItems[0].DownloadID, true); err != nil {
		t.Fatalf("RemoveItem(tv): %v", err)
	}
	if _, err := os.Stat(tvWatchDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tvWatchDir to be deleted, stat err = %v", err)
	}
}

type stubOnlyClient struct {
	items []DownloadItem
}

func (s *stubOnlyClient) Config() domain.DownloadClientConfig {
	return domain.DownloadClientConfig{
		Kind:     domain.DownloadClientKindQBittorrent,
		Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "radarr"},
	}
}
func (s *stubOnlyClient) Protocol() domain.Protocol { return domain.ProtocolTorrent }
func (s *stubOnlyClient) Test(context.Context) (*ClientInfo, error) {
	return &ClientInfo{}, nil
}
func (s *stubOnlyClient) Add(context.Context, AddRequest) (string, error) { return "", nil }
func (s *stubOnlyClient) GetItems(context.Context) ([]DownloadItem, error) {
	return s.items, nil
}
func (s *stubOnlyClient) RemoveItem(context.Context, string, bool) error   { return nil }
func (s *stubOnlyClient) MarkItemAsImported(context.Context, string) error { return nil }

func TestListForCategoriesFallbackOnPlainClient(t *testing.T) {
	stub := &stubOnlyClient{
		items: []DownloadItem{
			{DownloadID: "1", Title: "M1", Category: "radarr"},
			{DownloadID: "2", Title: "TV1", Category: "tv-sonarr"},
		},
	}

	if got := CategoryForMedia(stub, domain.MediaTypeMovie); got != "radarr" {
		t.Errorf("CategoryForMedia(stub) = %q, want radarr", got)
	}

	tv, err := ListForCategories(context.Background(), stub, []string{"tv-sonarr"})
	if err != nil {
		t.Fatalf("ListForCategories: %v", err)
	}
	if len(tv) != 1 || tv[0].DownloadID != "2" {
		t.Fatalf("tv = %+v, want item 2", tv)
	}
}
