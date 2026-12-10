package migrationcred

import "strings"

const maskedSecret = "********"

// MaskedFields also controls how an importer handles masks that have no saved
// credential. Prowlarr clears them; Radarr and Sonarr retain the incoming value.
type MaskedFields struct {
	APIKey           bool
	Password         bool
	ClearUnavailable bool
}

// An empty endpoint means that the route cannot be established. A direct route
// has no proxy but still needs a valid endpoint.
type effectiveRoute struct {
	endpoint string
	account  string
	target   string
	proxy    proxyRoute
}

func (r effectiveRoute) permitsReuse(previous effectiveRoute) bool {
	return r.endpoint != "" && r == previous
}

func isMasked(value string, reported bool) bool {
	return reported || strings.TrimSpace(value) == maskedSecret
}

func savedSecret(value string) bool {
	return value != "" && !isMasked(value, false)
}

type secretBinding struct {
	incoming, stored             effectiveRoute
	unreadable, clearUnavailable bool
}

func (b secretBinding) merge(next, previous string, masked bool) (string, bool) {
	if !isMasked(next, masked) {
		return next, true
	}
	if b.unreadable {
		return next, false
	}
	if savedSecret(previous) {
		if !b.incoming.permitsReuse(b.stored) {
			return next, false
		}
		return previous, true
	}
	if b.clearUnavailable {
		return "", true
	}
	return next, true
}
