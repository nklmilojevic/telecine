package indexer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	socks5Version          = 0x05
	socks5AuthNone         = 0x00
	socks5AuthUserPass     = 0x02
	socks5AuthNoAcceptable = 0xFF
	socks5UserPassVersion  = 0x01
	socks5CmdConnect       = 0x01
	socks5AtypIPv4         = 0x01
	socks5AtypDomain       = 0x03
	socks5AtypIPv6         = 0x04

	maxFlareSolverrResponseSize = 16 << 20 // 16 MiB
)

// ResolveProxy selects the first proxy sharing at least one tag with indexerTags,
// or falls back to the first global proxy (with empty Tags). Returns nil if none match.
func ResolveProxy(indexerTags []int64, proxies []domain.IndexerProxyConfig) *domain.IndexerProxyConfig {
	if len(proxies) == 0 {
		return nil
	}
	if len(indexerTags) > 0 {
		tagSet := make(map[int64]struct{}, len(indexerTags))
		for _, t := range indexerTags {
			tagSet[t] = struct{}{}
		}
		for i := range proxies {
			if len(proxies[i].Tags) == 0 {
				continue
			}
			for _, pt := range proxies[i].Tags {
				if _, ok := tagSet[pt]; ok {
					cp := cloneProxyConfig(proxies[i])
					return &cp
				}
			}
		}
	}
	for i := range proxies {
		if len(proxies[i].Tags) == 0 {
			cp := cloneProxyConfig(proxies[i])
			return &cp
		}
	}
	return nil
}

func cloneProxyConfig(p domain.IndexerProxyConfig) domain.IndexerProxyConfig {
	cp := p
	if len(p.Tags) > 0 {
		cp.Tags = append([]int64(nil), p.Tags...)
	}
	return cp
}

// NewProxyHTTPClient constructs an *http.Client routed through proxy.
// If proxy is nil, a standard *http.Client with baseTimeout is returned.
func NewProxyHTTPClient(proxy *domain.IndexerProxyConfig, baseTimeout time.Duration) (*http.Client, error) {
	if baseTimeout <= 0 {
		baseTimeout = defaultIndexerTimeout
	}
	if proxy == nil {
		return &http.Client{Timeout: baseTimeout}, nil
	}
	if err := proxy.Validate(); err != nil {
		return nil, err
	}

	timeout := baseTimeout
	if proxy.RequestTimeout > 0 {
		timeout = time.Duration(proxy.RequestTimeout) * time.Second
	}
	redactor := config.NewRedactor(proxy.Password)

	switch proxy.Kind {
	case domain.IndexerProxyKindHTTP:
		proxyURL, err := buildProxyEndpointURL("http", proxy.Host, proxy.Port, proxy.Username, proxy.Password)
		if err != nil {
			return nil, fmt.Errorf("invalid http proxy URL: %s", redactor.RedactString(err.Error()))
		}
		transport := cloneDefaultTransport()
		transport.Proxy = http.ProxyURL(proxyURL)
		return &http.Client{
			Timeout:   timeout,
			Transport: transport,
		}, nil

	case domain.IndexerProxyKindSOCKS5:
		dialer := &socks5Dialer{
			proxyAddr: net.JoinHostPort(stripURLSchemeAndBrackets(proxy.Host), strconv.Itoa(proxy.Port)),
			username:  proxy.Username,
			password:  proxy.Password,
			timeout:   timeout,
			redact:    redactor.RedactString,
		}
		transport := cloneDefaultTransport()
		transport.Proxy = nil
		transport.DialContext = dialer.DialContext
		return &http.Client{
			Timeout:   timeout,
			Transport: transport,
		}, nil

	case domain.IndexerProxyKindFlareSolverr:
		endpointURL, err := buildProxyEndpointURL("http", proxy.Host, proxy.Port, "", "")
		if err != nil {
			return nil, fmt.Errorf("invalid flaresolverr URL: %s", redactor.RedactString(err.Error()))
		}
		endpointURL.Path = strings.TrimRight(endpointURL.Path, "/") + "/v1"
		rt := &flareSolverrRoundTripper{
			endpointURL: endpointURL.String(),
			timeout:     timeout,
			httpClient: &http.Client{
				Timeout: timeout + 5*time.Second,
			},
			redact:   redactor.RedactString,
			sessions: make(map[string]flareSolverrSession),
		}
		return &http.Client{
			Timeout:   timeout + 5*time.Second,
			Transport: rt,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported indexer proxy kind %q", proxy.Kind)
	}
}

func cloneDefaultTransport() *http.Transport {
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		return dt.Clone()
	}
	return &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func buildProxyEndpointURL(defaultScheme, rawHost string, port int, username, password string) (*url.URL, error) {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return nil, errors.New("proxy host is required")
	}

	scheme := defaultScheme
	var hostname string
	basePath := ""
	if strings.Contains(host, "://") {
		parsed, err := url.Parse(host)
		if err != nil {
			return nil, err
		}
		if parsed.Scheme != "" {
			scheme = parsed.Scheme
		}
		hostname = parsed.Hostname()
		basePath = parsed.Path
	} else {
		hostname = strings.Trim(host, "[]")
	}
	if hostname == "" {
		return nil, errors.New("proxy hostname is required")
	}

	u := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(hostname, strconv.Itoa(port)),
		Path:   basePath,
	}
	if username != "" || password != "" {
		u.User = url.UserPassword(username, password)
	}
	return u, nil
}

