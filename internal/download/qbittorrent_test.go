package download

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func bencodeStr(s string) string {
	return strconv.Itoa(len(s)) + ":" + s
}

func buildTestBencodedTorrent(name string) ([]byte, string) {
	info := "d6:lengthi1024e4:name" + bencodeStr(name) + "12:piece lengthi16384e6:pieces" + bencodeStr("01234567890123456789") + "e"
	sum := sha1.Sum([]byte(info))
	full := "d8:announce" + bencodeStr("http://tracker/ann") + "4:info" + info + "e"
	return []byte(full), strings.ToUpper(hex.EncodeToString(sum[:]))
}

func TestQBittorrentAuthAndReauthOn403(t *testing.T) {
	var loginCalls atomic.Int32
	var versionCalls atomic.Int32
	currentCookie := "sid-1"

	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/qbit/api/v2/auth/login":
			if err := r.ParseForm(); err != nil {
				t.Fatalf("parse login form: %v", err)
			}
			if r.Form.Get("username") != "qbituser" || r.Form.Get("password") != "qbitpass" {
				_, _ = io.WriteString(w, "Fails.")
				return
			}
			n := loginCalls.Add(1)
			mu.Lock()
			if n > 1 {
				currentCookie = "sid-2"
			}
			cookieVal := currentCookie
			mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: cookieVal, Path: "/"})
			_, _ = io.WriteString(w, "Ok.")

		case "/qbit/api/v2/app/version":
			c, err := r.Cookie("SID")
			mu.Lock()
			expected := currentCookie
			mu.Unlock()
			if err != nil || c.Value != expected {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if versionCalls.Add(1) == 1 {
				// Simulate session expiry right before the second call.
				mu.Lock()
				currentCookie = "sid-expired"
				mu.Unlock()
			}
			_, _ = io.WriteString(w, "v4.6.5\n")

		case "/qbit/api/v2/app/preferences":
			c, err := r.Cookie("SID")
			mu.Lock()
			expected := currentCookie
			mu.Unlock()
			if err != nil || c.Value != expected {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"save_path": "/downloads/qbit"})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindQBittorrent,
		Name: "qBitMain",
		Settings: domain.QBittorrentSettings{
			Host:     host,
			Port:     port,
			URLBase:  "/qbit/",
			Username: "qbituser",
			Password: "qbitpass",
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// First Test logs in as sid-1, calls app/version (which rotates expected cookie),
	// then app/preferences receives 403, automatically re-logs in as sid-2, and succeeds.
	info, err := client.Test(context.Background())
	if err != nil {
		t.Fatalf("Test() error = %v", err)
	}
	if info.Version != "v4.6.5" {
		t.Fatalf("Version = %q, want v4.6.5", info.Version)
	}
	if len(info.OutputRoots) != 1 || info.OutputRoots[0] != "/downloads/qbit" {
		t.Fatalf("OutputRoots = %v, want [/downloads/qbit]", info.OutputRoots)
	}
	if loginCalls.Load() != 2 {
		t.Fatalf("loginCalls = %d, want 2 (initial + 403 re-auth)", loginCalls.Load())
	}
}

func TestQBittorrentBadCredentialsReturnsErrAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			_, _ = io.WriteString(w, "Fails.")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindQBittorrent,
		Name: "qBitBad",
		Settings: domain.QBittorrentSettings{
			Host:     host,
			Port:     port,
			Username: "admin",
			Password: "wrong",
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := client.Test(context.Background()); !errors.Is(err, ErrAuth) {
		t.Fatalf("Test() err = %v, want ErrAuth", err)
	}
}

