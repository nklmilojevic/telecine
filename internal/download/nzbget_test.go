package download

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestNZBGetOperations(t *testing.T) {
	var editCalls []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jsonrpc" {
			http.NotFound(w, r)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "nzbuser" || pass != "nzbpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
			ID     int    `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode nzbget rpc: %v", err)
		}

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
					{"Name": "Category1.Name", "Value": "movies"},
					{"Name": "Category1.DestDir", "Value": "${MainDir}/complete/movies"},
					{"Name": "Category2.Name", "Value": "tv"},
					{"Name": "Category2.DestDir", "Value": "${MainDir}/complete/tv"},
				},
			})

		case "append":
			if len(req.Params) < 6 {
				t.Fatalf("append params len = %d", len(req.Params))
			}
			content, _ := req.Params[1].(string)
			if content == base64.StdEncoding.EncodeToString([]byte("<nzb>test</nzb>")) {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": 101})
				return
			}
			if content == "https://indexer.example/nzb/202" {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": 102})
				return
			}
			t.Fatalf("unexpected append content %q", content)

		case "listgroups":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": []map[string]any{
					{
						"NZBID":           101,
						"NZBName":         "Active.NZB",
						"Category":        "movies",
						"DestDir":         "/downloads/incomplete/Active.NZB",
						"Status":          "DOWNLOADING",
						"FileSizeLo":      uint32(2048),
						"FileSizeHi":      uint32(0),
						"RemainingSizeLo": uint32(512),
						"RemainingSizeHi": uint32(0),
						"MinPostTime":     int64(1700000300),
					},
					{
						"NZBID":      999,
						"NZBName":    "Other.TV",
						"Category":   "tv",
						"Status":     "QUEUED",
						"FileSizeMB": 10.0,
					},
				},
			})

		case "history":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": []map[string]any{
					{
						"NZBID":       201,
						"Name":        "Success.Movie",
						"Category":    "movies",
						"DestDir":     "/downloads/complete/movies",
						"FinalDir":    "/downloads/complete/movies/Success.Movie",
						"Status":      "SUCCESS/ALL",
						"FileSizeMB":  100.0,
						"HistoryTime": int64(1700000400),
					},
					{
						"NZBID":    202,
						"Name":     "Encrypted.Movie",
						"Category": "movies",
						"Status":   "FAILURE/PASSWORD",
					},
					{
						"NZBID":    203,
						"Name":     "Deleted.Movie",
						"Category": "movies",
						"Status":   "DELETED/MANUAL",
					},
				},
			})

		case "editqueue":
			cmd, _ := req.Params[0].(string)
			idsRaw, _ := req.Params[2].([]any)
			idNum, _ := idsRaw[0].(float64)
			editCalls = append(editCalls, cmd)
			if cmd == "GroupFinalDelete" && int(idNum) == 101 {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": true})
				return
			}
			if cmd == "HistoryFinalDelete" && int(idNum) == 201 {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": true})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": false})

		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer srv.Close()

	host, port := parseServerHostPort(t, srv.URL)
	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindNZBGet,
		Name: "NZBGet",
		Settings: domain.NZBGetSettings{
			Host:     host,
			Port:     port,
			Username: "nzbuser",
			Password: "nzbpass",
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
	if info.Version != "21.1" {
		t.Fatalf("Version = %q, want 21.1", info.Version)
	}
	if len(info.OutputRoots) != 2 || info.OutputRoots[0] != "/downloads/complete" || info.OutputRoots[1] != "/downloads/complete/movies" {
		t.Fatalf("OutputRoots = %v", info.OutputRoots)
	}

	id1, err := client.Add(ctx, AddRequest{Filename: "Test.nzb", Data: []byte("<nzb>test</nzb>")})
	if err != nil || id1 != "101" {
		t.Fatalf("Add(data) = %q, %v", id1, err)
	}
	id2, err := client.Add(ctx, AddRequest{Title: "URL.nzb", DownloadURL: "https://indexer.example/nzb/202"})
	if err != nil || id2 != "102" {
		t.Fatalf("Add(url) = %q, %v", id2, err)
	}

	items, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems() error = %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("len(items) = %d, want 4", len(items))
	}
	if items[0].Status != ItemStatusDownloading || items[0].TotalSize != 2048 || items[0].RemainingSize != 512 {
		t.Fatalf("group item = %+v", items[0])
	}
	if items[1].Status != ItemStatusCompleted || !items[1].CanMoveFiles || items[1].OutputPath != "/downloads/complete/movies/Success.Movie" {
		t.Fatalf("history success item = %+v", items[1])
	}
	if items[2].Status != ItemStatusFailed || !items[2].IsEncrypted {
		t.Fatalf("history password item = %+v", items[2])
	}
	if items[3].Status != ItemStatusFailed {
		t.Fatalf("history deleted item = %+v", items[3])
	}

	if err := client.RemoveItem(ctx, "101", true); err != nil {
		t.Fatalf("RemoveItem(group) error = %v", err)
	}
	if err := client.RemoveItem(ctx, "201", true); err != nil {
		t.Fatalf("RemoveItem(history) error = %v", err)
	}
	if err := client.RemoveItem(ctx, "404", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoveItem(missing) err = %v, want ErrNotFound", err)
	}

	wantEdits := []string{"GroupFinalDelete", "GroupFinalDelete", "HistoryFinalDelete", "GroupFinalDelete", "HistoryFinalDelete"}
	if len(editCalls) != len(wantEdits) {
		t.Fatalf("editCalls = %v, want %v", editCalls, wantEdits)
	}
}