func stripURLSchemeAndBrackets(rawHost string) string {
	host := strings.TrimSpace(rawHost)
	if strings.Contains(host, "://") {
		if parsed, err := url.Parse(host); err == nil && parsed.Hostname() != "" {
			return parsed.Hostname()
		}
	}
	return strings.Trim(host, "[]")
}

// socks5Dialer implements a pure-Go RFC 1928 / RFC 1929 SOCKS5 client dialer.
type socks5Dialer struct {
	proxyAddr string
	username  string
	password  string
	timeout   time.Duration
	redact    func(string) string
}

func (d *socks5Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, fmt.Errorf("socks5: unsupported network %q", network)
	}

	targetHost, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("socks5: invalid target address %q: %v", addr, err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, fmt.Errorf("socks5: invalid target port %q", portStr)
	}

	dialTimeout := d.timeout
	if dialTimeout <= 0 {
		dialTimeout = defaultIndexerTimeout
	}
	baseDialer := &net.Dialer{Timeout: dialTimeout}
	conn, err := baseDialer.DialContext(ctx, "tcp", d.proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("socks5: dial proxy: %s", d.redact(err.Error()))
	}

	if err := d.handshake(ctx, conn, targetHost, uint16(portNum)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks5: %s", d.redact(err.Error()))
	}
	return conn, nil
}

