package migrationcred

import "github.com/nklmilojevic/telecine/internal/domain"

// MergeIndexerAPIKey checks the API endpoint and selected proxy together. Look
// up proxy routes only when there is a saved key to retain.
func MergeIndexerAPIKey(incoming domain.IndexerSettings, storedJSON *string, masked MaskedFields, storedTagsJSON string, incomingTags []int64, loadProxies func() ([]domain.IndexerProxyConfig, error)) (domain.IndexerSettings, string, error) {
	merge := func(key, base, apiPath string, kind domain.IndexerKind) (string, string, error) {
		if !isMasked(key, masked.APIKey) {
			return key, "", nil
		}
		binding := secretBinding{clearUnavailable: masked.ClearUnavailable}
		var previous, previousBase, previousPath string
		if storedJSON != nil {
			stored, err := domain.UnmarshalIndexerSettings(kind, []byte(*storedJSON))
			binding.unreadable = err != nil
			switch p := stored.(type) {
			case domain.TorznabSettings:
				previous, previousBase, previousPath = p.APIKey, p.BaseURL, p.APIPath
			case domain.NewznabSettings:
				previous, previousBase, previousPath = p.APIKey, p.BaseURL, p.APIPath
			}
		}
		if savedSecret(previous) {
			binding.incoming.endpoint = normalizeIndexerEndpoint(base, apiPath)
			binding.stored.endpoint = normalizeIndexerEndpoint(previousBase, previousPath)
			storedTags, err := DecodeRouteTags(storedTagsJSON)
			if err != nil {
				return key, "indexer proxy", nil //nolint:nilerr // unreadable stored routes block key reuse as a conflict, not a request failure
			}
			proxies, err := loadProxies()
			if err != nil {
				return key, "", err
			}
			var storedOK, incomingOK bool
			binding.stored.proxy, storedOK = selectedProxy(storedTags, proxies)
			binding.incoming.proxy, incomingOK = selectedProxy(incomingTags, proxies)
			if !storedOK || !incomingOK {
				return key, "indexer proxy", nil
			}
		}
		value, ok := binding.merge(key, previous, masked.APIKey)
		if !ok {
			if binding.unreadable {
				return key, "stored indexer settings", nil
			}
			if binding.incoming.endpoint == "" || binding.incoming.endpoint != binding.stored.endpoint {
				return key, "indexer endpoint", nil
			}
			return key, "indexer proxy", nil
		}
		return value, "", nil
	}
	var conflict string
	var err error
	switch s := incoming.(type) {
	case domain.TorznabSettings:
		s.APIKey, conflict, err = merge(s.APIKey, s.BaseURL, s.APIPath, s.IndexerKind())
		return s, conflict, err
	case domain.NewznabSettings:
		s.APIKey, conflict, err = merge(s.APIKey, s.BaseURL, s.APIPath, s.IndexerKind())
		return s, conflict, err
	default:
		return incoming, "", nil
	}
}
