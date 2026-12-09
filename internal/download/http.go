package download

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
)

const (
	defaultHTTPTimeout  = 30 * time.Second
	defaultUserAgent    = "telecine/1.0"
	maxResponseBodySize = 16 << 20 // 16 MiB
	redactedPlaceholder = "[REDACTED]"
)

var (
	basicAuthPattern  = regexp.MustCompile(`(?i)\bbasic\s+[A-Za-z0-9+/=]+`)
	sidCookiePattern  = regexp.MustCompile(`(?i)\b(SID=)([^;\s,"']+)`)
	authHeaderPattern = regexp.MustCompile(`(?i)\b(Authorization|Cookie|Set-Cookie|X-Api-Key)\s*[:=]\s*([^\r\n;]+)`)
)

type secretScrubber struct {
	base *config.Redactor
	own  *config.Redactor
}

func newSecretScrubber(base *config.Redactor, secrets ...string) *secretScrubber {
	return &secretScrubber{
		base: base,
		own:  config.NewRedactor(secrets...),
	}
}

func (s *secretScrubber) redactString(text string) string {
	if text == "" {
		return ""
	}
	out := text
	if s != nil {
		if s.own != nil {
			out = s.own.RedactString(out)
		}
		if s.base != nil {
			out = s.base.RedactString(out)
		}
	}
	out = basicAuthPattern.ReplaceAllString(out, "Basic "+redactedPlaceholder)
	out = sidCookiePattern.ReplaceAllString(out, "${1}"+redactedPlaceholder)
	out = authHeaderPattern.ReplaceAllString(out, "${1}: "+redactedPlaceholder)
	return out
}

func (s *secretScrubber) wrap(sentinel error, format string, args ...any) error {
	msg := s.redactString(fmt.Sprintf(format, args...))
	if sentinel != nil {
		return fmt.Errorf("%w: %s", sentinel, msg)
	}
	return errors.New(msg)
}

func (s *secretScrubber) wrapErr(sentinel error, prefix string, err error) error {
	if err == nil {
		return nil
	}
	return s.wrap(sentinel, "%s: %s", prefix, err.Error())
}

func resolveHTTPClient(opts clientOptions) *http.Client {
	if opts.httpClient != nil {
		return opts.httpClient
	}
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &http.Client{Timeout: timeout}
}

func buildBaseURL(host string, port int, useSSL bool, urlBase string) (*url.URL, error) {
	trimmedHost := strings.TrimSpace(host)
	if trimmedHost == "" {
		return nil, fmt.Errorf("%w: host must not be empty", ErrInvalidConfig)
	}
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("%w: invalid port %d", ErrInvalidConfig, port)
	}

	scheme := "http"
	if useSSL {
		scheme = "https"
	}

	parsedHost := trimmedHost
	parsedPath := ""
	if strings.Contains(trimmedHost, "://") {
		u, err := url.Parse(trimmedHost)
		if err != nil || u.Hostname() == "" {
			return nil, fmt.Errorf("%w: invalid host URL", ErrInvalidConfig)
		}
		if !useSSL && u.Scheme != "" {
			scheme = u.Scheme
		}
		parsedHost = u.Hostname()
		if port == 0 && u.Port() != "" {
			p, convErr := strconv.Atoi(u.Port())
			if convErr != nil || p < 0 || p > 65535 {
				return nil, fmt.Errorf("%w: invalid port in host", ErrInvalidConfig)
			}
			port = p
		}
		parsedPath = u.Path
	} else {
		parsedHost = strings.TrimRight(parsedHost, "/")
		if h, p, err := net.SplitHostPort(parsedHost); err == nil {
			parsedHost = h
			if port == 0 && p != "" {
				parsedPort, convErr := strconv.Atoi(p)
				if convErr != nil || parsedPort < 0 || parsedPort > 65535 {
					return nil, fmt.Errorf("%w: invalid port in host", ErrInvalidConfig)
				}
				port = parsedPort
			}
		}
	}

	hostPort := parsedHost
	if port > 0 {
		hostPort = net.JoinHostPort(parsedHost, strconv.Itoa(port))
	} else if strings.Contains(parsedHost, ":") && !strings.HasPrefix(parsedHost, "[") {
		hostPort = "[" + parsedHost + "]"
	}

	basePath := normalizeURLBase(urlBase)
	if basePath == "" && parsedPath != "" {
		basePath = normalizeURLBase(parsedPath)
	}

	return &url.URL{
		Scheme: scheme,
		Host:   hostPort,
		Path:   basePath,
	}, nil
}

func normalizeURLBase(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return ""
	}
	return "/" + trimmed
}

