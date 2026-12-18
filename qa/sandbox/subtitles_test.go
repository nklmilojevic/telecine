package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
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

// A data directory a previous run left has its subtitle providers turned
// off before telecine starts, so no worker can search before the sandbox
// is ready; priority and settings stay.
func TestARetainedDatabaseIsOfflineBeforeTelecineStarts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := disableStoredSubtitleProviders(ctx, dir, noEnv); err != nil {
		t.Fatalf("a fresh data directory: %v", err)
	}
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO subtitle_providers (kind, name, enabled, priority, settings_json)
		VALUES ('tvsubtitles', 'TVSubtitles', 1, 3, '{"baseUrl":"http://mirror.example"}')`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := disableStoredSubtitleProviders(ctx, dir, noEnv); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var enabled, priority int
	var settings string
	if err := st.ReaderDB().QueryRowContext(ctx, `SELECT enabled, priority, settings_json FROM subtitle_providers WHERE kind = 'tvsubtitles'`).Scan(&enabled, &priority, &settings); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 || priority != 3 || settings != `{"baseUrl":"http://mirror.example"}` {
		t.Fatalf("provider enabled=%d priority=%d settings=%s; want it off, the rest kept", enabled, priority, settings)
	}
}

// The child's HTTP requests to anything but this machine go to the proxy
// the sandbox gives it.
func TestTelecineRunsWithLoopbackOnlyHTTP(t *testing.T) {
	const proxy = "http://127.0.0.1:41234"
	env := offlineEnv([]string{"PATH=/bin", "HTTPS_PROXY=http://corp:3128", "no_proxy=*"}, proxy)
	get := func(name string) (string, bool) {
		for _, kv := range env {
			if k, v, _ := strings.Cut(kv, "="); k == name {
				return v, true
			}
		}
		return "", false
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if v, _ := get(name); v != proxy {
			t.Errorf("%s = %q, want the sandbox's proxy", name, v)
		}
	}
	if v, _ := get("no_proxy"); v != "127.0.0.1,localhost,::1" {
		t.Errorf("no_proxy = %q, want loopback only", v)
	}
	if _, ok := get("PATH"); !ok {
		t.Error("PATH was dropped")
	}
}

// The sandbox's proxy forwards nothing: a plain request and an HTTPS
// tunnel through it are both refused, and nothing answers once it stops.
func TestTheSandboxProxyRefusesEveryRequest(t *testing.T) {
	var reached atomic.Bool
	mark := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) })
	upstream := httptest.NewServer(mark)
	defer upstream.Close()
	tlsUpstream := httptest.NewTLSServer(mark)
	defer tlsUpstream.Close()
	proxy, stop, err := startRefusingProxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	proxyURL, err := url.Parse(proxy)
	if err != nil {
		t.Fatal(err)
	}
	// The client trusts the TLS upstream: only the proxy can stop it.
	trusting, ok := tlsUpstream.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("the TLS upstream's client transport is %T", tlsUpstream.Client().Transport)
	}
	tlsConfig := trusting.TLSClientConfig.Clone()
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: tlsConfig}}
	resp, err := client.Get(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || reached.Load() {
		t.Fatalf("a request through the proxy: %d, upstream reached %t; want it refused", resp.StatusCode, reached.Load())
	}
	resp, err = client.Get(tlsUpstream.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("an HTTPS tunnel through the proxy answered %d; want it refused", resp.StatusCode)
	}
	if !strings.Contains(err.Error(), http.StatusText(http.StatusForbidden)) || reached.Load() {
		t.Fatalf("an HTTPS tunnel through the proxy: %v, upstream reached %t; want the CONNECT refused", err, reached.Load())
	}
	stop()
	if resp, err := client.Get(upstream.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("the stopped proxy answered %d", resp.StatusCode)
	}
}

// A child started from a CGI-looking environment still reaches loopback
// directly and the internet only through the refusing proxy: Go's HTTP
// client refuses HTTP_PROXY outright when REQUEST_METHOD is set.
func TestTheOfflineChildIsNotACGIRequest(t *testing.T) {
	if urls := os.Getenv("QA_SANDBOX_PROXY_CHILD"); urls != "" {
		for _, u := range strings.Fields(urls) {
			resp, err := http.Get(u)
			if err != nil {
				fmt.Printf("%s error %v\n", u, err)
				continue
			}
			_ = resp.Body.Close()
			fmt.Printf("%s %d\n", u, resp.StatusCode)
		}
		return
	}
	local := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer local.Close()
	proxy, stop, err := startRefusingProxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	const remote = "http://telecine-qa.invalid/"
	cmd := exec.Command(os.Args[0], "-test.run=^TestTheOfflineChildIsNotACGIRequest$")
	cmd.Env = append(offlineEnv(append(os.Environ(), "REQUEST_METHOD=GET"), proxy), "QA_SANDBOX_PROXY_CHILD="+local.URL+" "+remote)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	for _, want := range []string{local.URL + " 200", remote + " 403"} {
		if !strings.Contains(string(out), want+"\n") {
			t.Errorf("the child said\n%s\nwant %q", out, want)
		}
	}
}