func (d *socks5Dialer) handshake(ctx context.Context, conn net.Conn, targetHost string, targetPort uint16) error {
	deadline := time.Now().Add(d.timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("set deadline: %w", err)
	}

	// Cancel blocked I/O promptly if ctx is cancelled before deadline.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	// Greeting: offer No-Auth (0x00), plus Username/Password (0x02) when credentials are configured.
	var greeting []byte
	hasCreds := d.username != "" || d.password != ""
	if hasCreds {
		greeting = []byte{socks5Version, 2, socks5AuthNone, socks5AuthUserPass}
	} else {
		greeting = []byte{socks5Version, 1, socks5AuthNone}
	}
	if _, err := conn.Write(greeting); err != nil {
		return fmt.Errorf("write greeting: %w", err)
	}

	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		return fmt.Errorf("read auth method: %w", err)
	}
	if methodResp[0] != socks5Version {
		return fmt.Errorf("unexpected socks version %d", methodResp[0])
	}

	switch methodResp[1] {
	case socks5AuthNone:
		// No authentication required.
	case socks5AuthUserPass:
		if !hasCreds {
			return errors.New("proxy required username/password auth but none configured")
		}
		if len(d.username) > 255 || len(d.password) > 255 {
			return errors.New("username or password exceeds 255 bytes")
		}
		authReq := make([]byte, 0, 3+len(d.username)+len(d.password))
		authReq = append(authReq, socks5UserPassVersion, byte(len(d.username)))
		authReq = append(authReq, d.username...)
		authReq = append(authReq, byte(len(d.password)))
		authReq = append(authReq, d.password...)
		if _, err := conn.Write(authReq); err != nil {
			return fmt.Errorf("write auth request: %w", err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			return fmt.Errorf("read auth response: %w", err)
		}
		if authResp[0] != socks5UserPassVersion || authResp[1] != 0x00 {
			return fmt.Errorf("authentication rejected (status %d)", authResp[1])
		}
	case socks5AuthNoAcceptable:
		return errors.New("no acceptable authentication method")
	default:
		return fmt.Errorf("unsupported auth method 0x%02x", methodResp[1])
	}

	// CONNECT request.
	reqBuf := make([]byte, 0, 22+len(targetHost))
	reqBuf = append(reqBuf, socks5Version, socks5CmdConnect, 0x00)
	if ip := net.ParseIP(targetHost); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			reqBuf = append(reqBuf, socks5AtypIPv4)
			reqBuf = append(reqBuf, ip4...)
		} else {
			reqBuf = append(reqBuf, socks5AtypIPv6)
			reqBuf = append(reqBuf, ip.To16()...)
		}
	} else {
		if len(targetHost) == 0 || len(targetHost) > 255 {
			return fmt.Errorf("invalid target domain length %d", len(targetHost))
		}
		reqBuf = append(reqBuf, socks5AtypDomain, byte(len(targetHost)))
		reqBuf = append(reqBuf, targetHost...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], targetPort)
	reqBuf = append(reqBuf, portBytes[:]...)

	if _, err := conn.Write(reqBuf); err != nil {
		return fmt.Errorf("write connect request: %w", err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fmt.Errorf("read connect reply header: %w", err)
	}
	if hdr[0] != socks5Version {
		return fmt.Errorf("unexpected reply socks version %d", hdr[0])
	}
	if hdr[1] != 0x00 {
		return fmt.Errorf("connect failed: %s (code %d)", socks5ReplyDescription(hdr[1]), hdr[1])
	}

	// Consume bound address and port.
	var discardLen int
	switch hdr[3] {
	case socks5AtypIPv4:
		discardLen = 4 + 2
	case socks5AtypIPv6:
		discardLen = 16 + 2
	case socks5AtypDomain:
		var alen [1]byte
		if _, err := io.ReadFull(conn, alen[:]); err != nil {
			return fmt.Errorf("read bound domain length: %w", err)
		}
		discardLen = int(alen[0]) + 2
	default:
		return fmt.Errorf("unsupported bound address type 0x%02x", hdr[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(discardLen)); err != nil {
		return fmt.Errorf("read bound address: %w", err)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	return conn.SetDeadline(time.Time{})
}

func socks5ReplyDescription(code byte) string {
	switch code {
	case 0x01:
		return "general SOCKS server failure"
	case 0x02:
		return "connection not allowed by ruleset"
	case 0x03:
		return "network unreachable"
	case 0x04:
		return "host unreachable"
	case 0x05:
		return "connection refused"
	case 0x06:
		return "TTL expired"
	case 0x07:
		return "command not supported"
	case 0x08:
		return "address type not supported"
	default:
		return "unknown error"
	}
}

type flareSolverrCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain,omitempty"`
	Path     string  `json:"path,omitempty"`
	Expires  float64 `json:"expires,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
}

type flareSolverrRequest struct {
	Cmd        string               `json:"cmd"`
	URL        string               `json:"url"`
	MaxTimeout int                  `json:"maxTimeout"`
	Cookies    []flareSolverrCookie `json:"cookies,omitempty"`
}

type flareSolverrResponse struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Solution struct {
		URL       string               `json:"url"`
		Status    int                  `json:"status"`
		Headers   map[string]string    `json:"headers"`
		Response  string               `json:"response"`
		UserAgent string               `json:"userAgent"`
		Cookies   []flareSolverrCookie `json:"cookies"`
	} `json:"solution"`
}

type flareSolverrSession struct {
	userAgent string
	cookies   []flareSolverrCookie
}

type flareSolverrRoundTripper struct {
	endpointURL string
	timeout     time.Duration
	httpClient  *http.Client
	redact      func(string) string

	mu       sync.Mutex
	sessions map[string]flareSolverrSession
}

func (rt *flareSolverrRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("flaresolverr: request and URL are required")
	}
	if req.Method != "" && !strings.EqualFold(req.Method, http.MethodGet) {
		return nil, fmt.Errorf("flaresolverr: only GET requests are supported, got %s", req.Method)
	}

	hostKey := strings.ToLower(req.URL.Hostname())
	rt.mu.Lock()
	sess := rt.sessions[hostKey]
	rt.mu.Unlock()

	maxTimeoutMs := int(rt.timeout.Milliseconds())
	if maxTimeoutMs <= 0 {
		maxTimeoutMs = int(defaultIndexerTimeout.Milliseconds())
	}

	payload := flareSolverrRequest{
		Cmd:        "request.get",
		URL:        req.URL.String(),
		MaxTimeout: maxTimeoutMs,
	}
	if len(sess.cookies) > 0 {
		payload.Cookies = append([]flareSolverrCookie(nil), sess.cookies...)
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("flaresolverr: encode request: %s", rt.redact(err.Error()))
	}

	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	fsReq, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.endpointURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("flaresolverr: build request: %s", rt.redact(err.Error()))
	}
	fsReq.Header.Set("Content-Type", "application/json")
	if sess.userAgent != "" {
		fsReq.Header.Set("User-Agent", sess.userAgent)
	} else if ua := req.Header.Get("User-Agent"); ua != "" {
		fsReq.Header.Set("User-Agent", ua)
	}

	fsResp, err := rt.httpClient.Do(fsReq)
	if err != nil {
		return nil, fmt.Errorf("flaresolverr: request failed: %s", rt.redact(err.Error()))
	}
	defer func() {
		_ = fsResp.Body.Close()
	}()

	rawBody, err := readBoundedBody(fsResp.Body, maxFlareSolverrResponseSize)
	if err != nil {
		return nil, fmt.Errorf("flaresolverr: read response: %s", rt.redact(err.Error()))
	}

	var decoded flareSolverrResponse
	if err := json.Unmarshal(rawBody, &decoded); err != nil {
		return nil, fmt.Errorf("flaresolverr: decode response (http %d): %s", fsResp.StatusCode, rt.redact(err.Error()))
	}

	if !strings.EqualFold(decoded.Status, "ok") {
		msg := strings.TrimSpace(decoded.Message)
		if msg == "" {
			msg = fmt.Sprintf("status %q (http %d)", decoded.Status, fsResp.StatusCode)
		}
		return nil, fmt.Errorf("flaresolverr: solver error: %s", rt.redact(msg))
	}

	if len(decoded.Solution.Cookies) > 0 || decoded.Solution.UserAgent != "" {
		rt.mu.Lock()
		updated := rt.sessions[hostKey]
		if len(decoded.Solution.Cookies) > 0 {
			updated.cookies = append([]flareSolverrCookie(nil), decoded.Solution.Cookies...)
		}
		if decoded.Solution.UserAgent != "" {
			updated.userAgent = decoded.Solution.UserAgent
		}
		rt.sessions[hostKey] = updated
		rt.mu.Unlock()
	}

	statusCode := decoded.Solution.Status
	if statusCode == 0 {
		statusCode = http.StatusOK
	}

	hdr := make(http.Header)
	for k, v := range decoded.Solution.Headers {
		hdr.Set(k, v)
	}
	for _, c := range decoded.Solution.Cookies {
		if c.Name != "" {
			cookie := &http.Cookie{
				Name:     c.Name,
				Value:    c.Value,
				Domain:   c.Domain,
				Path:     c.Path,
				HttpOnly: c.HTTPOnly,
				Secure:   c.Secure,
			}
			hdr.Add("Set-Cookie", cookie.String())
		}
	}
	if decoded.Solution.UserAgent != "" {
		hdr.Set("X-FlareSolverr-User-Agent", decoded.Solution.UserAgent)
	}

	respBytes := []byte(decoded.Solution.Response)
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		StatusCode:    statusCode,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        hdr,
		Body:          io.NopCloser(bytes.NewReader(respBytes)),
		ContentLength: int64(len(respBytes)),
		Request:       req,
	}, nil
}
