package v3

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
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
	if err := config.SyncConfigDirectory(configPath); errors.Is(err, syscall.EINVAL) {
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

func TestActivatePreservedAPIKeyConcurrentCallsPersistTheLiveWinner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := config.Default()
	cfg.AuthMethod = config.AuthMethodNone
	cfg.DataDir = tmpDir
	cfg.APIKey = "initial-key-000000000000"
	if err := config.SaveAPIKey(cfgPath, cfg, cfg.APIKey); err != nil {
		t.Fatalf("SaveAPIKey: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := range 8 {
		wg.Add(2)
		key := fmt.Sprintf("preserved-api-key-worker-%02d", i)
		go func(k string) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v3/system/migration", nil)
			rec := httptest.NewRecorder()
			if _, err := srv.activatePreservedAPIKey(rec, req, k); err != nil {
				errCh <- err
			}
		}(key)
		go func() {
			defer wg.Done()
			_ = srv.CurrentAuthState()
			_ = srv.CurrentAPIKey()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("activatePreservedAPIKey error: %v", err)
	}
	gotLive := srv.CurrentAPIKey()
	if !strings.HasPrefix(gotLive, "preserved-api-key-worker-") {
		t.Fatalf("unexpected final API key: %q", gotLive)
	}
	reloaded, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config after concurrent rotations: %v", err)
	}
	if reloaded.APIKey != gotLive {
		t.Fatalf("persisted API key %q != live winner %q", reloaded.APIKey, gotLive)
	}
	if cfg.APIKey != gotLive {
		t.Fatalf("in-memory cfg API key %q != live winner %q", cfg.APIKey, gotLive)
	}
}

