package migrationcred

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type proxyRoute struct {
	name, endpoint, account string
	kind                    domain.IndexerProxyKind
}

// proxyEndpoint follows the destination construction in indexer.NewProxyHTTPClient.
func proxyEndpoint(p domain.IndexerProxyConfig) string {
	if !p.Kind.Valid() || p.Port < 1 || p.Port > 65535 {
		return ""
	}
	host := strings.TrimSpace(p.Host)
	scheme, path := "http", ""
	if strings.Contains(host, "://") {
		u, err := url.Parse(host)
		if err != nil || u.Hostname() == "" {
			return ""
		}
		scheme, host, path = u.Scheme, u.Hostname(), u.Path
	}
	switch p.Kind {
	case domain.IndexerProxyKindSOCKS5:
		scheme, path = "socks5", ""
	case domain.IndexerProxyKindFlareSolverr:
		path = strings.TrimRight(path, "/") + "/v1"
	}
	if scheme != "http" && scheme != "https" && p.Kind != domain.IndexerProxyKindSOCKS5 {
		return ""
	}
	authority := canonicalHostPort(scheme, host, p.Port)
	if authority == "" {
		return ""
	}
	return (&url.URL{Scheme: scheme, Host: authority, Path: path}).String()
}

func selectedProxy(tags []int64, proxies []domain.IndexerProxyConfig) (proxyRoute, bool) {
	if proxies == nil {
		return proxyRoute{}, false
	}
	p := indexer.ResolveProxy(tags, proxies)
	if p == nil {
		return proxyRoute{}, true
	}
	route := proxyRoute{name: p.Name, endpoint: proxyEndpoint(*p), account: p.Username, kind: p.Kind}
	return route, route.endpoint != ""
}

func SameSelectedProxy(beforeTags, afterTags []int64, before, after []domain.IndexerProxyConfig) bool {
	old, oldOK := selectedProxy(beforeTags, before)
	next, nextOK := selectedProxy(afterTags, after)
	return oldOK && nextOK && old == next
}

func DecodeRouteTags(raw string) ([]int64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var tags []int64
	err := json.Unmarshal([]byte(raw), &tags)
	return tags, err
}

// A nil catalog means the proxy selection cannot be established.
func ReadProxyRoutes(rows []sqlc.IndexerProxy) []domain.IndexerProxyConfig {
	routes := make([]domain.IndexerProxyConfig, 0, len(rows))
	for _, row := range rows {
		tags, err := DecodeRouteTags(row.TagsJson)
		if err != nil {
			return nil
		}
		route, err := readProxySettings(row.Kind, row.SettingsJson)
		if err != nil {
			route = domain.IndexerProxyConfig{Kind: domain.IndexerProxyKind(row.Kind)}
		}
		route.Password = ""
		route.ID, route.Name, route.Tags = row.ID, row.Name, tags
		routes = append(routes, route)
	}
	return routes
}

func readProxySettings(kind, raw string) (domain.IndexerProxyConfig, error) {
	var p domain.IndexerProxyConfig
	err := json.Unmarshal([]byte(raw), &p)
	p.Kind = domain.IndexerProxyKind(kind)
	return p, err
}

func MergeProxyPassword(incoming domain.IndexerProxyConfig, storedJSON *string, masked bool) (string, bool) {
	if !isMasked(incoming.Password, masked) {
		return incoming.Password, true
	}
	binding := secretBinding{clearUnavailable: true}
	var previous domain.IndexerProxyConfig
	if storedJSON != nil {
		var err error
		previous, err = readProxySettings(string(incoming.Kind), *storedJSON)
		binding.unreadable = err != nil
		binding.stored = effectiveRoute{endpoint: proxyEndpoint(previous), account: previous.Username}
	}
	binding.incoming = effectiveRoute{endpoint: proxyEndpoint(incoming), account: incoming.Username}
	return binding.merge(incoming.Password, previous.Password, masked)
}

func StoredIndexerProxyRoutes(ctx context.Context, q *sqlc.Queries) func() ([]domain.IndexerProxyConfig, error) {
	return sync.OnceValues(func() ([]domain.IndexerProxyConfig, error) {
		rows, err := q.ListIndexerProxies(ctx)
		if err != nil {
			return nil, fmt.Errorf("list indexer proxy routes: %w", err)
		}
		return ReadProxyRoutes(rows), nil
	})
}
