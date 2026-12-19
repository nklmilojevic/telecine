package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/sqliteuri"
	"github.com/nklmilojevic/telecine/internal/store"
	_ "modernc.org/sqlite" // the driver telecine opens its database with
)

// TelecineSupervisor manages the lifecycle of a real bin/telecine subprocess.
type TelecineSupervisor struct {
	binPath    string
	dataDir    string
	logPath    string
	port       int
	sonarrPort int
	// controlPort is the sandbox's control API port, bound after the
	// child starts: nothing the supervisor opens may take it.
	controlPort int
	tmdbURL     string
	skyhookURL  string

	mu     sync.Mutex
	cmd    *exec.Cmd
	exited chan exitResult
	logF   *os.File
	apiKey string
	// stopProxy closes the offline proxy of the running child.
	stopProxy func()
}

type exitResult struct {
	err error
}

// SupervisorConfig configures TelecineSupervisor.
type SupervisorConfig struct {
	BinPath    string
	DataDir    string
	LogPath    string
	TMDBURL    string
	SkyHookURL string
	// ControlPort is the port the control API is to listen on.
	ControlPort int
}

// NewTelecineSupervisor allocates two free localhost TCP ports and returns an unstarted supervisor.
func NewTelecineSupervisor(cfg SupervisorConfig) (*TelecineSupervisor, error) {
	port, err := allocateFreePort()
	if err != nil {
		return nil, fmt.Errorf("allocate telecine port: %w", err)
	}
	sonarrPort, err := allocateFreePort()
	if err != nil {
		return nil, fmt.Errorf("allocate sonarr port: %w", err)
	}
	for sonarrPort == port {
		sonarrPort, err = allocateFreePort()
		if err != nil {
			return nil, fmt.Errorf("allocate distinct sonarr port: %w", err)
		}
	}

	return &TelecineSupervisor{
		binPath:     cfg.BinPath,
		dataDir:     cfg.DataDir,
		logPath:     cfg.LogPath,
		port:        port,
		sonarrPort:  sonarrPort,
		controlPort: cfg.ControlPort,
		tmdbURL:     cfg.TMDBURL,
		skyhookURL:  cfg.SkyHookURL,
	}, nil
}

// TelecineURL returns the primary HTTP URL for Telecine.
func (s *TelecineSupervisor) TelecineURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", s.port)
}

// SonarrURL returns the Sonarr compatibility port HTTP URL for Telecine.
func (s *TelecineSupervisor) SonarrURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", s.sonarrPort)
}

// PID returns the current running telecine process ID (0 if stopped).
func (s *TelecineSupervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil && s.cmd.Process != nil {
		return s.cmd.Process.Pid
	}
	return 0
}

// APIKey reads the latest api_key from <dataDir>/config.yaml (falling back to cached value).
func (s *TelecineSupervisor) APIKey() string {
	if key, err := readConfigAPIKey(filepath.Join(s.dataDir, "config.yaml")); err == nil && key != "" {
		s.mu.Lock()
		s.apiKey = key
		s.mu.Unlock()
		return key
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apiKey
}

// Start launches bin/telecine, waits for GET /ping == 200, and loads the persisted API key.
func (s *TelecineSupervisor) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.cmd != nil {
		s.mu.Unlock()
		return errors.New("telecine process already running")
	}

	if err := os.MkdirAll(s.dataDir, 0o750); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("mkdir data dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.logPath), 0o750); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("mkdir log dir: %w", err)
	}

	// Off the ports the child and the control API are to listen on.
	proxy, stopProxy, err := startRefusingProxy(s.port, s.sonarrPort, s.controlPort)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("start the offline proxy: %w", err)
	}
	env := s.childEnv(proxy)

	// Offline before any worker runs: a retained database may hold an
	// enabled provider and a queued search that the command runner claims
	// before /ping answers.
	if err := disableStoredSubtitleProviders(ctx, s.dataDir, lookupIn(env)); err != nil {
		stopProxy()
		s.mu.Unlock()
		return err
	}

	logF, err := os.OpenFile(s.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		stopProxy()
		s.mu.Unlock()
		return fmt.Errorf("open telecine log: %w", err)
	}

	cmd := exec.Command(s.binPath,
		"serve",
		"--data-dir", s.dataDir,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(s.port),
	)
	cmd.Stdout = logF
	cmd.Stderr = logF
	cmd.Env = env

	if err := cmd.Start(); err != nil {
		_ = logF.Close()
		stopProxy()
		s.mu.Unlock()
		return fmt.Errorf("start telecine %q: %w", s.binPath, err)
	}

	exited := make(chan exitResult, 1)
	go func() {
		err := cmd.Wait()
		stopProxy()
		exited <- exitResult{err: err}
		close(exited)
	}()

	s.cmd = cmd
	s.exited = exited
	s.logF = logF
	s.stopProxy = stopProxy
	s.mu.Unlock()

	if err := s.waitForPing(ctx, exited, 30*time.Second); err != nil {
		_ = s.Stop()
		return err
	}

	apiKey, err := readConfigAPIKey(filepath.Join(s.dataDir, "config.yaml"))
	if err != nil {
		_ = s.Stop()
		return fmt.Errorf("read api_key from config.yaml: %w", err)
	}

	s.mu.Lock()
	s.apiKey = apiKey
	s.mu.Unlock()
	return nil
}

