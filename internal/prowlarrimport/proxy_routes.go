package prowlarrimport

import (
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type proxyRoutePlan struct {
	requested   []domain.IndexerProxyConfig
	accepted    []domain.IndexerProxyConfig
	hasRejected bool
}

func (p proxyRoutePlan) keepsRequestedRoute(tags []int64) bool {
	if !p.hasRejected {
		return true
	}
	return migrationcred.SameSelectedProxy(tags, tags, p.requested, p.accepted)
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
		var key string
		switch s := settings.(type) {
		case domain.TorznabSettings:
			key = s.APIKey
		case domain.NewznabSettings:
			key = s.APIKey
		}
		if key == "" || strings.TrimSpace(key) == maskedSecret {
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
