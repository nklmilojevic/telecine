package migrationcred

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type httpOrigin struct{ scheme, authority string }

func requestOrigin(u *url.URL) httpOrigin {
	if u == nil || u.Opaque != "" {
		return httpOrigin{}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "http" || scheme == "https" {
		if authority := CanonicalURLHost(scheme, u.Host); authority != "" {
			return httpOrigin{scheme, authority}
		}
	}
	return httpOrigin{}
}

const maxRedirects = 10

// SameOriginClient keeps the caller's transport and redirect hook, without
// allowing the hook to override the migration credential's origin boundary.
func SameOriginClient(base *http.Client, origin *url.URL) *http.Client {
	c := &http.Client{Timeout: 30 * time.Second}
	if base != nil {
		*c = *base
	}
	expected := requestOrigin(origin)
	allowed := func(req *http.Request) bool {
		return expected != (httpOrigin{}) && requestOrigin(req.URL) == expected &&
			(req.Host == "" || CanonicalURLHost(expected.scheme, req.Host) == expected.authority)
	}
	prior := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return &requestError{message: fmt.Sprintf("stopped after %d redirects", maxRedirects)}
		}
		if !allowed(req) {
			return &requestError{message: "refusing cross-origin redirect"}
		}
		if prior != nil {
			if err := prior(req, via); err != nil {
				if err == http.ErrUseLastResponse {
					return err
				}
				return &requestError{message: "redirect rejected by HTTP client policy", cause: err}
			}
			if !allowed(req) {
				return &requestError{message: "refusing cross-origin redirect"}
			}
		}
		return nil
	}
	return c
}

// SafeRequestError drops the URL and underlying text that net/http attaches to
// failures, including rejected or malformed redirect locations. Preserve matching
// via errors.Is without exposing the cause through errors.Unwrap.
func SafeRequestError(err error) error {
	if u, ok := err.(*url.Error); ok {
		if safe, ok := u.Err.(*requestError); ok {
			return safe
		}
	}
	return &requestError{message: "HTTP request failed", cause: err}
}

type requestError struct {
	message string
	cause   error
}

func (e *requestError) Error() string        { return e.message }
func (e *requestError) Is(target error) bool { return errors.Is(e.cause, target) }