// Stop terminates the telecine subprocess gracefully (SIGTERM, then SIGKILL after 10s).
func (s *TelecineSupervisor) Stop() error {
	s.mu.Lock()
	cmd := s.cmd
	exited := s.exited
	logF := s.logF
	stopProxy := s.stopProxy
	s.cmd = nil
	s.exited = nil
	s.logF = nil
	s.stopProxy = nil
	s.mu.Unlock()
	if stopProxy != nil {
		defer stopProxy()
	}

	if cmd == nil || cmd.Process == nil {
		if logF != nil {
			_ = logF.Close()
		}
		return nil
	}

	_ = cmd.Process.Signal(syscall.SIGTERM)

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()

	select {
	case <-exited:
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-exited
	}

	if logF != nil {
		_ = logF.Close()
	}
	return nil
}

// Restart stops and restarts bin/telecine on the same data-dir and ports.
func (s *TelecineSupervisor) Restart(ctx context.Context) (int, error) {
	if err := s.Stop(); err != nil {
		return 0, err
	}
	if err := s.Start(ctx); err != nil {
		return 0, err
	}
	return s.PID(), nil
}

func (s *TelecineSupervisor) waitForPing(ctx context.Context, exited <-chan exitResult, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	client := &http.Client{Timeout: 2 * time.Second}
	pingURL := s.TelecineURL() + "/ping"

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pingURL, nil)
		if err == nil {
			resp, derr := client.Do(req)
			if derr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
			}
		}

		select {
		case res := <-exited:
			return fmt.Errorf("telecine exited before /ping became ready: %v (see %s)", res.err, s.logPath)
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for %s == 200 (see %s)", pingURL, s.logPath)
		case <-ticker.C:
		}
	}
}

func readConfigAPIKey(configPath string) (string, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return "", err
	}
	var parsed struct {
		APIKey string `yaml:"api_key"`
	}
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	key := strings.TrimSpace(parsed.APIKey)
	if key == "" {
		return "", fmt.Errorf("api_key is empty in %q", configPath)
	}
	return key, nil
}

func allocateFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("unexpected addr type %T", ln.Addr())
	}
	return tcpAddr.Port, nil
}

// childEnv is the environment telecine runs with: the sandbox's own
// TELECINE_* settings, none inherited, and offline but for loopback, with
// proxy as its only way out.
func (s *TelecineSupervisor) childEnv(proxy string) []string {
	return append(offlineEnv(filterTelecineEnv(os.Environ()), proxy),
		"TELECINE_SONARR_PORT="+strconv.Itoa(s.sonarrPort),
		"TELECINE_TMDB_API_KEY=qa-mock-key",
		"TELECINE_TMDB_BASE_URL="+s.tmdbURL,
		"TELECINE_SKYHOOK_BASE_URL="+s.skyhookURL,
		"TELECINE_APPLICATION_URL="+s.TelecineURL(),
	)
}

