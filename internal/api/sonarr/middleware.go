package sonarr

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
)

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wroteHeader {
		sr.status = code
		sr.wroteHeader = true
		sr.ResponseWriter.WriteHeader(code)
	}
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	if !sr.wroteHeader {
		sr.status = http.StatusOK
		sr.wroteHeader = true
	}
	return sr.ResponseWriter.Write(p)
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func (s *Server) buildHandler() http.Handler {
	var h http.Handler = s.mux
	h = s.authMiddleware(h)
	h = s.loggingMiddleware(h)
	h = s.recoveryMiddleware(h)
	h = s.pathNormalizationMiddleware(h)
	return h
}

func (s *Server) pathNormalizationMiddleware(next http.Handler) http.Handler {
	urlBase := strings.TrimSpace(s.urlBase)
	if urlBase != "" && !strings.HasPrefix(urlBase, "/") {
		urlBase = "/" + urlBase
	}
	urlBase = strings.TrimRight(urlBase, "/")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clone := r.Clone(r.Context())
		p := clone.URL.Path
		if urlBase != "" {
			if p == urlBase {
				p = "/"
			} else if strings.HasPrefix(p, urlBase+"/") {
				p = strings.TrimPrefix(p, urlBase)
			}
		}
		if len(p) > 1 && strings.HasSuffix(p, "/") {
			p = strings.TrimRight(p, "/")
			if p == "" {
				p = "/"
			}
		}
		clone.URL.Path = p
		clone.URL.RawPath = ""
		w.Header().Set("X-Application-Version", s.version)
		next.ServeHTTP(w, clone)
	})
}

func (s *Server) recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sr, ok := w.(*statusRecorder)
		if !ok {
			sr = &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		}
		defer func() {
			if rec := recover(); rec != nil {
				stack := s.redactor.RedactString(string(debug.Stack()))
				s.logger.Error("http handler panic recovered",
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.Any("panic", s.redactor.RedactString(toString(rec))),
					slog.String("stack", stack),
				)
				if !sr.wroteHeader {
					writeError(sr, http.StatusInternalServerError, "Internal Server Error", s.redactor)
				}
			}
		}()
		next.ServeHTTP(sr, r)
	})
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sr, r)

		redactedQuery := ""
		if r.URL.RawQuery != "" {
			redactedQuery = strings.TrimPrefix(s.redactor.RedactString("?"+r.URL.RawQuery), "?")
		}
		status := sr.status
		if status >= http.StatusInternalServerError && r.Context().Err() != nil {
			status = 499
		}
		s.logger.Info("http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.String("query", redactedQuery),
			slog.Int("status", status),
			slog.Duration("duration", time.Since(start)),
		)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicRequest(r, s.uiHandler != nil) {
			next.ServeHTTP(w, r)
			return
		}
		provided := extractAPIKey(r)
		if config.VerifyAPIKey(provided, s.currentAPIKey()) || (s.sessionValidator != nil && s.sessionValidator(r)) {
			next.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusUnauthorized, "Unauthorized", s.redactor)
	})
}

func isPublicRequest(r *http.Request, hasUI bool) bool {
	p := r.URL.Path
	if p == "/ping" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return true
	}
	if p == "/api" && r.Method == http.MethodGet {
		return true
	}
	if hasUI && !strings.HasPrefix(p, "/api/") {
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
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		const bearerPrefix = "bearer "
		if len(auth) > len(bearerPrefix) && strings.EqualFold(auth[:len(bearerPrefix)], bearerPrefix) {
			return strings.TrimSpace(auth[len(bearerPrefix):])
		}
	}
	return ""
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case error:
		return x.Error()
	default:
		return "panic"
	}
}
