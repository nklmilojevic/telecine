package download

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestTransmissionCSRFAndOperations(t *testing.T) {
	const wantSessionID = "csrf-token-42"
	var csrfChallenges atomic.Int32
	var gotSetLabels []string
	var gotRemovedIDs []string
	var gotDeleteLocal bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/transmission/rpc" {
			http.NotFound(w, r)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "rpcuser" || pass != "rpcpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get(transmissionSessionHeader) != wantSessionID {
			csrfChallenges.Add(1)
			w.Header().Set(transmissionSessionHeader, wantSessionID)
			w.WriteHeader(http.StatusConflict)
			return
		}

		var rpcReq struct {
			Method    string          `json:"method"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpcReq); err != nil {
			t.Fatalf("decode rpc req: %v", err)
		}

		switch rpcReq.Method {
		case "session-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"version":      "4.0.5",
					"download-dir": "/downloads/transmission",
				},
			})

		case "torrent-add":
			var args map[string]any
			_ = json.Unmarshal(rpcReq.Arguments, &args)
			if metainfo, hasMeta := args["metainfo"].(string); hasMeta {
				if metainfo != base64.StdEncoding.EncodeToString([]byte("raw-torrent")) {
					t.Fatalf("unexpected metainfo: %q", metainfo)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrent-added": map[string]any{
							"id":         10,
							"name":       "Movie.A",
							"hashString": "abcdef0123456789abcdef0123456789abcdef01",
						},
					},
				})
				return
			}
			// Simulate duplicate torrent response on URL add.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrent-duplicate": map[string]any{
						"id":         11,
						"name":       "Movie.Dup",
						"hashString": "1234567890abcdef1234567890abcdef12345678",
					},
				},
			})

		case "torrent-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{
							"id":            1,
							"hashString":    "aaaa1111",
							"name":          "Downloading.Movie",
							"totalSize":     int64(5000),
							"leftUntilDone": int64(2500),
							"status":        4,
							"eta":           int64(60),
							"downloadDir":   "/downloads/complete",
							"uploadRatio":   0.5,
							"labels":        []string{"movies"},
							"addedDate":     int64(1700000100),
						},
						{
							"id":            2,
							"hashString":    "bbbb2222",
							"name":          "Finished.Stopped.Movie",
							"totalSize":     int64(8000),
							"leftUntilDone": int64(0),
							"status":        0,
							"eta":           int64(-1),
							"downloadDir":   "/downloads/complete",
							"isFinished":    true,
							"percentDone":   1.0,
							"uploadRatio":   2.1,
							"labels":        []string{"movies"},
						},
						{
							"id":            3,
							"hashString":    "cccc3333",
							"name":          "Other.Category",
							"totalSize":     int64(1000),
							"leftUntilDone": int64(0),
							"status":        6,
							"downloadDir":   "/downloads/tv",
							"labels":        []string{"tv"},
						},
						{
							"id":          4,
							"hashString":  "dddd4444",
							"name":        "LocalError.Movie",
							"totalSize":   int64(1000),
							"status":      0,
							"error":       3,
							"errorString": "No data found",
							"downloadDir": "/downloads/complete",
							"labels":      []string{"movies"},
						},
					},
				},
			})

		case "torrent-set":
			var args struct {
				Labels []string `json:"labels"`
			}
			_ = json.Unmarshal(rpcReq.Arguments, &args)
			gotSetLabels = args.Labels
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})

		case "torrent-remove":
			var args struct {
				IDs             []string `json:"ids"`
				DeleteLocalData bool     `json:"delete-local-data"`
			}
			_ = json.Unmarshal(rpcReq.Arguments, &args)
			gotRemovedIDs = args.IDs
			gotDeleteLocal = args.DeleteLocalData
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})

		default:
			t.Fatalf("unexpected rpc method %q", rpcReq.Method)
		}
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindTransmission,
		Name: "Transmission",
		Settings: domain.TransmissionSettings{
			Host:               host,
			Port:               port,
			URLBase:            "/transmission/",
			Username:           "rpcuser",
			Password:           "rpcpass",
			Category:           "movies",
			PostImportCategory: "movies-imported",
			Directory:          "/downloads/movies",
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
	if info.Version != "4.0.5" || len(info.OutputRoots) != 2 {
		t.Fatalf("Test() info = %+v", info)
	}
	if csrfChallenges.Load() != 1 {
		t.Fatalf("csrfChallenges = %d, want 1", csrfChallenges.Load())
	}

	// Add via metainfo
	addedID, err := client.Add(ctx, AddRequest{Data: []byte("raw-torrent")})
	if err != nil {
		t.Fatalf("Add(metainfo) error = %v", err)
	}
	if addedID != "ABCDEF0123456789ABCDEF0123456789ABCDEF01" {
		t.Fatalf("addedID = %q", addedID)
	}

	// Add duplicate via magnet
	dupID, err := client.Add(ctx, AddRequest{DownloadURL: "magnet:?xt=urn:btih:1234567890abcdef1234567890abcdef12345678"})
	if err != nil {
		t.Fatalf("Add(duplicate) error = %v", err)
	}
	if dupID != "1234567890ABCDEF1234567890ABCDEF12345678" {
		t.Fatalf("dupID = %q", dupID)
	}

	items, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems() error = %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3 (tv category filtered out)", len(items))
	}
	if items[0].Status != ItemStatusDownloading || items[0].OutputPath != "/downloads/complete/Downloading.Movie" {
		t.Fatalf("item[0] = %+v", items[0])
	}
	if items[0].RemainingTime == nil || *items[0].RemainingTime != 60*time.Second {
		t.Fatalf("item[0].RemainingTime = %v", items[0].RemainingTime)
	}
	if items[1].Status != ItemStatusCompleted || !items[1].CanMoveFiles || !items[1].CanBeRemoved || items[1].RemainingTime != nil {
		t.Fatalf("item[1] = %+v", items[1])
	}
	if items[2].Status != ItemStatusFailed || items[2].Message != "No data found" {
		t.Fatalf("item[2] = %+v", items[2])
	}

	if err := client.MarkItemAsImported(ctx, "BBBB2222"); err != nil {
		t.Fatalf("MarkItemAsImported() error = %v", err)
	}
	if len(gotSetLabels) != 1 || gotSetLabels[0] != "movies-imported" {
		t.Fatalf("gotSetLabels = %v", gotSetLabels)
	}

	if err := client.RemoveItem(ctx, "BBBB2222", true); err != nil {
		t.Fatalf("RemoveItem() error = %v", err)
	}
	if len(gotRemovedIDs) != 1 || gotRemovedIDs[0] != "bbbb2222" || !gotDeleteLocal {
		t.Fatalf("RemoveItem sent ids=%v deleteLocal=%v", gotRemovedIDs, gotDeleteLocal)
	}
}