func TestHostConfigKeyRotationRollsBackFailedSaveSurvivesConcurrentPutsAndRespectsEnvManagedKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.DBPath = filepath.Join(tmpDir, "telecine.db")
	cfg.APIKey = "initial-key-11111111111111111111"
	cfg.AuthMethod = config.AuthMethodForms
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("config.Save: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1) Failed DB host-setting upsert during key rotation must leave live AND persisted keys unchanged.
	if _, err := st.WriterDB().ExecContext(ctx, `
		CREATE TRIGGER fail_host_setting_write
		BEFORE INSERT ON settings
		WHEN NEW.key = 'host'
		BEGIN
			SELECT RAISE(ABORT, 'simulated host setting write failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	failBody := []byte(`{"apiKey":"should-not-activate-key-22222222","logLevel":"debug"}`)
	failReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(failBody))
	failReq.Header.Set("X-Api-Key", cfg.APIKey)
	failReq.Header.Set("Content-Type", "application/json")
	failRec := httptest.NewRecorder()
	srv.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on failing host setting upsert, got %d (%s)", failRec.Code, failRec.Body.String())
	}
	if !strings.Contains(failRec.Body.String(), "simulated host setting write failure") {
		t.Fatalf("expected simulated host setting write failure error, got %q", failRec.Body.String())
	}
	if srv.CurrentAPIKey() != "initial-key-11111111111111111111" {
		t.Fatalf("live key mutated despite failed DB save: %q", srv.CurrentAPIKey())
	}
	reloaded, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.APIKey != "initial-key-11111111111111111111" {
		t.Fatalf("persisted config key mutated despite failed DB save: %q", reloaded.APIKey)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `DROP TRIGGER fail_host_setting_write`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// 2) In no-auth mode, concurrent partial PUTs remain authorized throughout rotation
	// and must not revert the rotated key.
	srv.setAuthState(config.AuthMethodNone, "", "")
	rotatedKey := "rotated-concurrent-key-333333333"
	var wg sync.WaitGroup
	errCh := make(chan string, 10)
	wg.Add(1)
	go func() {
		defer wg.Done()
		body := []byte(fmt.Sprintf(`{"apiKey":%q}`, rotatedKey))
		req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.handleUpdateHostConfig(rec, req)
		if rec.Code != http.StatusAccepted {
			errCh <- fmt.Sprintf("rotation PUT status=%d body=%s", rec.Code, rec.Body.String())
		}
	}()
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(`{"logLevel":"debug"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.handleUpdateHostConfig(rec, req)
			if rec.Code != http.StatusAccepted {
				errCh <- fmt.Sprintf("partial PUT %d status=%d body=%s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatalf("concurrent host config PUT failed: %s", msg)
	}
	if got := srv.CurrentAPIKey(); got != rotatedKey {
		t.Fatalf("partial PUT reverted or clobbered rotated key: got %q, want %q", got, rotatedKey)
	}
	reloadedAfterRotate, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config after concurrent PUTs: %v", err)
	}
	if reloadedAfterRotate.APIKey != rotatedKey {
		t.Fatalf("persisted config key after concurrent PUTs = %q, want %q", reloadedAfterRotate.APIKey, rotatedKey)
	}

	storedAfterRotate, err := st.ReadQueries().GetSetting(ctx, settingKeyHost)
	if err != nil {
		t.Fatal(err)
	}
	var hostAfterRotate HostConfigResource
	if err := json.Unmarshal([]byte(storedAfterRotate.ValueJson), &hostAfterRotate); err != nil {
		t.Fatal(err)
	}
	if hostAfterRotate.LogLevel != "debug" {
		t.Fatalf("persisted logLevel after concurrent PUTs = %q, want debug", hostAfterRotate.LogLevel)
	}

	// 3) Malformed stored host setting must NOT cause activatePreservedAPIKey to fail after activation.
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       settingKeyHost,
		ValueJson: "{malformed-json",
		UpdatedAt: "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("corrupt host setting: %v", err)
	}
	migReq := httptest.NewRequest(http.MethodPost, "/api/v3/system/migration", nil)
	migRec := httptest.NewRecorder()
	activated, err := srv.activatePreservedAPIKey(migRec, migReq, "migrated-key-444444444444444444")
	if err != nil {
		t.Fatalf("activatePreservedAPIKey failed on malformed host setting: %v", err)
	}
	if activated != "migrated-key-444444444444444444" || srv.CurrentAPIKey() != activated {
		t.Fatalf("unexpected activated key: %q / live %q", activated, srv.CurrentAPIKey())
	}

	// Restore valid host setting before testing env-managed key rotation.
	if _, err := st.WriterDB().ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingKeyHost); err != nil {
		t.Fatalf("clean host setting: %v", err)
	}

	// 4) Environment-managed TELECINE_API_KEY must reject live rotation with 409 Conflict,
	// leave config.yaml untouched, and never persist the env API key into SQLite on unrelated host PUTs.
	const envKey = "env-managed-key-5555555555555555"
	envCfg, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		if k == "TELECINE_API_KEY" {
			return envKey, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}
	if !envCfg.APIKeyManagedByEnv() {
		t.Fatalf("expected APIKeyManagedByEnv() == true")
	}
	envSrv, err := NewServer(ServerConfig{
		Config:     &envCfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer env: %v", err)
	}
	beforeYAML, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml before rejected rotation: %v", err)
	}
	rotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(`{"apiKey":"attempt-override-6666666666666"}`))
	rotReq.Header.Set("X-Api-Key", envKey)
	rotReq.Header.Set("Content-Type", "application/json")
	rotRec := httptest.NewRecorder()
	envSrv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for env-managed API key rotation, got %d (%s)", rotRec.Code, rotRec.Body.String())
	}
	if envSrv.CurrentAPIKey() != envKey {
		t.Fatalf("env-managed live key was mutated: %q", envSrv.CurrentAPIKey())
	}
	afterYAML, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml after rejected rotation: %v", err)
	}
	if !bytes.Equal(beforeYAML, afterYAML) {
		t.Fatalf("config.yaml changed after rejected env-managed rotation:\nbefore:\n%s\nafter:\n%s", string(beforeYAML), string(afterYAML))
	}

	// Unrelated host settings PUT must still return the live env key in the HTTP response
	// while NEVER writing the env-managed API key into SQLite settings[key='host'].
	hostPutReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(`{"instanceName":"EnvManagedCinema"}`))
	hostPutReq.Header.Set("X-Api-Key", envKey)
	hostPutReq.Header.Set("Content-Type", "application/json")
	hostPutRec := httptest.NewRecorder()
	envSrv.ServeHTTP(hostPutRec, hostPutReq)
	if hostPutRec.Code != http.StatusAccepted {
		t.Fatalf("unrelated host config PUT status=%d, want 202 (%s)", hostPutRec.Code, hostPutRec.Body.String())
	}
	var hostResp HostConfigResource
	if err := json.Unmarshal(hostPutRec.Body.Bytes(), &hostResp); err != nil {
		t.Fatalf("decode host config response: %v", err)
	}
	if hostResp.APIKey != envKey || hostResp.InstanceName != "EnvManagedCinema" {
		t.Fatalf("unexpected host config response: apiKey=%q instanceName=%q", hostResp.APIKey, hostResp.InstanceName)
	}
	storedRow, err := st.ReadQueries().GetSetting(ctx, settingKeyHost)
	if err != nil {
		t.Fatalf("GetSetting(host): %v", err)
	}
	if strings.Contains(storedRow.ValueJson, envKey) {
		t.Fatalf("SQLite host setting leaked env-managed API key: %s", storedRow.ValueJson)
	}
	var storedHost HostConfigResource
	if err := json.Unmarshal([]byte(storedRow.ValueJson), &storedHost); err != nil {
		t.Fatalf("unmarshal stored host setting: %v", err)
	}
	if storedHost.APIKey != "" {
		t.Fatalf("stored SQLite host apiKey = %q, want empty", storedHost.APIKey)
	}

	// 5) Rotating API key via PUT /api/v3/config/host?rotateApiKey=true with a valid forms session
	// cookie must refresh the session cookie so the browser is not logged out while invalidating the old cookie.
	formsHash, err := config.HashPassword("super-secret-pass-123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	srv.setAuthState(config.AuthMethodForms, "admin", formsHash)
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", strings.NewReader(`{"username":"admin","password":"super-secret-pass-123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("forms login status=%d, want 200 (%s)", loginRec.Code, loginRec.Body.String())
	}
	var oldSessionCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == config.SessionCookieName {
			oldSessionCookie = c
			break
		}
	}
	if oldSessionCookie == nil || oldSessionCookie.Value == "" {
		t.Fatalf("expected forms login to set %s cookie", config.SessionCookieName)
	}

	const formsRotatedKey = "forms-rotated-key-77777777777777"
	formsRotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, formsRotatedKey)))
	formsRotReq.Header.Set("Content-Type", "application/json")
	formsRotReq.AddCookie(oldSessionCookie)
	formsRotRec := httptest.NewRecorder()
	srv.ServeHTTP(formsRotRec, formsRotReq)
	if formsRotRec.Code != http.StatusAccepted {
		t.Fatalf("forms-authenticated API key rotation status=%d, want 202 (%s)", formsRotRec.Code, formsRotRec.Body.String())
	}
	var newSessionCookie *http.Cookie
	for _, c := range formsRotRec.Result().Cookies() {
		if c.Name == config.SessionCookieName {
			newSessionCookie = c
			break
		}
	}
	if newSessionCookie == nil || newSessionCookie.Value == "" || newSessionCookie.Value == oldSessionCookie.Value {
		t.Fatalf("expected refreshed %s cookie after API key rotation, got %+v", config.SessionCookieName, newSessionCookie)
	}
	checkNewReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	checkNewReq.AddCookie(newSessionCookie)
	checkNewRec := httptest.NewRecorder()
	srv.ServeHTTP(checkNewRec, checkNewReq)
	if checkNewRec.Code != http.StatusOK {
		t.Fatalf("refreshed session cookie rejected after rotation: status=%d (%s)", checkNewRec.Code, checkNewRec.Body.String())
	}
	checkOldReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	checkOldReq.AddCookie(oldSessionCookie)
	checkOldRec := httptest.NewRecorder()
	srv.ServeHTTP(checkOldRec, checkOldReq)
	if checkOldRec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-rotation session cookie still accepted after rotation: status=%d, want 401", checkOldRec.Code)
	}
}

