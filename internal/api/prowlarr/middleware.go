package prowlarr

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
)

func (s *Server) buildHandler() http.Handler {
	var h http.Handler = s.mux
	h = s.authMiddleware(h)
	h = s.loggingMiddleware(h)
	h = s.recoveryMiddleware(h)
	h = s.securityHeadersMiddleware(h)
	h = s.urlBaseMiddleware(h)
	return h
}

func (s *Server) urlBaseMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.urlBase != "" {
			if r.URL.Path == s.urlBase {
				r2 := r.Clone(r.Context())
				r2.URL.Path = "/"
				next.ServeHTTP(w, r2)
				return
			}
			if strings.HasPrefix(r.URL.Path, s.urlBase+"/") {
				r2 := r.Clone(r.Context())
				r2.URL.Path = strings.TrimPrefix(r.URL.Path, s.urlBase)
				if r2.URL.Path == "" {
					r2.URL.Path = "/"
				}
				next.ServeHTTP(w, r2)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("X-Application-Version", s.version)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http handler panic recovered",
					"panic", s.redactor.RedactString(fmt.Sprint(rec)),
					"path", r.URL.Path,
					"stack", s.redactor.RedactString(string(debug.Stack())),
				)
				if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					return
				}
				writeError(w, http.StatusInternalServerError, "Internal server error", s.redactor)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicEndpoint(r) {
			next.ServeHTTP(w, r)
			return
		}

		if s.sessionValidator != nil && s.sessionValidator(r) {
			next.ServeHTTP(w, r)
			return
		}

		if !config.VerifyAPIKey(extractAPIKey(r), s.currentAPIKey()) {
			writeError(w, http.StatusUnauthorized, "Unauthorized", s.redactor)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isPublicEndpoint(r *http.Request) bool {
	if r.URL.Path == "/ping" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return true
	}
	return false
}

func extractAPIKey(r *http.Request) string {
	if key := strings.TrimSpace(r.Header.Get("X-Api-Key")); key != "" {
		return key
	}
	if key := strings.TrimSpace(r.URL.Query().Get("apikey")); key != "" {
		return key
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

type statusResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)

		duration := time.Since(start)
		query := sanitizeQueryForLog(r.URL.RawQuery, s.redactor)
		s.logger.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"query", query,
			"status", sw.status,
			"duration_ms", duration.Milliseconds(),
		)
	})
}

func sanitizeQueryForLog(rawQuery string, redactor *config.Redactor) string {
	const maxLogQueryBytes = 4096
	if len(rawQuery) > maxLogQueryBytes {
		return "[OMITTED: query too long]"
	}
	if rawQuery == "" {
		return ""
	}
	if _, err := url.ParseQuery(rawQuery); err != nil {
		return "[REDACTED]"
	}

	origPairs := strings.Split(rawQuery, "&")
	var redactedPairs []string
	rawChanged := false
	if redactor != nil {
		// Detect redactions crossing query delimiters before applying parameter masking.
		if redactedRaw := redactor.RedactStringWithoutQueryParams(rawQuery); redactedRaw != rawQuery {
			rawChanged = true
			redactedPairs = strings.Split(redactedRaw, "&")
			if len(redactedPairs) != len(origPairs) {
				return "[REDACTED]"
			}
		}
	}

	type cleanParam struct {
		val       string
		sensitive bool
	}
	byKey := make(map[string][]cleanParam, len(origPairs))
	for i, seg := range origPairs {
		if seg == "" {
			if rawChanged && redactedPairs[i] != "" {
				return "[REDACTED]"
			}
			continue
		}
		origRawK, origRawV, origHasEq := strings.Cut(seg, "=")
		origK, err := url.QueryUnescape(origRawK)
		if err != nil {
			return "[REDACTED]"
		}
		origV, err := url.QueryUnescape(origRawV)
		if err != nil {
			return "[REDACTED]"
		}

		valK := origK
		valV := origV
		if rawChanged {
			redRawK, redRawV, redHasEq := strings.Cut(redactedPairs[i], "=")
			if redHasEq != origHasEq || redRawK != redactor.RedactStringWithoutQueryParams(origRawK) ||
				redRawV != redactor.RedactStringWithoutQueryParams(origRawV) {
				return "[REDACTED]"
			}
			rk, kerr := url.QueryUnescape(redRawK)
			if kerr != nil {
				return "[REDACTED]"
			}
			rv, verr := url.QueryUnescape(redRawV)
			if verr != nil {
				return "[REDACTED]"
			}
			valK = rk
			valV = rv
		}

		sensitive := config.IsSensitiveKey(origK) || config.IsSensitiveKey(valK)
		cleanKey := valK
		if redactor != nil {
			cleanKey = redactor.RedactString(cleanKey)
		}
		cleanVal := "[REDACTED]"
		if !sensitive {
			cleanVal = valV
			if redactor != nil {
				cleanVal = redactor.RedactString(cleanVal)
			}
		}
		byKey[cleanKey] = append(byKey[cleanKey], cleanParam{
			val:       cleanVal,
			sensitive: sensitive,
		})
	}

	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		escapedKey := url.QueryEscape(k)
		for _, p := range byKey[k] {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(escapedKey)
			b.WriteByte('=')
			if p.sensitive {
				b.WriteString("[REDACTED]")
			} else {
				b.WriteString(url.QueryEscape(p.val))
			}
		}
	}
	out := b.String()
	if redactor != nil {
		out = redactor.RedactString(out)
	}
	return out
}
