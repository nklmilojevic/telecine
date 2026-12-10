package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type sabItem struct {
	NzoID       string  `json:"nzoId"`
	Name        string  `json:"name"`
	Category    string  `json:"category"`
	Status      string  `json:"status"`
	ActionLine  string  `json:"actionLine,omitempty"`
	FailMessage string  `json:"failMessage,omitempty"`
	MB          float64 `json:"mb"`
	MBLeft      float64 `json:"mbleft"`
	TimeLeft    string  `json:"timeleft"`
	Bytes       int64   `json:"bytes"`
	Storage     string  `json:"storage,omitempty"`
	Completed   int64   `json:"completed,omitempty"`
	InHistory   bool    `json:"inHistory"`
}

// SABAdvanceRequest is the payload for POST /_qa/sab/advance.
type SABAdvanceRequest struct {
	Status      string   `json:"status"`
	ActionLine  string   `json:"actionLine,omitempty"`
	FailMessage string   `json:"failMessage,omitempty"`
	MBLeft      *float64 `json:"mbleft,omitempty"`
	TimeLeft    *string  `json:"timeleft,omitempty"`
	NzoID       string   `json:"nzoId,omitempty"`
	SeasonPack  bool     `json:"seasonPack,omitempty"`
}

// SABServer implements a protocol-accurate SABnzbd HTTP API mock.
type SABServer struct {
	server      *http.Server
	url         string
	port        int
	completeDir string
	fixtures    *MediaFixtures

	mu    sync.Mutex
	seq   int
	items []*sabItem
}

// StartSABServer starts the local SABnzbd mock server on 127.0.0.1:0.
func StartSABServer(completeDir string, fixtures *MediaFixtures) (*SABServer, error) {
	if err := os.MkdirAll(completeDir, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir sab complete dir: %w", err)
	}
	for _, sub := range []string{"movies", "tv-sonarr"} {
		if err := os.MkdirAll(filepath.Join(completeDir, sub), 0o750); err != nil {
			return nil, fmt.Errorf("mkdir sab category dir %q: %w", sub, err)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, fmt.Errorf("unexpected listener addr type %T", ln.Addr())
	}

	s := &SABServer{
		url:         "http://" + ln.Addr().String(),
		port:        tcpAddr.Port,
		completeDir: completeDir,
		fixtures:    fixtures,
		items:       make([]*sabItem, 0),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api", s.handleAPI)
	mux.HandleFunc("/sabnzbd/api", s.handleAPI)

	s.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = s.server.Serve(ln)
	}()

	return s, nil
}

// URL returns the base URL of the SABnzbd mock server.
func (s *SABServer) URL() string {
	return s.url
}

// Port returns the ephemeral TCP port of the SABnzbd mock server.
func (s *SABServer) Port() int {
	return s.port
}

// Close shuts down the SABnzbd mock HTTP server.
func (s *SABServer) Close() error {
	return s.server.Close()
}

func (s *SABServer) handleAPI(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := strings.ToLower(strings.TrimSpace(q.Get("mode")))

	switch mode {
	case "version":
		writeJSON(w, http.StatusOK, map[string]any{"version": "4.3.2"})

	case "get_config":
		writeJSON(w, http.StatusOK, map[string]any{
			"config": map[string]any{
				"misc": map[string]any{
					"complete_dir": s.completeDir,
				},
				"categories": []map[string]any{
					{"name": "*", "dir": ""},
					{"name": "movies", "dir": "movies"},
					{"name": "tv-sonarr", "dir": "tv-sonarr"},
					{"name": "tv", "dir": "tv-sonarr"},
				},
			},
		})

	case "addurl", "addfile":
		s.handleAdd(w, r)

	case "queue":
		if strings.EqualFold(q.Get("name"), "delete") {
			s.handleDelete(w, r, false)
			return
		}
		s.handleQueue(w)

	case "history":
		if strings.EqualFold(q.Get("name"), "delete") {
			s.handleDelete(w, r, true)
			return
		}
		s.handleHistory(w, r)

	case "delete":
		s.handleDeleteAny(w, r)

	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"status": false,
			"error":  fmt.Sprintf("unknown mode %q", mode),
		})
	}
}

func (s *SABServer) handleAdd(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cat := strings.TrimSpace(q.Get("cat"))
	if cat == "" {
		cat = "movies"
	}
	name := strings.TrimSpace(q.Get("nzbname"))
	if name == "" {
		name = strings.TrimSpace(q.Get("name"))
	}

	if r.Method == http.MethodPost {
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if strings.Contains(ct, "multipart/form-data") {
			if err := r.ParseMultipartForm(16 << 20); err == nil {
				if v := strings.TrimSpace(r.FormValue("cat")); v != "" {
					cat = v
				}
				if v := strings.TrimSpace(r.FormValue("nzbname")); v != "" {
					name = v
				}
				if name == "" {
					if _, hdr, ferr := r.FormFile("name"); ferr == nil && hdr != nil {
						name = strings.TrimSuffix(hdr.Filename, ".nzb")
					}
				}
			}
		} else {
			if err := r.ParseForm(); err == nil {
				if v := strings.TrimSpace(r.FormValue("cat")); v != "" && q.Get("cat") == "" {
					cat = v
				}
				if v := strings.TrimSpace(r.FormValue("nzbname")); v != "" && name == "" {
					name = v
				}
			}
		}
	}

	if strings.HasPrefix(name, "http://") || strings.HasPrefix(name, "https://") {
		base := filepath.Base(name)
		name = strings.TrimSuffix(base, ".nzb")
	}
	name = strings.TrimSuffix(strings.TrimSpace(name), ".nzb")

	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("SABnzbd_nzo_%04d", s.seq)
	if name == "" {
		name = fmt.Sprintf("Release.%04d", s.seq)
	}
	item := &sabItem{
		NzoID:    id,
		Name:     name,
		Category: cat,
		Status:   "Downloading",
		MB:       1500.0,
		MBLeft:   1200.0,
		TimeLeft: "00:05:00",
		Bytes:    1500 * 1024 * 1024,
	}
	s.items = append(s.items, item)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  true,
		"nzo_ids": []string{id},
	})
}