func TestHostConfigKeyRotationDoesNotLeakEnvOnlySecrets(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	const (
		initialKey = "file-only-initial-key-1111111111"
		rotatedKey = "file-only-rotated-key-2222222222"
		envSecret  = "env-only-tmdb-secret-do-not-persist"
	)
	initialYAML := "host: 127.0.0.1\nport: 8080\ndata_dir: " + tmpDir + "\ndb_path: " + filepath.Join(tmpDir, "telecine.db") + "\napi_key: " + initialKey + "\nauth_method: forms\n"
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	cfg, err := config.LoadWithEnv(cfgPath, func(k string) (string, bool) {
		if k == "TELECINE_TMDB_API_KEY" {
			return envSecret, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadWithEnv: %v", err)
	}
	if cfg.TMDBAPIKey != envSecret {
		t.Fatalf("expected env-injected TMDBAPIKey, got %q", cfg.TMDBAPIKey)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// JSON null payload must still be rejected with 400.
	nullReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader("null"))
	nullReq.Header.Set("X-Api-Key", initialKey)
	nullReq.Header.Set("Content-Type", "application/json")
	nullRec := httptest.NewRecorder()
	srv.ServeHTTP(nullRec, nullReq)
	if nullRec.Code != http.StatusBadRequest {
		t.Fatalf("PUT null host config status=%d, want 400 (%s)", nullRec.Code, nullRec.Body.String())
	}

	// Rotate API key via PUT /api/v3/config/host; env-only TMDB secret must NOT be written to disk.
	rotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, rotatedKey)))
	rotReq.Header.Set("X-Api-Key", initialKey)
	rotReq.Header.Set("Content-Type", "application/json")
	rotRec := httptest.NewRecorder()
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusAccepted {
		t.Fatalf("PUT rotated apiKey status=%d body=%s", rotRec.Code, rotRec.Body.String())
	}

	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if !strings.Contains(string(rawCfg), rotatedKey) {
		t.Fatalf("config.yaml missing rotated key:\n%s", string(rawCfg))
	}
	if strings.Contains(string(rawCfg), envSecret) {
		t.Fatalf("config.yaml leaked env-only TELECINE_TMDB_API_KEY secret:\n%s", string(rawCfg))
	}
}

