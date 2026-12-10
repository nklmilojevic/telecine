package migrationcred

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestSameOriginClientRedirectPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		allowed        bool
	}{
		{"default port and ASCII case", "https://INDEXER.example:443", "https://indexer.example", true},
		{"other scheme", "https://indexer.example", "http://indexer.example", false},
		{"other host", "https://indexer.example", "https://other.example", false},
		{"other port", "https://indexer.example", "https://indexer.example:8443", false},
		{"distinct Unicode host", "https://İ.example", "https://i.example", false},
		{"same IPv6 zone", "https://[FE80::1%25Eth0]", "https://[fe80::1%25Eth0]:443", true},
		{"other IPv6 zone", "https://[fe80::1%25Eth0]", "https://[fe80::1%25eth0]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, err := url.Parse(tc.from)
			if err != nil {
				t.Fatal(err)
			}
			next, err := url.Parse(tc.to)
			if err != nil {
				t.Fatal(err)
			}
			called := false
			base := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
				called = true
				return nil
			}}
			client := SameOriginClient(base, origin)
			if err := client.CheckRedirect(&http.Request{URL: next}, nil); (err == nil) != tc.allowed || called != tc.allowed {
				t.Fatalf("redirect: error=%v, hook called=%t, want allowed=%t", err, called, tc.allowed)
			}
		})
	}
}

func TestSameOriginClientLimitsRedirectsBeforeCallingHook(t *testing.T) {
	origin := &url.URL{Scheme: "https", Host: "indexer.example"}
	base := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		t.Fatal("custom policy called after redirect limit")
		return nil
	}}
	client := SameOriginClient(base, origin)
	if err := client.CheckRedirect(&http.Request{URL: origin}, make([]*http.Request, 10)); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("expected redirect limit, got %v", err)
	}
}

func TestSameOriginClientChecksRequestAfterRedirectHook(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*http.Request)
	}{
		{"URL authority", func(req *http.Request) { req.URL.Host = "other.example" }},
		{"Host override", func(req *http.Request) { req.Host = "other.example" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := &url.URL{Scheme: "https", Host: "indexer.example"}
			called := false
			base := &http.Client{CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				called = true
				tc.mutate(req)
				return nil
			}}
			next := *origin
			if err := SameOriginClient(base, origin).CheckRedirect(&http.Request{URL: &next}, nil); err == nil || !called {
				t.Fatalf("expected rejection after caller hook, called=%t err=%v", called, err)
			}
		})
	}
}
