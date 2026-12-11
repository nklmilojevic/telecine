package prowlarr

import (
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestMatchIndexerProxyFallsBackAfterProxyBecomesGlobal(t *testing.T) {
	cfg := domain.IndexerConfig{Tags: []int64{10}}
	proxies := []domain.IndexerProxyConfig{{Name: "Proxy", Tags: []int64{10}}}
	for _, tags := range [][]int64{{10}, nil} {
		proxies[0].Tags = tags
		if got := matchIndexerProxy(cfg, proxies); got == nil || got.Name != "Proxy" {
			t.Fatalf("proxy with tags %v was not selected", tags)
		}
	}
}
