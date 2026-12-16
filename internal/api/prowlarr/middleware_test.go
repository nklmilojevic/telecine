package prowlarr

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
)

func TestAuthMiddlewareFailsClosedOnEmptyAPIKey(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cases := []struct {
		name string
		cfg  ServerConfig
	}{
		{name: "empty static key", cfg: ServerConfig{Store: st, APIKey: ""}},
		{name: "empty dynamic key", cfg: ServerConfig{Store: st, APIKeyFunc: func() string { return "" }}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := NewServer(tc.cfg)
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}

			// Protected endpoint without key must return 401.
			req := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 for empty server API key, got %d (%s)", rec.Code, rec.Body.String())
			}

			// Protected endpoint with empty X-Api-Key header must also return 401.
			req2 := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
			req2.Header.Set("X-Api-Key", "")
			rec2 := httptest.NewRecorder()
			srv.ServeHTTP(rec2, req2)
			if rec2.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 when both keys empty, got %d", rec2.Code)
			}

			// /ping remains public.
			pingReq := httptest.NewRequest(http.MethodGet, "/ping", nil)
			pingRec := httptest.NewRecorder()
			srv.ServeHTTP(pingRec, pingReq)
			if pingRec.Code != http.StatusOK {
				t.Fatalf("expected 200 on /ping, got %d", pingRec.Code)
			}
		})
	}
}

func TestLoggingMiddlewareRedactsLeadingQuerySecret(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	redactor := config.NewRedactor()

	srv, err := NewServer(ServerConfig{
		Store:    st,
		APIKey:   "valid-key",
		Logger:   logger,
		Redactor: redactor,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Send a sensitive query parameter NOT registered in redactor.AddSecrets,
	// positioned first in RawQuery, plus percent-encoded sensitive param names.
	req := httptest.NewRequest(http.MethodGet, "/ping?apikey=unregistered-secret-value&%74oken=encoded-token-secret&%41pi%4bey=encoded-apikey-secret&safe=1", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ping status=%d", rec.Code)
	}

	logged := logBuf.String()
	for _, leaked := range []string{"unregistered-secret-value", "encoded-token-secret", "encoded-apikey-secret"} {
		if strings.Contains(logged, leaked) {
			t.Fatalf("sensitive query value %q leaked into logs: %s", leaked, logged)
		}
	}
	if !strings.Contains(logged, "safe=1") {
		t.Fatalf("expected non-sensitive query param to remain logged: %s", logged)
	}

	// Malformed query string must never fall back to logging raw input.
	logBuf.Reset()
	badReq := httptest.NewRequest(http.MethodGet, "/ping?apikey=raw-malformed-secret;extra=1", nil)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusOK {
		t.Fatalf("GET /ping malformed query status=%d", badRec.Code)
	}
	if strings.Contains(logBuf.String(), "raw-malformed-secret") {
		t.Fatalf("malformed query raw value leaked into logs: %s", logBuf.String())
	}
}

func TestSanitizeQueryForLogPreservesCapsWithTrailingAPIKey(t *testing.T) {
	t.Parallel()

	got := sanitizeQueryForLog("t=caps&apikey=request-key", config.NewRedactor())
	if want := "apikey=[REDACTED]&t=caps"; got != want {
		t.Fatalf("sanitized query = %q, want %q", got, want)
	}
}

func TestSanitizeQueryForLogOmitsOversizedQuery(t *testing.T) {
	t.Parallel()
	query := "q=test&" + strings.Repeat("&", 4096)
	if got := sanitizeQueryForLog(query, nil); got != "[OMITTED: query too long]" {
		t.Fatalf("oversized query log = %q, want omission marker", got)
	}
}

func TestSanitizeQueryForLogRedactsBareSecretKey(t *testing.T) {
	t.Parallel()

	const slashSecret = "tok/en/secret/123"
	const plusSlashSecret = "tok/en+secret/456"
	const delimSecret = "sec=ret&part/789"
	redactor := config.NewRedactor(slashSecret, plusSlashSecret, delimSecret)

	// Bare and value query parameters containing registered secrets (raw and percent-encoded).
	for _, tc := range []struct {
		rawQuery     string
		secret       string
		wantFailFull bool
	}{
		{rawQuery: url.QueryEscape(slashSecret) + "&q=movies", secret: slashSecret},
		{rawQuery: slashSecret + "&q=movies", secret: slashSecret},
		{rawQuery: url.QueryEscape(plusSlashSecret) + "&q=movies", secret: plusSlashSecret},
		{rawQuery: plusSlashSecret + "&q=movies", secret: plusSlashSecret},
		{rawQuery: "x=" + plusSlashSecret + "&q=movies", secret: plusSlashSecret},
		{rawQuery: delimSecret + "&q=movies", secret: delimSecret, wantFailFull: true},
	} {
		got := sanitizeQueryForLog(tc.rawQuery, redactor)
		if strings.Contains(got, tc.secret) {
			t.Fatalf("sanitizeQueryForLog(%q) leaked raw secret: %q", tc.rawQuery, got)
		}
		if strings.Contains(got, url.QueryEscape(tc.secret)) {
			t.Fatalf("sanitizeQueryForLog(%q) leaked escaped secret: %q", tc.rawQuery, got)
		}
		if strings.Contains(got, "tok%2Fen+secret%2F456") {
			t.Fatalf("sanitizeQueryForLog(%q) leaked partially escaped secret: %q", tc.rawQuery, got)
		}
		if tc.wantFailFull {
			if got != "[REDACTED]" {
				t.Fatalf("sanitizeQueryForLog(%q) = %q, want fail-closed [REDACTED]", tc.rawQuery, got)
			}
		} else if !strings.Contains(got, "q=movies") {
			t.Fatalf("sanitizeQueryForLog(%q) dropped benign param: %q", tc.rawQuery, got)
		}
	}

	// Sensitivity classification must still be based on the original key name (including trimmed whitespace),
	// even if a registered secret overlaps a sensitive parameter name.
	gotSensitive := sanitizeQueryForLog("+api_key+=secret-val&q=test", redactor)
	if strings.Contains(gotSensitive, "secret-val") {
		t.Fatalf("expected whitespace-padded sensitive key value to be redacted, got %q", gotSensitive)
	}
	overlapRedactor := config.NewRedactor("token")
	gotOverlap := sanitizeQueryForLog("access_token=super-jwt-val&q=test", overlapRedactor)
	if strings.Contains(gotOverlap, "super-jwt-val") {
		t.Fatalf("expected sensitive key value to remain redacted when secret overlaps key name, got %q", gotOverlap)
	}

	// A synthetic registered string spanning '&' into the next sensitive parameter name must
	// fail closed rather than merging the sensitive value under a benign key.
	mergeRedactor := config.NewRedactor("foo&api")
	gotMerged := sanitizeQueryForLog("q=foo&apikey=super-secret-api-value&t=search", mergeRedactor)
	if gotMerged != "[REDACTED]" || strings.Contains(gotMerged, "super-secret-api-value") {
		t.Fatalf("expected fail-closed redaction when secret spans parameter delimiter, got %q", gotMerged)
	}

	// A synthetic registered string spanning '=' in a sensitive parameter must also fail closed.
	eqRedactor := config.NewRedactor("apikey=part1")
	gotEq := sanitizeQueryForLog("apikey=part1=part2-secret&q=test", eqRedactor)
	if gotEq != "[REDACTED]" || strings.Contains(gotEq, "part2-secret") {
		t.Fatalf("expected fail-closed redaction when secret spans '=', got %q", gotEq)
	}
}
