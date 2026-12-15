package v3

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestGrabReleaseRejectsUnsupportedURLSchemesOnCacheMiss(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)

	cases := []struct {
		name      string
		dlURL     string
		magnetURL string
	}{
		{name: "file downloadUrl", dlURL: "file:///etc/passwd"},
		{name: "ftp downloadUrl", dlURL: "ftp://evil.example/file.torrent"},
		{name: "javascript downloadUrl", dlURL: "javascript:alert(1)"},
		{name: "http magnetUrl", magnetURL: "https://evil.example/not-a-magnet"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.doRaw(t, http.MethodPost, "/api/v3/release", ReleaseResource{
				GUID:        "uncached-" + tc.name,
				IndexerID:   999,
				Title:       "Inception.2010.1080p.BluRay",
				DownloadURL: tc.dlURL,
				MagnetURL:   tc.magnetURL,
			}, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d (%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPushReleaseValidatesMagnetURLScheme(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)

	for _, tc := range []struct {
		name string
		body ReleaseResource
	}{
		{
			name: "invalid magnetUrl alone",
			body: ReleaseResource{
				Title:     "Test.Movie.2024.1080p.BluRay.x264-GRP",
				MagnetURL: "file:///etc/passwd",
				Protocol:  "torrent",
			},
		},
		{
			name: "invalid magnetUrl paired with valid downloadUrl",
			body: ReleaseResource{
				Title:       "Test.Movie.2024.1080p.BluRay.x264-GRP",
				DownloadURL: "https://tracker.example/download/123.torrent",
				MagnetURL:   "http://tracker.example/not-a-magnet",
				Protocol:    "torrent",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.doRaw(t, http.MethodPost, "/api/v3/release/push", tc.body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST /api/v3/release/push status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
			}
			var failures []ValidationFailure
			if err := json.Unmarshal(rec.Body.Bytes(), &failures); err != nil {
				t.Fatalf("decode validation failures: %v (%s)", err, rec.Body.String())
			}
			found := false
			for _, f := range failures {
				if f.PropertyName == "magnetUrl" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected magnetUrl validation failure, got %+v", failures)
			}
		})
	}

	// Valid magnetUrl passes validation.
	okRec := h.doRaw(t, http.MethodPost, "/api/v3/release/push", ReleaseResource{
		Title:     "Test.Movie.2024.1080p.BluRay.x264-GRP",
		MagnetURL: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		Protocol:  "torrent",
	}, true)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid magnetUrl push, got %d (%s)", okRec.Code, okRec.Body.String())
	}
}