func TestRotateAPIKeyKeepsImplicitDBPathWithEnvDataDir(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	envDataDir := filepath.Join(tmpDir, "env-library")
	if err := os.MkdirAll(envDataDir, 0o750); err != nil {
		t.Fatalf("mkdir envDataDir: %v", err)
	}
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	lookup := func(k string) (string, bool) {
		if k == "TELECINE_DATA_DIR" {
			return envDataDir, true
		}
		return "", false
	}

	cfg, err := config.LoadWithEnv(cfgPath, lookup)
	if err != nil {
		t.Fatalf("initial LoadWithEnv: %v", err)
	}
	wantDB := filepath.Join(envDataDir, "telecine.db")
	if cfg.DBPath != wantDB {
		t.Fatalf("initial DBPath = %q, want %q", cfg.DBPath, wantDB)
	}

	requireConfigDirectorySync(t, cfgPath)

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	rotatedKey := "rotated-env-data-dir-key-0123456"
	body, _ := json.Marshal(HostConfigResource{
		ID:                     1,
		BindAddress:            "*",
		Port:                   8080,
		InstanceName:           "Telecine",
		AuthenticationMethod:   config.AuthMethodForms,
		AuthenticationRequired: "enabled",
		APIKey:                 rotatedKey,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(body))
	req.Header.Set("X-Api-Key", cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/config/host status=%d body=%s", rec.Code, rec.Body.String())
	}

	envDataDir = t.TempDir()
	wantDB = filepath.Join(envDataDir, "telecine.db")
	reloaded, err := config.LoadWithEnv(cfgPath, lookup)
	if err != nil {
		t.Fatalf("reload config with TELECINE_DATA_DIR: %v", err)
	}
	if reloaded.APIKey != rotatedKey {
		t.Fatalf("reloaded APIKey = %q, want %q", reloaded.APIKey, rotatedKey)
	}
	if reloaded.DBPath != wantDB {
		t.Fatalf("reloaded DBPath = %q, want %q", reloaded.DBPath, wantDB)
	}
}

func TestHostConfigRejectsSupersededAPIKeyWithoutExplicitIntent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := config.Default()
	cfg.DataDir = tmpDir
	const (
		key1 = "superseded-initial-key-111111111"
		key2 = "superseded-rotated-key-222222222"
		key3 = "superseded-migrated-key-33333333"
	)
	cfg.APIKey = key1
	if err := config.SaveAPIKey(cfgPath, cfg, key1); err != nil {
		t.Fatalf("SaveAPIKey: %v", err)
	}

	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Tab A loads host config while key1 is active.
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq.Header.Set("X-Api-Key", key1)
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/config/host status=%d", getRec.Code)
	}
	var staleHostCfg HostConfigResource
	if err := json.Unmarshal(getRec.Body.Bytes(), &staleHostCfg); err != nil {
		t.Fatalf("decode hostCfg: %v", err)
	}

	// Ordinary PUT without rotateApiKey/allowApiKeyChange must NOT rotate key1 -> key2.
	noIntentRec := httptest.NewRecorder()
	noIntentReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, key2)))
	noIntentReq.Header.Set("X-Api-Key", key1)
	noIntentReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(noIntentRec, noIntentReq)
	if noIntentRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when rotating key without explicit intent, got %d (%s)", noIntentRec.Code, noIntentRec.Body.String())
	}
	if srv.CurrentAPIKey() != key1 {
		t.Fatalf("live API key mutated without explicit intent: got %q, want %q", srv.CurrentAPIKey(), key1)
	}

	// Tab B explicitly rotates key1 -> key2.
	rotRec := httptest.NewRecorder()
	rotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, key2)))
	rotReq.Header.Set("X-Api-Key", key1)
	rotReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusAccepted {
		t.Fatalf("rotate key1->key2 status=%d body=%s", rotRec.Code, rotRec.Body.String())
	}

	// Verify persisted superseded fingerprints contain SHA-256 of key1 and NEVER plaintext keys.
	fpRow, err := st.ReadQueries().GetSetting(ctx, settingKeySupersededAPIKeys)
	if err != nil {
		t.Fatalf("GetSetting(%s): %v", settingKeySupersededAPIKeys, err)
	}
	if strings.Contains(fpRow.ValueJson, key1) || strings.Contains(fpRow.ValueJson, key2) {
		t.Fatalf("superseded_api_key_fingerprints leaked plaintext API key: %s", fpRow.ValueJson)
	}
	var gotFingerprints []string
	if err := json.Unmarshal([]byte(fpRow.ValueJson), &gotFingerprints); err != nil {
		t.Fatalf("unmarshal superseded_api_key_fingerprints: %v (%s)", err, fpRow.ValueJson)
	}
	wantKey1Digest := fmt.Sprintf("%x", sha256.Sum256([]byte(key1)))
	if len(gotFingerprints) != 1 || gotFingerprints[0] != wantKey1Digest {
		t.Fatalf("superseded_api_key_fingerprints = %v, want [%s]", gotFingerprints, wantKey1Digest)
	}

	// Tab A submits stale host config (still carrying superseded key1) without explicit restore intent.
	staleHostCfg.LogLevel = "debug"
	staleBody, _ := json.Marshal(staleHostCfg)
	staleRec := httptest.NewRecorder()
	staleReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", bytes.NewReader(staleBody))
	staleReq.Header.Set("X-Api-Key", key2)
	staleReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for stale superseded API key, got %d (%s)", staleRec.Code, staleRec.Body.String())
	}
	if srv.CurrentAPIKey() != key2 {
		t.Fatalf("live API key reverted to %q, want %q", srv.CurrentAPIKey(), key2)
	}

	// Even with ?rotateApiKey=true, a superseded key requires ?allowSupersededApiKey=true.
	staleRotRec := httptest.NewRecorder()
	staleRotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(staleBody))
	staleRotReq.Header.Set("X-Api-Key", key2)
	staleRotReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(staleRotRec, staleRotReq)
	if staleRotRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for superseded key even with rotateApiKey=true, got %d (%s)", staleRotRec.Code, staleRotRec.Body.String())
	}

	// Restart server against the same persisted DB and config.yaml (now holding key2).
	restartedCfg, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config for restart: %v", err)
	}
	srv2, err := NewServer(ServerConfig{
		Config:     &restartedCfg,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer after restart: %v", err)
	}
	if srv2.CurrentAPIKey() != key2 {
		t.Fatalf("restarted server active key = %q, want %q", srv2.CurrentAPIKey(), key2)
	}

	// Replaying the stale pre-rotation snapshot against the restarted server must still return 409.
	for _, targetURL := range []string{"/api/v3/config/host", "/api/v3/config/host?rotateApiKey=true"} {
		replayRec := httptest.NewRecorder()
		replayReq := httptest.NewRequest(http.MethodPut, targetURL, bytes.NewReader(staleBody))
		replayReq.Header.Set("X-Api-Key", key2)
		replayReq.Header.Set("Content-Type", "application/json")
		srv2.ServeHTTP(replayRec, replayReq)
		if replayRec.Code != http.StatusConflict {
			t.Fatalf("restarted server PUT %s with stale key1 status=%d, want 409 (%s)", targetURL, replayRec.Code, replayRec.Body.String())
		}
		if srv2.CurrentAPIKey() != key2 {
			t.Fatalf("restarted server active key changed to %q, want %q", srv2.CurrentAPIKey(), key2)
		}
	}

	// Migration preserveApiKey rotation (key2 -> key3) must also persist key2's fingerprint across restart.
	migrationReq := httptest.NewRequest(http.MethodPost, "/api/v3/migration/radarr", nil)
	migrationReq.Header.Set("X-Api-Key", key2)
	if _, err := srv2.activatePreservedAPIKey(httptest.NewRecorder(), migrationReq, key3); err != nil {
		t.Fatalf("activatePreservedAPIKey key2->key3: %v", err)
	}
	restartedCfg3, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config after migration rotation: %v", err)
	}
	srv3, err := NewServer(ServerConfig{
		Config:     &restartedCfg3,
		ConfigPath: cfgPath,
		Store:      st,
	})
	if err != nil {
		t.Fatalf("NewServer after migration rotation: %v", err)
	}
	staleKey2Rec := httptest.NewRecorder()
	staleKey2Req := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, key2)))
	staleKey2Req.Header.Set("X-Api-Key", key3)
	staleKey2Req.Header.Set("Content-Type", "application/json")
	srv3.ServeHTTP(staleKey2Rec, staleKey2Req)
	if staleKey2Rec.Code != http.StatusConflict {
		t.Fatalf("restarted server accepted superseded key2 after migration rotation: status=%d (%s)", staleKey2Rec.Code, staleKey2Rec.Body.String())
	}

	// ?allowSupersededApiKey=true alone must NOT authorize a never-used key (#6).
	const neverUsedKey = "never-used-key-9999999999999999"
	neverUsedRec := httptest.NewRecorder()
	neverUsedReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?allowSupersededApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, neverUsedKey)))
	neverUsedReq.Header.Set("X-Api-Key", key3)
	neverUsedReq.Header.Set("Content-Type", "application/json")
	srv3.ServeHTTP(neverUsedRec, neverUsedReq)
	if neverUsedRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when allowSupersededApiKey=true is paired with never-used key, got %d (%s)", neverUsedRec.Code, neverUsedRec.Body.String())
	}
	if srv3.CurrentAPIKey() != key3 {
		t.Fatalf("live API key changed to %q with never-used key under allowSupersededApiKey=true, want %q", srv3.CurrentAPIKey(), key3)
	}

	// Explicit intent (?allowSupersededApiKey=true) restores key1 and supersedes key3.
	restoreRec := httptest.NewRecorder()
	restoreReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?allowSupersededApiKey=true", bytes.NewReader(staleBody))
	restoreReq.Header.Set("X-Api-Key", key3)
	restoreReq.Header.Set("Content-Type", "application/json")
	srv3.ServeHTTP(restoreRec, restoreReq)
	if restoreRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 with allowSupersededApiKey=true, got %d (%s)", restoreRec.Code, restoreRec.Body.String())
	}
	if srv3.CurrentAPIKey() != key1 {
		t.Fatalf("live API key = %q, want restored %q", srv3.CurrentAPIKey(), key1)
	}
	reloaded, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.APIKey != key1 {
		t.Fatalf("persisted API key = %q, want restored %q", reloaded.APIKey, key1)
	}
}

