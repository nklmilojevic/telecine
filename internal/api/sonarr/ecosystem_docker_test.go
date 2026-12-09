package sonarr

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
	"github.com/nklmilojevic/telecine/internal/store"
)

type liveSonarrEcosystemServer struct {
	t           *testing.T
	srv         *Server
	hostBaseURL string
	dockerURL   string
	apiKey      string
	logBuf      *bytes.Buffer
}

func startLiveSonarrEcosystemServer(t *testing.T, urlBase string) *liveSonarrEcosystemServer {
	t.Helper()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	nowFn := func() time.Time { return time.Now().UTC() }
	var logBuf bytes.Buffer
	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.APIKey = "11112222333344445555666677778888"
	cfg.URLBase = urlBase
	redactor := config.NewRedactor(cfg.Secrets()...)
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&logBuf, nil), redactor))

	seriesSvc := library.NewSeriesService(st, nil, library.WithSeriesClock(nowFn))
	srv, err := NewServer(ServerConfig{
		Config:   &cfg,
		URLBase:  urlBase,
		Store:    st,
		Series:   seriesSvc,
		Redactor: redactor,
		Logger:   logger,
		Now:      nowFn,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("expected *net.TCPAddr, got %T", ln.Addr())
	}

	httpSrv := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if ser := httpSrv.Serve(ln); ser != nil && !errors.Is(ser, http.ErrServerClosed) {
			t.Logf("telecine sonarr http server error: %v", ser)
		}
	}()
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	})

	normBase := strings.TrimRight(urlBase, "/")
	return &liveSonarrEcosystemServer{
		t:           t,
		srv:         srv,
		hostBaseURL: fmt.Sprintf("http://127.0.0.1:%d%s", addr.Port, normBase),
		dockerURL:   fmt.Sprintf("http://host.docker.internal:%d%s", addr.Port, normBase),
		apiKey:      cfg.APIKey,
		logBuf:      &logBuf,
	}
}

type dockerComposeHarness struct {
	t           *testing.T
	composeFile string
	projectName string
	baseDir     string
	env         []string
}

func newDockerComposeHarness(t *testing.T, prefix string, extraEnv ...string) *dockerComposeHarness {
	t.Helper()
	if os.Getenv("TELECINE_DOCKER_E2E") != "1" {
		t.Skip("set TELECINE_DOCKER_E2E=1 to run live Docker Sonarr ecosystem tests")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not found on PATH: %v", err)
	}

	composeFile, err := filepath.Abs(filepath.Join("..", "..", "..", "test", "e2e", "docker-compose.ecosystem.yml"))
	if err != nil {
		t.Fatalf("resolve compose file: %v", err)
	}
	if _, err := os.Stat(composeFile); err != nil {
		t.Fatalf("stat compose file %q: %v", composeFile, err)
	}

	tmpParent := filepath.Join(filepath.Dir(composeFile), ".tmp")
	if err := os.MkdirAll(tmpParent, 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", tmpParent, err)
	}
	baseDir, err := os.MkdirTemp(tmpParent, prefix+"-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(baseDir)
	})
	if resolved, rerr := filepath.EvalSymlinks(baseDir); rerr == nil {
		baseDir = resolved
	}

	env := append(
		os.Environ(),
		fmt.Sprintf("E2E_PUID=%d", os.Getuid()),
		fmt.Sprintf("E2E_PGID=%d", os.Getgid()),
	)
	env = append(env, extraEnv...)

	h := &dockerComposeHarness{
		t:           t,
		composeFile: composeFile,
		projectName: fmt.Sprintf("telecine-%s-%d", prefix, time.Now().UnixNano()),
		baseDir:     baseDir,
		env:         env,
	}

	t.Cleanup(func() {
		out, derr := h.run("--profile", "prowlarr", "--profile", "recyclarr", "down", "-v", "--remove-orphans")
		if derr != nil {
			t.Logf("docker compose down -v warning: %v\n%s", derr, out)
		}
	})

	return h
}

