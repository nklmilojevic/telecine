package migrationcred

import (
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestMergeIndexerAPIKeyRequiresVerifiableProxyRoute(t *testing.T) {
	const key = "stored-fixture-key"
	stored := `{"baseUrl":"https://indexer.example","apiKey":"` + key + `"}`
	incoming := domain.TorznabSettings{BaseURL: "https://INDEXER.example:443", APIKey: maskedSecret}
	const good = `{"host":"proxy.example","port":8080}`
	for _, tc := range []struct {
		name, settings, tags string
		allowed              bool
	}{
		{"same proxy", good, "[1]", true},
		{"unreadable selected proxy", `{"host":true}`, "[1]", false},
		{"unreadable unrelated proxy", `{"host":true}`, "[2]", true},
		{"unreadable proxy tags", good, "{}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxies := ReadProxyRoutes([]sqlc.IndexerProxy{{Name: "HTTP", Kind: "http", SettingsJson: tc.settings, TagsJson: tc.tags}})
			merged, conflict, err := MergeIndexerAPIKey(incoming, &stored, MaskedFields{}, "[1]", []int64{1}, func() ([]domain.IndexerProxyConfig, error) {
				return proxies, nil
			})
			want := incoming.APIKey
			if tc.allowed {
				want = key
			}
			got, ok := merged.(domain.TorznabSettings)
			if err != nil || !ok || (conflict == "") != tc.allowed || got.APIKey != want {
				t.Fatalf("retention result: conflict=%q, err=%v; want allowed=%t", conflict, err, tc.allowed)
			}
		})
	}
}
