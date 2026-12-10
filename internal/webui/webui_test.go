package webui_test

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/webui"
)

var immutableAssetRe = regexp.MustCompile(`/_app/immutable/[^"'\s<>]+\.(?:js|css)`)

func TestHandlerServesIndexAndAssetsAndSPARoutes(t *testing.T) {
	t.Parallel()

	h := webui.Handler()

	// 1. Root path returns index.html with HTTP 200 and no-cache.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code == http.StatusServiceUnavailable && strings.Contains(rec.Body.String(), "make build-ui") {
		t.Skip("web UI dist not built; run make build-ui to test embedded SPA serving")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("GET / Content-Type = %q, want text/html", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("GET / Cache-Control = %q, want no-cache", cc)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Telecine") {
		t.Fatalf("GET / HTML missing expected Telecine title/content")
	}

	// 2. Hashed immutable asset extracted from index.html is served with immutable caching.
	assetPath := immutableAssetRe.FindString(body)
	if assetPath == "" {
		t.Fatalf("GET / HTML did not reference any /_app/immutable/*.{js,css} asset")
	}
	assetReq := httptest.NewRequest(http.MethodGet, assetPath, nil)
	assetRec := httptest.NewRecorder()
	h.ServeHTTP(assetRec, assetReq)

	if assetRec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", assetPath, assetRec.Code)
	}
	if cc := assetRec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("GET %s Cache-Control = %q, want immutable", assetPath, cc)
	}
	if assetRec.Body.Len() == 0 {
		t.Fatalf("GET %s returned empty body", assetPath)
	}

	// 3. Client-side SPA routes fall back to index.html with HTTP 200.
	spaRoutes := []string{
		"/movies/1",
		"/add",
		"/queue",
		"/activity",
		"/manual-import",
		"/settings",
		"/migration",
	}
	for _, route := range spaRoutes {
		sReq := httptest.NewRequest(http.MethodGet, route, nil)
		sRec := httptest.NewRecorder()
		h.ServeHTTP(sRec, sReq)
		if sRec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", route, sRec.Code)
		}
		if ct := sRec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Fatalf("GET %s Content-Type = %q, want text/html", route, ct)
		}
		if !strings.Contains(sRec.Body.String(), "Telecine") {
			t.Fatalf("GET %s did not return SPA index HTML", route)
		}
	}

	// 4. Unknown /_app/* and /api/* paths return 404 (not SPA fallback).
	for _, missing := range []string{"/_app/immutable/does-not-exist.js", "/api/v3/movie", "/api"} {
		mReq := httptest.NewRequest(http.MethodGet, missing, nil)
		mRec := httptest.NewRecorder()
		h.ServeHTTP(mRec, mReq)
		if mRec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", missing, mRec.Code)
		}
	}

	// 5. HEAD / returns 200.
	headReq := httptest.NewRequest(http.MethodHead, "/", nil)
	headRec := httptest.NewRecorder()
	h.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD / status = %d, want 200", headRec.Code)
	}
}