// lookupIn looks a variable up in env as the child sees it: the last
// setting of a name wins.
func lookupIn(env []string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		for i := len(env) - 1; i >= 0; i-- {
			if k, v, ok := strings.Cut(env[i], "="); ok && k == name {
				return v, true
			}
		}
		return "", false
	}
}

// startRefusingProxy serves, on an ephemeral loopback port the sandbox
// holds, an HTTP proxy that forwards nothing: every request through it,
// CONNECT included, is refused. stop closes it.
func startRefusingProxy(exclude ...int) (proxyURL string, stop func(), _ error) {
	ln, err := listenAvoiding(exclude)
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "the QA sandbox is offline", http.StatusForbidden)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	var once sync.Once
	return "http://" + ln.Addr().String(), func() { once.Do(func() { _ = srv.Close() }) }, nil
}

// listenLoopback listens on a free loopback port.
var listenLoopback = listenOnLoopback

func listenOnLoopback() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }

// listenAvoiding listens on a free loopback port other than exclude. A
// listener given one of those is held until another is found, so the
// system does not hand the same port out again, then closed.
func listenAvoiding(exclude []int) (net.Listener, error) {
	var turnedDown []net.Listener
	defer func() {
		for _, l := range turnedDown {
			_ = l.Close()
		}
	}()
	for range 16 {
		ln, err := listenLoopback()
		if err != nil {
			return nil, err
		}
		if addr, ok := ln.Addr().(*net.TCPAddr); !ok || !slices.Contains(exclude, addr.Port) {
			return ln, nil
		}
		turnedDown = append(turnedDown, ln)
	}
	return nil, fmt.Errorf("no free loopback port apart from %v", exclude)
}

// offlineEnv sends every HTTP request of the child that is not to this
// machine to proxy, which refuses it, so a worker that starts before the
// sandbox finishes configuring telecine cannot reach the internet. The
// sandbox's own servers are on loopback. REQUEST_METHOD is dropped too:
// with it set, Go takes the child for a CGI request and refuses every
// plain HTTP request rather than use HTTP_PROXY.
func offlineEnv(env []string, proxy string) []string {
	out := make([]string, 0, len(env)+6)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "REQUEST_METHOD":
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"HTTP_PROXY="+proxy, "HTTPS_PROXY="+proxy, "http_proxy="+proxy, "https_proxy="+proxy,
		"NO_PROXY=127.0.0.1,localhost,::1", "no_proxy=127.0.0.1,localhost,::1")
}

