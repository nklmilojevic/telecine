package v3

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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/openapicheck"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

type liveEcosystemServer struct {
	t            *testing.T
	srv          *Server
	spec         *openapicheck.Spec
	hostBaseURL  string
	dockerURL    string
	apiKey       string
	rootDir      string
	downloadsDir string
	logBuf       *bytes.Buffer
}

func startLiveEcosystemServer(t *testing.T) *liveEcosystemServer {
	t.Helper()

	ctx := context.Background()
	tmpDir := t.TempDir()
	rootDir := filepath.Join(tmpDir, "movies")
	downloadsDir := filepath.Join(tmpDir, "downloads")
	for _, d := range []string{rootDir, downloadsDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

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
	redactor := config.NewRedactor(cfg.Secrets()...)
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&logBuf, nil), redactor))

	meta := newStubMetadataProvider(nowFn())
	var prober mediainfo.Prober = stubMediaProber{}
	builder := organizer.NewBuilder(organizer.DefaultNamingConfig())

	libSvc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Provider:  meta,
		Organizer: builder,
		Now:       nowFn,
	})
	if err != nil {
		t.Fatalf("library.NewService: %v", err)
	}

	impCfg := importer.DefaultConfig()
	impCfg.RootFolders = []string{rootDir}
	impCfg.AllowedDownloadDirs = []string{downloadsDir}
	impCfg.Clock = nowFn
	imp := importer.New(st, prober, builder, impCfg)

	bus := scheduler.NewEventBus(scheduler.WithEventBusClock(nowFn))
	t.Cleanup(bus.Close)

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
		Library:             libSvc,
		Metadata:            meta,
		Prober:              prober,
		Importer:            imp,
		EventBus:            bus,
		AllowedDownloadDirs: []string{downloadsDir},
		RootFolders:         []string{rootDir},
		Clock:               nowFn,
	})
	if err != nil {
		t.Fatalf("scheduler.NewService: %v", err)
	}

	runner := scheduler.NewCommandRunner(st, bus, scheduler.WithCommandClock(nowFn))
	runner.RegisterServiceHandlers(svc)
	sched := scheduler.NewScheduler(runner, scheduler.DefaultScheduleConfig(), scheduler.WithSchedulerClock(nowFn))

	srv, err := NewServer(ServerConfig{
		Config:               &cfg,
		Store:                st,
		Library:              libSvc,
		Metadata:             meta,
		Importer:             imp,
		Service:              svc,
		CommandRunner:        runner,
		Scheduler:            sched,
		EventBus:             bus,
		Organizer:            builder,
		Prober:               prober,
		Redactor:             redactor,
		Logger:               logger,
		SSEKeepaliveInterval: 15 * time.Second,
		Now:                  nowFn,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	port := tcpPort(t, ln)

	httpSrv := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if ser := httpSrv.Serve(ln); ser != nil && !errors.Is(ser, http.ErrServerClosed) {
			t.Logf("telecine http server error: %v", ser)
		}
	}()
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	})

	return &liveEcosystemServer{
		t:            t,
		srv:          srv,
		spec:         loadTestOpenAPISpec(t),
		hostBaseURL:  fmt.Sprintf("http://127.0.0.1:%d", port),
		dockerURL:    fmt.Sprintf("http://host.docker.internal:%d", port),
		apiKey:       cfg.APIKey,
		rootDir:      rootDir,
		downloadsDir: downloadsDir,
		logBuf:       &logBuf,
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
		t.Skip("set TELECINE_DOCKER_E2E=1 to run live Docker ecosystem tests")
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
		out, derr := h.run("--profile", "radarr", "--profile", "prowlarr", "--profile", "recyclarr", "down", "-v", "--remove-orphans")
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

func tcpPort(t *testing.T, ln net.Listener) int {
	t.Helper()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("expected *net.TCPAddr, got %T", ln.Addr())
	}
	return addr.Port
}

func mustMap(t *testing.T, v any, label string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s: expected JSON object, got %T", label, v)
	}
	return m
}

func mustSlice(t *testing.T, v any, label string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s: expected JSON array, got %T", label, v)
	}
	return s
}

func allocateEphemeralPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate port: %v", err)
	}
	port := tcpPort(t, ln)
	_ = ln.Close()
	return port
}

