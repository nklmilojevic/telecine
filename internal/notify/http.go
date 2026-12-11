package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

func combineRedactor(base, own *config.Redactor, err error) error {
	if err == nil {
		return nil
	}
	orig := err.Error()
	msg := orig
	if own != nil {
		msg = own.RedactString(msg)
	}
	if base != nil {
		msg = base.RedactString(msg)
	}
	if msg == orig {
		return err
	}
	return errors.New(msg)
}

func newSecretRedactor(secrets ...string) *config.Redactor {
	return config.NewRedactor(secrets...)
}

func isSensitiveHeaderKey(key string) bool {
	norm := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(key), "-", ""), "_", ""))
	switch norm {
	case "authorization", "xapikey", "apikey", "token", "authtoken", "xplextoken", "xembytoken", "secret":
		return true
	default:
		return strings.HasSuffix(norm, "token") ||
			strings.HasSuffix(norm, "secret") ||
			strings.HasSuffix(norm, "apikey") ||
			strings.HasSuffix(norm, "password")
	}
}

// BuildBaseURL constructs the normalized HTTP(S) base URL used by media-server
// notifiers (Plex, Jellyfin) while retaining any valid escaped path from host.
func BuildBaseURL(host string, port int, useSSL bool, urlBase string) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", errors.New("host is required")
	}

	var parsed *url.URL
	if strings.Contains(host, "://") {
		u, err := url.Parse(host)
		if err != nil {
			return "", fmt.Errorf("invalid host URL: %w", err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
		}
		if u.Hostname() == "" {
			return "", errors.New("host URL missing hostname")
		}
		parsed = u
		if port > 0 && u.Port() == "" {
			u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(port))
		}
	} else {
		scheme := "http"
		if useSSL {
			scheme = "https"
		}
		hostPort := host
		if _, _, splitErr := net.SplitHostPort(host); splitErr != nil && port > 0 {
			hostPort = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
		}
		parsed = &url.URL{
			Scheme: scheme,
			Host:   hostPort,
		}
	}

	cleanBase := strings.Trim(strings.TrimSpace(urlBase), "/")
	existingRaw := strings.Trim(parsed.EscapedPath(), "/")
	var joinedRaw string
	if existingRaw != "" {
		joinedRaw = "/" + existingRaw
	}
	if cleanBase != "" {
		joinedRaw += (&url.URL{Path: "/" + cleanBase}).EscapedPath()
	}
	if joinedRaw == "" {
		parsed.Path = ""
		parsed.RawPath = ""
	} else {
		unescaped, err := url.PathUnescape(joinedRaw)
		if err != nil {
			return "", fmt.Errorf("invalid path encoding: %w", err)
		}
		parsed.Path = unescaped
		parsed.RawPath = joinedRaw
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""

	return strings.TrimRight(parsed.String(), "/"), nil
}

func validateHTTPURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("URL missing host")
	}
	return u, nil
}

func doJSONRequest(
	ctx context.Context,
	client *http.Client,
	method string,
	targetURL string,
	payload any,
	headers map[string]string,
	basicUser string,
	basicPass string,
) (int, []byte, error) {
	return doJSONRequestWithLimit(ctx, client, method, targetURL, payload, headers, basicUser, basicPass, maxErrorBodyBytes)
}

func doJSONRequestWithLimit(
	ctx context.Context,
	client *http.Client,
	method string,
	targetURL string,
	payload any,
	headers map[string]string,
	basicUser string,
	basicPass string,
	maxSuccessBytes int64,
) (int, []byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if basicUser != "" || basicPass != "" {
		req.SetBasicAuth(basicUser, basicPass)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	limit := int64(maxErrorBodyBytes)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if maxSuccessBytes <= 0 {
			return resp.StatusCode, nil, nil
		}
		limit = maxSuccessBytes
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
	if readErr != nil {
		return resp.StatusCode, nil, fmt.Errorf("read response body (status %d): %w", resp.StatusCode, readErr)
	}
	return resp.StatusCode, respBody, nil
}

func checkHTTPStatus(status int, body []byte) error {
	if status >= 200 && status < 300 {
		return nil
	}
	if len(body) > maxErrorBodyBytes {
		body = body[:maxErrorBodyBytes]
	}
	snippet := strings.TrimSpace(string(body))
	if snippet != "" {
		return fmt.Errorf("unexpected HTTP status %d: %s", status, snippet)
	}
	return fmt.Errorf("unexpected HTTP status %d", status)
}

func applyPathMapping(path, mapFrom, mapTo string) string {
	if path == "" || mapFrom == "" {
		return path
	}

	trimmedFrom := strings.TrimRight(mapFrom, "/\\")
	trimmedTo := strings.TrimRight(mapTo, "/\\")

	if trimmedFrom != "" {
		if path == trimmedFrom {
			return mapTo
		}
		if strings.HasPrefix(path, trimmedFrom+"/") {
			rest := path[len(trimmedFrom):]
			if strings.Contains(trimmedTo, `\`) && !strings.Contains(trimmedTo, "/") {
				rest = strings.ReplaceAll(rest, "/", `\`)
			}
			return trimmedTo + rest
		}
		if strings.HasPrefix(path, trimmedFrom+`\`) {
			rest := path[len(trimmedFrom):]
			if !strings.Contains(trimmedTo, `\`) {
				rest = strings.ReplaceAll(rest, `\`, "/")
			}
			return trimmedTo + rest
		}
	}

	if strings.HasPrefix(path, mapFrom) {
		return mapTo + strings.TrimPrefix(path, mapFrom)
	}
	return path
}

func formatBytes(size int64) string {
	if size <= 0 {
		return "0 B"
	}
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit && exp < 5; n /= unit {
		div *= unit
		exp++
	}
	suffixes := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	return fmt.Sprintf("%.2f %s", float64(size)/float64(div), suffixes[exp])
}

func eventPosterRemoteURL(ev Event) string {
	if ev.Movie != nil {
		if url := findPosterRemoteURL(ev.Movie.Images); url != "" {
			return url
		}
	}
	if ev.Series != nil {
		if url := findPosterRemoteURL(ev.Series.Images); url != "" {
			return url
		}
	}
	return ""
}

func findPosterRemoteURL(images []domain.Image) string {
	for _, img := range images {
		if img.CoverType != domain.ImageTypePoster {
			continue
		}
		if strings.HasPrefix(img.RemoteURL, "http://") || strings.HasPrefix(img.RemoteURL, "https://") {
			return img.RemoteURL
		}
		if strings.HasPrefix(img.URL, "http://") || strings.HasPrefix(img.URL, "https://") {
			return img.URL
		}
	}
	return ""
}
