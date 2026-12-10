package migrationcred

import (
	"strings"

	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// MergeOpenSubtitlesSecrets treats omitted Bazarr credentials like masks. The
// settings passed here already include Telecine's base URL override.
func MergeOpenSubtitlesSecrets(incoming, stored subtitle.OpenSubtitlesSettings, unreadable bool) (subtitle.OpenSubtitlesSettings, bool) {
	binding := secretBinding{
		incoming: openSubtitlesRoute(incoming), stored: openSubtitlesRoute(stored),
		unreadable: unreadable, clearUnavailable: true,
	}
	key, keyOK := binding.merge(incoming.APIKey, stored.APIKey, incoming.APIKey == "")
	password, passOK := binding.merge(incoming.Password, stored.Password, incoming.Password == "")
	if !keyOK || !passOK {
		return incoming, false
	}
	incoming.APIKey, incoming.Password = key, password
	return incoming, true
}

func openSubtitlesRoute(s subtitle.OpenSubtitlesSettings) effectiveRoute {
	base := strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	if base == "" {
		base = "https://api.opensubtitles.com/api/v1"
	}
	if strings.ContainsAny(base, "?#") {
		return effectiveRoute{}
	}
	return effectiveRoute{endpoint: httpEndpoint(base), account: strings.TrimSpace(s.Username)}
}
