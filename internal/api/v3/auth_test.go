package v3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/api/prowlarr"
	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

func TestIssueVerifiedLoginSessionUsesCurrentSigningCredentials(t *testing.T) {
	srv, _, _, _ := newAuthTestServer(t, config.AuthMethodForms)
	srv.setAuthState(config.AuthMethodForms, "admin", "verified-account-hash")
	verified := srv.CurrentAuthState()
	login := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", nil)

	srv.setAPIKey("new-login-session-signing-key", "rotated-session-generation")
	rec := httptest.NewRecorder()
	if state, ok := srv.issueVerifiedLoginSession(rec, login, verified, false); !ok || state != verified {
		t.Fatal("key rotation did not allow the unchanged verified account to log in")
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login issued %d cookies, want one", len(cookies))
	}
	check := httptest.NewRequest(http.MethodGet, "/api/v3/auth/status", nil)
	check.AddCookie(cookies[0])
	if !srv.ValidateBrowserSession(check) {
		t.Fatal("fresh login cookie is not valid under the rotated key and generation")
	}

	srv.setAuthState(config.AuthMethodForms, verified.Username, "changed-account-hash")
	rec = httptest.NewRecorder()
	if _, ok := srv.issueVerifiedLoginSession(rec, login, verified, false); ok || len(rec.Result().Cookies()) != 0 {
		t.Fatal("stale account verification issued a cookie")
	}
}

