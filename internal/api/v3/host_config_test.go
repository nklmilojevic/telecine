package v3

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
)

func TestHostConfigReportsLiveAPIKeyAndAuthMethodAndRedactsSecrets(t *testing.T) {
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
	cfg.APIKey = "initial-live-key-1234567890"
	cfg.AuthMethod = config.AuthMethodForms
	if err := config.SaveAPIKey(cfgPath, cfg, cfg.APIKey); err != nil {
		t.Fatalf("SaveAPIKey seed: %v", err)
	}

	redactor := config.NewRedactor(cfg.Secrets()...)
	requireConfigDirectorySync(t, cfgPath)

	srv, err := NewServer(ServerConfig{
		Config:     &cfg,
		ConfigPath: cfgPath,
		Store:      st,
		Redactor:   redactor,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1) defaultHostConfig reflects live auth method (forms).
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq.Header.Set("X-Api-Key", cfg.APIKey)
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/config/host status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var hostCfg HostConfigResource
	if err := json.Unmarshal(getRec.Body.Bytes(), &hostCfg); err != nil {
		t.Fatalf("decode hostCfg: %v", err)
	}
	if hostCfg.AuthenticationMethod != config.AuthMethodForms {
		t.Fatalf("default authenticationMethod=%q, want %q", hostCfg.AuthenticationMethod, config.AuthMethodForms)
	}
	if hostCfg.APIKey != cfg.APIKey {
		t.Fatalf("apiKey=%q, want %q", hostCfg.APIKey, cfg.APIKey)
	}

	// 2) Even if stored DB setting contains a stale apiKey and stale authenticationMethod,
	// GET returns live s.currentAPIKey() and live CurrentAuthState().Method.
	stale := hostCfg
	stale.APIKey = "stale-db-key-should-not-win"
	stale.AuthenticationMethod = config.AuthMethodNone
	if err := srv.saveSettingJSON(ctx, settingKeyHost, stale); err != nil {
		t.Fatalf("saveSettingJSON: %v", err)
	}
	getRec2 := httptest.NewRecorder()
	getReq2 := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq2.Header.Set("X-Api-Key", cfg.APIKey)
	srv.ServeHTTP(getRec2, getReq2)
	var hostCfg2 HostConfigResource
	if err := json.Unmarshal(getRec2.Body.Bytes(), &hostCfg2); err != nil {
		t.Fatalf("decode hostCfg2: %v", err)
	}
	if hostCfg2.APIKey != cfg.APIKey {
		t.Fatalf("expected live key %q, got stale %q", cfg.APIKey, hostCfg2.APIKey)
	}
	if hostCfg2.AuthenticationMethod != config.AuthMethodForms {
		t.Fatalf("expected live authenticationMethod %q, got stale %q", config.AuthMethodForms, hostCfg2.AuthenticationMethod)
	}

	// 3) Secret edits and key rotation must be separate requests. Both report the live auth method.
	rotatedKey := "rotated-live-key-abcdefghij"
	hostCfg2.APIKey = rotatedKey
	hostCfg2.AuthenticationMethod = config.AuthMethodNone
	hostCfg2.ProxyPassword = "super-proxy-secret"
	hostCfg2.SSLCertPassword = "super-ssl-secret"
	hostCfg2.OIDCClientSecret = "super-oidc-secret"
	body, _ := json.Marshal(hostCfg2)

	unintendedRec := httptest.NewRecorder()
	unintendedReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", bytes.NewReader(body))
	unintendedReq.Header.Set("X-Api-Key", cfg.APIKey)
	unintendedReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(unintendedRec, unintendedReq)
	if unintendedRec.Code != http.StatusConflict {
		t.Fatalf("PUT /api/v3/config/host without rotateApiKey=true status=%d, want 409 (%s)", unintendedRec.Code, unintendedRec.Body.String())
	}

	mixed := putRotationTestHost(srv, cfg.APIKey, "/api/v3/config/host?rotateApiKey=true", string(body))
	if mixed.Code != http.StatusBadRequest || !strings.Contains(mixed.Body.String(), "save host credential changes separately") {
		t.Fatalf("combined credential edit and rotation: status %d, body %s", mixed.Code, mixed.Body.String())
	}
	hostCfg2.APIKey = ""
	secretsBody, _ := json.Marshal(hostCfg2)
	if rec := putRotationTestHost(srv, cfg.APIKey, "/api/v3/config/host", string(secretsBody)); rec.Code != http.StatusAccepted {
		t.Fatalf("save host secrets separately: status %d, body %s", rec.Code, rec.Body.String())
	}

	putRec := httptest.NewRecorder()
	putReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host?rotateApiKey=true", bytes.NewReader(body))
	putReq.Header.Set("X-Api-Key", cfg.APIKey)
	putReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/config/host status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var putResp HostConfigResource
	if err := json.Unmarshal(putRec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("decode putResp: %v", err)
	}
	if putResp.AuthenticationMethod != config.AuthMethodForms {
		t.Fatalf("PUT response presented unapplied authenticationMethod=%q, want %q", putResp.AuthenticationMethod, config.AuthMethodForms)
	}

	if srv.CurrentAPIKey() != rotatedKey {
		t.Fatalf("live apiKey=%q, want %q", srv.CurrentAPIKey(), rotatedKey)
	}
	reloaded, err := config.LoadWithEnv(cfgPath, nil)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.APIKey != rotatedKey {
		t.Fatalf("persisted config apiKey=%q, want %q", reloaded.APIKey, rotatedKey)
	}

	// Verify host secrets were registered with redactor.
	for _, sec := range []string{"super-proxy-secret", "super-ssl-secret", "super-oidc-secret", rotatedKey} {
		if got := redactor.RedactString("leak=" + sec); strings.Contains(got, sec) {
			t.Fatalf("secret %q was not redacted after host config update: %q", sec, got)
		}
	}
}
