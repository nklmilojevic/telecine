package v3

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
)

func TestHostConfigWriteRequiresCurrentAuthorization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.Default()
	cfg.APIKey = "host-config-test-key"
	requestAuthorized := true
	validateSession := func(*http.Request) bool { return requestAuthorized }
	srv, err := NewServer(ServerConfig{
		Config: &cfg, Store: st, SessionValidator: validateSession,
	})
	if err != nil {
		t.Fatal(err)
	}

	tv, err := sonarr.NewServer(sonarr.ServerConfig{
		Store: st, HostCredentials: srv, SessionValidator: validateSession,
		APIKeyFunc: srv.CurrentAPIKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		handler http.Handler
	}{
		{name: "Radarr", handler: srv},
		{name: "Sonarr", handler: tv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requestAuthorized = true
			body := io.MultiReader(readerFunc(func([]byte) (int, error) {
				requestAuthorized = false
				return 0, io.EOF
			}), strings.NewReader(`{"instanceName":"Updated"}`))
			req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", body)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			tc.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), cfg.APIKey) {
				t.Fatalf("host PUT must return 401 without the API key once authorization expires; got status %d", rec.Code)
			}
			if _, err := st.ReadQueries().GetSetting(ctx, settingKeyHost); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("host setting lookup = %v, want no saved setting", err)
			}
		})
	}
}

func TestSonarrHostConfigWritesResponseAfterReleasingCredentialLock(t *testing.T) {
	srv, st, _, _ := newAuthTestServer(t, config.AuthMethodForms)
	tv, err := sonarr.NewServer(sonarr.ServerConfig{Store: st, HostCredentials: srv, APIKeyFunc: srv.CurrentAPIKey})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"saved update", `{"instanceName":"Updated"}`, http.StatusAccepted},
		{"invalid host setting", `{"proxyType":"invalid"}`, http.StatusBadRequest},
		{"pending rotation", `{"instanceName":"Not updated"}`, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status == http.StatusConflict {
				if err := srv.saveSettingJSON(context.Background(), store.PendingAPIKeyRotationSetting, struct{}{}); err != nil {
					t.Fatal(err)
				}
			}
			recorder := httptest.NewRecorder()
			writer := hostResponseWriter{ResponseRecorder: recorder, beforeHeader: func() {
				if !srv.authWriteMu.TryLock() {
					t.Error("response began while the credential write lock was held")
					return
				}
				srv.authWriteMu.Unlock()
			}}
			req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", srv.CurrentAPIKey())
			tv.ServeHTTP(writer, req)
			if recorder.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", recorder.Code, tc.status, recorder.Body.String())
			}
		})
	}
}

type hostResponseWriter struct {
	*httptest.ResponseRecorder
	beforeHeader func()
}

func (w hostResponseWriter) WriteHeader(status int) {
	w.beforeHeader()
	w.ResponseRecorder.WriteHeader(status)
}

