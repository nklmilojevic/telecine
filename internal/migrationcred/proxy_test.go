package migrationcred

import (
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestMergeProxyPasswordBindsEndpointAndAccount(t *testing.T) {
	const key = "stored-fixture-password"
	stored := `{"host":"PROXY.example","port":443,"username":"operator","password":"` + key + `"}`
	for _, tc := range []struct {
		name, host, account string
		allowed             bool
	}{
		{"same endpoint", "http://proxy.example", "operator", true},
		{"changed scheme", "https://proxy.example", "operator", false},
		{"changed account", "proxy.example", "other-operator", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			incoming := domain.IndexerProxyConfig{Kind: domain.IndexerProxyKindHTTP, Host: tc.host, Port: 443, Username: tc.account, Password: maskedSecret}
			merged, allowed := MergeProxyPassword(incoming, &stored, false)
			want := maskedSecret
			if tc.allowed {
				want = key
			}
			if allowed != tc.allowed || merged != want {
				t.Fatalf("proxy password retention allowed=%t, want %t", allowed, tc.allowed)
			}
		})
	}
}
