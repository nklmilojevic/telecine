package sonarr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestSonarrHostConfigOverlaysLiveAPIKeyAfterMigration(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Simulate a shared host setting row retaining an older API key after migration/rotation.
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       settingKeyHost,
		ValueJson: `{"apiKey":"stale-pre-migration-key","instanceName":"MigratedTelecine"}`,
		UpdatedAt: "2026-12-10T00:00:00Z",
	}); err != nil {
		t.Fatalf("UpsertSetting: %v", err)
	}

	activeKey := "live-active-api-key-0001"
	srv, err := NewServer(ServerConfig{
		Store:      st,
		APIKey:     activeKey,
		APIKeyFunc: func() string { return activeKey },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	readHost := func(key string) HostConfigResource {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
		req.Header.Set("X-Api-Key", key)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v3/config/host status=%d body=%s", rec.Code, rec.Body.String())
		}
		var hostCfg HostConfigResource
		if err := json.Unmarshal(rec.Body.Bytes(), &hostCfg); err != nil {
			t.Fatalf("decode host config: %v", err)
		}
		return hostCfg
	}

	got := readHost(activeKey)
	if got.APIKey != activeKey {
		t.Fatalf("GET /api/v3/config/host apiKey = %q, want live key %q", got.APIKey, activeKey)
	}
	if got.InstanceName != "MigratedTelecine" {
		t.Fatalf("GET /api/v3/config/host instanceName = %q, want MigratedTelecine", got.InstanceName)
	}

	// Live key rotation via APIKeyFunc must also be reflected immediately without rewriting the stored host row.
	activeKey = "live-rotated-api-key-0002"
	gotRotated := readHost(activeKey)
	if gotRotated.APIKey != activeKey {
		t.Fatalf("GET /api/v3/config/host after rotation apiKey = %q, want %q", gotRotated.APIKey, activeKey)
	}
}

type testHostCredentials func(*http.Request) (string, bool)

func (auth testHostCredentials) AuthorizedAPIKey(r *http.Request) (string, bool) {
	return auth(r)
}

func (auth testHostCredentials) WithAuthorizedAPIKeyWrite(r *http.Request, write func(string)) bool {
	key, ok := auth(r)
	if ok {
		write(key)
	}
	return ok
}

func TestSonarrHostConfigRejectsAPIKeyChangeAndDoesNotPersistLiveKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const envLiveKey = "env-managed-live-secret-key-9999"
	sharedAuthorized := false
	srv, err := NewServer(ServerConfig{
		Store:      st,
		APIKey:     envLiveKey,
		APIKeyFunc: func() string { return envLiveKey },
		HostCredentials: testHostCredentials(func(*http.Request) (string, bool) {
			return envLiveKey, sharedAuthorized
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	for _, path := range []string{"/api/v3/config/host", "/api/v3/config/host/1"} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			body := ""
			if method == http.MethodPut {
				body = `{"instanceName":"ShouldNotSave"}`
			}
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", envLiveKey)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), envLiveKey) {
				t.Fatalf("%s %s with denied shared authorization: want 401 without the live key, got %d", method, path, rec.Code)
			}
		}
	}
	sharedAuthorized = true

	// 1. Attempting to change apiKey via Sonarr host config PUT must fail validation instead of
	// echoing an unactivated replacement key.
	badBody := `{"id":1,"instanceName":"ShouldNotSave","apiKey":"attempted-replacement-key-0000"}`
	badReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host", strings.NewReader(badBody))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("X-Api-Key", envLiveKey)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/v3/config/host with changed apiKey status=%d, want 400 body=%s", badRec.Code, badRec.Body.String())
	}
	if !strings.Contains(badRec.Body.String(), `"apiKey"`) {
		t.Fatalf("expected apiKey validation error, got body=%s", badRec.Body.String())
	}
	if strings.Contains(badRec.Body.String(), "attempted-replacement-key-0000") {
		t.Fatalf("validation error must not echo attempted replacement apiKey: %s", badRec.Body.String())
	}

	// Immediate GET must still report the live key and default instanceName.
	getReq1 := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq1.Header.Set("X-Api-Key", envLiveKey)
	getRec1 := httptest.NewRecorder()
	srv.ServeHTTP(getRec1, getReq1)
	if getRec1.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/config/host status=%d body=%s", getRec1.Code, getRec1.Body.String())
	}
	var got1 HostConfigResource
	if err := json.Unmarshal(getRec1.Body.Bytes(), &got1); err != nil {
		t.Fatalf("decode GET host config: %v", err)
	}
	if got1.APIKey != envLiveKey || got1.InstanceName == "ShouldNotSave" {
		t.Fatalf("unexpected host config after rejected PUT: %+v", got1)
	}

	// 2. Updating another field while keeping the live apiKey must succeed, echo the live key,
	// and NEVER persist the overlaid live/env API key into SQLite.
	goodBody := fmt.Sprintf(`{"id":1,"instanceName":"UpdatedSonarrHost","apiKey":%q}`, envLiveKey)
	goodReq := httptest.NewRequest(http.MethodPut, "/api/v3/config/host/1", strings.NewReader(goodBody))
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set("X-Api-Key", envLiveKey)
	goodRec := httptest.NewRecorder()
	srv.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusAccepted {
		t.Fatalf("PUT /api/v3/config/host/1 status=%d, want 202 body=%s", goodRec.Code, goodRec.Body.String())
	}
	var putResp HostConfigResource
	if err := json.Unmarshal(goodRec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if putResp.APIKey != envLiveKey || putResp.InstanceName != "UpdatedSonarrHost" {
		t.Fatalf("unexpected PUT response: %+v", putResp)
	}

	// Verify the raw SQLite setting row does not contain the live/env API key.
	rawRow, err := st.ReadQueries().GetSetting(ctx, settingKeyHost)
	if err != nil {
		t.Fatalf("GetSetting(%q): %v", settingKeyHost, err)
	}
	if strings.Contains(rawRow.ValueJson, envLiveKey) {
		t.Fatalf("SQLite host setting persisted overlaid live API key: %s", rawRow.ValueJson)
	}
	var stored HostConfigResource
	if err := json.Unmarshal([]byte(rawRow.ValueJson), &stored); err != nil {
		t.Fatalf("unmarshal stored host setting: %v", err)
	}
	if stored.APIKey != "" {
		t.Fatalf("stored host setting apiKey = %q, want empty", stored.APIKey)
	}

	// Subsequent GET must still overlay the live key and preserve the updated instanceName.
	getReq2 := httptest.NewRequest(http.MethodGet, "/api/v3/config/host", nil)
	getReq2.Header.Set("X-Api-Key", envLiveKey)
	getRec2 := httptest.NewRecorder()
	srv.ServeHTTP(getRec2, getReq2)
	if getRec2.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/config/host after PUT status=%d body=%s", getRec2.Code, getRec2.Body.String())
	}
	var got2 HostConfigResource
	if err := json.Unmarshal(getRec2.Body.Bytes(), &got2); err != nil {
		t.Fatalf("decode GET host config after PUT: %v", err)
	}
	if got2.APIKey != envLiveKey || got2.InstanceName != "UpdatedSonarrHost" {
		t.Fatalf("unexpected GET host config after PUT: %+v", got2)
	}
}