func (s *SABServer) handleQueue(w http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()

	slots := make([]map[string]any, 0)
	for _, it := range s.items {
		if it.InHistory {
			continue
		}
		slots = append(slots, map[string]any{
			"nzo_id":   it.NzoID,
			"filename": it.Name,
			"cat":      it.Category,
			"mb":       fmt.Sprintf("%.2f", it.MB),
			"mbleft":   fmt.Sprintf("%.2f", it.MBLeft),
			"timeleft": it.TimeLeft,
			"status":   it.Status,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"queue": map[string]any{
			"slots": slots,
		},
	})
}

func (s *SABServer) handleHistory(w http.ResponseWriter, r *http.Request) {
	limit := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	slots := make([]map[string]any, 0)
	for i := len(s.items) - 1; i >= 0; i-- {
		it := s.items[i]
		if !it.InHistory {
			continue
		}
		slots = append(slots, map[string]any{
			"nzo_id":       it.NzoID,
			"name":         it.Name,
			"category":     it.Category,
			"bytes":        it.Bytes,
			"storage":      it.Storage,
			"status":       it.Status,
			"action_line":  it.ActionLine,
			"fail_message": it.FailMessage,
			"completed":    it.Completed,
		})
		if limit > 0 && len(slots) >= limit {
			break
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"history": map[string]any{
			"slots": slots,
		},
	})
}

func (s *SABServer) handleDelete(w http.ResponseWriter, r *http.Request, historyOnly bool) {
	q := r.URL.Query()
	val := strings.TrimSpace(q.Get("value"))
	delFiles := q.Get("del_files") == "1"

	deleted := s.deleteItems(val, delFiles, true, historyOnly)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  true,
		"nzo_ids": deleted,
	})
}

func (s *SABServer) handleDeleteAny(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	val := strings.TrimSpace(q.Get("value"))
	delFiles := q.Get("del_files") == "1"

	deleted := s.deleteItems(val, delFiles, false, false)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  true,
		"nzo_ids": deleted,
	})
}

func (s *SABServer) deleteItems(value string, delFiles, filterScope, historyOnly bool) []string {
	ids := make(map[string]bool)
	for _, part := range strings.Split(value, ",") {
		if p := strings.TrimSpace(part); p != "" {
			ids[p] = true
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	deleted := make([]string, 0)
	kept := make([]*sabItem, 0, len(s.items))
	for _, it := range s.items {
		match := ids[it.NzoID]
		if match && filterScope && it.InHistory != historyOnly {
			match = false
		}
		if !match {
			kept = append(kept, it)
			continue
		}
		deleted = append(deleted, it.NzoID)
		if delFiles && it.Storage != "" {
			_ = os.RemoveAll(it.Storage)
		}
	}
	s.items = kept
	return deleted
}

// Advance updates a SABnzbd item's state via POST /_qa/sab/advance.
// When status == "Completed", it materializes real ffmpeg MKV files into
// <completeDir>/<cat>/<releaseName>/ with mtime 5 minutes ago.
func (s *SABServer) Advance(req SABAdvanceRequest) (*sabItem, error) {
	status := strings.TrimSpace(req.Status)
	if status == "" {
		return nil, fmt.Errorf("status is required")
	}

	s.mu.Lock()
	var target *sabItem
	if strings.TrimSpace(req.NzoID) != "" {
		for _, it := range s.items {
			if it.NzoID == strings.TrimSpace(req.NzoID) {
				target = it
				break
			}
		}
	} else if len(s.items) > 0 {
		target = s.items[len(s.items)-1]
	}
	if target == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("no matching SABnzbd item found")
	}

	lower := strings.ToLower(status)
	if lower == "completed" {
		catDir := target.Category
		if catDir == "" || catDir == "*" {
			catDir = "movies"
		}
		if strings.EqualFold(catDir, "tv") {
			catDir = "tv-sonarr"
		}
		releaseDir := filepath.Join(s.completeDir, sanitizePathComponent(catDir), sanitizePathComponent(target.Name))
		releaseName := target.Name
		s.mu.Unlock()

		totalBytes, err := s.fixtures.MaterializeRelease(releaseDir, releaseName, req.SeasonPack)
		if err != nil {
			return nil, fmt.Errorf("materialize sab release %q: %w", releaseName, err)
		}

		s.mu.Lock()
		target.Status = status
		target.ActionLine = req.ActionLine
		if req.FailMessage != "" {
			target.FailMessage = req.FailMessage
		}
		target.InHistory = true
		target.Storage = releaseDir
		target.Bytes = totalBytes
		target.MBLeft = 0
		target.TimeLeft = "00:00:00"
		target.Completed = time.Now().UTC().Unix()
		cp := *target
		s.mu.Unlock()
		return &cp, nil
	}

	target.Status = status
	target.ActionLine = req.ActionLine
	if req.FailMessage != "" {
		target.FailMessage = req.FailMessage
	}
	if req.MBLeft != nil {
		target.MBLeft = *req.MBLeft
	}
	if req.TimeLeft != nil {
		target.TimeLeft = *req.TimeLeft
	}
	target.InHistory = lower == "failed" || lower == "running" ||
		lower == "extracting" || lower == "unpacking" || lower == "verifying" ||
		lower == "repairing" || lower == "moving" || req.ActionLine != ""
	cp := *target
	s.mu.Unlock()
	return &cp, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