func writeArrConfigXML(t *testing.T, dir, appName string, port int, apiKey string) {
	t.Helper()
	content := fmt.Sprintf(`<Config>
  <BindAddress>*</BindAddress>
  <Port>%d</Port>
  <SslPort>9898</SslPort>
  <EnableSsl>False</EnableSsl>
  <LaunchBrowser>False</LaunchBrowser>
  <ApiKey>%s</ApiKey>
  <AuthenticationMethod>None</AuthenticationMethod>
  <AuthenticationRequired>DisabledForLocalAddresses</AuthenticationRequired>
  <Branch>master</Branch>
  <LogLevel>info</LogLevel>
  <UrlBase></UrlBase>
  <InstanceName>%s</InstanceName>
</Config>
`, port, apiKey, appName)
	if err := os.WriteFile(filepath.Join(dir, "config.xml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write config.xml for %s: %v", appName, err)
	}
}

func readArrAPIKey(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	var cfg struct {
		ApiKey string `xml:"ApiKey"`
	}
	if err := xml.Unmarshal(data, &cfg); err != nil {
		return ""
	}
	return strings.TrimSpace(cfg.ApiKey)
}

func doHTTP(t *testing.T, method, urlStr, apiKey string, body any) (int, string, []byte) {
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
	return resp.StatusCode, resp.Header.Get("Content-Type"), respBody
}

func waitForArrReady(t *testing.T, baseURL, statusPath, configXMLPath string, initialKey string, timeout time.Duration, logsFn func() string) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 3 * time.Second}
	apiKey := initialKey
	for time.Now().Before(deadline) {
		if parsed := readArrAPIKey(configXMLPath); parsed != "" {
			apiKey = parsed
		}
		pingResp, err := client.Get(baseURL + "/ping")
		if err == nil {
			_ = pingResp.Body.Close()
			if pingResp.StatusCode == http.StatusOK && apiKey != "" {
				req, _ := http.NewRequest(http.MethodGet, baseURL+statusPath, nil)
				req.Header.Set("X-Api-Key", apiKey)
				stResp, serr := client.Do(req)
				if serr == nil {
					_ = stResp.Body.Close()
					if stResp.StatusCode == http.StatusOK {
						return apiKey
					}
				}
			}
		}
		time.Sleep(1 * time.Second)
	}
	t.Fatalf("timed out waiting for %s to become ready; logs:\n%s", baseURL, logsFn())
	return ""
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case json.Number, float64:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func decodeJSONValue(t *testing.T, raw []byte, contextLabel string) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		t.Fatalf("%s: invalid JSON: %v\nbody=%s", contextLabel, err, string(raw))
	}
	return val
}