func TestQBittorrentAddStatesDeleteAndPostImport(t *testing.T) {
	torrentBytes, wantTorrentHash := buildTestBencodedTorrent("Movie.2024")
	var (
		gotMultipartFilename string
		gotMultipartData     string
		gotCategory          string
		gotPaused            string
		gotStopped           string
		gotSeq               string
		gotFirstLast         string
		gotLayout            string
		gotMagnetURLs        string
		gotDeletedHash       string
		gotDeleteFiles       string
		gotPostImportHash    string
		gotPostImportCat     string
		gotInfoCategoryQuery string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "ok", Path: "/"})
			_, _ = io.WriteString(w, "Ok.")

		case "/api/v2/torrents/add":
			ct := r.Header.Get("Content-Type")
			if strings.HasPrefix(ct, "multipart/form-data") {
				if err := r.ParseMultipartForm(4 << 20); err != nil {
					t.Fatalf("ParseMultipartForm: %v", err)
				}
				f, hdr, err := r.FormFile("torrents")
				if err != nil {
					t.Fatalf("FormFile(torrents): %v", err)
				}
				b, _ := io.ReadAll(f)
				_ = f.Close()
				gotMultipartFilename = hdr.Filename
				gotMultipartData = string(b)
				gotCategory = r.FormValue("category")
				gotPaused = r.FormValue("paused")
				gotStopped = r.FormValue("stopped")
				gotSeq = r.FormValue("sequentialDownload")
				gotFirstLast = r.FormValue("firstLastPiecePrio")
				gotLayout = r.FormValue("contentLayout")
			} else {
				if err := r.ParseForm(); err != nil {
					t.Fatalf("ParseForm: %v", err)
				}
				gotMagnetURLs = r.Form.Get("urls")
			}
			_, _ = io.WriteString(w, "Ok.")

		case "/api/v2/torrents/info":
			gotInfoCategoryQuery = r.URL.Query().Get("category")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":         "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"name":         "Queued.Movie",
					"category":     "movies",
					"size":         int64(1000),
					"amount_left":  int64(1000),
					"eta":          int64(8640000),
					"state":        "queuedDL",
					"save_path":    "/downloads",
					"content_path": "",
					"ratio":        0.0,
					"added_on":     int64(1700000000),
				},
				{
					"hash":         "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
					"name":         "Active.Movie",
					"category":     "movies",
					"size":         int64(2000),
					"amount_left":  int64(500),
					"eta":          int64(120),
					"state":        "downloading",
					"save_path":    "/downloads",
					"content_path": "/downloads/Active.Movie",
					"ratio":        0.2,
				},
				{
					"hash":         "cccccccccccccccccccccccccccccccccccccccc",
					"name":         "Paused.DL.Movie",
					"category":     "movies",
					"size":         int64(2000),
					"amount_left":  int64(500),
					"eta":          int64(-1),
					"state":        "stoppedDL",
					"content_path": "/downloads/Paused.DL.Movie",
				},
				{
					"hash":         "dddddddddddddddddddddddddddddddddddddddd",
					"name":         "Seeding.Movie",
					"category":     "movies",
					"size":         int64(3000),
					"amount_left":  int64(0),
					"eta":          int64(0),
					"state":        "uploading",
					"content_path": "/downloads/Seeding.Movie",
					"ratio":        1.5,
				},
				{
					"hash":         "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
					"name":         "Paused.UP.Movie",
					"category":     "movies",
					"size":         int64(4000),
					"amount_left":  int64(0),
					"eta":          int64(0),
					"state":        "pausedUP",
					"content_path": "/downloads/Paused.UP.Movie",
					"ratio":        2.0,
				},
				{
					"hash":         "ffffffffffffffffffffffffffffffffffffffff",
					"name":         "Missing.Movie",
					"category":     "movies",
					"size":         int64(1000),
					"amount_left":  int64(0),
					"state":        "missingFiles",
					"content_path": "/downloads/Missing.Movie",
				},
				{
					"hash":         "1111111111111111111111111111111111111111",
					"name":         "Error.Movie",
					"category":     "movies",
					"size":         int64(1000),
					"amount_left":  int64(1000),
					"state":        "error",
					"content_path": "/downloads/Error.Movie",
				},
			})

		case "/api/v2/torrents/delete":
			_ = r.ParseForm()
			gotDeletedHash = r.Form.Get("hashes")
			gotDeleteFiles = r.Form.Get("deleteFiles")
			w.WriteHeader(http.StatusOK)

		case "/api/v2/torrents/setCategory":
			_ = r.ParseForm()
			gotPostImportHash = r.Form.Get("hashes")
			gotPostImportCat = r.Form.Get("category")
			w.WriteHeader(http.StatusOK)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindQBittorrent,
		Name: "qBit",
		Settings: domain.QBittorrentSettings{
			Host:               host,
			Port:               port,
			Category:           "movies",
			PostImportCategory: "movies-imported",
			SequentialOrder:    true,
			FirstAndLast:       true,
			ContentLayout:      1,
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()

	// 1. Multipart .torrent add + infohash computation
	id, err := client.Add(ctx, AddRequest{
		Title:    "Movie.2024",
		Filename: "Movie.2024.torrent",
		Data:     torrentBytes,
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("Add(torrent) error = %v", err)
	}
	if id != wantTorrentHash {
		t.Fatalf("Add(torrent) id = %q, want %q", id, wantTorrentHash)
	}
	if gotMultipartFilename != "Movie.2024.torrent" || gotMultipartData != string(torrentBytes) {
		t.Fatalf("unexpected multipart file: name=%q len=%d", gotMultipartFilename, len(gotMultipartData))
	}
	if gotCategory != "movies" || gotPaused != "true" || gotStopped != "true" || gotSeq != "true" || gotFirstLast != "true" || gotLayout != "Original" {
		t.Fatalf("unexpected add params: cat=%q paused=%q stopped=%q seq=%q fl=%q layout=%q", gotCategory, gotPaused, gotStopped, gotSeq, gotFirstLast, gotLayout)
	}

	// 2. Magnet URL add (base32 btih)
	// Base32 of 20 zero bytes = AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA -> 40 hex zeros
	magnetID, err := client.Add(ctx, AddRequest{
		DownloadURL: "magnet:?xt=urn:btih:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&dn=ZeroMovie",
	})
	if err != nil {
		t.Fatalf("Add(magnet) error = %v", err)
	}
	if magnetID != strings.Repeat("0", 40) {
		t.Fatalf("Add(magnet) id = %q, want 40 zeros", magnetID)
	}
	if !strings.HasPrefix(gotMagnetURLs, "magnet:?xt=urn:btih:") {
		t.Fatalf("urls form value = %q", gotMagnetURLs)
	}

	// 3. GetItems mapping
	items, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems() error = %v", err)
	}
	if gotInfoCategoryQuery != "movies" {
		t.Fatalf("torrents/info category query = %q, want movies", gotInfoCategoryQuery)
	}
	if len(items) != 7 {
		t.Fatalf("len(items) = %d, want 7", len(items))
	}

	if items[0].Status != ItemStatusQueued || items[0].OutputPath != "/downloads" || items[0].RemainingTime != nil {
		t.Fatalf("item[0] = %+v", items[0])
	}
	if items[0].AddedAt == nil || !items[0].AddedAt.Equal(time.Unix(1700000000, 0).UTC()) {
		t.Fatalf("item[0].AddedAt = %v", items[0].AddedAt)
	}
	if items[1].Status != ItemStatusDownloading || items[1].RemainingTime == nil || *items[1].RemainingTime != 120*time.Second || items[1].OutputPath != "/downloads/Active.Movie" {
		t.Fatalf("item[1] = %+v", items[1])
	}
	if items[2].Status != ItemStatusPaused {
		t.Fatalf("item[2].Status = %q, want paused", items[2].Status)
	}
	if items[3].Status != ItemStatusCompleted || items[3].CanMoveFiles || items[3].CanBeRemoved || items[3].SeedRatio != 1.5 {
		t.Fatalf("item[3] (active seeding) = %+v", items[3])
	}
	if items[4].Status != ItemStatusCompleted || !items[4].CanMoveFiles || !items[4].CanBeRemoved {
		t.Fatalf("item[4] (pausedUP) = %+v", items[4])
	}
	if items[5].Status != ItemStatusWarning {
		t.Fatalf("item[5].Status = %q, want warning", items[5].Status)
	}
	if items[6].Status != ItemStatusFailed {
		t.Fatalf("item[6].Status = %q, want failed", items[6].Status)
	}

	// 4. MarkItemAsImported & RemoveItem
	if err := client.MarkItemAsImported(ctx, "EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE"); err != nil {
		t.Fatalf("MarkItemAsImported() error = %v", err)
	}
	if gotPostImportHash != "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" || gotPostImportCat != "movies-imported" {
		t.Fatalf("setCategory got hash=%q cat=%q", gotPostImportHash, gotPostImportCat)
	}

	if err := client.RemoveItem(ctx, "EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE", true); err != nil {
		t.Fatalf("RemoveItem() error = %v", err)
	}
	if gotDeletedHash != "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" || gotDeleteFiles != "true" {
		t.Fatalf("delete got hash=%q deleteFiles=%q", gotDeletedHash, gotDeleteFiles)
	}
}