func joinURLPath(base *url.URL, elem ...string) string {
	u := *base
	parts := make([]string, 0, len(elem)+1)
	if trimmed := strings.Trim(base.Path, "/"); trimmed != "" {
		parts = append(parts, trimmed)
	}
	for _, e := range elem {
		if trimmed := strings.Trim(e, "/"); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if len(parts) == 0 {
		u.Path = "/"
	} else {
		u.Path = "/" + strings.Join(parts, "/")
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func readResponseBody(resp *http.Response) ([]byte, error) {
	limited := io.LimitReader(resp.Body, maxResponseBodySize+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBodySize {
		return nil, fmt.Errorf("response body exceeded %d bytes", maxResponseBodySize)
	}
	return data, nil
}

func doHTTP(ctx context.Context, client *http.Client, req *http.Request, scrubber *secretScrubber) (int, http.Header, []byte, error) {
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return 0, nil, nil, scrubber.wrapErr(ErrRequestFailed, "http request", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := readResponseBody(resp)
	if err != nil {
		return resp.StatusCode, resp.Header, nil, scrubber.wrapErr(ErrRequestFailed, "read response", err)
	}
	return resp.StatusCode, resp.Header, body, nil
}

func buildMultipartFile(fieldName, filename string, data []byte, fields map[string]string) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return nil, "", err
		}
	}
	part, err := mw.CreateFormFile(fieldName, filename)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(data); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

func appendUniqueString(dst []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" {
		return dst
	}
	for _, existing := range dst {
		if existing == val {
			return dst
		}
	}
	return append(dst, val)
}

func extractMagnetInfoHash(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "magnet") {
		return ""
	}
	for _, xt := range u.Query()["xt"] {
		lower := strings.ToLower(strings.TrimSpace(xt))
		const prefix = "urn:btih:"
		if !strings.HasPrefix(lower, prefix) {
			continue
		}
		hash := strings.TrimSpace(xt[len(prefix):])
		if len(hash) == 40 && isHexString(hash) {
			return strings.ToUpper(hash)
		}
		if len(hash) == 32 {
			decoded, decErr := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(hash))
			if decErr == nil && len(decoded) == 20 {
				return strings.ToUpper(hex.EncodeToString(decoded))
			}
		}
	}
	return ""
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return len(s) > 0
}

// extractTorrentInfoHash computes the uppercase hex SHA-1 of the bencoded "info" dictionary.
func extractTorrentInfoHash(data []byte) (string, bool) {
	if len(data) < 2 || data[0] != 'd' {
		return "", false
	}
	pos := 1
	for pos < len(data) {
		if data[pos] == 'e' {
			return "", false
		}
		key, next, ok := readBencodeBytes(data, pos)
		if !ok {
			return "", false
		}
		valStart := next
		valEnd, ok := skipBencodeValue(data, valStart)
		if !ok {
			return "", false
		}
		if string(key) == "info" {
			sum := sha1.Sum(data[valStart:valEnd])
			return strings.ToUpper(hex.EncodeToString(sum[:])), true
		}
		pos = valEnd
	}
	return "", false
}

func readBencodeBytes(data []byte, pos int) ([]byte, int, bool) {
	colon := bytes.IndexByte(data[pos:], ':')
	if colon <= 0 {
		return nil, 0, false
	}
	n, err := strconv.Atoi(string(data[pos : pos+colon]))
	if err != nil || n < 0 {
		return nil, 0, false
	}
	start := pos + colon + 1
	if start+n > len(data) {
		return nil, 0, false
	}
	return data[start : start+n], start + n, true
}

func skipBencodeValue(data []byte, pos int) (int, bool) {
	if pos >= len(data) {
		return 0, false
	}
	switch data[pos] {
	case 'i':
		end := bytes.IndexByte(data[pos+1:], 'e')
		if end <= 0 {
			return 0, false
		}
		return pos + 1 + end + 1, true
	case 'l':
		p := pos + 1
		for p < len(data) && data[p] != 'e' {
			next, ok := skipBencodeValue(data, p)
			if !ok {
				return 0, false
			}
			p = next
		}
		if p >= len(data) || data[p] != 'e' {
			return 0, false
		}
		return p + 1, true
	case 'd':
		p := pos + 1
		for p < len(data) && data[p] != 'e' {
			_, kEnd, ok := readBencodeBytes(data, p)
			if !ok {
				return 0, false
			}
			vEnd, ok := skipBencodeValue(data, kEnd)
			if !ok {
				return 0, false
			}
			p = vEnd
		}
		if p >= len(data) || data[p] != 'e' {
			return 0, false
		}
		return p + 1, true
	default:
		if data[pos] >= '0' && data[pos] <= '9' {
			_, next, ok := readBencodeBytes(data, pos)
			return next, ok
		}
		return 0, false
	}
}

func parseDurationHHMMSS(raw string) *time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ":")
	if len(parts) != 3 {
		return nil
	}
	hours, errH := strconv.Atoi(parts[0])
	mins, errM := strconv.Atoi(parts[1])
	secs, errS := strconv.Atoi(parts[2])
	if errH != nil || errM != nil || errS != nil || hours < 0 || mins < 0 || secs < 0 {
		return nil
	}
	d := time.Duration(hours)*time.Hour + time.Duration(mins)*time.Minute + time.Duration(secs)*time.Second
	return &d
}
