package radarrimport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/radarrimport"
)

func allocateDockerHostPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener addr %T", ln.Addr())
	}
	return addr.Port
}

func doRadarrJSON(t *testing.T, method, urlStr, apiKey string, body any) (int, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, urlStr, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, urlStr, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, urlStr, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, urlStr, err)
	}
	return resp.StatusCode, respBody
}

func setProviderField(schema map[string]any, name string, value any) {
	fields, ok := schema["fields"].([]any)
	if !ok {
		return
	}
	for _, f := range fields {
		fm, ok := f.(map[string]any)
		if !ok {
			continue
		}
		if fn, _ := fm["name"].(string); strings.EqualFold(fn, name) {
			fm["value"] = value
		}
	}
}

func TestDockerE2E_ImportRadarrBackup(t *testing.T) {
	if os.Getenv("TELECINE_DOCKER_E2E") != "1" {
		t.Skip("set TELECINE_DOCKER_E2E=1 to run Docker Radarr migration E2E test")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker binary not found: %v", err)
	}
	if out, err := exec.Command("docker", "compose", "version").CombinedOutput(); err != nil {
		t.Skipf("docker compose unavailable: %v\n%s", err, string(out))
	}

	tmpParent, err := filepath.Abs(filepath.Join("..", "..", "test", "e2e", ".tmp"))
	if err != nil {
		t.Fatalf("resolve .tmp dir: %v", err)
	}
	if err := os.MkdirAll(tmpParent, 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", tmpParent, err)
	}
	baseDir, err := os.MkdirTemp(tmpParent, "radarr-import-e2e-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(baseDir)
	})
	if resolved, rerr := filepath.EvalSymlinks(baseDir); rerr == nil {
		baseDir = resolved
	}
	radarrConfigDir := filepath.Join(baseDir, "radarr-config")
	radarrMoviesDir := filepath.Join(baseDir, "radarr-movies")
	for _, d := range []string{radarrConfigDir, radarrMoviesDir} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	const seededAPIKey = "11223344556677889900aabbccddeeff"
	configXMLContent := fmt.Sprintf(`<Config>
  <BindAddress>*</BindAddress>
  <Port>7878</Port>
  <SslPort>9898</SslPort>
  <EnableSsl>False</EnableSsl>
  <LaunchBrowser>False</LaunchBrowser>
  <ApiKey>%s</ApiKey>
  <AuthenticationMethod>None</AuthenticationMethod>
  <AuthenticationRequired>DisabledForLocalAddresses</AuthenticationRequired>
  <Branch>master</Branch>
  <LogLevel>info</LogLevel>
  <UrlBase></UrlBase>
  <InstanceName>RadarrE2E</InstanceName>
</Config>
`, seededAPIKey)
	if err := os.WriteFile(filepath.Join(radarrConfigDir, "config.xml"), []byte(configXMLContent), 0o666); err != nil {
		t.Fatalf("write config.xml: %v", err)
	}

	port := allocateDockerHostPort(t)
	composePath := filepath.Join(baseDir, "docker-compose.yml")
	composeYAML := fmt.Sprintf(`services:
  radarr:
    image: lscr.io/linuxserver/radarr:latest
    environment:
      - PUID=%d
      - PGID=%d
      - TZ=UTC
    ports:
      - "127.0.0.1:%d:7878"
    volumes:
      - "%s:/config"
      - "%s:/movies"
    extra_hosts:
      - "host.docker.internal:host-gateway"
`, os.Getuid(), os.Getgid(), port, radarrConfigDir, radarrMoviesDir)
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}

	projectName := fmt.Sprintf("telecine-radarr-e2e-%d", time.Now().UnixNano())
	runCompose := func(args ...string) (string, error) {
		full := append([]string{"compose", "-f", composePath, "-p", projectName}, args...)
		out, err := exec.Command("docker", full...).CombinedOutput()
		return string(out), err
	}

	t.Cleanup(func() {
		out, err := runCompose("down", "-v", "--remove-orphans")
		if err != nil {
			t.Logf("docker compose down failed: %v\n%s", err, out)
		}
	})

	if out, err := runCompose("up", "-d", "radarr"); err != nil {
		t.Fatalf("docker compose up radarr failed: %v\n%s", err, out)
	}

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	apiKey := seededAPIKey
	deadline := time.Now().Add(120 * time.Second)
	ready := false
	httpClient := &http.Client{Timeout: 3 * time.Second}
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(filepath.Join(radarrConfigDir, "config.xml")); err == nil {
			var parsed struct {
				ApiKey string `xml:"ApiKey"`
			}
			if xml.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.ApiKey) != "" {
				apiKey = strings.TrimSpace(parsed.ApiKey)
			}
		}
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v3/system/status", nil)
		req.Header.Set("X-Api-Key", apiKey)
		resp, err := httpClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(1 * time.Second)
	}
	if !ready {
		logs, _ := runCompose("logs", "--tail=80", "radarr")
		t.Fatalf("timed out waiting for Radarr container; logs:\n%s", logs)
	}

	// 1. Add Root Folder (/movies inside container).
	status, body := doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/rootfolder", apiKey, map[string]any{
		"path": "/movies",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/rootfolder = %d: %s", status, string(body))
	}

	// 2. Add Tag.
	status, body = doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/tag", apiKey, map[string]any{
		"label": "e2e-4k",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/tag = %d: %s", status, string(body))
	}
	var createdTag struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &createdTag); err != nil {
		t.Fatalf("unmarshal tag: %v", err)
	}

	// 3. Add Custom Format.
	status, body = doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/customformat", apiKey, map[string]any{
		"name":                            "E2E-Remux",
		"includeCustomFormatWhenRenaming": true,
		"specifications": []map[string]any{
			{
				"name":           "Remux",
				"implementation": "ReleaseTitleSpecification",
				"negate":         false,
				"required":       true,
				"fields": []map[string]any{
					{"name": "value", "value": `\bRemux\b`},
				},
			},
		},
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/customformat = %d: %s", status, string(body))
	}
	var createdCF struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &createdCF); err != nil {
		t.Fatalf("unmarshal customformat: %v", err)
	}

	// 4. Add Quality Profile referencing that Custom Format.
	_, schemaBody := doRadarrJSON(t, http.MethodGet, baseURL+"/api/v3/qualityprofile/schema", apiKey, nil)
	var qpSchema map[string]any
	if err := json.Unmarshal(schemaBody, &qpSchema); err != nil {
		t.Fatalf("unmarshal qp schema: %v", err)
	}
	qpSchema["name"] = "E2E-Profile"
	qpSchema["upgradeAllowed"] = true
	qpSchema["cutoff"] = 7 // Bluray-1080p
	if items, ok := qpSchema["items"].([]any); ok {
		for _, item := range items {
			if im, ok := item.(map[string]any); ok {
				im["allowed"] = true
			}
		}
	}
	if fis, ok := qpSchema["formatItems"].([]any); ok {
		for _, fi := range fis {
			if fm, ok := fi.(map[string]any); ok {
				if fid, ok := fm["format"].(float64); ok && int64(fid) == createdCF.ID {
					fm["score"] = 250
				}
			}
		}
	}
	status, body = doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/qualityprofile", apiKey, qpSchema)
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/qualityprofile = %d: %s", status, string(body))
	}
	var createdQP struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &createdQP); err != nil {
		t.Fatalf("unmarshal qualityprofile: %v", err)
	}

	// 5. Add a Movie (using direct movie payload; if Radarr rejects offline metadata, skip movie or verify).
	movieDir := filepath.Join(radarrMoviesDir, "The Matrix (1999)")
	if err := os.MkdirAll(movieDir, 0o777); err != nil {
		t.Fatalf("mkdir movieDir: %v", err)
	}
	status, body = doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/movie", apiKey, map[string]any{
		"title":               "The Matrix",
		"tmdbId":              603,
		"year":                1999,
		"qualityProfileId":    createdQP.ID,
		"rootFolderPath":      "/movies",
		"path":                "/movies/The Matrix (1999)",
		"monitored":           true,
		"minimumAvailability": "released",
		"tags":                []int64{createdTag.ID},
		"addOptions": map[string]any{
			"searchForMovie": false,
		},
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/movie = %d: %s", status, string(body))
	}
	movieAdded := true

	// 6. Start a tiny Torznab server on 0.0.0.0 so Radarr inside Docker validates the indexer cleanly.
	torzLn, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen torznab mock: %v", err)
	}
	torzAddr, ok := torzLn.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected torznab listener addr %T", torzLn.Addr())
	}
	torzSrv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			if r.URL.Query().Get("t") == "caps" {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><caps><server title="MockTorz"/><limits max="100" default="50"/><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q,imdbid,tmdbid"/></searching><categories><category id="2000" name="Movies"/></categories></caps>`))
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel><title>MockTorz</title><item><title>The.Matrix.1999.1080p.BluRay.x264-GRP</title><guid>mock-guid-1</guid><pubDate>Mon, 01 Jan 2024 00:00:00 +0000</pubDate><enclosure url="http://127.0.0.1/mock.torrent" length="2000000000" type="application/x-bittorrent"/><torznab:attr name="seeders" value="10"/><torznab:attr name="peers" value="12"/></item></channel></rss>`))
		}),
	}
	go func() { _ = torzSrv.Serve(torzLn) }()
	t.Cleanup(func() { _ = torzSrv.Close() })

	// Add Torznab Indexer using schema.
	_, idxSchemaBody := doRadarrJSON(t, http.MethodGet, baseURL+"/api/v3/indexer/schema", apiKey, nil)
	var idxSchemas []map[string]any
	if err := json.Unmarshal(idxSchemaBody, &idxSchemas); err != nil {
		t.Fatalf("unmarshal indexer schema: %v", err)
	}
	var torzSchema map[string]any
	for _, s := range idxSchemas {
		if impl, _ := s["implementation"].(string); strings.EqualFold(impl, "Torznab") {
			torzSchema = s
			break
		}
	}
	if torzSchema == nil {
		t.Fatalf("Torznab schema not found")
	}
	torzSchema["name"] = "E2E-Torznab"
	torzSchema["enableRss"] = true
	torzSchema["enableAutomaticSearch"] = true
	torzSchema["enableInteractiveSearch"] = true
	torzSchema["tags"] = []int64{createdTag.ID}
	setProviderField(torzSchema, "baseUrl", fmt.Sprintf("http://host.docker.internal:%d", torzAddr.Port))
	setProviderField(torzSchema, "apiPath", "/api")
	setProviderField(torzSchema, "apiKey", "torz-secret-key")
	status, body = doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/indexer?forceSave=true", apiKey, torzSchema)
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/indexer = %d: %s", status, string(body))
	}

	// 7. Start mock qBittorrent & Deluge endpoints on host.docker.internal so Radarr validates & saves both.
	startMockListener := func(handler http.Handler) int {
		ln, lerr := net.Listen("tcp", "0.0.0.0:0")
		if lerr != nil {
			t.Fatalf("listen mock: %v", lerr)
		}
		addr, ok := ln.Addr().(*net.TCPAddr)
		if !ok {
			t.Fatalf("unexpected listener addr %T", ln.Addr())
		}
		srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: handler}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })
		return addr.Port
	}

	qbitPort := startMockListener(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "mock-sid", Path: "/"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/webapiVersion":
			_, _ = w.Write([]byte("2.9.3"))
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v4.6.5"))
		case "/api/v2/app/preferences":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"save_path":"/downloads","max_ratio_enabled":false,"queueing_enabled":true}`))
		case "/api/v2/torrents/categories":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"radarr":{"name":"radarr","savePath":""},"movies":{"name":"movies","savePath":""}}`))
		case "/api/v2/torrents/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))

	delugePort := startMockListener(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		var res any
		switch req.Method {
		case "auth.login":
			http.SetCookie(w, &http.Cookie{Name: "_session_id", Value: "mock-deluge", Path: "/"})
			res = true
		case "web.connected":
			res = true
		case "system.listMethods":
			res = []string{"daemon.get_version", "label.get_labels", "core.get_config", "web.update_ui"}
		case "daemon.get_version":
			res = "2.1.1"
		case "core.get_config":
			res = map[string]any{"move_completed_path": "/downloads"}
		case "label.get_labels":
			res = []string{"radarr", "movies"}
		case "web.update_ui":
			res = map[string]any{"torrents": map[string]any{}}
		default:
			res = map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": res, "error": nil})
	}))

	// Add qBittorrent AND Deluge download clients.
	_, dcSchemaBody := doRadarrJSON(t, http.MethodGet, baseURL+"/api/v3/downloadclient/schema", apiKey, nil)
	var dcSchemas []map[string]any
	if err := json.Unmarshal(dcSchemaBody, &dcSchemas); err != nil {
		t.Fatalf("unmarshal downloadclient schema: %v", err)
	}
	findDCSchema := func(impl string) map[string]any {
		for _, s := range dcSchemas {
			if im, _ := s["implementation"].(string); strings.EqualFold(im, impl) {
				b, _ := json.Marshal(s)
				var copyMap map[string]any
				_ = json.Unmarshal(b, &copyMap)
				return copyMap
			}
		}
		t.Fatalf("download client schema %q not found", impl)
		return nil
	}

	qbit := findDCSchema("QBittorrent")
	qbit["name"] = "E2E-qBit"
	qbit["enable"] = true
	setProviderField(qbit, "host", "host.docker.internal")
	setProviderField(qbit, "port", qbitPort)
	setProviderField(qbit, "username", "admin")
	setProviderField(qbit, "password", "qbit-pass-123")
	status, body = doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/downloadclient?forceSave=true", apiKey, qbit)
	if status != http.StatusCreated {
		t.Fatalf("POST qBittorrent = %d: %s", status, string(body))
	}

	deluge := findDCSchema("Deluge")
	deluge["name"] = "E2E-Deluge"
	deluge["enable"] = true
	setProviderField(deluge, "host", "host.docker.internal")
	setProviderField(deluge, "port", delugePort)
	setProviderField(deluge, "password", "deluge-pass")
	status, body = doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/downloadclient?forceSave=true", apiKey, deluge)
	if status != http.StatusCreated {
		t.Fatalf("POST Deluge = %d: %s", status, string(body))
	}

	// 8. Trigger Backup command and wait for completion.
	status, body = doRadarrJSON(t, http.MethodPost, baseURL+"/api/v3/command", apiKey, map[string]any{
		"name": "Backup",
	})
	if status != http.StatusCreated && status != http.StatusAccepted {
		t.Fatalf("POST /api/v3/command Backup = %d: %s", status, string(body))
	}
	var cmdResp struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &cmdResp); err != nil {
		t.Fatalf("unmarshal command response: %v", err)
	}
	cmdDone := false
	cmdDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(cmdDeadline) {
		_, cBody := doRadarrJSON(t, http.MethodGet, fmt.Sprintf("%s/api/v3/command/%d", baseURL, cmdResp.ID), apiKey, nil)
		var stResp struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(cBody, &stResp) == nil && stResp.Status == "completed" {
			cmdDone = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !cmdDone {
		t.Fatalf("Radarr Backup command %d did not complete in time", cmdResp.ID)
	}

	// Locate the generated backup zip under Backups/manual/.
	var backupZip string
	walkErr := filepath.WalkDir(filepath.Join(radarrConfigDir, "Backups"), func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), ".zip") {
			backupZip = p
			return errors.New("found")
		}
		return nil
	})
	if backupZip == "" {
		t.Fatalf("no backup zip generated under %s (walk err=%v)", filepath.Join(radarrConfigDir, "Backups"), walkErr)
	}

	// 9. Run telecine radarrimport against the real Radarr backup zip.
	ctx := context.Background()
	st := openTempStore(t)
	rep1, err := radarrimport.Import(ctx, st, radarrimport.Options{
		BackupZipPath:  backupZip,
		PreserveAPIKey: true,
		IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("Import backup zip: %v", err)
	}
	if !rep1.PreservedAPIKey || rep1.ExtractedAPIKey != apiKey {
		t.Fatalf("API key mismatch: got=%q want=%q", rep1.ExtractedAPIKey, apiKey)
	}
	if rep1.RootFolders.Created != 1 || rep1.Tags.Created != 1 || rep1.CustomFormats.Created != 1 ||
		rep1.Indexers.Created != 1 || rep1.DownloadClients.Created != 1 {
		t.Fatalf("unexpected created counts: %+v", rep1)
	}
	if movieAdded && rep1.Movies.Created != 1 {
		t.Fatalf("expected 1 movie imported, got %+v", rep1.Movies)
	}
	if len(rep1.SkippedProviders) != 1 || rep1.SkippedProviders[0].Implementation != "Deluge" {
		t.Fatalf("expected Deluge in skippedProviders, got %+v", rep1.SkippedProviders)
	}

	counts1 := snapshotRowCounts(t, st)

	// 10. Re-run import-radarr and assert 0 duplicates & identical row counts.
	rep2, err := radarrimport.Import(ctx, st, radarrimport.Options{
		BackupZipPath:  backupZip,
		PreserveAPIKey: true,
		IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("second Import backup zip: %v", err)
	}
	counts2 := snapshotRowCounts(t, st)
	if counts1 != counts2 {
		t.Fatalf("row counts changed on 2nd run: %+v vs %+v", counts1, counts2)
	}
	if rep2.Movies.Created != 0 || rep2.CustomFormats.Created != 0 || rep2.QualityProfiles.Created != 0 ||
		rep2.Indexers.Created != 0 || rep2.DownloadClients.Created != 0 || rep2.Tags.Created != 0 {
		t.Fatalf("expected zero created on 2nd run, got %+v", rep2)
	}

	// 11. Also verify live API import against the running Radarr container flags masked secrets.
	stLive := openTempStore(t)
	liveRep, err := radarrimport.Import(ctx, stLive, radarrimport.Options{
		URL:    baseURL,
		APIKey: apiKey,
	})
	if err != nil {
		t.Fatalf("live API import from Docker Radarr: %v", err)
	}
	if len(liveRep.MaskedSecretProviders) < 2 {
		t.Fatalf("expected masked secrets flagged for E2E-Torznab and E2E-qBit, got %+v", liveRep.MaskedSecretProviders)
	}
	if len(liveRep.SkippedProviders) != 1 || liveRep.SkippedProviders[0].Implementation != "Deluge" {
		t.Fatalf("expected Deluge skipped in live API mode, got %+v", liveRep.SkippedProviders)
	}
}