func (d *dockerComposeHarness) run(args ...string) (string, error) {
	fullArgs := append([]string{"compose", "-p", d.projectName, "-f", d.composeFile}, args...)
	cmd := exec.CommandContext(context.Background(), "docker", fullArgs...)
	cmd.Env = d.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func allocateEphemeralDockerPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("expected *net.TCPAddr, got %T", ln.Addr())
	}
	return addr.Port
}

func doEcosystemHTTP(t *testing.T, method, urlStr, apiKey string, body any) (int, []byte) {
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
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s failed: %v", method, urlStr, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, urlStr, err)
	}
	return resp.StatusCode, respBody
}

func setDockerSchemaField(schema map[string]any, fieldName string, val any) {
	fields, ok := schema["fields"].([]any)
	if !ok {
		return
	}
	for _, raw := range fields {
		f, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := f["name"].(string); strings.EqualFold(name, fieldName) {
			f["value"] = val
			return
		}
	}
}

func TestDockerE2E_RecyclarrSonarrSync(t *testing.T) {
	telecine := startLiveSonarrEcosystemServer(t, "/sonarr")

	recyclarrKey := "99998888777766665555444433332222"
	d := newDockerComposeHarness(t, "sonarr-recyclarr", "RECYCLARR_API_KEY="+recyclarrKey)

	recyclarrConfigDir := filepath.Join(d.baseDir, "recyclarr-config")
	if err := os.MkdirAll(recyclarrConfigDir, 0o777); err != nil {
		t.Fatalf("mkdir %q: %v", recyclarrConfigDir, err)
	}
	if err := os.Chmod(recyclarrConfigDir, 0o777); err != nil {
		t.Fatalf("chmod %q: %v", recyclarrConfigDir, err)
	}
	d.env = append(d.env, "RECYCLARR_CONFIG_DIR="+recyclarrConfigDir)

	// Real Sonarr v4 TRaSH Guide Custom Formats + Quality Profile + Series Quality Definition.
	recyclarrYML := fmt.Sprintf(`sonarr:
  telecine-sonarr-e2e:
    base_url: %s
    api_key: %s
    quality_definition:
      type: series
    quality_profiles:
      - name: WEB-1080p
        reset_unmatched_scores:
          enabled: true
        upgrade:
          allowed: true
          until_quality: WEB 1080p
          until_score: 10000
        qualities:
          - name: WEB 1080p
            qualities:
              - WEBDL-1080p
              - WEBRip-1080p
          - name: Bluray-1080p
          - name: HDTV-1080p
    custom_formats:
      - trash_ids:
          - e6258996055b9fbab7e9cb2f75819294  # WEB Tier 01
          - 47435ece6b99a0b477caf360e79ba0bb  # x265 (HD)
          - c9eafd50846d299b862ca9bb6ea91950  # x265
        assign_scores_to:
          - name: WEB-1080p
`, telecine.dockerURL, telecine.apiKey)
	if err := os.WriteFile(filepath.Join(recyclarrConfigDir, "recyclarr.yml"), []byte(recyclarrYML), 0o644); err != nil {
		t.Fatalf("write recyclarr.yml: %v", err)
	}

	if out, err := d.run("--profile", "recyclarr", "up", "-d", "recyclarr"); err != nil {
		t.Fatalf("docker compose up recyclarr failed: %v\n%s", err, out)
	}

	deadline := time.Now().Add(60 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		out, err := d.run("--profile", "recyclarr", "exec", "-T", "recyclarr", "recyclarr", "list", "custom-formats", "sonarr")
		if err == nil && strings.Contains(out, "e6258996055b9fbab7e9cb2f75819294") {
			ready = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !ready {
		logs, _ := d.run("--profile", "recyclarr", "logs", "--tail=100", "recyclarr")
		t.Fatalf("recyclarr server/resources not ready in time; logs:\n%s", logs)
	}

	// Run 1: Initial Sonarr sync.
	out1, err := d.run("--profile", "recyclarr", "exec", "-T", "recyclarr", "recyclarr", "sync", "sonarr", "--log", "debug")
	if err != nil {
		t.Fatalf("recyclarr sync sonarr (1st) failed: %v\noutput:\n%s\ntelecine logs:\n%s", err, out1, telecine.logBuf.String())
	}
	t.Logf("Recyclarr Sonarr 1st sync output:\n%s", out1)

	cfStatus, cfBody := doEcosystemHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/customformat", telecine.apiKey, nil)
	if cfStatus != http.StatusOK {
		t.Fatalf("GET /sonarr/api/v3/customformat status = %d", cfStatus)
	}
	var cfs []CustomFormatResource
	if err := json.Unmarshal(cfBody, &cfs); err != nil {
		t.Fatalf("unmarshal customformats: %v", err)
	}
	if len(cfs) == 0 {
		t.Fatalf("expected >0 custom formats created after 1st sync")
	}
	cfNames := make([]string, 0, len(cfs))
	for _, cf := range cfs {
		cfNames = append(cfNames, cf.Name)
		if len(cf.Specifications) == 0 {
			t.Fatalf("custom format %q synced with 0 specifications", cf.Name)
		}
	}
	for _, wantName := range []string{"WEB Tier 01", "x265 (HD)", "x265"} {
		if !slices.Contains(cfNames, wantName) {
			t.Fatalf("expected TRaSH custom format %q in telecine Sonarr API, got %v", wantName, cfNames)
		}
	}

	qpStatus, qpBody := doEcosystemHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/qualityprofile", telecine.apiKey, nil)
	if qpStatus != http.StatusOK {
		t.Fatalf("GET /sonarr/api/v3/qualityprofile status = %d", qpStatus)
	}
	var qps []QualityProfileResource
	if err := json.Unmarshal(qpBody, &qps); err != nil {
		t.Fatalf("unmarshal qualityprofiles: %v", err)
	}
	var syncedProfile *QualityProfileResource
	for i := range qps {
		if qps[i].Name == "WEB-1080p" {
			syncedProfile = &qps[i]
			break
		}
	}
	if syncedProfile == nil {
		t.Fatalf("expected synced quality profile 'WEB-1080p', got %+v", qps)
	}
	nonZeroScores := 0
	for _, fi := range syncedProfile.FormatItems {
		if fi.Score != 0 {
			nonZeroScores++
		}
	}
	if nonZeroScores == 0 {
		t.Fatalf("expected non-zero custom format scores in synced profile, got %+v", syncedProfile.FormatItems)
	}

	// Run 2: Idempotency check.
	out2, err := d.run("--profile", "recyclarr", "exec", "-T", "recyclarr", "recyclarr", "sync", "sonarr", "--log", "debug")
	if err != nil {
		t.Fatalf("recyclarr sync sonarr (2nd) failed: %v\noutput:\n%s", err, out2)
	}
	t.Logf("Recyclarr Sonarr 2nd sync output:\n%s", out2)

	_, cfBody2 := doEcosystemHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/customformat", telecine.apiKey, nil)
	var cfs2 []CustomFormatResource
	if err := json.Unmarshal(cfBody2, &cfs2); err != nil {
		t.Fatalf("unmarshal customformats after 2nd sync: %v", err)
	}
	if len(cfs2) != len(cfs) {
		t.Fatalf("idempotency violation: custom format count changed from %d to %d", len(cfs), len(cfs2))
	}

	_, qpBody2 := doEcosystemHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/qualityprofile", telecine.apiKey, nil)
	var qps2 []QualityProfileResource
	if err := json.Unmarshal(qpBody2, &qps2); err != nil {
		t.Fatalf("unmarshal qualityprofiles after 2nd sync: %v", err)
	}
	if len(qps2) != len(qps) {
		t.Fatalf("idempotency violation: quality profile count changed from %d to %d", len(qps), len(qps2))
	}
}

func TestDockerE2E_SonarrBackupImport(t *testing.T) {
	if os.Getenv("TELECINE_DOCKER_E2E") != "1" {
		t.Skip("set TELECINE_DOCKER_E2E=1 to run live Docker Sonarr ecosystem tests")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not found on PATH: %v", err)
	}

	tmpParent, err := filepath.Abs(filepath.Join("..", "..", "..", "test", "e2e", ".tmp"))
	if err != nil {
		t.Fatalf("resolve .tmp dir: %v", err)
	}
	if err := os.MkdirAll(tmpParent, 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", tmpParent, err)
	}
	baseDir, err := os.MkdirTemp(tmpParent, "sonarr-backup-e2e-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(baseDir)
	})
	if resolved, rerr := filepath.EvalSymlinks(baseDir); rerr == nil {
		baseDir = resolved
	}

	sonarrConfigDir := filepath.Join(baseDir, "sonarr-config")
	sonarrTVDir := filepath.Join(baseDir, "sonarr-tv")
	for _, dir := range []string{sonarrConfigDir, sonarrTVDir} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatalf("chmod %q: %v", dir, err)
		}
	}

	const seededAPIKey = "11223344556677889900aabbccddeeff"
	configXMLContent := fmt.Sprintf(`<Config>
  <BindAddress>*</BindAddress>
  <Port>8989</Port>
  <SslPort>9898</SslPort>
  <EnableSsl>False</EnableSsl>
  <LaunchBrowser>False</LaunchBrowser>
  <ApiKey>%s</ApiKey>
  <AuthenticationMethod>None</AuthenticationMethod>
  <AuthenticationRequired>DisabledForLocalAddresses</AuthenticationRequired>
  <Branch>main</Branch>
  <LogLevel>info</LogLevel>
  <UrlBase></UrlBase>
  <InstanceName>SonarrE2E</InstanceName>
</Config>
`, seededAPIKey)
	if err := os.WriteFile(filepath.Join(sonarrConfigDir, "config.xml"), []byte(configXMLContent), 0o666); err != nil {
		t.Fatalf("write config.xml: %v", err)
	}

	port := allocateEphemeralDockerPort(t)
	composePath := filepath.Join(baseDir, "docker-compose.yml")
	composeYAML := fmt.Sprintf(`services:
  sonarr:
    image: lscr.io/linuxserver/sonarr:latest
    environment:
      - PUID=%d
      - PGID=%d
      - TZ=UTC
    ports:
      - "127.0.0.1:%d:8989"
    volumes:
      - "%s:/config"
      - "%s:/tv"
    extra_hosts:
      - "host.docker.internal:host-gateway"
`, os.Getuid(), os.Getgid(), port, sonarrConfigDir, sonarrTVDir)
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}

	projectName := fmt.Sprintf("telecine-sonarr-e2e-%d", time.Now().UnixNano())
	runCompose := func(args ...string) (string, error) {
		full := append([]string{"compose", "-f", composePath, "-p", projectName}, args...)
		out, cerr := exec.Command("docker", full...).CombinedOutput()
		return string(out), cerr
	}
	t.Cleanup(func() {
		out, derr := runCompose("down", "-v", "--remove-orphans")
		if derr != nil {
			t.Logf("docker compose down failed: %v\n%s", derr, out)
		}
	})

	if out, uerr := runCompose("up", "-d", "sonarr"); uerr != nil {
		t.Fatalf("docker compose up sonarr failed: %v\n%s", uerr, out)
	}

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	apiKey := seededAPIKey
	deadline := time.Now().Add(120 * time.Second)
	ready := false
	httpClient := &http.Client{Timeout: 3 * time.Second}
	for time.Now().Before(deadline) {
		if raw, rerr := os.ReadFile(filepath.Join(sonarrConfigDir, "config.xml")); rerr == nil {
			var parsed struct {
				ApiKey string `xml:"ApiKey"`
			}
			if xml.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.ApiKey) != "" {
				apiKey = strings.TrimSpace(parsed.ApiKey)
			}
		}
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v3/system/status", nil)
		req.Header.Set("X-Api-Key", apiKey)
		resp, gerr := httpClient.Do(req)
		if gerr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(1 * time.Second)
	}
	if !ready {
		logs, _ := runCompose("logs", "--tail=80", "sonarr")
		t.Fatalf("timed out waiting for Sonarr container; logs:\n%s", logs)
	}

	// 1. Add Root Folder (/tv inside container), Tag, Custom Format, and Quality Profile.
	status, body := doEcosystemHTTP(t, http.MethodPost, baseURL+"/api/v3/rootfolder", apiKey, map[string]any{
		"path": "/tv",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/rootfolder = %d: %s", status, string(body))
	}

	status, body = doEcosystemHTTP(t, http.MethodPost, baseURL+"/api/v3/tag", apiKey, map[string]any{
		"label": "e2e-tv",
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

	status, body = doEcosystemHTTP(t, http.MethodPost, baseURL+"/api/v3/customformat", apiKey, map[string]any{
		"name":                            "E2E-WEB",
		"includeCustomFormatWhenRenaming": true,
		"specifications": []map[string]any{
			{
				"name":           "WEB",
				"implementation": "ReleaseTitleSpecification",
				"negate":         false,
				"required":       true,
				"fields": []map[string]any{
					{"name": "value", "value": `\bWEB\b`},
				},
			},
		},
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/customformat = %d: %s", status, string(body))
	}
	var createdCF struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &createdCF); err != nil {
		t.Fatalf("unmarshal customformat: %v", err)
	}

	_, qpSchemaBody := doEcosystemHTTP(t, http.MethodGet, baseURL+"/api/v3/qualityprofile/schema", apiKey, nil)
	var qpSchema map[string]any
	if err := json.Unmarshal(qpSchemaBody, &qpSchema); err != nil {
		t.Fatalf("unmarshal qp schema: %v", err)
	}
	qpSchema["name"] = "E2E-Sonarr-Profile"
	qpSchema["upgradeAllowed"] = true
	var chosenCutoff any
	if items, ok := qpSchema["items"].([]any); ok {
		for _, item := range items {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			im["allowed"] = true
			if subItems, ok := im["items"].([]any); ok {
				for _, sub := range subItems {
					if sm, ok := sub.(map[string]any); ok {
						sm["allowed"] = true
					}
				}
			}
			if idVal, ok := im["id"].(float64); ok && idVal > 0 {
				chosenCutoff = int(idVal)
			} else if qObj, ok := im["quality"].(map[string]any); ok {
				if qid, ok := qObj["id"].(float64); ok && qid > 0 {
					chosenCutoff = int(qid)
				}
			}
		}
	}
	if chosenCutoff != nil {
		qpSchema["cutoff"] = chosenCutoff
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
	status, body = doEcosystemHTTP(t, http.MethodPost, baseURL+"/api/v3/qualityprofile", apiKey, qpSchema)
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/qualityprofile = %d: %s", status, string(body))
	}

	// 2. Add Torznab Indexer against mock Torznab server on host.docker.internal.
	torzLn, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen torznab mock: %v", err)
	}
	torzAddr, ok := torzLn.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("expected *net.TCPAddr, got %T", torzLn.Addr())
	}
	torzSrv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			if r.URL.Query().Get("t") == "caps" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><caps><server title="MockTorzTV"/><limits max="100" default="50"/><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tvdbid,season,ep"/></searching><categories><category id="5000" name="TV"/></categories></caps>`)
				return
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel><title>MockTorzTV</title><item><title>Breaking.Bad.S01E01.1080p.WEB.x264-GRP</title><guid>mock-tv-1</guid><pubDate>Mon, 01 Jan 2024 00:00:00 +0000</pubDate><enclosure url="http://127.0.0.1/mock.torrent" length="2000000000" type="application/x-bittorrent"/><torznab:attr name="seeders" value="10"/><torznab:attr name="peers" value="12"/></item></channel></rss>`)
		}),
	}
	go func() { _ = torzSrv.Serve(torzLn) }()
	t.Cleanup(func() { _ = torzSrv.Close() })

	_, idxSchemaBody := doEcosystemHTTP(t, http.MethodGet, baseURL+"/api/v3/indexer/schema", apiKey, nil)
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
		t.Fatalf("Torznab schema not found in Sonarr")
	}
	torzSchema["name"] = "E2E-Sonarr-Torznab"
	torzSchema["enableRss"] = true
	torzSchema["enableAutomaticSearch"] = true
	torzSchema["enableInteractiveSearch"] = true
	torzSchema["tags"] = []int64{createdTag.ID}
	setDockerSchemaField(torzSchema, "baseUrl", fmt.Sprintf("http://host.docker.internal:%d", torzAddr.Port))
	setDockerSchemaField(torzSchema, "apiPath", "/api")
	setDockerSchemaField(torzSchema, "apiKey", "sonarr-torz-secret")
	status, body = doEcosystemHTTP(t, http.MethodPost, baseURL+"/api/v3/indexer?forceSave=true", apiKey, torzSchema)
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v3/indexer = %d: %s", status, string(body))
	}

	// 3. Trigger Backup command in Sonarr container and locate the generated .zip.
	status, body = doEcosystemHTTP(t, http.MethodPost, baseURL+"/api/v3/command", apiKey, map[string]any{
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
		_, cBody := doEcosystemHTTP(t, http.MethodGet, fmt.Sprintf("%s/api/v3/command/%d", baseURL, cmdResp.ID), apiKey, nil)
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
		t.Fatalf("Sonarr Backup command %d did not complete in time", cmdResp.ID)
	}

	var backupZip string
	walkErr := filepath.WalkDir(filepath.Join(sonarrConfigDir, "Backups"), func(p string, d os.DirEntry, werr error) error {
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
		t.Fatalf("no backup zip generated under %s (walk err=%v)", filepath.Join(sonarrConfigDir, "Backups"), walkErr)
	}

	// 4. Import the real Sonarr container's backup zip into Telecine and verify idempotency + preserved key.
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rep1, err := sonarrimport.Run(ctx, sonarrimport.Options{
		BackupZip:      backupZip,
		TargetStore:    st,
		PreserveAPIKey: true,
	})
	if err != nil {
		t.Fatalf("sonarrimport.Run (1st): %v", err)
	}
	if !rep1.APIKeyPreserved || rep1.ExtractedAPIKey != apiKey {
		t.Fatalf("API key mismatch: preserved=%v got=%q want=%q", rep1.APIKeyPreserved, rep1.ExtractedAPIKey, apiKey)
	}
	if rep1.Counts.RootFolders.Created != 1 || rep1.Counts.Tags.Created != 1 || rep1.Counts.CustomFormats.Created != 1 ||
		rep1.Counts.QualityProfiles.Created < 1 || rep1.Counts.Indexers.Created != 1 {
		t.Fatalf("unexpected created counts from Sonarr backup zip: %+v", rep1.Counts)
	}

	// Run 2: idempotent pass creates 0 duplicate records.
	rep2, err := sonarrimport.Run(ctx, sonarrimport.Options{
		BackupZip:      backupZip,
		TargetStore:    st,
		PreserveAPIKey: true,
	})
	if err != nil {
		t.Fatalf("sonarrimport.Run (2nd): %v", err)
	}
	if rep2.Counts.RootFolders.Created != 0 || rep2.Counts.Tags.Created != 0 || rep2.Counts.CustomFormats.Created != 0 ||
		rep2.Counts.QualityProfiles.Created != 0 || rep2.Counts.Indexers.Created != 0 {
		t.Fatalf("expected 0 created on 2nd Sonarr import, got %+v", rep2.Counts)
	}

	// 5. Also verify live API import against the running Sonarr container.
	stLive, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine-live.db"))
	if err != nil {
		t.Fatalf("store.Open live: %v", err)
	}
	defer func() { _ = stLive.Close() }()

	liveRep, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromURL:     baseURL,
		FromAPIKey:  apiKey,
		TargetStore: stLive,
	})
	if err != nil {
		t.Fatalf("sonarrimport.Run (live API): %v", err)
	}
	if liveRep.Source != "live_api" || liveRep.Counts.Indexers.Created != 1 || len(liveRep.MaskedSecretFields) == 0 {
		t.Fatalf("unexpected live Sonarr API import report: %+v", liveRep)
	}
}