func newAuthTestServer(t *testing.T, authMethod string) (*Server, *store.Store, string, *time.Time) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.DBPath = filepath.Join(dir, "telecine.db")
	cfg.APIKey = "test-api-key-0123456789abcdef0123"
	cfg.AuthMethod = authMethod
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save initial config: %v", err)
	}

	st, err := store.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	bus := scheduler.NewEventBus()
	t.Cleanup(bus.Close)

	libSvc, err := library.NewService(library.ServiceConfig{Store: st})
	if err != nil {
		t.Fatalf("library.NewService: %v", err)
	}

	redactor := config.NewRedactor(cfg.Secrets()...)
	srv, err := NewServer(ServerConfig{
		Config:               &cfg,
		ConfigPath:           cfgPath,
		Store:                st,
		Library:              libSvc,
		EventBus:             bus,
		Redactor:             redactor,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		SSEKeepaliveInterval: 30 * time.Millisecond,
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, st, cfgPath, &now
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestHandleUpdateAuthCredentialsRequiresAuthorization(t *testing.T) {
	srv, _, configPath, _ := newAuthTestServer(t, config.AuthMethodForms)
	request := httptest.NewRequest(http.MethodPut, "/api/v3/auth/credentials", strings.NewReader(`{"username":"updated","password":"test-password"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.handleUpdateAuthCredentials(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("credentials update without authorization = %d, want 401", response.Code)
	}
	cfg, err := config.LoadWithEnv(configPath, nil)
	if err != nil || cfg.AuthUsername != "" || srv.CurrentAuthState().Username != "" {
		t.Fatalf("unauthenticated credentials update changed the account: %v", err)
	}
}

func TestAuthCredentialsPersistenceFailureLeavesLiveCredentials(t *testing.T) {
	srv, _, configPath, _ := newAuthTestServer(t, config.AuthMethodForms)
	setup := httptest.NewRequest(http.MethodPost, "/api/v3/auth/setup", strings.NewReader(`{"username":"admin","password":"test-password"}`))
	setupResponse := httptest.NewRecorder()
	srv.ServeHTTP(setupResponse, setup)
	cookie := findCookie(setupResponse.Result().Cookies(), config.SessionCookieName)
	if setupResponse.Code != http.StatusOK || cookie == nil {
		t.Fatalf("setup did not issue a session: status %d", setupResponse.Code)
	}

	srv.configPath = t.TempDir()
	update := httptest.NewRequest(http.MethodPut, "/api/v3/auth/credentials", strings.NewReader(`{"authMethod":"external","username":"updated"}`))
	update.AddCookie(cookie)
	response := httptest.NewRecorder()
	srv.ServeHTTP(response, update)
	if response.Code != http.StatusInternalServerError || len(response.Result().Cookies()) != 0 {
		t.Fatalf("failed update published a response credential: status %d", response.Code)
	}

	status := httptest.NewRequest(http.MethodGet, "/api/v3/auth/status", nil)
	status.AddCookie(cookie)
	statusResponse := httptest.NewRecorder()
	srv.ServeHTTP(statusResponse, status)
	var live authStatusResponse
	if err := json.Unmarshal(statusResponse.Body.Bytes(), &live); err != nil {
		t.Fatal(err)
	}
	if statusResponse.Code != http.StatusOK || !live.Authenticated || live.AuthMethod != config.AuthMethodForms || live.Username != "admin" {
		t.Fatalf("failed update changed live credentials: status %d, auth status %+v", statusResponse.Code, live)
	}
	persisted, err := config.LoadWithEnv(configPath, nil)
	if err != nil || persisted.AuthUsername != "admin" || persisted.AuthMethod != config.AuthMethodForms {
		t.Fatalf("failed update changed persisted credentials: %v", err)
	}
}

func TestFormsAuthLifecycleAndCrossServerValidation(t *testing.T) {
	srv, st, cfgPath, nowPtr := newAuthTestServer(t, config.AuthMethodForms)

	sonarrSrv, err := sonarr.NewServer(sonarr.ServerConfig{
		Config:           srv.cfg,
		URLBase:          "/sonarr",
		APIKeyFunc:       srv.CurrentAPIKey,
		HostCredentials:  srv,
		SessionValidator: srv.ValidateBrowserSession,
		Store:            st,
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:              func() time.Time { return *nowPtr },
	})
	if err != nil {
		t.Fatalf("sonarr.NewServer: %v", err)
	}

	prowlarrSrv, err := prowlarr.NewServer(prowlarr.ServerConfig{
		Store:            st,
		APIKeyFunc:       srv.CurrentAPIKey,
		SessionValidator: srv.ValidateBrowserSession,
		URLBase:          "/prowlarr",
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:              func() time.Time { return *nowPtr },
	})
	if err != nil {
		t.Fatalf("prowlarr.NewServer: %v", err)
	}

	rootMux := http.NewServeMux()
	rootMux.Handle("/sonarr/", sonarrSrv)
	rootMux.Handle("/sonarr", sonarrSrv)
	rootMux.Handle("/prowlarr/", prowlarrSrv)
	rootMux.Handle("/prowlarr", prowlarrSrv)
	rootMux.Handle("/", srv)

	// 1. Initial GET /api/v3/auth/status: unauthenticated, hasCredentials=false
	rec := httptest.NewRecorder()
	rootMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v3/auth/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("initial status code = %d, want 200", rec.Code)
	}
	var stResp authStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if stResp.Authenticated || stResp.HasCredentials || stResp.AuthMethod != config.AuthMethodForms {
		t.Fatalf("unexpected initial auth status: %+v", stResp)
	}

	// Unauthenticated API endpoints still return 401
	for _, path := range []string{"/api/v3/movie", "/sonarr/api/v3/series", "/prowlarr/api/v1/system/status"} {
		r := httptest.NewRecorder()
		rootMux.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
		if r.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", path, r.Code)
		}
	}

	// 2. POST /api/v3/auth/setup sets cookie and persists PBKDF2 hash
	setupBody := `{"username":"admin","password":"telecine-password-1","rememberMe":true}`
	setupReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/setup", strings.NewReader(setupBody))
	setupReq.Header.Set("Content-Type", "application/json")
	setupRec := httptest.NewRecorder()
	rootMux.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("setup status = %d, want 200: %s", setupRec.Code, setupRec.Body.String())
	}
	cookie := findCookie(setupRec.Result().Cookies(), config.SessionCookieName)
	if cookie == nil || cookie.Value == "" || !cookie.HttpOnly {
		t.Fatalf("expected HttpOnly %s cookie from setup, got %+v", config.SessionCookieName, cookie)
	}

	// Verify persisted config has hash (not plaintext) and preserved APIKey
	reloadedCfg, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloadedCfg.APIKey != srv.CurrentAPIKey() {
		t.Fatalf("api_key changed on setup")
	}
	if reloadedCfg.AuthUsername != "admin" || !config.VerifyPassword("telecine-password-1", reloadedCfg.AuthPasswordHash) {
		t.Fatalf("persisted auth credentials mismatch: %+v", reloadedCfg)
	}

	// 2nd setup attempt must return 409 Conflict
	setupReq2 := httptest.NewRequest(http.MethodPost, "/api/v3/auth/setup", strings.NewReader(setupBody))
	setupReq2.Header.Set("Content-Type", "application/json")
	setupRec2 := httptest.NewRecorder()
	rootMux.ServeHTTP(setupRec2, setupReq2)
	if setupRec2.Code != http.StatusConflict {
		t.Fatalf("second setup status = %d, want 409", setupRec2.Code)
	}

	// 3. Session cookie authenticates Radarr, Sonarr, Prowlarr, and SSE /api/v3/events
	for _, path := range []string{"/api/v3/movie", "/sonarr/api/v3/series", "/prowlarr/api/v1/system/status"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		r := httptest.NewRecorder()
		rootMux.ServeHTTP(r, req)
		if r.Code != http.StatusOK {
			t.Fatalf("cookie GET %s = %d, want 200: %s", path, r.Code, r.Body.String())
		}
	}

	for _, path := range []string{"/api/v3/config/host", "/api/v3/config/host/1", "/sonarr/api/v3/config/host", "/sonarr/api/v3/config/host/1"} {
		unauthorized := httptest.NewRecorder()
		rootMux.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, path, nil))
		if unauthorized.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", path, unauthorized.Code)
		}
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		rootMux.ServeHTTP(response, request)
		var host HostConfigResource
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &host) != nil || host.APIKey != reloadedCfg.APIKey {
			t.Fatalf("authenticated GET %s did not return the configured API key (status %d)", path, response.Code)
		}
	}

	hostUpdate := httptest.NewRequest(http.MethodPut, "/sonarr/api/v3/config/host/1", strings.NewReader(`{"instanceName":"Telecine TV"}`))
	hostUpdate.AddCookie(cookie)
	hostUpdateResponse := httptest.NewRecorder()
	rootMux.ServeHTTP(hostUpdateResponse, hostUpdate)
	var updatedHost HostConfigResource
	if hostUpdateResponse.Code != http.StatusAccepted || json.Unmarshal(hostUpdateResponse.Body.Bytes(), &updatedHost) != nil || updatedHost.APIKey != reloadedCfg.APIKey || updatedHost.InstanceName != "Telecine TV" {
		t.Fatalf("authorized Sonarr host PUT did not keep the live key and update the instance name: status %d", hostUpdateResponse.Code)
	}

	// Live HTTP test server for SSE streaming with cookie (no ?apikey=)
	ts := httptest.NewServer(rootMux)
	defer ts.Close()
	sseReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v3/events", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	sseReq.AddCookie(cookie)
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelSSE()
	sseReq = sseReq.WithContext(sseCtx)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/v3/events with cookie: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK {
		_ = sseResp.Body.Close()
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	line, err := bufio.NewReader(sseResp.Body).ReadString('\n')
	_ = sseResp.Body.Close()
	if err != nil || !strings.Contains(line, "keepalive") {
		t.Fatalf("expected SSE keepalive line, got %q (err=%v)", line, err)
	}

	// 4. Logout clears cookie and rejects subsequent unauthenticated request
	logoutRec := httptest.NewRecorder()
	rootMux.ServeHTTP(logoutRec, httptest.NewRequest(http.MethodPost, "/api/v3/auth/logout", nil))
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout status = %d, want 200", logoutRec.Code)
	}
	cleared := findCookie(logoutRec.Result().Cookies(), config.SessionCookieName)
	if cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("expected MaxAge < 0 on logout cookie, got %+v", cleared)
	}

	// 5. Login with form-urlencoded succeeds
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "telecine-password-1")
	form.Set("rememberMe", "false")
	loginFormReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", strings.NewReader(form.Encode()))
	loginFormReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginFormRec := httptest.NewRecorder()
	rootMux.ServeHTTP(loginFormRec, loginFormReq)
	if loginFormRec.Code != http.StatusOK {
		t.Fatalf("form login status = %d, want 200: %s", loginFormRec.Code, loginFormRec.Body.String())
	}
	oldCookie := findCookie(loginFormRec.Result().Cookies(), config.SessionCookieName)
	if oldCookie == nil || oldCookie.Value == "" {
		t.Fatalf("expected session cookie after form login")
	}

	// 6. PUT /api/v3/auth/credentials requires auth and invalidates old cookies while issuing a fresh one
	unauthCredReq := httptest.NewRequest(http.MethodPut, "/api/v3/auth/credentials", strings.NewReader(`{"password":"new-pass-2"}`))
	unauthCredRec := httptest.NewRecorder()
	rootMux.ServeHTTP(unauthCredRec, unauthCredReq)
	if unauthCredRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated PUT /api/v3/auth/credentials = %d, want 401", unauthCredRec.Code)
	}

	credReq := httptest.NewRequest(http.MethodPut, "/api/v3/auth/credentials", strings.NewReader(`{"username":"admin2","password":"new-pass-2"}`))
	credReq.Header.Set("Content-Type", "application/json")
	credReq.AddCookie(oldCookie)
	credRec := httptest.NewRecorder()
	rootMux.ServeHTTP(credRec, credReq)
	if credRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v3/auth/credentials = %d, want 200: %s", credRec.Code, credRec.Body.String())
	}
	freshCookie := findCookie(credRec.Result().Cookies(), config.SessionCookieName)
	if freshCookie == nil || freshCookie.Value == "" || freshCookie.Value == oldCookie.Value {
		t.Fatalf("expected fresh rotated session cookie on credentials update")
	}

	// Old cookie is immediately rejected
	oldCheckReq := httptest.NewRequest(http.MethodGet, "/api/v3/movie", nil)
	oldCheckReq.AddCookie(oldCookie)
	oldCheckRec := httptest.NewRecorder()
	rootMux.ServeHTTP(oldCheckRec, oldCheckReq)
	if oldCheckRec.Code != http.StatusUnauthorized {
		t.Fatalf("old cookie after password change = %d, want 401", oldCheckRec.Code)
	}

	// Fresh cookie works
	freshCheckReq := httptest.NewRequest(http.MethodGet, "/api/v3/movie", nil)
	freshCheckReq.AddCookie(freshCookie)
	freshCheckRec := httptest.NewRecorder()
	rootMux.ServeHTTP(freshCheckRec, freshCheckReq)
	if freshCheckRec.Code != http.StatusOK {
		t.Fatalf("fresh cookie after password change = %d, want 200", freshCheckRec.Code)
	}

	// 7. Failed logins trigger 429 Too Many Requests after 10 failures
	for i := range maxLoginFailures {
		badReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", bytes.NewBufferString(`{"username":"admin2","password":"wrong"}`))
		badReq.Header.Set("Content-Type", "application/json")
		badReq.RemoteAddr = "203.0.113.50:4444"
		badRec := httptest.NewRecorder()
		rootMux.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusUnauthorized {
			t.Fatalf("bad login attempt %d = %d, want 401", i+1, badRec.Code)
		}
	}
	throttledReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", bytes.NewBufferString(`{"username":"admin2","password":"new-pass-2"}`))
	throttledReq.Header.Set("Content-Type", "application/json")
	throttledReq.RemoteAddr = "203.0.113.50:4444"
	throttledRec := httptest.NewRecorder()
	rootMux.ServeHTTP(throttledRec, throttledReq)
	if throttledRec.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled login status = %d, want 429", throttledRec.Code)
	}

	// Advancing past 1 minute resets rate limiter
	*nowPtr = nowPtr.Add(61 * time.Second)
	okReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", bytes.NewBufferString(`{"username":"admin2","password":"new-pass-2"}`))
	okReq.Header.Set("Content-Type", "application/json")
	okReq.RemoteAddr = "203.0.113.50:4444"
	okRec := httptest.NewRecorder()
	rootMux.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("login after cooldown = %d, want 200: %s", okRec.Code, okRec.Body.String())
	}
}

func TestAuthMethodNoneAndExternal(t *testing.T) {
	for _, method := range []string{config.AuthMethodNone, config.AuthMethodExternal} {
		t.Run(method, func(t *testing.T) {
			srv, st, _, _ := newAuthTestServer(t, method)

			sonarrSrv, err := sonarr.NewServer(sonarr.ServerConfig{
				Config:           srv.cfg,
				URLBase:          "/sonarr",
				APIKeyFunc:       srv.CurrentAPIKey,
				SessionValidator: srv.ValidateBrowserSession,
				Store:            st,
				Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil {
				t.Fatalf("sonarr.NewServer: %v", err)
			}
			prowlarrSrv, err := prowlarr.NewServer(prowlarr.ServerConfig{
				Store:            st,
				APIKeyFunc:       srv.CurrentAPIKey,
				SessionValidator: srv.ValidateBrowserSession,
				URLBase:          "/prowlarr",
				Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil {
				t.Fatalf("prowlarr.NewServer: %v", err)
			}

			rootMux := http.NewServeMux()
			rootMux.Handle("/sonarr/", sonarrSrv)
			rootMux.Handle("/prowlarr/", prowlarrSrv)
			rootMux.Handle("/", srv)

			rec := httptest.NewRecorder()
			rootMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v3/auth/status", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			var stResp authStatusResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &stResp); err != nil {
				t.Fatalf("decode status: %v", err)
			}
			if !stResp.Authenticated || stResp.AuthMethod != method {
				t.Fatalf("expected authenticated=true for %s, got %+v", method, stResp)
			}

			for _, path := range []string{"/api/v3/movie", "/sonarr/api/v3/series", "/prowlarr/api/v1/system/status"} {
				r := httptest.NewRecorder()
				rootMux.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
				if r.Code != http.StatusOK {
					t.Fatalf("GET %s under %s = %d, want 200", path, method, r.Code)
				}
			}
		})
	}
}

func TestAuthSetupRejectsNonFormsAuthMethod(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for _, method := range []string{config.AuthMethodNone, config.AuthMethodExternal} {
		t.Run(method, func(t *testing.T) {
			cfg := config.Default()
			cfg.DataDir = tmpDir
			cfg.APIKey = "auth-setup-test-key"
			cfg.AuthMethod = method
			srv, err := NewServer(ServerConfig{
				Config: &cfg,
				Store:  st,
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}

			body := `{"username":"admin","password":"strong-password-123","rememberMe":false}`
			req := httptest.NewRequest(http.MethodPost, "/api/v3/auth/setup", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict {
				t.Fatalf("method=%q: POST /api/v3/auth/setup status=%d, want 409 (%s)", method, rec.Code, rec.Body.String())
			}
			state := srv.CurrentAuthState()
			if state.Username != "" || state.PasswordHash != "" {
				t.Fatalf("credentials should not have been set for method=%q: %+v", method, state)
			}
		})
	}
}
