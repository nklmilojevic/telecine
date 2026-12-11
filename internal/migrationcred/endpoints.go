// Package migrationcred binds masked credentials to their stored destination.
package migrationcred

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

func canonicalHostname(raw string) string {
	host := raw
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return ""
	}
	// Preserve IPv6 zone identifiers (%<zone>) case-sensitively while normalizing
	// IP literals and DNS hostnames case-insensitively.
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	if strings.ContainsAny(host, "[]:/@?#%\\ \t\r\n") {
		return ""
	}
	return foldASCII(host)
}

func CanonicalURLHost(scheme, rawHost string) string {
	var hostname string
	var port int
	if h, p, err := net.SplitHostPort(rawHost); err == nil {
		hostname = h
		port, err = strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return ""
		}
	} else if strings.HasPrefix(rawHost, "[") && strings.HasSuffix(rawHost, "]") {
		hostname = rawHost[1 : len(rawHost)-1]
		if !strings.Contains(hostname, ":") {
			return ""
		}
	} else {
		if strings.Contains(rawHost, ":") {
			return ""
		}
		hostname = rawHost
	}
	return canonicalHostPort(scheme, hostname, port)
}

func canonicalHostPort(scheme, hostname string, port int) string {
	host := canonicalHostname(hostname)
	if host == "" {
		return ""
	}
	if (scheme == "http" && port == 80) || (scheme == "https" && port == 443) {
		port = 0
	}
	if port > 0 {
		return net.JoinHostPort(host, strconv.Itoa(port))
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

func foldASCII(host string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, host)
}

// normalizeIndexerEndpoint mirrors internal/indexer/indexer.go:buildAPIEndpoint
// so credential binding compares the exact API endpoint the indexer requests.
func normalizeIndexerEndpoint(rawBase, rawAPIPath string) string {
	base := strings.TrimSpace(rawBase)
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	u.Scheme = scheme
	u.Host = CanonicalURLHost(scheme, u.Host)
	if u.Host == "" {
		return ""
	}

	apiPath := strings.TrimSpace(rawAPIPath)
	if apiPath == "" {
		apiPath = "/api"
	}
	basePath := strings.TrimRight(u.Path, "/")
	cleanAPIPath := strings.TrimLeft(apiPath, "/")
	if cleanAPIPath != "" {
		u.Path = basePath + "/" + cleanAPIPath
	} else if basePath == "" {
		u.Path = "/"
	} else {
		u.Path = basePath
	}
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}

func normalizeURLBase(raw string) string {
	return strings.Trim(strings.TrimSpace(raw), "/")
}

// normalizeDownloadClientEndpoint mirrors internal/download/http.go:buildBaseURL
// while keeping any path in a host URL or urlBase strictly case-sensitive.
func normalizeDownloadClientEndpoint(host string, port int, useSSL bool, urlBase string) *url.URL {
	trimmedHost := strings.TrimSpace(host)
	if trimmedHost == "" || port < 0 || port > 65535 {
		return nil
	}

	scheme := "http"
	if useSSL {
		scheme = "https"
	}

	var (
		parsedHost string
		parsedPath string
	)
	effectivePort := port
	if strings.Contains(trimmedHost, "://") {
		u, err := url.Parse(trimmedHost)
		if err != nil || u.Hostname() == "" {
			return nil
		}
		if !useSSL && u.Scheme != "" {
			scheme = strings.ToLower(u.Scheme)
		}
		if scheme != "http" && scheme != "https" {
			return nil
		}
		parsedHost = u.Hostname()
		if effectivePort == 0 && u.Port() != "" {
			p, convErr := strconv.Atoi(u.Port())
			if convErr != nil || p < 0 || p > 65535 {
				return nil
			}
			effectivePort = p
		}
		parsedPath = u.Path
	} else {
		// download.buildBaseURL does not split scheme-less hosts at '/'; any
		// embedded path/query/fragment left after trimming trailing slashes
		// produces an invalid authority, so reject it for credential reuse.
		hostNoTrail := strings.TrimRight(trimmedHost, "/")
		if hostNoTrail == "" || strings.ContainsAny(hostNoTrail, "/?#") {
			return nil
		}
		parsedHost = hostNoTrail
		if h, p, err := net.SplitHostPort(parsedHost); err == nil {
			parsedHost = h
			if effectivePort == 0 && p != "" {
				parsedPort, convErr := strconv.Atoi(p)
				if convErr != nil || parsedPort < 0 || parsedPort > 65535 {
					return nil
				}
				effectivePort = parsedPort
			}
		}
	}

	hostPort := canonicalHostPort(scheme, parsedHost, effectivePort)
	if hostPort == "" {
		return nil
	}
	basePath := normalizeURLBase(urlBase)
	if basePath == "" && parsedPath != "" {
		basePath = normalizeURLBase(parsedPath)
	}
	path := ""
	if basePath != "" {
		path = "/" + basePath
	}
	// download.buildBaseURL constructs scheme://host[:port][/basePath] without URL
	// userinfo, so omit u.User here to mirror actual download client requests.
	return &url.URL{Scheme: scheme, Host: hostPort, Path: path}
}
