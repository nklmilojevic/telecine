package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RecordedWebhook captures a single webhook delivery received by the Chaski mock server.
type RecordedWebhook struct {
	Path       string `json:"path"`
	ReceivedAt string `json:"receivedAt"`
	Body       any    `json:"body"`
}

// ChaskiServer accepts Telecine/Radarr/Sonarr webhooks and stores them for QA inspection.
type ChaskiServer struct {
	server *http.Server
	url    string

	mu       sync.Mutex
	webhooks []RecordedWebhook
}

// StartChaskiServer starts the local Chaski webhook receiver on 127.0.0.1:0.
func StartChaskiServer() (*ChaskiServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	c := &ChaskiServer{
		url:      "http://" + ln.Addr().String(),
		webhooks: make([]RecordedWebhook, 0),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/hooks/", c.handleHook)
	mux.HandleFunc("/", c.handleHook)

	c.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = c.server.Serve(ln)
	}()

	return c, nil
}

// URL returns the base HTTP URL of the Chaski server.
func (c *ChaskiServer) URL() string {
	return c.url
}

// Close shuts down the Chaski HTTP server.
func (c *ChaskiServer) Close() error {
	return c.server.Close()
}

// Webhooks returns a snapshot copy of all recorded webhooks.
func (c *ChaskiServer) Webhooks() []RecordedWebhook {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]RecordedWebhook, len(c.webhooks))
	copy(out, c.webhooks)
	return out
}

// Clear removes all recorded webhooks.
func (c *ChaskiServer) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.webhooks = make([]RecordedWebhook, 0)
}

func (c *ChaskiServer) handleHook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	var parsed any
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" {
		if jerr := json.Unmarshal(raw, &parsed); jerr != nil {
			parsed = string(raw)
		}
	}

	rec := RecordedWebhook{
		Path:       r.URL.Path,
		ReceivedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Body:       parsed,
	}

	c.mu.Lock()
	c.webhooks = append(c.webhooks, rec)
	c.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}
