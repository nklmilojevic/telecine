package main

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type qbitItem struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	Category    string  `json:"category"`
	Size        int64   `json:"size"`
	TotalSize   int64   `json:"total_size"`
	AmountLeft  int64   `json:"amount_left"`
	ETA         int64   `json:"eta"`
	State       string  `json:"state"`
	ContentPath string  `json:"content_path"`
	SavePath    string  `json:"save_path"`
	Ratio       float64 `json:"ratio"`
	AddedOn     int64   `json:"added_on"`
}

// QBitAdvanceRequest is the payload for POST /_qa/qbit/advance.
type QBitAdvanceRequest struct {
	State      string `json:"state"`
	Hash       string `json:"hash,omitempty"`
	SeasonPack bool   `json:"seasonPack,omitempty"`
}

// QBitServer implements a protocol-accurate qBittorrent v2 HTTP API mock.
type QBitServer struct {
	server   *http.Server
	url      string
	port     int
	savePath string
	fixtures *MediaFixtures

	mu    sync.Mutex
	seq   int
	items []*qbitItem
}

// StartQBitServer starts the local qBittorrent mock server on 127.0.0.1:0.
func StartQBitServer(savePath string, fixtures *MediaFixtures) (*QBitServer, error) {
	if err := os.MkdirAll(savePath, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir qbit save path: %w", err)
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

	q := &QBitServer{
		url:      "http://" + ln.Addr().String(),
		port:     tcpAddr.Port,
		savePath: savePath,
		fixtures: fixtures,
		items:    make([]*qbitItem, 0),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/auth/login", q.handleLogin)
	mux.HandleFunc("/api/v2/app/version", q.handleVersion)
	mux.HandleFunc("/api/v2/app/preferences", q.handlePreferences)
	mux.HandleFunc("/api/v2/torrents/categories", q.handleCategories)
	mux.HandleFunc("/api/v2/torrents/add", q.handleAdd)
	mux.HandleFunc("/api/v2/torrents/info", q.handleInfo)
	mux.HandleFunc("/api/v2/torrents/delete", q.handleDelete)
	mux.HandleFunc("/api/v2/torrents/setCategory", q.handleSetCategory)

	q.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = q.server.Serve(ln)
	}()

	return q, nil
}

// URL returns the base HTTP URL of the qBittorrent mock server.
func (q *QBitServer) URL() string {
	return q.url
}

// Port returns the ephemeral TCP port of the qBittorrent mock server.
func (q *QBitServer) Port() int {
	return q.port
}

// Close shuts down the qBittorrent mock server.
func (q *QBitServer) Close() error {
	return q.server.Close()
}

func (q *QBitServer) handleLogin(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:  "SID",
		Value: "qa-qbit-session-id",
		Path:  "/",
	})
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("Ok."))
}

func (q *QBitServer) handleVersion(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("v4.6.7"))
}

func (q *QBitServer) handlePreferences(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"save_path": q.savePath,
	})
}

func (q *QBitServer) handleCategories(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"movies":    map[string]any{"name": "movies", "savePath": ""},
		"radarr":    map[string]any{"name": "radarr", "savePath": ""},
		"tv-sonarr": map[string]any{"name": "tv-sonarr", "savePath": ""},
	})
}

