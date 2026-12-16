package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// The sandbox turns off every enabled subtitle provider, OpenSubtitles too,
// keeping each one's priority and leaving its settings, such as a custom
// mirror, as they are.
func TestDisableNetworkSubtitleProvidersKeepsPriorityAndSettings(t *testing.T) {
	var mu sync.Mutex
	puts := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "qa-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/subtitles/provider":
			_, _ = io.WriteString(w, `[
				{"kind":"opensubtitlescom","enabled":true,"priority":4,"settings":{"apiKey":"x"}},
				{"kind":"gestdown","enabled":true,"priority":7,"settings":{"baseUrl":"http://mirror.example"}},
				{"kind":"tvsubtitles","enabled":false,"priority":2,"settings":{}}
			]`)
		case r.Method == http.MethodPut:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			puts[filepath.Base(r.URL.Path)] = body
			mu.Unlock()
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "config.yaml"), []byte("api_key: qa-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr, ok := srv.Listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("stub address %v is not TCP", srv.Listener.Addr())
	}
	sup := &TelecineSupervisor{dataDir: dataDir, port: addr.Port}
	if err := sup.DisableNetworkSubtitleProviders(context.Background()); err != nil {
		t.Fatalf("DisableNetworkSubtitleProviders: %v", err)
	}

	want := map[string]float64{"opensubtitlescom": 4, "gestdown": 7}
	if len(puts) != len(want) {
		t.Fatalf("updated providers %v, want only the enabled %v", puts, want)
	}
	for kind, priority := range want {
		body := puts[kind]
		if body == nil || body["enabled"] != false || body["priority"] != priority {
			t.Fatalf("%s update = %v, want enabled false and priority %v", kind, body, priority)
		}
		if _, ok := body["settings"]; ok {
			t.Fatalf("%s update sends settings %v; they must be left as they are", kind, body["settings"])
		}
	}
}
