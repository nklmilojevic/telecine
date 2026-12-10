package prowlarrimport

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadLiveAPIOmitsRejectedRedirectLocation(t *testing.T) {
	const location = "/private-fixture-path"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, location, http.StatusFound)
	}))
	defer srv.Close()

	sentinel := errors.New("fixture redirect policy")
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return sentinel
	}
	_, err := ReadLiveAPI(context.Background(), srv.URL, "test-api-key", client, nil)
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "redirect rejected by HTTP client policy") {
		t.Fatalf("expected redirect rejection, got %v", err)
	}
	if strings.Contains(err.Error(), location) {
		t.Fatalf("redirect error exposed its location: %v", err)
	}
}