func (q *QBitServer) handleAdd(w http.ResponseWriter, r *http.Request) {
	var (
		category string
		name     string
		hash     string
		paused   bool
		rawData  []byte
		rawURLs  string
	)

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(16 << 20); err == nil {
			category = strings.TrimSpace(r.FormValue("category"))
			paused = strings.EqualFold(r.FormValue("paused"), "true") || strings.EqualFold(r.FormValue("stopped"), "true")
			rawURLs = strings.TrimSpace(r.FormValue("urls"))
			if f, hdr, ferr := r.FormFile("torrents"); ferr == nil {
				rawData, _ = io.ReadAll(io.LimitReader(f, 8<<20))
				_ = f.Close()
				if hdr != nil {
					name = strings.TrimSuffix(hdr.Filename, ".torrent")
				}
			}
		}
	} else {
		if err := r.ParseForm(); err == nil {
			category = strings.TrimSpace(r.FormValue("category"))
			paused = strings.EqualFold(r.FormValue("paused"), "true") || strings.EqualFold(r.FormValue("stopped"), "true")
			rawURLs = strings.TrimSpace(r.FormValue("urls"))
		}
	}

	if len(rawData) > 0 {
		if parsedName, parsedHash, ok := parseSimpleTorrentMeta(rawData); ok {
			if parsedName != "" {
				name = parsedName
			}
			hash = parsedHash
		}
	}

	if rawURLs != "" {
		firstURL := strings.TrimSpace(strings.Split(rawURLs, "\n")[0])
		if strings.HasPrefix(strings.ToLower(firstURL), "magnet:") {
			if u, err := url.Parse(firstURL); err == nil {
				if dn := strings.TrimSpace(u.Query().Get("dn")); dn != "" && name == "" {
					name = dn
				}
				for _, xt := range u.Query()["xt"] {
					lowerXT := strings.ToLower(xt)
					if strings.HasPrefix(lowerXT, "urn:btih:") && hash == "" {
						hash = strings.TrimPrefix(lowerXT, "urn:btih:")
					}
				}
			}
		} else if name == "" {
			if u, err := url.Parse(firstURL); err == nil {
				name = strings.TrimSuffix(filepath.Base(u.Path), ".torrent")
			}
		}
	}

	q.mu.Lock()
	q.seq++
	if name == "" {
		name = fmt.Sprintf("Torrent.Release.%04d", q.seq)
	}
	if hash == "" {
		sum := sha1.Sum([]byte(fmt.Sprintf("%s-%d", name, q.seq)))
		hash = hex.EncodeToString(sum[:])
	}
	hash = strings.ToLower(strings.TrimSpace(hash))

	state := "downloading"
	if paused {
		state = "pausedDL"
	}
	item := &qbitItem{
		Hash:        hash,
		Name:        name,
		Category:    category,
		Size:        1500 * 1024 * 1024,
		TotalSize:   1500 * 1024 * 1024,
		AmountLeft:  1200 * 1024 * 1024,
		ETA:         300,
		State:       state,
		SavePath:    q.savePath,
		ContentPath: filepath.Join(q.savePath, sanitizePathComponent(name)),
		Ratio:       0.0,
		AddedOn:     time.Now().UTC().Unix(),
	}
	q.items = append(q.items, item)
	q.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"added_torrent_ids": []string{hash},
		"success_count":     1,
		"failure_count":     0,
		"pending_count":     0,
	})
}

func (q *QBitServer) handleInfo(w http.ResponseWriter, r *http.Request) {
	catFilter := strings.TrimSpace(r.URL.Query().Get("category"))
	hashFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hashes")))

	q.mu.Lock()
	defer q.mu.Unlock()

	out := make([]qbitItem, 0, len(q.items))
	for _, it := range q.items {
		if catFilter != "" && !strings.EqualFold(it.Category, catFilter) {
			continue
		}
		if hashFilter != "" && !strings.Contains(hashFilter, strings.ToLower(it.Hash)) {
			continue
		}
		out = append(out, *it)
	}
	writeJSON(w, http.StatusOK, out)
}

func (q *QBitServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	hashesRaw := r.FormValue("hashes")
	if hashesRaw == "" {
		hashesRaw = r.URL.Query().Get("hashes")
	}
	delFiles := strings.EqualFold(r.FormValue("deleteFiles"), "true")

	targets := make(map[string]bool)
	for _, h := range strings.Split(hashesRaw, "|") {
		if lh := strings.ToLower(strings.TrimSpace(h)); lh != "" {
			targets[lh] = true
		}
	}

	q.mu.Lock()
	defer q.mu.Unlock()

	kept := make([]*qbitItem, 0, len(q.items))
	for _, it := range q.items {
		if targets["all"] || targets[strings.ToLower(it.Hash)] {
			if delFiles && it.ContentPath != "" {
				_ = os.RemoveAll(it.ContentPath)
			}
			continue
		}
		kept = append(kept, it)
	}
	q.items = kept

	w.WriteHeader(http.StatusOK)
}

func (q *QBitServer) handleSetCategory(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	hashesRaw := r.FormValue("hashes")
	cat := strings.TrimSpace(r.FormValue("category"))

	targets := make(map[string]bool)
	for _, h := range strings.Split(hashesRaw, "|") {
		if lh := strings.ToLower(strings.TrimSpace(h)); lh != "" {
			targets[lh] = true
		}
	}

	q.mu.Lock()
	for _, it := range q.items {
		if targets[strings.ToLower(it.Hash)] {
			it.Category = cat
		}
	}
	q.mu.Unlock()

	w.WriteHeader(http.StatusOK)
}