func TestHostConfigKeyRotationPreservesFormsSessionExpiry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	pwHash, err := config.HashPassword("s3cret-pass")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	const (
		key1 = "session-rotate-key-111111111111"
		key2 = "session-rotate-key-222222222222"
	)
	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.APIKey = key1
	cfg.AuthMethod = config.AuthMethodForms
	cfg.AuthUsername = "admin"
	cfg.AuthPasswordHash = pwHash
	if err := config.SaveAPIKey(cfgPath, cfg, key1); err != nil {
		t.Fatalf("SaveAPIKey: %v", err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Log in with rememberMe=false -> 7-day session.
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v3/auth/login", strings.NewReader(`{"username":"admin","password":"s3cret-pass","rememberMe":false}`))
	loginReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v3/auth/login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var origCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == config.SessionCookieName {
			origCookie = c
			break
		}
	}
	if origCookie == nil || origCookie.Value == "" {
		t.Fatalf("expected session cookie from login")
	}
	origSecret := config.SessionSecret(key1, pwHash)
	origExp, ok := config.VerifySessionTokenExpiry(origCookie.Value, "admin", origSecret, now)
	if !ok {
		t.Fatalf("original session token failed verification")
	}
	wantExp := now.Add(sessionDurationDefault)
	if !origExp.Equal(wantExp) {
		t.Fatalf("original session expiry = %v, want %v", origExp, wantExp)
	}

	// Advance clock by 5 days so only 2 days remain, then rotate API key using only the forms session cookie.
	now = now.Add(5 * 24 * time.Hour)
	rotRec := httptest.NewRecorder()
	rotReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", strings.NewReader(fmt.Sprintf(`{"apiKey":%q}`, key2)))
	rotReq.Header.Set("Content-Type", "application/json")
	rotReq.AddCookie(origCookie)
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/config/host?rotateApiKey=true status=%d body=%s", rotRec.Code, rotRec.Body.String())
	}

	var rotatedCookie *http.Cookie
	for _, c := range rotRec.Result().Cookies() {
		if c.Name == config.SessionCookieName {
			rotatedCookie = c
			break
		}
	}
	if rotatedCookie == nil || rotatedCookie.Value == "" {
		t.Fatalf("expected replacement session cookie after API key rotation")
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	checkReq.AddCookie(rotatedCookie)
	if !srv.ValidateBrowserSession(checkReq) {
		t.Fatal("replacement session token failed verification under rotated key")
	}
	if !rotatedCookie.Expires.Equal(origExp) {
		t.Fatalf("rotated session expiry = %v, want preserved %v (must not extend session)", rotatedCookie.Expires, origExp)
	}
	wantMaxAge := int(origExp.Sub(now) / time.Second)
	if rotatedCookie.MaxAge != wantMaxAge {
		t.Fatalf("rotated session cookie MaxAge = %d, want remaining %d", rotatedCookie.MaxAge, wantMaxAge)
	}

	// Once the original 7-day expiry elapses, the rotated cookie must be rejected.
	now = origExp.Add(time.Second)
	expiredRec := httptest.NewRecorder()
	expiredReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	expiredReq.AddCookie(rotatedCookie)
	srv.ServeHTTP(expiredRec, expiredReq)
	if expiredRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after original session expiry, got %d (%s)", expiredRec.Code, expiredRec.Body.String())
	}
}