func TestDockerEcosystem_DifferentialVsRealRadarr(t *testing.T) {
	telecine := startLiveEcosystemServer(t)

	radarrPort := allocateEphemeralPort(t)
	d := newDockerComposeHarness(t, "radarr", fmt.Sprintf("RADARR_PORT=%d", radarrPort))

	radarrConfigDir := filepath.Join(d.baseDir, "radarr-config")
	radarrMoviesDir := filepath.Join(d.baseDir, "radarr-movies")
	for _, dir := range []string{radarrConfigDir, radarrMoviesDir} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}
	seededRadarrKey := "aaaaaaaaaaaaaaaabbbbbbbbbbbbbbbb"
	writeArrConfigXML(t, radarrConfigDir, "Radarr", 7878, seededRadarrKey)

	d.env = append(d.env,
		"RADARR_CONFIG_DIR="+radarrConfigDir,
		"RADARR_MOVIES_DIR="+radarrMoviesDir,
	)

	if out, err := d.run("--profile", "radarr", "up", "-d", "radarr"); err != nil {
		t.Fatalf("docker compose up radarr failed: %v\n%s", err, out)
	}

	radarrBaseURL := fmt.Sprintf("http://127.0.0.1:%d", radarrPort)
	radarrKey := waitForArrReady(t, radarrBaseURL, "/api/v3/system/status", filepath.Join(radarrConfigDir, "config.xml"), seededRadarrKey, 90*time.Second, func() string {
		out, _ := d.run("--profile", "radarr", "logs", "--tail=80", "radarr")
		return out
	})

	endpoints := []struct {
		path         string
		rootKind     string
		requiredKeys []string
		openapiCheck bool
	}{
		{path: "/ping", rootKind: "object", requiredKeys: []string{"status"}, openapiCheck: true},
		{path: "/api", rootKind: "object", requiredKeys: []string{"current", "deprecated"}, openapiCheck: true},
		{path: "/api/v3/system/status", rootKind: "object", requiredKeys: []string{"appName", "version", "instanceName", "isProduction", "authentication", "urlBase"}, openapiCheck: true},
		{path: "/api/v3/language", rootKind: "array", requiredKeys: []string{"id", "name"}, openapiCheck: true},
		{path: "/api/v3/indexerflag", rootKind: "array", requiredKeys: []string{"id", "name"}, openapiCheck: true},
		{path: "/api/v3/qualitydefinition", rootKind: "array", requiredKeys: []string{"id", "title", "weight", "minSize", "quality"}, openapiCheck: true},
		{path: "/api/v3/qualityprofile", rootKind: "array", requiredKeys: []string{"id", "name", "upgradeAllowed", "cutoff", "items", "language"}, openapiCheck: true},
		{path: "/api/v3/qualityprofile/schema", rootKind: "object", requiredKeys: []string{"name", "upgradeAllowed", "cutoff", "items", "formatItems", "language"}, openapiCheck: true},
		{path: "/api/v3/customformat", rootKind: "array", openapiCheck: true},
		{path: "/api/v3/customformat/schema", rootKind: "array", requiredKeys: []string{"implementation", "implementationName", "fields", "negate", "required"}, openapiCheck: true},
		{path: "/api/v3/indexer/schema", rootKind: "array", requiredKeys: []string{"implementation", "implementationName", "configContract", "fields", "protocol"}, openapiCheck: true},
		{path: "/api/v3/downloadclient/schema", rootKind: "array", requiredKeys: []string{"implementation", "implementationName", "configContract", "fields", "protocol"}, openapiCheck: true},
		{path: "/api/v3/notification/schema", rootKind: "array", requiredKeys: []string{"implementation", "implementationName", "configContract", "fields"}, openapiCheck: true},
		{path: "/api/v3/config/naming", rootKind: "object", requiredKeys: []string{"id", "renameMovies", "standardMovieFormat", "movieFolderFormat"}, openapiCheck: true},
		{path: "/api/v3/config/mediamanagement", rootKind: "object", requiredKeys: []string{"id", "autoUnmonitorPreviouslyDownloadedMovies", "recycleBin", "downloadPropersAndRepacks"}, openapiCheck: true},
		{path: "/api/v3/config/host", rootKind: "object", requiredKeys: []string{"id", "port", "urlBase", "instanceName", "authenticationMethod"}, openapiCheck: true},
		{path: "/api/v3/movie", rootKind: "array", openapiCheck: true},
		{path: "/api/v3/tag", rootKind: "array", openapiCheck: true},
		{path: "/api/v3/rootfolder", rootKind: "array", openapiCheck: true},
	}

	radarrSchemas := make(map[string]map[string]map[string]string)

	for _, ep := range endpoints {
		t.Run(ep.path, func(t *testing.T) {
			rStatus, _, rBody := doHTTP(t, http.MethodGet, radarrBaseURL+ep.path, radarrKey, nil)
			tStatus, tCT, tBody := doHTTP(t, http.MethodGet, telecine.hostBaseURL+ep.path, telecine.apiKey, nil)

			if rStatus != tStatus {
				t.Fatalf("status mismatch on %s: real Radarr=%d, telecine=%d\nradarr=%s\ntelecine=%s",
					ep.path, rStatus, tStatus, string(rBody), string(tBody))
			}
			if tStatus != http.StatusOK {
				t.Fatalf("expected 200 on %s, got %d", ep.path, tStatus)
			}

			if ep.openapiCheck && telecine.spec != nil {
				if err := telecine.spec.ValidateResponse(openapicheck.HTTPResponse{
					Method:      http.MethodGet,
					Path:        ep.path,
					StatusCode:  tStatus,
					ContentType: tCT,
					Body:        tBody,
				}); err != nil {
					t.Fatalf("OpenAPI validation failed for telecine %s: %v", ep.path, err)
				}
			}

			rVal := decodeJSONValue(t, rBody, "real Radarr "+ep.path)
			tVal := decodeJSONValue(t, tBody, "telecine "+ep.path)

			if jsonKind(rVal) != ep.rootKind {
				t.Fatalf("real Radarr %s root JSON kind = %s, expected %s", ep.path, jsonKind(rVal), ep.rootKind)
			}
			if jsonKind(tVal) != ep.rootKind {
				t.Fatalf("telecine %s root JSON kind = %s, want %s (must never be null); body=%s", ep.path, jsonKind(tVal), ep.rootKind, string(tBody))
			}

			var rSample, tSample map[string]any
			switch ep.rootKind {
			case "object":
				rSample = mustMap(t, rVal, "real Radarr "+ep.path)
				tSample = mustMap(t, tVal, "telecine "+ep.path)
			case "array":
				rArr := mustSlice(t, rVal, "real Radarr "+ep.path)
				tArr := mustSlice(t, tVal, "telecine "+ep.path)
				if len(rArr) > 0 && len(tArr) > 0 {
					rSample, _ = rArr[0].(map[string]any)
					tSample, _ = tArr[0].(map[string]any)
				}
			}

			if rSample != nil && tSample != nil {
				for _, k := range ep.requiredKeys {
					rv, rOK := rSample[k]
					tv, tOK := tSample[k]
					if !rOK {
						t.Fatalf("real Radarr %s missing expected key %q", ep.path, k)
					}
					if !tOK {
						t.Fatalf("telecine %s missing key %q present in real Radarr", ep.path, k)
					}
					rk, tk := jsonKind(rv), jsonKind(tv)
					if rk != tk && rk != "null" {
						t.Fatalf("telecine %s key %q kind mismatch: radarr=%s, telecine=%s", ep.path, k, rk, tk)
					}
				}
			}

			// Collect ThingiProvider schemas for curated provider comparison.
			if strings.HasSuffix(ep.path, "/schema") && ep.rootKind == "array" {
				radarrSchemas[ep.path] = extractSchemaFieldMap(t, mustSlice(t, rVal, "real Radarr "+ep.path))
				tSchemas := extractSchemaFieldMap(t, mustSlice(t, tVal, "telecine "+ep.path))
				compareThingiSchemas(t, ep.path, radarrSchemas[ep.path], tSchemas)
			}
		})
	}
}

