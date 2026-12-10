package prowlarrimport

import (
	"net/url"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A rejected selector still participates in source selection, but has no trusted endpoint.
type rejectedProxySelector struct {
	position int
	name     string
	tags     []int64
}

type proxyRoutePlan struct {
	source   []domain.IndexerProxyConfig
	accepted []domain.IndexerProxyConfig
	rejected map[string]bool
}

func newProxyRoutePlan(proxies []domain.IndexerProxyConfig, rejected []rejectedProxySelector, accepted []domain.IndexerProxyConfig) proxyRoutePlan {
	plan := proxyRoutePlan{
		source:   make([]domain.IndexerProxyConfig, 0, len(proxies)+len(rejected)),
		accepted: accepted,
		rejected: make(map[string]bool),
	}
	for len(proxies) > 0 || len(rejected) > 0 {
		if len(rejected) > 0 && rejected[0].position == len(plan.source) {
			r := rejected[0]
			plan.source = append(plan.source, domain.IndexerProxyConfig{Name: r.name, Tags: r.tags})
			plan.rejected[r.name] = true
			rejected = rejected[1:]
		} else {
			p := proxies[0]
			p.Name = strings.TrimSpace(p.Name)
			plan.source = append(plan.source, p)
			proxies = proxies[1:]
		}
	}
	return plan
}

func (p proxyRoutePlan) keepsRequestedRoute(sourceTags, targetTags []int64, incomingCredentials bool) bool {
	if !incomingCredentials {
		selected := indexer.ResolveProxy(sourceTags, p.source)
		if selected == nil || !p.rejected[selected.Name] {
			return true
		}
	}
	return migrationcred.SameSelectedProxy(sourceTags, targetTags, p.source, p.accepted)
}

func indexerHasCredentials(settings domain.IndexerSettings, keyMasked bool) bool {
	var key, base, additional string
	switch s := settings.(type) {
	case domain.TorznabSettings:
		key, base, additional = s.APIKey, s.BaseURL, s.AdditionalParameters
	case domain.NewznabSettings:
		key, base, additional = s.APIKey, s.BaseURL, s.AdditionalParameters
	}
	if (!keyMasked && key != "" && strings.TrimSpace(key) != maskedSecret) || strings.TrimSpace(additional) != "" {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(base))
	return err == nil && u.User != nil
}

// Protect keys even when their indexers are absent from the import or skipped.
// A nil result means that a stored indexer's credentials or tags are unreadable.
func keyedIndexerTags(rows []sqlc.Indexer) [][]int64 {
	keyed := make([][]int64, 0)
	for _, row := range rows {
		settings, err := domain.UnmarshalIndexerSettings(domain.IndexerKind(row.Kind), []byte(row.SettingsJson))
		if err != nil {
			return nil
		}
		if !indexerHasCredentials(settings, false) {
			continue
		}
		tags, err := migrationcred.DecodeRouteTags(row.TagsJson)
		if err != nil {
			return nil
		}
		keyed = append(keyed, tags)
	}
	return keyed
}

func preservesProxyRoutes(keyedTags [][]int64, before, after []domain.IndexerProxyConfig) bool {
	if keyedTags == nil {
		return false
	}
	for _, tags := range keyedTags {
		if !migrationcred.SameSelectedProxy(tags, tags, before, after) {
			return false
		}
	}
	return true
}