// Advance updates a qBittorrent item's state via POST /_qa/qbit/advance.
// When state is uploading/pausedUP (or other completed seeding states), it writes real
// ffmpeg MKV files into <qbitDir>/<name>/ with mtime 5 minutes ago.
func (q *QBitServer) Advance(req QBitAdvanceRequest) (*qbitItem, error) {
	state := strings.TrimSpace(req.State)
	if state == "" {
		return nil, fmt.Errorf("state is required")
	}

	q.mu.Lock()
	var target *qbitItem
	if h := strings.ToLower(strings.TrimSpace(req.Hash)); h != "" {
		for _, it := range q.items {
			if strings.ToLower(it.Hash) == h {
				target = it
				break
			}
		}
	} else if len(q.items) > 0 {
		target = q.items[len(q.items)-1]
	}
	if target == nil {
		q.mu.Unlock()
		return nil, fmt.Errorf("no matching qBittorrent item found")
	}

	lower := strings.ToLower(state)
	isCompleted := lower == "uploading" || lower == "pausedup" || lower == "stoppedup" ||
		lower == "stalledup" || lower == "forcedup" || lower == "queuedup"

	if isCompleted {
		releaseDir := filepath.Join(q.savePath, sanitizePathComponent(target.Name))
		releaseName := target.Name
		q.mu.Unlock()

		totalBytes, err := q.fixtures.MaterializeRelease(releaseDir, releaseName, req.SeasonPack)
		if err != nil {
			return nil, fmt.Errorf("materialize qbit release %q: %w", releaseName, err)
		}

		q.mu.Lock()
		target.State = state
		target.ContentPath = releaseDir
		target.Size = totalBytes
		target.TotalSize = totalBytes
		target.AmountLeft = 0
		target.ETA = 8640000
		target.Ratio = 1.5
		cp := *target
		q.mu.Unlock()
		return &cp, nil
	}

	target.State = state
	cp := *target
	q.mu.Unlock()
	return &cp, nil
}

// parseSimpleTorrentMeta extracts info.name and the exact SHA-1 infohash from a
// bencoded v1 .torrent payload generated by our indexer (or standard clients).
func parseSimpleTorrentMeta(data []byte) (name string, infoHash string, ok bool) {
	infoKey := []byte("4:info")
	idx := indexOfBytes(data, infoKey)
	if idx < 0 {
		return "", "", false
	}
	infoStart := idx + len(infoKey)
	infoEnd, valid := skipBencodeValue(data, infoStart)
	if !valid || infoEnd <= infoStart {
		return "", "", false
	}
	infoRaw := data[infoStart:infoEnd]
	sum := sha1.Sum(infoRaw)
	infoHash = hex.EncodeToString(sum[:])

	nameKey := []byte("4:name")
	if nIdx := indexOfBytes(infoRaw, nameKey); nIdx >= 0 {
		pos := nIdx + len(nameKey)
		if s, _, okStr := readBencodeString(infoRaw, pos); okStr {
			name = s
		}
	}
	return name, infoHash, true
}

func indexOfBytes(haystack, needle []byte) int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func readBencodeString(data []byte, pos int) (string, int, bool) {
	if pos >= len(data) || data[pos] < '0' || data[pos] > '9' {
		return "", pos, false
	}
	length := 0
	for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
		length = length*10 + int(data[pos]-'0')
		pos++
	}
	if pos >= len(data) || data[pos] != ':' {
		return "", pos, false
	}
	pos++
	if pos+length > len(data) {
		return "", pos, false
	}
	return string(data[pos : pos+length]), pos + length, true
}

func skipBencodeValue(data []byte, pos int) (int, bool) {
	if pos >= len(data) {
		return pos, false
	}
	switch data[pos] {
	case 'i':
		pos++
		for pos < len(data) && data[pos] != 'e' {
			pos++
		}
		if pos >= len(data) {
			return pos, false
		}
		return pos + 1, true
	case 'l':
		pos++
		for pos < len(data) && data[pos] != 'e' {
			var ok bool
			pos, ok = skipBencodeValue(data, pos)
			if !ok {
				return pos, false
			}
		}
		if pos >= len(data) {
			return pos, false
		}
		return pos + 1, true
	case 'd':
		pos++
		for pos < len(data) && data[pos] != 'e' {
			var ok bool
			_, pos, ok = readBencodeString(data, pos)
			if !ok {
				return pos, false
			}
			pos, ok = skipBencodeValue(data, pos)
			if !ok {
				return pos, false
			}
		}
		if pos >= len(data) {
			return pos, false
		}
		return pos + 1, true
	default:
		_, next, ok := readBencodeString(data, pos)
		return next, ok
	}
}
