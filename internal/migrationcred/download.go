package migrationcred

import (
	"net/url"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
)

// MergeDownloadClientSecrets allows a masked update only when saved settings
// are readable and every retained credential stays on the same route and account.
func MergeDownloadClientSecrets(incoming, stored domain.DownloadClientSettings, updating bool, masked MaskedFields) (domain.DownloadClientSettings, bool) {
	binding := secretBinding{clearUnavailable: masked.ClearUnavailable}
	bind := func(next, previous effectiveRoute, readable bool) {
		binding.incoming, binding.stored = next, previous
		binding.unreadable = updating && !readable
	}
	var keyOK, passOK bool
	switch s := incoming.(type) {
	case domain.QBittorrentSettings:
		p, ok := stored.(domain.QBittorrentSettings)
		bind(downloadRoute(s.Host, s.Port, s.UseSSL, s.URLBase, s.Username), downloadRoute(p.Host, p.Port, p.UseSSL, p.URLBase, p.Username), ok)
		s.APIKey, keyOK = binding.merge(s.APIKey, p.APIKey, masked.APIKey)
		s.Password, passOK = binding.merge(s.Password, p.Password, masked.Password)
		if keyOK && passOK {
			return s, true
		}
	case domain.TransmissionSettings:
		p, ok := stored.(domain.TransmissionSettings)
		bind(transmissionRoute(s), transmissionRoute(p), ok)
		s.Password, passOK = binding.merge(s.Password, p.Password, masked.Password)
		if passOK {
			return s, true
		}
	case domain.SABnzbdSettings:
		p, ok := stored.(domain.SABnzbdSettings)
		bind(downloadRoute(s.Host, s.Port, s.UseSSL, s.URLBase, s.Username), downloadRoute(p.Host, p.Port, p.UseSSL, p.URLBase, p.Username), ok)
		s.APIKey, keyOK = binding.merge(s.APIKey, p.APIKey, masked.APIKey)
		s.Password, passOK = binding.merge(s.Password, p.Password, masked.Password)
		if keyOK && passOK {
			return s, true
		}
	case domain.NZBGetSettings:
		p, ok := stored.(domain.NZBGetSettings)
		bind(downloadRoute(s.Host, s.Port, s.UseSSL, s.URLBase, s.Username), downloadRoute(p.Host, p.Port, p.UseSSL, p.URLBase, p.Username), ok)
		s.Password, passOK = binding.merge(s.Password, p.Password, masked.Password)
		if passOK {
			return s, true
		}
	default:
		return incoming, true
	}
	return incoming, false
}

func downloadRoute(host string, port int, ssl bool, base, account string) effectiveRoute {
	return effectiveRoute{endpoint: endpointString(normalizeDownloadClientEndpoint(host, port, ssl, base)), account: account}
}

func transmissionRoute(s domain.TransmissionSettings) effectiveRoute {
	base := normalizeDownloadClientEndpoint(s.Host, s.Port, s.UseSSL, s.URLBase)
	if base == nil {
		return effectiveRoute{}
	}
	return effectiveRoute{endpoint: download.BuildTransmissionRPCURL(base), account: s.Username}
}

func endpointString(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}
