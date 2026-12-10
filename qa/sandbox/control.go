package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// SandboxState is returned by GET /_qa/state and printed as the READY {...} JSON line.
type SandboxState struct {
	ControlURL  string      `json:"controlUrl"`
	TelecineURL string      `json:"telecineUrl"`
	SonarrURL   string      `json:"sonarrUrl"`
	SABURL      string      `json:"sabUrl"`
	QBitURL     string      `json:"qbitUrl"`
	IndexerURL  string      `json:"indexerUrl"`
	ChaskiURL   string      `json:"chaskiUrl"`
	APIKey      string      `json:"apiKey"`
	MediaDir    string      `json:"mediaDir"`
	Backups     BackupPaths `json:"backups"`
	TelecinePID int         `json:"telecinePid"`
}

// ControlServer exposes the /_qa/* control endpoints for QA journeys.
type ControlServer struct {
	server     *http.Server
	url        string
	mediaDir   string
	backups    BackupPaths
	fixtures   *MediaFixtures
	sab        *SABServer
	qbit       *QBitServer
	indexer    *IndexerServer
	chaski     *ChaskiServer
	supervisor *TelecineSupervisor
}

// ControlConfig configures ControlServer.
type ControlConfig struct {
	Port       int
	MediaDir   string
	Backups    BackupPaths
	Fixtures   *MediaFixtures
	SAB        *SABServer
	QBit       *QBitServer
	Indexer    *IndexerServer
	Chaski     *ChaskiServer
	Supervisor *TelecineSupervisor
}

// StartControlServer starts the sandbox control HTTP API on 127.0.0.1:<Port>.
func StartControlServer(cfg ControlConfig) (*ControlServer, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Port))
	if err != nil {
		return nil, fmt.Errorf("listen control port %d: %w", cfg.Port, err)
	}

	c := &ControlServer{
		url:        "http://" + ln.Addr().String(),
		mediaDir:   cfg.MediaDir,
		backups:    cfg.Backups,
		fixtures:   cfg.Fixtures,
		sab:        cfg.SAB,
		qbit:       cfg.QBit,
		indexer:    cfg.Indexer,
		chaski:     cfg.Chaski,
		supervisor: cfg.Supervisor,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/_qa/state", c.handleState)
	mux.HandleFunc("/_qa/sab/advance", c.handleSABAdvance)
	mux.HandleFunc("/_qa/qbit/advance", c.handleQBitAdvance)
	mux.HandleFunc("/_qa/manual/drop", c.handleManualDrop)
	mux.HandleFunc("/_qa/webhooks", c.handleWebhooks)
	mux.HandleFunc("/_qa/telecine/restart", c.handleTelecineRestart)
	mux.HandleFunc("/_qa/files", c.handleFiles)

	c.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = c.server.Serve(ln)
	}()

	return c, nil
}

// State returns the current SandboxState snapshot.
func (c *ControlServer) State() SandboxState {
	return SandboxState{
		ControlURL:  c.url,
		TelecineURL: c.supervisor.TelecineURL(),
		SonarrURL:   c.supervisor.SonarrURL(),
		SABURL:      c.sab.URL(),
		QBitURL:     c.qbit.URL(),
		IndexerURL:  c.indexer.URL(),
		ChaskiURL:   c.chaski.URL(),
		APIKey:      c.supervisor.APIKey(),
		MediaDir:    c.mediaDir,
		Backups:     c.backups,
		TelecinePID: c.supervisor.PID(),
	}
}

// Close shuts down the control HTTP server.
func (c *ControlServer) Close() error {
	return c.server.Close()
}

func (c *ControlServer) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, c.State())
}

func (c *ControlServer) handleSABAdvance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req SABAdvanceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	item, err := c.sab.Advance(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (c *ControlServer) handleQBitAdvance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req QBitAdvanceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	item, err := c.qbit.Advance(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (c *ControlServer) handleManualDrop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Filename string `json:"filename"`
		Subdir   string `json:"subdir,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	filename := sanitizePathComponent(req.Filename)
	if filename == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "filename is required"})
		return
	}

	downloadsRoot := filepath.Join(c.mediaDir, "downloads")
	var relParts []string
	for _, seg := range strings.Split(filepath.ToSlash(strings.TrimSpace(req.Subdir)), "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		relParts = append(relParts, sanitizePathComponent(seg))
	}
	targetDir := downloadsRoot
	if len(relParts) > 0 {
		targetDir = filepath.Join(append([]string{downloadsRoot}, relParts...)...)
	}
	dstPath := filepath.Join(targetDir, filename)

	if _, err := c.fixtures.WriteFeatureMKV(dstPath); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	setPastMtime(targetDir)

	writeJSON(w, http.StatusOK, map[string]string{
		"folder": targetDir,
		"path":   dstPath,
	})
}

func (c *ControlServer) handleWebhooks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"webhooks": c.chaski.Webhooks(),
		})
	case http.MethodDelete:
		c.chaski.Clear()
		writeJSON(w, http.StatusOK, map[string]any{
			"cleared":  true,
			"webhooks": []RecordedWebhook{},
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (c *ControlServer) handleTelecineRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pid, err := c.supervisor.Restart(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "restarted",
		"pid":    pid,
	})
}

func (c *ControlServer) handleFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	files, err := WalkMediaFiles(c.mediaDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"files": files,
	})
}
