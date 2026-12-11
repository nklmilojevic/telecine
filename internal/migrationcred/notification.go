package migrationcred

import (
	"net/url"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/notify"
)

func MergeNotificationSecrets(incoming domain.NotificationSettings, storedJSON *string, reported func(string) bool, clearUnavailable bool) (domain.NotificationSettings, string) {
	if incoming == nil {
		return nil, ""
	}
	var stored domain.NotificationSettings
	binding := secretBinding{clearUnavailable: clearUnavailable}
	if storedJSON != nil {
		var err error
		stored, err = domain.UnmarshalNotificationSettings(incoming.NotificationKind(), []byte(*storedJSON))
		binding.unreadable = err != nil
	}
	merge := func(next, previous, field string, nextRoute, previousRoute effectiveRoute) (string, bool) {
		binding.incoming, binding.stored = nextRoute, previousRoute
		return binding.merge(next, previous, reported(field))
	}
	var ok bool
	switch s := incoming.(type) {
	case domain.WebhookSettings:
		p, _ := stored.(domain.WebhookSettings)
		s.Password, ok = merge(s.Password, p.Password, "password", webhookRoute(s), webhookRoute(p))
		if ok {
			return s, ""
		}
	case domain.AppriseSettings:
		p, _ := stored.(domain.AppriseSettings)
		s.AuthPassword, ok = merge(s.AuthPassword, p.AuthPassword, "authpassword", appriseRoute(s), appriseRoute(p))
		if ok {
			return s, ""
		}
	case domain.PlexSettings:
		p, _ := stored.(domain.PlexSettings)
		s.AuthToken, ok = merge(s.AuthToken, p.AuthToken, "authtoken", mediaServerRoute(s.Host, s.Port, s.UseSSL, s.URLBase), mediaServerRoute(p.Host, p.Port, p.UseSSL, p.URLBase))
		if ok {
			return s, ""
		}
	case domain.JellyfinSettings:
		p, _ := stored.(domain.JellyfinSettings)
		s.APIKey, ok = merge(s.APIKey, p.APIKey, "apikey", mediaServerRoute(s.Host, s.Port, s.UseSSL, s.URLBase), mediaServerRoute(p.Host, p.Port, p.UseSSL, p.URLBase))
		if ok {
			return s, ""
		}
	default:
		return incoming, ""
	}
	if binding.unreadable {
		return incoming, "stored notification settings are unreadable"
	}
	switch incoming.(type) {
	case domain.PlexSettings, domain.JellyfinSettings:
		return incoming, "notification endpoint changed"
	default:
		return incoming, "notification endpoint or account changed"
	}
}

func webhookRoute(s domain.WebhookSettings) effectiveRoute {
	return effectiveRoute{endpoint: httpEndpoint(strings.TrimSpace(s.URL)), account: s.Username}
}

// Apprise appends its notification path to the server URL as text. A query or
// fragment delimiter makes the appended path unverifiable as a request path.
func appriseRoute(s domain.AppriseSettings) effectiveRoute {
	server := strings.TrimRight(strings.TrimSpace(s.ServerURL), "/")
	if strings.ContainsAny(server, "?#") {
		return effectiveRoute{}
	}
	key := strings.TrimSpace(s.ConfigurationKey)
	stateless := strings.TrimSpace(s.StatelessURLs)
	path := "/notify"
	if key != "" {
		path += "/" + url.PathEscape(key)
		stateless = ""
	} else if stateless == "" {
		return effectiveRoute{}
	}
	return effectiveRoute{endpoint: httpEndpoint(server + path), account: s.AuthUsername, target: stateless}
}

func mediaServerRoute(host string, port int, useSSL bool, urlBase string) effectiveRoute {
	if port < 0 || port > 65535 {
		return effectiveRoute{}
	}
	raw, err := notify.BuildBaseURL(host, port, useSSL, urlBase)
	if err != nil || strings.ContainsAny(raw, "?#") {
		return effectiveRoute{}
	}
	return effectiveRoute{endpoint: httpEndpoint(raw)}
}

// httpEndpoint retains the escaped path, userinfo and the exact query; those can
// distinguish otherwise similar routes or accounts.
func httpEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	origin := requestOrigin(u)
	if origin == (httpOrigin{}) {
		return ""
	}
	u.Scheme, u.Host = origin.scheme, origin.authority
	if u.Path == "" {
		u.Path = "/"
	}
	u.Fragment = ""
	return u.String()
}
