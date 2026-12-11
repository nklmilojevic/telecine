package radarrimport_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport"
)

func TestReadLiveAPIRedirectPolicy(t *testing.T) {
	const (
		path  = "/private-fixture-path"
		query = "private-fixture-query"
		key   = "fixture-radarr-api-key"
	)
	sentinel := errors.New("fixture redirect policy")
	for _, tc := range []struct {
		name, location, want string
		hookErr              error
		hookCalled           bool
	}{
		{"foreign origin", "http://other.example" + path + "?tag=" + query, "cross-origin redirect", nil, false},
		{"custom rejection", path + "?tag=" + query, "redirect rejected by HTTP client policy", sentinel, true},
		{"custom last response", path + "?tag=" + query, "returned HTTP 302", http.ErrUseLastResponse, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != key {
					t.Error("initial request was missing the fixture API key")
				}
				w.Header().Set("Location", tc.location)
				w.WriteHeader(http.StatusFound)
				_, _ = fmt.Fprint(w, tc.location, key)
			}))
			defer srv.Close()
			called := false
			client := srv.Client()
			client.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
				called = true
				if tc.hookErr == sentinel {
					return fmt.Errorf("%w: %s", sentinel, req.URL)
				}
				return tc.hookErr
			}
			_, err := radarrimport.ReadLiveAPI(context.Background(), srv.URL, key, false, radarrimport.WithHTTPClient(client))
			if err == nil || !strings.Contains(err.Error(), tc.want) || called != tc.hookCalled || errors.Is(err, sentinel) != (tc.hookErr == sentinel) {
				t.Fatalf("redirect: error=%v, hook called=%t; want %q, hook called=%t", err, called, tc.want, tc.hookCalled)
			}
			for _, private := range []string{path, query, key} {
				if strings.Contains(err.Error(), private) {
					t.Fatal("redirect error included a private fixture value")
				}
			}
		})
	}
}