func extractSchemaFieldMap(t *testing.T, items []any) map[string]map[string]string {
	t.Helper()
	out := make(map[string]map[string]string, len(items))
	for _, rawItem := range items {
		obj, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		impl, _ := obj["implementation"].(string)
		if impl == "" {
			continue
		}
		contract, _ := obj["configContract"].(string)
		fieldsMap := map[string]string{
			"__configContract": contract,
		}
		if rawFields, ok := obj["fields"].([]any); ok {
			for _, rf := range rawFields {
				fObj, ok := rf.(map[string]any)
				if !ok {
					continue
				}
				fname, _ := fObj["name"].(string)
				ftype, _ := fObj["type"].(string)
				if fname != "" {
					fieldsMap[strings.ToLower(fname)] = ftype
				}
			}
		}
		out[impl] = fieldsMap
	}
	return out
}

func compareThingiSchemas(t *testing.T, path string, radarrMap, telecineMap map[string]map[string]string) {
	t.Helper()
	for impl, tFields := range telecineMap {
		rFields, ok := radarrMap[impl]
		if !ok {
			t.Fatalf("%s: telecine implementation %q not found in real Radarr schema", path, impl)
		}
		if tFields["__configContract"] != rFields["__configContract"] {
			t.Fatalf("%s (%s): configContract mismatch: real Radarr=%q, telecine=%q",
				path, impl, rFields["__configContract"], tFields["__configContract"])
		}
		for fname, tType := range tFields {
			if fname == "__configContract" {
				continue
			}
			rType, exists := rFields[fname]
			if !exists {
				t.Fatalf("%s (%s): telecine field %q not found in real Radarr schema", path, impl, fname)
			}
			if tType != rType {
				t.Fatalf("%s (%s): field %q type mismatch: real Radarr=%q, telecine=%q",
					path, impl, fname, rType, tType)
			}
		}
	}
}

