package download

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestSABnzbdOperations(t *testing.T) {
	const apiKey = "sab-api-key-999"
	var (
		gotAddFileName string
		gotAddFileData string
		gotAddURL      string
		gotDeleted     []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sab/api" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("output") != "json" || q.Get("apikey") != apiKey {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": false,
				"error":  "API Key Incorrect",
			})
			return
		}

		switch q.Get("mode") {
		case "version":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "4.3.2"})

		case "get_config":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"config": map[string]any{
					"misc": map[string]any{"complete_dir": "/downloads/complete"},
					"categories": []map[string]any{
						{"name": "movies", "dir": "movies"},
						{"name": "tv", "dir": "tv"},
					},
				},
			})

		case "addfile":
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				t.Fatalf("ParseMultipartForm: %v", err)
			}
			f, hdr, err := r.FormFile("name")
			if err != nil {
				t.Fatalf("FormFile(name): %v", err)
			}
			b, _ := io.ReadAll(f)
			_ = f.Close()
			gotAddFileName = hdr.Filename
			gotAddFileData = string(b)
			if q.Get("cat") != "movies" || q.Get("priority") != "-2" {
				t.Fatalf("unexpected addfile query: %v", q)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  true,
				"nzo_ids": []string{"SABnzbd_nzo_file_1"},
			})

		case "addurl":
			gotAddURL = q.Get("name")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  true,
				"nzo_ids": []string{"SABnzbd_nzo_url_2"},
			})

		case "queue":
			if q.Get("name") == "delete" {
				id := q.Get("value")
				if id == "SABnzbd_nzo_file_1" {
					gotDeleted = append(gotDeleted, "queue:"+id+":del="+q.Get("del_files"))
					_ = json.NewEncoder(w).Encode(map[string]any{"status": true, "nzo_ids": []string{id}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": false})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"queue": map[string]any{
					"slots": []map[string]any{
						{
							"nzo_id":   "SABnzbd_nzo_q1",
							"filename": "Downloading.Movie",
							"cat":      "movies",
							"mb":       "100.0",
							"mbleft":   "25.0",
							"timeleft": "0:02:30",
							"status":   "Downloading",
						},
						{
							"nzo_id":   "SABnzbd_nzo_other",
							"filename": "Other.Show",
							"cat":      "tv",
							"mb":       "50.0",
							"mbleft":   "50.0",
							"status":   "Queued",
						},
					},
				},
			})

		case "history":
			if q.Get("name") == "delete" {
				id := q.Get("value")
				if id == "SABnzbd_nzo_h1" {
					gotDeleted = append(gotDeleted, "history:"+id+":del="+q.Get("del_files"))
					_ = json.NewEncoder(w).Encode(map[string]any{"status": true, "nzo_ids": []string{id}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": false})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"history": map[string]any{
					"slots": []map[string]any{
						{
							"nzo_id":    "SABnzbd_nzo_h1",
							"name":      "Completed.Movie",
							"category":  "movies",
							"bytes":     int64(2048),
							"storage":   "/downloads/complete/movies/Completed.Movie",
							"status":    "Completed",
							"completed": int64(1700000200),
						},
						{
							"nzo_id":       "SABnzbd_nzo_h2",
							"name":         "Encrypted.Movie",
							"category":     "movies",
							"bytes":        int64(4096),
							"status":       "Failed",
							"fail_message": "Unpacking failed, archive encrypted with password",
						},
					},
				},
			})

		default:
			t.Fatalf("unexpected mode %q", q.Get("mode"))
		}
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindSABnzbd,
		Name: "SABnzbd",
		Settings: domain.SABnzbdSettings{
			Host:     host,
			Port:     port,
			URLBase:  "/sab",
			APIKey:   apiKey,
			Category: "movies",
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()

	info, err := client.Test(ctx)
	if err != nil {
		t.Fatalf("Test() error = %v", err)
	}
	if info.Version != "4.3.2" {
		t.Fatalf("Version = %q, want 4.3.2", info.Version)
	}
	if len(info.OutputRoots) != 2 || info.OutputRoots[0] != "/downloads/complete" || info.OutputRoots[1] != "/downloads/complete/movies" {
		t.Fatalf("OutputRoots = %v", info.OutputRoots)
	}

	// Add file
	id1, err := client.Add(ctx, AddRequest{
		Title:    "Movie.NZB",
		Filename: "Movie.nzb",
		Data:     []byte("<nzb/>"),
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("Add(file) error = %v", err)
	}
	if id1 != "SABnzbd_nzo_file_1" || gotAddFileName != "Movie.nzb" || gotAddFileData != "<nzb/>" {
		t.Fatalf("Add(file) got id=%q name=%q data=%q", id1, gotAddFileName, gotAddFileData)
	}

	// Add URL
	id2, err := client.Add(ctx, AddRequest{
		Title:       "Movie.URL",
		DownloadURL: "https://indexer.example/getnzb/123",
	})
	if err != nil {
		t.Fatalf("Add(url) error = %v", err)
	}
	if id2 != "SABnzbd_nzo_url_2" || gotAddURL != "https://indexer.example/getnzb/123" {
		t.Fatalf("Add(url) got id=%q url=%q", id2, gotAddURL)
	}

	// GetItems combines queue + history & filters category
	items, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems() error = %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}
	if items[0].Status != ItemStatusDownloading || items[0].TotalSize != 100*bytesPerMiB || items[0].RemainingSize != 25*bytesPerMiB {
		t.Fatalf("queue item = %+v", items[0])
	}
	if items[0].RemainingTime == nil || *items[0].RemainingTime != (2*time.Minute+30*time.Second) {
		t.Fatalf("queue item RemainingTime = %v", items[0].RemainingTime)
	}
	if items[1].Status != ItemStatusCompleted || !items[1].CanMoveFiles || !items[1].CanBeRemoved || items[1].OutputPath != "/downloads/complete/movies/Completed.Movie" {
		t.Fatalf("history completed item = %+v", items[1])
	}
	if items[2].Status != ItemStatusFailed || !items[2].IsEncrypted {
		t.Fatalf("history failed item = %+v", items[2])
	}

	// Remove from queue and history
	if err := client.RemoveItem(ctx, "SABnzbd_nzo_file_1", true); err != nil {
		t.Fatalf("RemoveItem(queue) error = %v", err)
	}
	if err := client.RemoveItem(ctx, "SABnzbd_nzo_h1", true); err != nil {
		t.Fatalf("RemoveItem(history) error = %v", err)
	}
	if len(gotDeleted) != 2 || gotDeleted[0] != "queue:SABnzbd_nzo_file_1:del=1" || gotDeleted[1] != "history:SABnzbd_nzo_h1:del=1" {
		t.Fatalf("gotDeleted = %v", gotDeleted)
	}

	// Auth failure maps to ErrAuth
	badClient, err := NewClient(domain.DownloadClientConfig{
		Kind:     domain.DownloadClientKindSABnzbd,
		Name:     "SABBad",
		Settings: domain.SABnzbdSettings{Host: host, Port: port, URLBase: "/sab", APIKey: "wrong"},
	})
	if err != nil {
		t.Fatalf("NewClient(bad): %v", err)
	}
	if _, err := badClient.Test(ctx); !errors.Is(err, ErrAuth) {
		t.Fatalf("Test(bad key) err = %v, want ErrAuth", err)
	}
}

func TestSABnzbdQueueDecimalCommasAndPostProcessing(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("mode") {
		case "queue":
			_, _ = w.Write([]byte(`{
				"queue": {
					"slots": [
						{"nzo_id":"nzo_dl","filename":"Active.Movie","cat":"movies","mb":"14,336.50","mbleft":" 8200.12 ","timeleft":"01:02:03","status":"Downloading"},
						{"nzo_id":"nzo_fetch","filename":"Fetch.Movie","cat":"movies","mb":"4096.00","mbleft":"0","timeleft":"00:00:00","status":"Fetching"},
						{"nzo_id":"nzo_unpack","filename":"Unpack.Movie","cat":"movies","mb":"2048.00","mbleft":"0.00","timeleft":"00:00:00","status":"Extracting"}
					]
				}
			}`))
		case "history":
			_, _ = w.Write([]byte(`{"history":{"slots":[]}}`))
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	host, portStr, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portStr)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind:     domain.DownloadClientKindSABnzbd,
		Name:     "SAB",
		Settings: domain.SABnzbdSettings{Host: host, Port: port, APIKey: "k", Category: "movies"},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	items, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}
	totalMB := 14336.50
	leftMB := 8200.12
	wantTotal := int64(totalMB * bytesPerMiB)
	wantLeft := int64(leftMB * bytesPerMiB)
	if items[0].Status != ItemStatusDownloading || items[0].TotalSize != wantTotal || items[0].RemainingSize != wantLeft {
		t.Fatalf("downloading item = %+v, want total=%d left=%d", items[0], wantTotal, wantLeft)
	}
	if items[0].RemainingTime == nil || *items[0].RemainingTime != (time.Hour+2*time.Minute+3*time.Second) {
		t.Fatalf("downloading RemainingTime = %v", items[0].RemainingTime)
	}
	if items[1].Status != ItemStatusQueued || items[1].TotalSize != 4096*bytesPerMiB || items[1].RemainingSize != 0 {
		t.Fatalf("fetching item = %+v", items[1])
	}
	if items[2].Status != ItemStatusDownloading || items[2].RemainingSize != 0 {
		t.Fatalf("extracting item = %+v", items[2])
	}
}