func TestHostConfigReadUsesAuthorizedCredentialSnapshot(t *testing.T) {
	srv, _, _, _ := newAuthTestServer(t, config.AuthMethodForms)
	key := srv.CurrentAPIKey()
	srv.sessionValidator = func(*http.Request) bool {
		srv.setAuthState(config.AuthMethodExternal, "", "")
		return true
	}

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	srv.handleGetHostConfig(response, request)
	var host HostConfigResource
	if err := json.Unmarshal(response.Body.Bytes(), &host); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || host.APIKey != key || host.AuthenticationMethod != config.AuthMethodForms {
		t.Fatalf("host response did not use the selected credential snapshot: status %d, method %s", response.Code, host.AuthenticationMethod)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func requireConfigDirectorySync(t *testing.T, configPath string) {
	t.Helper()
	if err := config.SyncConfigDirectory(configPath); errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL) {
		t.Skipf("config directory sync unsupported: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
}

func TestHostConfigRestoredKeyDoesNotRestoreBrowserSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	passwordHash, err := config.HashPassword("test-password")
	if err != nil {
		t.Fatal(err)
	}
	const keyA, keyB = "initial-test-api-key", "rotated-test-api-key"
	cfg := config.Default()
	cfg.APIKey = keyA
	cfg.DataDir = dir
	cfg.DBPath = filepath.Join(dir, "telecine.db")
	cfg.AuthUsername = "admin"
	cfg.AuthPasswordHash = passwordHash
	configPath := filepath.Join(dir, "telecine.yaml")
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	requireConfigDirectorySync(t, configPath)
	now := time.Now().UTC()
	boot := func() *Server {
		t.Helper()
		loaded, err := config.LoadWithEnv(configPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		srv, err := NewServer(ServerConfig{Config: &loaded, ConfigPath: configPath, Store: st, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	srv := boot()
	responseCookie := func(rec *httptest.ResponseRecorder, wantStatus int) *http.Cookie {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("response status = %d, want %d", rec.Code, wantStatus)
		}
		for _, cookie := range rec.Result().Cookies() {
			if cookie.Name == config.SessionCookieName && cookie.Value != "" {
				return cookie
			}
		}
		t.Fatal("missing browser session cookie")
		return nil
	}
	login := func(remember bool) *http.Cookie {
		t.Helper()
		body := fmt.Sprintf(`{"username":"admin","password":"test-password","rememberMe":%t}`, remember)
		req := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return responseCookie(rec, http.StatusOK)
	}
	rotate := func(cookie *http.Cookie, key, intent string) *http.Cookie {
		t.Helper()
		body := fmt.Sprintf(`{"apiKey":%q}`, key)
		req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?"+intent, strings.NewReader(body))
		req.AddCookie(cookie)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return responseCookie(rec, http.StatusAccepted)
	}
	validate := func(cookie *http.Cookie) bool {
		req := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
		req.AddCookie(cookie)
		return srv.ValidateBrowserSession(req)
	}

	rotatingBrowser, otherBrowser := login(false), login(true)
	rotated := rotate(rotatingBrowser, keyB, "rotateApiKey=true")
	srv = boot()
	if !validate(rotated) || validate(otherBrowser) {
		t.Fatal("after rotation and restart only the refreshed session should be valid")
	}
	restored := rotate(rotated, keyA, "allowSupersededApiKey=true")
	srv = boot()
	if srv.CurrentAPIKey() != keyA || !validate(restored) || validate(otherBrowser) || validate(rotated) {
		t.Fatal("restoring the API key should not restore any original sessions")
	}
}

func TestActivatePreservedAPIKeyRequiresAuthorization(t *testing.T) {
	srv, _, configPath, _ := newAuthTestServer(t, config.AuthMethodForms)
	initialKey := srv.CurrentAPIKey()
	attempt := httptest.NewRequest(http.MethodPost, "/api/v3/migration/radarr", nil)
	if key, err := srv.activatePreservedAPIKey(httptest.NewRecorder(), attempt, "preserved-test-key"); key != "" || !errors.Is(err, errAPIKeyActivationUnauthorized) {
		t.Fatalf("unauthenticated key activation did not return an authorization error: %v", err)
	}
	storedKey, err := config.ReadFileAPIKey(configPath)
	if err != nil || storedKey != initialKey || srv.CurrentAPIKey() != initialKey {
		t.Fatalf("unauthenticated key activation changed the credential: %v", err)
	}
}

func TestHostConfigRecoversPendingAPIKeyRotationOnStartup(t *testing.T) {
	t.Parallel()
	const oldKey, newKey = "previous-test-api-key", "next-test-api-key"
	for _, tc := range []struct {
		name           string
		key            string
		commit         bool
		unavailableDir bool
	}{
		{name: "before config write", key: oldKey},
		{name: "after config write", key: newKey, commit: true},
		{name: "after config write with unavailable config directory", key: newKey, commit: true, unavailableDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			configDir := filepath.Join(dir, "config")
			dbPath, configPath := filepath.Join(dir, "telecine.db"), filepath.Join(configDir, "telecine.yaml")
			st, err := store.Open(ctx, dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			cfg := config.Default()
			cfg.DataDir, cfg.DBPath, cfg.APIKey = dir, dbPath, oldKey
			if err := config.Save(configPath, cfg); err != nil {
				t.Fatal(err)
			}
			requireConfigDirectorySync(t, configPath)
			srv, err := NewServer(ServerConfig{Config: &cfg, ConfigPath: configPath, Store: st})
			if err != nil {
				t.Fatal(err)
			}
			pending := pendingAPIKeyRotation{
				PreviousFingerprint:    apiKeyFingerprint(oldKey),
				NextFingerprint:        apiKeyFingerprint(newKey),
				SupersededFingerprints: []string{apiKeyFingerprint(oldKey)},
				SessionGeneration:      "test-session-generation",
				HostConfig:             &HostConfigResource{InstanceName: "Restarted"},
			}
			if err := srv.saveSettingJSON(ctx, store.PendingAPIKeyRotationSetting, pending); err != nil {
				t.Fatal(err)
			}
			if tc.commit {
				if err := config.SaveAPIKey(configPath, cfg, tc.key); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.Open(ctx, dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			loaded, err := config.LoadWithEnv(configPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.unavailableDir {
				unavailableDir := configDir + ".unavailable"
				if err := os.Rename(configDir, unavailableDir); err != nil {
					t.Fatal(err)
				}
				if _, err := NewServer(ServerConfig{Config: &loaded, ConfigPath: configPath, Store: reopened}); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("startup with unavailable config directory: %v", err)
				}
				if _, err := reopened.ReadQueries().GetSetting(ctx, store.PendingAPIKeyRotationSetting); err != nil {
					t.Fatalf("pending rotation must remain until the config directory can be synced: %v", err)
				}
				if err := os.Rename(unavailableDir, configDir); err != nil {
					t.Fatal(err)
				}
			}
			srv, err = NewServer(ServerConfig{Config: &loaded, ConfigPath: configPath, Store: reopened})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := reopened.ReadQueries().GetSetting(ctx, store.PendingAPIKeyRotationSetting); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("pending rotation after startup: %v, want no row", err)
			}
			host, err := srv.currentHostConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if srv.CurrentAPIKey() != tc.key || srv.isSupersededAPIKey(oldKey) != tc.commit || (host.InstanceName == "Restarted") != tc.commit || (srv.sessionGeneration == pending.SessionGeneration) != tc.commit {
				t.Fatal("rotation, host settings, and browser session generation did not reconcile together")
			}
		})
	}
}

func TestHostConfigRotationPreflightsConfigDirectory(t *testing.T) {
	srv, st, configPath, _ := newAuthTestServer(t, config.AuthMethodForms)
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	key := srv.CurrentAPIKey()
	srv.syncConfigDir = func(string) error { return errors.ErrUnsupported }
	rec := putRotationTestHost(srv, key, `/api/v3/config/host?rotateApiKey=true`, `{"apiKey":"rotation-test-new-key"}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "without durable config directory sync") {
		t.Fatalf("rotation preflight rejection: status %d, body %s", rec.Code, rec.Body.String())
	}
	after, err := os.ReadFile(configPath)
	if err != nil || !bytes.Equal(before, after) || srv.CurrentAPIKey() != key {
		t.Fatalf("preflight failure changed live or persisted configuration: %v", err)
	}
	if _, err := st.ReadQueries().GetSetting(context.Background(), store.PendingAPIKeyRotationSetting); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("pending journal after preflight rejection: %v, want absent", err)
	}
}

func TestHostConfigRotationRequiresItsExistingConfigAndExpectedKey(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		change        func(string) error
	}{
		{"missing config", "persist API key", os.Remove},
		{"changed file key", "no longer matches the expected key", func(path string) error {
			return config.SaveAPIKey(path, config.Default(), "externally-replaced-test-key")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, configPath, _ := newAuthTestServer(t, config.AuthMethodForms)
			key := srv.CurrentAPIKey()
			if err := tc.change(configPath); err != nil {
				t.Fatal(err)
			}
			before, beforeErr := os.ReadFile(configPath)
			if beforeErr != nil && !errors.Is(beforeErr, os.ErrNotExist) {
				t.Fatal(beforeErr)
			}
			srv.syncConfigDir = func(string) error { return nil }
			rec := putRotationTestHost(srv, key, "/api/v3/config/host?rotateApiKey=true", `{"apiKey":"rotation-test-replacement-key"}`)
			if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), tc.message) {
				t.Fatalf("rotation: status %d, body %s", rec.Code, rec.Body.String())
			}
			after, afterErr := os.ReadFile(configPath)
			if (beforeErr == nil && (afterErr != nil || !bytes.Equal(before, after))) ||
				(beforeErr != nil && !errors.Is(afterErr, os.ErrNotExist)) || srv.CurrentAPIKey() != key {
				t.Fatalf("rotation changed the live key or persisted config: %v", afterErr)
			}
			if _, err := st.ReadQueries().GetSetting(context.Background(), store.PendingAPIKeyRotationSetting); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("pending journal after refusal: %v, want absent", err)
			}
		})
	}
}

func TestPendingHostRotationPreservesSecretsAndBlocksHostEditsUntilRestart(t *testing.T) {
	ctx := context.Background()
	srv, st, configPath, _ := newAuthTestServer(t, config.AuthMethodForms)
	oldKey := srv.CurrentAPIKey()
	const newKey = "rotation-test-new-key"
	requireConfigDirectorySync(t, configPath)

	const credentials = `{"password":"synthetic-host-password","oidcClientSecret":"synthetic-oidc-secret","proxyPassword":"synthetic-proxy-password","sslCertPassword":"synthetic-ssl-password"}`
	if rec := putRotationTestHost(srv, oldKey, "/api/v3/config/host", credentials); rec.Code != http.StatusAccepted {
		t.Fatalf("save host credentials: status %d, body %s", rec.Code, rec.Body.String())
	}
	calls := 0
	srv.syncConfigDir = func(path string) error {
		calls++
		if calls == 2 {
			return errors.New("injected post-rename sync failure")
		}
		return config.SyncConfigDirectory(path)
	}
	rotation := putRotationTestHost(srv, oldKey, "/api/v3/config/host?rotateApiKey=true", fmt.Sprintf(`{"apiKey":%q,"instanceName":"Reconciled"}`, newKey))
	if rotation.Code != http.StatusInternalServerError || !strings.Contains(rotation.Body.String(), "injected post-rename sync failure") {
		t.Fatalf("rotation after rename: status %d, body %s", rotation.Code, rotation.Body.String())
	}
	if key, err := config.ReadFileAPIKey(configPath); err != nil || key != newKey || srv.CurrentAPIKey() != oldKey {
		t.Fatalf("post-rename fault did not leave the expected file/live rotation state: %v", err)
	}
	row, err := st.ReadQueries().GetSetting(ctx, store.PendingAPIKeyRotationSetting)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"password"`, `"oidcClientSecret"`, `"proxyPassword"`, `"sslCertPassword"`, "synthetic-", newKey} {
		if strings.Contains(row.ValueJson, field) {
			t.Fatal("rotation journal contains a credential")
		}
	}
	tv, err := sonarr.NewServer(sonarr.ServerConfig{Store: st, APIKeyFunc: srv.CurrentAPIKey})
	if err != nil {
		t.Fatal(err)
	}
	for _, handler := range []http.Handler{srv, tv.Handler()} {
		if rec := putRotationTestHost(handler, oldKey, "/api/v3/config/host", `{"instanceName":"Later edit"}`); rec.Code != http.StatusConflict {
			t.Fatalf("pending rotation host edit: status %d, body %s", rec.Code, rec.Body.String())
		}
	}

	cfg, err := config.LoadWithEnv(configPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := NewServer(ServerConfig{Config: &cfg, ConfigPath: configPath, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	host, err := restarted.currentHostConfig(ctx)
	want := [4]string{"synthetic-host-password", "synthetic-oidc-secret", "synthetic-proxy-password", "synthetic-ssl-password"}
	if err != nil || host.rotationSecrets() != want || host.InstanceName != "Reconciled" || restarted.CurrentAPIKey() != newKey {
		t.Fatalf("restart did not reconcile host settings and retain committed secrets: %v", err)
	}
	if rec := putRotationTestHost(restarted, newKey, "/api/v3/config/host", `{"instanceName":"Later edit"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("host edit after reconciliation: status %d, body %s", rec.Code, rec.Body.String())
	}
}

func putRotationTestHost(handler http.Handler, key, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", key)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}