func TestDockerEcosystem_LiveRecyclarrSync(t *testing.T) {
	telecine := startLiveEcosystemServer(t)

	recyclarrKey := "99998888777766665555444433332222"
	d := newDockerComposeHarness(t, "recyclarr", "RECYCLARR_API_KEY="+recyclarrKey)

	recyclarrConfigDir := filepath.Join(d.baseDir, "recyclarr-config")
	if err := os.MkdirAll(recyclarrConfigDir, 0o777); err != nil {
		t.Fatalf("mkdir %q: %v", recyclarrConfigDir, err)
	}
	d.env = append(d.env, "RECYCLARR_CONFIG_DIR="+recyclarrConfigDir)

	// Real TRaSH Guide Custom Formats + Quality Profile + Quality Definition.
	recyclarrYML := fmt.Sprintf(`radarr:
  telecine-e2e:
    base_url: %s
    api_key: %s
    quality_definition:
      type: movie
    quality_profiles:
      - trash_id: d1d67249d3890e49bc12e275d989a7e9  # HD Bluray + WEB
        reset_unmatched_scores:
          enabled: true
    custom_formats:
      - trash_ids:
          - ed38b889b31be83fda192888e2286d83  # BR-DISK
          - 90a6f9a284dff5103f6346090e6280c8  # LQ
          - dc98083864ea246d05a42df0d05f81cc  # x265 (HD)
        assign_scores_to:
          - trash_id: d1d67249d3890e49bc12e275d989a7e9  # HD Bluray + WEB
`, telecine.dockerURL, telecine.apiKey)
	if err := os.WriteFile(filepath.Join(recyclarrConfigDir, "recyclarr.yml"), []byte(recyclarrYML), 0o644); err != nil {
		t.Fatalf("write recyclarr.yml: %v", err)
	}

	if out, err := d.run("--profile", "recyclarr", "up", "-d", "recyclarr"); err != nil {
		t.Fatalf("docker compose up recyclarr failed: %v\n%s", err, out)
	}

	// Wait for Recyclarr v9 server and official TRaSH resource provider initialization.
	deadline := time.Now().Add(60 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		out, err := d.run("--profile", "recyclarr", "exec", "-T", "recyclarr", "recyclarr", "list", "custom-formats", "radarr")
		if err == nil && strings.Contains(out, "ed38b889b31be83fda192888e2286d83") {
			ready = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !ready {
		logs, _ := d.run("--profile", "recyclarr", "logs", "--tail=100", "recyclarr")
		t.Fatalf("recyclarr server/resources not ready in time; logs:\n%s", logs)
	}

	// First sync.
	out1, err := d.run("--profile", "recyclarr", "exec", "-T", "recyclarr", "recyclarr", "sync", "radarr", "--log", "debug")
	if err != nil {
		t.Fatalf("recyclarr sync radarr (1st) failed: %v\noutput:\n%s\ntelecine logs:\n%s", err, out1, telecine.logBuf.String())
	}
	t.Logf("Recyclarr 1st sync output:\n%s", out1)

	// Verify Custom Formats & Quality Profile on telecine + validate OpenAPI.
	cfStatus, cfCT, cfBody := doHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/customformat", telecine.apiKey, nil)
	if cfStatus != http.StatusOK {
		t.Fatalf("GET /api/v3/customformat status = %d", cfStatus)
	}
	if telecine.spec != nil {
		if err := telecine.spec.ValidateResponse(openapicheck.HTTPResponse{
			Method:      http.MethodGet,
			Path:        "/api/v3/customformat",
			StatusCode:  cfStatus,
			ContentType: cfCT,
			Body:        cfBody,
		}); err != nil {
			t.Fatalf("OpenAPI validation failed for /api/v3/customformat: %v", err)
		}
	}
	var cfs []CustomFormatResource
	if err := json.Unmarshal(cfBody, &cfs); err != nil {
		t.Fatalf("unmarshal customformats: %v", err)
	}
	cfNames := make([]string, 0, len(cfs))
	for _, cf := range cfs {
		cfNames = append(cfNames, cf.Name)
		if len(cf.Specifications) == 0 {
			t.Fatalf("custom format %q synced with 0 specifications", cf.Name)
		}
	}
	for _, wantName := range []string{"BR-DISK", "LQ", "x265 (HD)"} {
		if !slices.Contains(cfNames, wantName) {
			t.Fatalf("expected TRaSH custom format %q in telecine, got %v", wantName, cfNames)
		}
	}

	qpStatus, qpCT, qpBody := doHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/qualityprofile", telecine.apiKey, nil)
	if qpStatus != http.StatusOK {
		t.Fatalf("GET /api/v3/qualityprofile status = %d", qpStatus)
	}
	if telecine.spec != nil {
		if err := telecine.spec.ValidateResponse(openapicheck.HTTPResponse{
			Method:      http.MethodGet,
			Path:        "/api/v3/qualityprofile",
			StatusCode:  qpStatus,
			ContentType: qpCT,
			Body:        qpBody,
		}); err != nil {
			t.Fatalf("OpenAPI validation failed for /api/v3/qualityprofile: %v", err)
		}
	}
	var qps []QualityProfileResource
	if err := json.Unmarshal(qpBody, &qps); err != nil {
		t.Fatalf("unmarshal qualityprofiles: %v", err)
	}
	var syncedProfile *QualityProfileResource
	for i := range qps {
		if qps[i].Name == "HD Bluray + WEB" {
			syncedProfile = &qps[i]
			break
		}
	}
	if syncedProfile == nil {
		t.Fatalf("expected synced quality profile 'HD Bluray + WEB', got %+v", qps)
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

	// Second sync (idempotency check).
	out2, err := d.run("--profile", "recyclarr", "exec", "-T", "recyclarr", "recyclarr", "sync", "radarr", "--log", "debug")
	if err != nil {
		t.Fatalf("recyclarr sync radarr (2nd) failed: %v\noutput:\n%s", err, out2)
	}
	t.Logf("Recyclarr 2nd sync output:\n%s", out2)

	_, _, cfBody2 := doHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/customformat", telecine.apiKey, nil)
	var cfs2 []CustomFormatResource
	if err := json.Unmarshal(cfBody2, &cfs2); err != nil {
		t.Fatalf("unmarshal customformats after 2nd sync: %v", err)
	}
	if len(cfs2) != len(cfs) {
		t.Fatalf("idempotency violation: custom format count changed from %d to %d", len(cfs), len(cfs2))
	}
	_, _, qpBody2 := doHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/qualityprofile", telecine.apiKey, nil)
	var qps2 []QualityProfileResource
	if err := json.Unmarshal(qpBody2, &qps2); err != nil {
		t.Fatalf("unmarshal qualityprofiles after 2nd sync: %v", err)
	}
	if len(qps2) != len(qps) {
		t.Fatalf("idempotency violation: quality profile count changed from %d to %d", len(qps), len(qps2))
	}
}

func TestDockerEcosystem_LiveProwlarrSync(t *testing.T) {
	telecine := startLiveEcosystemServer(t)

	// Start mock Torznab server on 0.0.0.0:<mockPort> reachable as http://host.docker.internal:<mockPort>
	mockLn, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen mock torznab: %v", err)
	}
	mockPort := tcpPort(t, mockLn)
	mockDockerURL := fmt.Sprintf("http://host.docker.internal:%d", mockPort)

	mockSrv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch strings.ToLower(q.Get("t")) {
			case "caps":
				w.Header().Set("Content-Type", "application/xml; charset=utf-8")
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <server title="MockTorznab" />
  <limits max="100" default="100" />
  <searching>
    <search available="yes" supportedParams="q" />
    <movie-search available="yes" supportedParams="q,imdbid,tmdbid" />
    <tv-search available="no" />
  </searching>
  <categories>
    <category id="2000" name="Movies">
      <subcat id="2030" name="Movies/SD" />
      <subcat id="2040" name="Movies/HD" />
      <subcat id="2045" name="Movies/UHD" />
    </category>
  </categories>
</caps>`)
			default:
				w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/mirror">
  <channel>
    <title>MockTorznab</title>
    <item>
      <title>Inception.2010.1080p.BluRay.x264-GROUP</title>
      <guid>mock-guid-1</guid>
      <pubDate>Tue, 08 Dec 2026 12:00:00 +0000</pubDate>
      <enclosure url="%s/dl/1.torrent" length="4500000000" type="application/x-bittorrent" />
      <torznab:attr name="category" value="2040" />
      <torznab:attr name="seeders" value="42" />
      <torznab:attr name="peers" value="50" />
    </item>
  </channel>
</rss>`, mockDockerURL)
			}
		}),
	}
	go func() {
		_ = mockSrv.Serve(mockLn)
	}()
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mockSrv.Shutdown(shutCtx)
	})

	prowlarrPort := allocateEphemeralPort(t)
	d := newDockerComposeHarness(t, "prowlarr", fmt.Sprintf("PROWLARR_PORT=%d", prowlarrPort))

	prowlarrConfigDir := filepath.Join(d.baseDir, "prowlarr-config")
	if err := os.MkdirAll(prowlarrConfigDir, 0o777); err != nil {
		t.Fatalf("mkdir %q: %v", prowlarrConfigDir, err)
	}
	seededProwlarrKey := "ccccccccccccccccdddddddddddddddd"
	writeArrConfigXML(t, prowlarrConfigDir, "Prowlarr", prowlarrPort, seededProwlarrKey)
	d.env = append(d.env, "PROWLARR_CONFIG_DIR="+prowlarrConfigDir)

	if out, err := d.run("--profile", "prowlarr", "up", "-d", "prowlarr"); err != nil {
		t.Fatalf("docker compose up prowlarr failed: %v\n%s", err, out)
	}

	prowlarrBaseURL := fmt.Sprintf("http://127.0.0.1:%d", prowlarrPort)
	prowlarrKey := waitForArrReady(t, prowlarrBaseURL, "/api/v1/system/status", filepath.Join(prowlarrConfigDir, "config.xml"), seededProwlarrKey, 90*time.Second, func() string {
		out, _ := d.run("--profile", "prowlarr", "logs", "--tail=80", "prowlarr")
		return out
	})

	// 1. Create Generic Torznab indexer in Prowlarr via /api/v1/indexer/schema -> /api/v1/indexer
	idxSchemaStatus, _, idxSchemaBody := doHTTP(t, http.MethodGet, prowlarrBaseURL+"/api/v1/indexer/schema", prowlarrKey, nil)
	if idxSchemaStatus != http.StatusOK {
		t.Fatalf("Prowlarr GET /api/v1/indexer/schema status = %d: %s", idxSchemaStatus, string(idxSchemaBody))
	}
	var idxSchemas []map[string]any
	if err := json.Unmarshal(idxSchemaBody, &idxSchemas); err != nil {
		t.Fatalf("unmarshal Prowlarr indexer schemas: %v", err)
	}
	var torznabSchema map[string]any
	for _, s := range idxSchemas {
		if impl, _ := s["implementation"].(string); impl == "Torznab" {
			torznabSchema = s
			break
		}
	}
	if torznabSchema == nil {
		t.Fatalf("Prowlarr did not return Torznab indexer schema")
	}
	torznabSchema["name"] = "MockTorznab"
	torznabSchema["enable"] = true
	torznabSchema["appProfileId"] = 1
	setSchemaField(torznabSchema, "baseUrl", mockDockerURL)
	setSchemaField(torznabSchema, "apiPath", "/api")
	setSchemaField(torznabSchema, "apiKey", "mock-torznab-key")

	createIdxStatus, _, createIdxBody := doHTTP(t, http.MethodPost, prowlarrBaseURL+"/api/v1/indexer", prowlarrKey, torznabSchema)
	if createIdxStatus != http.StatusCreated && createIdxStatus != http.StatusOK {
		t.Fatalf("Prowlarr POST /api/v1/indexer failed (%d): %s", createIdxStatus, string(createIdxBody))
	}

	// 2. Configure telecine as a Radarr application in Prowlarr (/api/v1/applications/schema -> /api/v1/applications)
	appSchemaStatus, _, appSchemaBody := doHTTP(t, http.MethodGet, prowlarrBaseURL+"/api/v1/applications/schema", prowlarrKey, nil)
	if appSchemaStatus != http.StatusOK {
		t.Fatalf("Prowlarr GET /api/v1/applications/schema status = %d: %s", appSchemaStatus, string(appSchemaBody))
	}
	var appSchemas []map[string]any
	if err := json.Unmarshal(appSchemaBody, &appSchemas); err != nil {
		t.Fatalf("unmarshal Prowlarr application schemas: %v", err)
	}
	var radarrAppSchema map[string]any
	for _, s := range appSchemas {
		if impl, _ := s["implementation"].(string); impl == "Radarr" {
			radarrAppSchema = s
			break
		}
	}
	if radarrAppSchema == nil {
		t.Fatalf("Prowlarr did not return Radarr application schema")
	}
	radarrAppSchema["name"] = "Telecine"
	radarrAppSchema["syncLevel"] = "fullSync"
	setSchemaField(radarrAppSchema, "prowlarrUrl", prowlarrBaseURL)
	setSchemaField(radarrAppSchema, "baseUrl", telecine.dockerURL)
	setSchemaField(radarrAppSchema, "apiKey", telecine.apiKey)
	setSchemaField(radarrAppSchema, "syncCategories", []int{2000, 2030, 2040, 2045})

	createAppStatus, _, createAppBody := doHTTP(t, http.MethodPost, prowlarrBaseURL+"/api/v1/applications", prowlarrKey, radarrAppSchema)
	if createAppStatus != http.StatusCreated && createAppStatus != http.StatusOK {
		plogs, _ := d.run("--profile", "prowlarr", "logs", "--tail=120", "prowlarr")
		t.Fatalf("Prowlarr POST /api/v1/applications failed (%d): %s\ntelecine logs:\n%s\nprowlarr logs:\n%s",
			createAppStatus, string(createAppBody), telecine.logBuf.String(), plogs)
	}

	// 3. Trigger ApplicationIndexerSync command and wait for completion.
	cmdStatus, _, cmdBody := doHTTP(t, http.MethodPost, prowlarrBaseURL+"/api/v1/command", prowlarrKey, map[string]any{
		"name": "ApplicationIndexerSync",
	})
	if cmdStatus != http.StatusCreated && cmdStatus != http.StatusOK {
		t.Fatalf("Prowlarr POST /api/v1/command ApplicationIndexerSync failed (%d): %s", cmdStatus, string(cmdBody))
	}
	var cmdObj struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(cmdBody, &cmdObj); err != nil || cmdObj.ID <= 0 {
		t.Fatalf("unexpected Prowlarr command response: %s", string(cmdBody))
	}

	cmdDeadline := time.Now().Add(45 * time.Second)
	cmdDone := false
	for time.Now().Before(cmdDeadline) {
		st, _, body := doHTTP(t, http.MethodGet, prowlarrBaseURL+"/api/v1/command/"+strconv.FormatInt(cmdObj.ID, 10), prowlarrKey, nil)
		if st == http.StatusOK {
			var statusObj struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(body, &statusObj)
			if statusObj.Status == "completed" {
				cmdDone = true
				break
			}
			if statusObj.Status == "failed" || statusObj.Status == "aborted" {
				t.Fatalf("Prowlarr ApplicationIndexerSync ended with status=%s message=%q\ntelecine logs:\n%s",
					statusObj.Status, statusObj.Message, telecine.logBuf.String())
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !cmdDone {
		t.Fatalf("timed out waiting for Prowlarr ApplicationIndexerSync to complete\ntelecine logs:\n%s", telecine.logBuf.String())
	}

	// 4. Query telecine's /api/v3/indexer and validate OpenAPI + synced Torznab indexer fields.
	idxStatus, idxCT, idxBody := doHTTP(t, http.MethodGet, telecine.hostBaseURL+"/api/v3/indexer", telecine.apiKey, nil)
	if idxStatus != http.StatusOK {
		t.Fatalf("GET /api/v3/indexer status = %d: %s", idxStatus, string(idxBody))
	}
	if telecine.spec != nil {
		if err := telecine.spec.ValidateResponse(openapicheck.HTTPResponse{
			Method:      http.MethodGet,
			Path:        "/api/v3/indexer",
			StatusCode:  idxStatus,
			ContentType: idxCT,
			Body:        idxBody,
		}); err != nil {
			t.Fatalf("OpenAPI validation failed for /api/v3/indexer: %v", err)
		}
	}

	var syncedIndexers []IndexerResource
	if err := json.Unmarshal(idxBody, &syncedIndexers); err != nil {
		t.Fatalf("unmarshal telecine indexers: %v", err)
	}
	if len(syncedIndexers) != 1 {
		t.Fatalf("expected 1 synced indexer on telecine, got %d: %s\ntelecine logs:\n%s",
			len(syncedIndexers), string(idxBody), telecine.logBuf.String())
	}
	got := syncedIndexers[0]
	if got.Implementation != "Torznab" || !strings.Contains(got.Name, "MockTorznab") {
		t.Fatalf("unexpected synced indexer: %+v", got)
	}
	fi := indexFields(got.Fields)
	baseURLVal := fi.str("", "baseUrl")
	if !strings.HasPrefix(baseURLVal, prowlarrBaseURL) {
		t.Fatalf("expected synced Torznab baseUrl to start with %s, got %q", prowlarrBaseURL, baseURLVal)
	}
	cats, err := fi.intSlice(nil, "categories")
	if err != nil || len(cats) == 0 {
		t.Fatalf("expected non-empty categories on synced indexer, got %v (err=%v)", cats, err)
	}
	t.Logf("Prowlarr synced indexer verified: name=%q implementation=%q baseUrl=%q categories=%v",
		got.Name, got.Implementation, baseURLVal, cats)
}

func setSchemaField(schema map[string]any, fieldName string, val any) {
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