func TestQBittorrentV5Login204AndJSONAdd(t *testing.T) {
	torrentBytes, torrentHash := buildTestBencodedTorrent("V5Movie.2026.mkv")
	var failNextAdd atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "QBT_SID_8080", Value: "v5-cookie", Path: "/"})
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/torrents/add":
			if r.Header.Get("Referer") == "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			c, err := r.Cookie("QBT_SID_8080")
			if err != nil || c.Value != "v5-cookie" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if failNextAdd.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"added_torrent_ids": []string{},
					"failure_count":     1,
					"pending_count":     0,
					"success_count":     0,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"added_torrent_ids": []string{strings.ToLower(torrentHash)},
				"failure_count":     0,
				"pending_count":     0,
				"success_count":     1,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindQBittorrent,
		Name: "qBitV5",
		Settings: domain.QBittorrentSettings{
			Host:     host,
			Port:     port,
			Username: "admin",
			Password: "secret",
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	gotID, err := client.Add(context.Background(), AddRequest{
		Title:    "V5Movie.2026",
		Filename: "v5movie.torrent",
		Data:     torrentBytes,
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if gotID != torrentHash {
		t.Fatalf("Add() id = %q, want %q", gotID, torrentHash)
	}

	failNextAdd.Store(true)
	if _, err := client.Add(context.Background(), AddRequest{
		Title:    "V5Movie.2026",
		Filename: "v5movie.torrent",
		Data:     torrentBytes,
	}); !errors.Is(err, ErrRequestFailed) {
		t.Fatalf("expected ErrRequestFailed when failure_count=1, got %v", err)
	}
}

func TestQBittorrent_ContentLayoutMapping(t *testing.T) {
	cases := []struct {
		name       string
		setting    int
		wantLayout string
		wantSet    bool
	}{
		{name: "default_omitted", setting: 0, wantLayout: "", wantSet: false},
		{name: "original", setting: 1, wantLayout: "Original", wantSet: true},
		{name: "subfolder", setting: 2, wantLayout: "Subfolder", wantSet: true},
		{name: "no_subfolder", setting: 3, wantLayout: "NoSubfolder", wantSet: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotLayout string
			var gotSet bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/torrents/add" {
					http.NotFound(w, r)
					return
				}
				if err := r.ParseForm(); err != nil {
					t.Errorf("ParseForm: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				gotLayout = r.Form.Get("contentLayout")
				_, gotSet = r.Form["contentLayout"]
				_, _ = io.WriteString(w, "Ok.")
			}))
			defer srv.Close()

			host, port := parseServerHostPort(t, srv.URL)
			client, err := NewClient(domain.DownloadClientConfig{
				Kind: domain.DownloadClientKindQBittorrent,
				Name: "qBitLayout",
				Settings: domain.QBittorrentSettings{
					Host:          host,
					Port:          port,
					ContentLayout: tc.setting,
				},
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			_, err = client.Add(context.Background(), AddRequest{
				DownloadURL: "magnet:?xt=urn:btih:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&dn=LayoutMovie",
			})
			if err != nil {
				t.Fatalf("Add: %v", err)
			}
			if gotSet != tc.wantSet || gotLayout != tc.wantLayout {
				t.Fatalf("contentLayout = (%q, present=%v), want (%q, present=%v)",
					gotLayout, gotSet, tc.wantLayout, tc.wantSet)
			}
		})
	}
}