// disableStoredSubtitleProviders turns off, in a database a previous run
// left in dataDir, every subtitle provider, keeping priority and settings
// as DisableNetworkSubtitleProviders does. A fresh data directory has no
// database and nothing to do. The database is the one telecine serve
// --data-dir opens with the child's environment, looked up by lookupEnv; a
// retained config naming another one is refused. It holds the serving
// lock while it works, so a database another server is serving is never
// changed, and it migrates nothing: the schema is the selected binary's to
// upgrade, and one with no subtitle providers yet is left as it is.
func disableStoredSubtitleProviders(ctx context.Context, dataDir string, lookupEnv func(string) (string, bool)) error {
	path, err := sandboxDatabase(dataDir, lookupEnv)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect telecine database: %w", err)
	}
	lock, err := lockServing(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Set("mode", "rw")
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", sqliteuri.File(abs, q))
	if err != nil {
		return fmt.Errorf("open telecine database to disable subtitle providers: %w", err)
	}
	defer func() { _ = db.Close() }()
	var has bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'subtitle_providers')`).Scan(&has); err != nil {
		return fmt.Errorf("inspect telecine database: %w", err)
	}
	if !has {
		return nil
	}
	if _, err := db.ExecContext(ctx, `UPDATE subtitle_providers SET enabled = 0 WHERE enabled <> 0`); err != nil {
		return fmt.Errorf("disable stored subtitle providers: %w", err)
	}
	return db.Close()
}

// sandboxDatabase is the database telecine serve --data-dir dataDir opens:
// dataDir/telecine.db, unless the retained config.yaml, read with the
// child's environment, names another, which the sandbox refuses rather
// than prepare the wrong file.
func sandboxDatabase(dataDir string, lookupEnv func(string) (string, bool)) (string, error) {
	want := filepath.Join(dataDir, "telecine.db")
	cfg, err := config.ReadWithEnv(filepath.Join(dataDir, "config.yaml"), lookupEnv, config.InitOverrides{})
	if err != nil {
		return "", fmt.Errorf("read the sandbox config: %w", err)
	}
	if cfg.DBPath != "" && cfg.DBPath != filepath.Join(cfg.DataDir, "telecine.db") && filepath.Clean(cfg.DBPath) != filepath.Clean(want) {
		return "", fmt.Errorf("the sandbox config names database %q; the sandbox only runs on %q", cfg.DBPath, want)
	}
	// A database linked from elsewhere is another installation's, though
	// the data directory itself may be a link.
	if info, err := os.Lstat(want); err == nil && info.Mode()&os.ModeSymlink != 0 {
		dir, err := filepath.EvalSymlinks(dataDir)
		if err != nil {
			return "", fmt.Errorf("resolve the sandbox data directory: %w", err)
		}
		target, err := filepath.EvalSymlinks(want)
		if err != nil {
			return "", fmt.Errorf("resolve the sandbox database %q: %w", want, err)
		}
		if filepath.Dir(target) != dir {
			return "", fmt.Errorf("the sandbox database %q links to %q, outside the data directory %q", want, target, dir)
		}
	}
	// So is a file with another name elsewhere: a hard link. Its lock file
	// is named after this path, so another server's lock does not hold it.
	if info, err := os.Stat(want); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode().IsRegular() && st.Nlink > 1 {
			return "", fmt.Errorf("the sandbox database %q has %d hard links; another installation may use it", want, st.Nlink)
		}
	}
	return want, nil
}

// lockServing takes the lock telecine serve holds on the database at path,
// the same one (store.LockServing), failing if a server holds it now.
func lockServing(path string) (*os.File, error) {
	lock, err := store.LockServing(path)
	if err != nil {
		return nil, fmt.Errorf("another telecine is serving %q: %w", path, err)
	}
	return lock, nil
}

func filterTelecineEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "TELECINE_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// DisableNetworkSubtitleProviders turns off every enabled subtitle provider,
// since each one reaches a public site, so the sandbox stays offline. It
// keeps each provider's priority and leaves its settings as they are, so
// switching one back on restores it. The change lives in telecine's
// database and survives restarts.
func (s *TelecineSupervisor) DisableNetworkSubtitleProviders(ctx context.Context) error {
	client := &http.Client{Timeout: 5 * time.Second}
	call := func(method, path string, body io.Reader) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, s.TelecineURL()+path, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", s.APIKey())
		return client.Do(req)
	}

	resp, err := call(http.MethodGet, "/api/v3/subtitles/provider", nil)
	if err != nil {
		return fmt.Errorf("list subtitle providers: %w", err)
	}
	var providers []struct {
		Kind     string `json:"kind"`
		Enabled  bool   `json:"enabled"`
		Priority int    `json:"priority"`
	}
	err = json.NewDecoder(resp.Body).Decode(&providers)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || err != nil {
		return fmt.Errorf("list subtitle providers: status %d: %v", resp.StatusCode, err)
	}

	for _, p := range providers {
		if !p.Enabled {
			continue
		}
		// No settings field: telecine keeps the provider's settings.
		body := fmt.Sprintf(`{"enabled":false,"priority":%d}`, p.Priority)
		resp, err := call(http.MethodPut, "/api/v3/subtitles/provider/"+p.Kind, strings.NewReader(body))
		if err != nil {
			return fmt.Errorf("disable subtitle provider %s: %w", p.Kind, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("disable subtitle provider %s: status %d", p.Kind, resp.StatusCode)
		}
	}
	return nil
}
