package config

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

const redactedValue = "[REDACTED]"

var (
	bearerPattern     = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9\-._~+/]+=*`)
	queryParamPattern = regexp.MustCompile(`(?i)([?&](?:api_?key|token|access_token|password|secret|x-api-key)=)([^&\s#]+)`)
)

// Redactor scrubs configured secrets, bearer tokens, and sensitive URL query parameters.
type Redactor struct {
	mu      sync.RWMutex
	secrets []string
}

// NewRedactor constructs a Redactor for the supplied secret values.
func NewRedactor(secrets ...string) *Redactor {
	r := &Redactor{}
	r.AddSecrets(secrets...)
	return r
}

// Clone returns an independent redactor with the same configured secrets.
// A nil receiver returns an empty redactor.
func (r *Redactor) Clone() *Redactor {
	if r == nil {
		return NewRedactor()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return &Redactor{secrets: slices.Clone(r.secrets)}
}

// AddSecrets registers additional secrets to be scrubbed by future redactions.
func (r *Redactor) AddSecrets(secrets ...string) {
	if r == nil || len(secrets) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	seen := make(map[string]struct{}, len(r.secrets)+len(secrets))
	cleaned := make([]string, 0, len(r.secrets)+len(secrets))
	for _, s := range r.secrets {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		cleaned = append(cleaned, s)
	}
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		cleaned = append(cleaned, s)
	}
	sort.Slice(cleaned, func(i, j int) bool {
		if len(cleaned[i]) != len(cleaned[j]) {
			return len(cleaned[i]) > len(cleaned[j])
		}
		return cleaned[i] < cleaned[j]
	})
	r.secrets = cleaned
}

// RedactString replaces secrets, Bearer tokens, and sensitive query parameters in s.
func (r *Redactor) RedactString(s string) string {
	return queryParamPattern.ReplaceAllString(r.RedactStringWithoutQueryParams(s), "${1}"+redactedValue)
}

// RedactStringWithoutQueryParams scrubs registered secrets and bearer tokens without interpreting URL query syntax.
func (r *Redactor) RedactStringWithoutQueryParams(s string) string {
	if s == "" {
		return ""
	}
	out := s
	if r != nil {
		r.mu.RLock()
		secrets := r.secrets
		r.mu.RUnlock()
		for _, secret := range secrets {
			out = strings.ReplaceAll(out, secret, redactedValue)
		}
	}
	return bearerPattern.ReplaceAllString(out, "Bearer "+redactedValue)
}

// RedactError returns an error whose message has been scrubbed by RedactString.
func (r *Redactor) RedactError(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(r.RedactString(err.Error()))
}

// RedactingHandler wraps a slog.Handler and redacts sensitive attribute keys, secrets, URLs, and error strings.
type RedactingHandler struct {
	next     slog.Handler
	redactor *Redactor
}

// NewRedactingHandler wraps next with secret redaction.
func NewRedactingHandler(next slog.Handler, redactor *Redactor) *RedactingHandler {
	if redactor == nil {
		redactor = NewRedactor()
	}
	return &RedactingHandler{
		next:     next,
		redactor: redactor,
	}
}

func (h *RedactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *RedactingHandler) Handle(ctx context.Context, rec slog.Record) error {
	clean := slog.NewRecord(rec.Time, rec.Level, h.redactor.RedactString(rec.Message), rec.PC)
	attrs := make([]slog.Attr, 0, rec.NumAttrs())
	rec.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, h.redactAttr(a))
		return true
	})
	clean.AddAttrs(attrs...)
	return h.next.Handle(ctx, clean)
}

func (h *RedactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	redacted := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		redacted[i] = h.redactAttr(a)
	}
	return &RedactingHandler{
		next:     h.next.WithAttrs(redacted),
		redactor: h.redactor,
	}
}

func (h *RedactingHandler) WithGroup(name string) slog.Handler {
	return &RedactingHandler{
		next:     h.next.WithGroup(name),
		redactor: h.redactor,
	}
}

func (h *RedactingHandler) redactAttr(a slog.Attr) slog.Attr {
	if IsSensitiveKey(a.Key) {
		return slog.String(a.Key, redactedValue)
	}
	return slog.Attr{
		Key:   a.Key,
		Value: h.redactValue(a.Value),
	}
}

func (h *RedactingHandler) redactValue(v slog.Value) slog.Value {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.StringValue(h.redactor.RedactString(v.String()))
	case slog.KindGroup:
		group := v.Group()
		out := make([]slog.Attr, len(group))
		for i, ga := range group {
			out[i] = h.redactAttr(ga)
		}
		return slog.GroupValue(out...)
	case slog.KindAny:
		switch val := v.Any().(type) {
		case error:
			return slog.StringValue(h.redactor.RedactString(val.Error()))
		case []byte:
			return slog.StringValue(h.redactor.RedactString(string(val)))
		case *url.URL:
			if val == nil {
				return slog.AnyValue(nil)
			}
			return slog.StringValue(h.redactor.RedactString(val.Redacted()))
		case fmt.Stringer:
			if rv := reflect.ValueOf(val); rv.Kind() == reflect.Pointer && rv.IsNil() {
				return v
			}
			return slog.StringValue(h.redactor.RedactString(val.String()))
		}
	}
	return v
}

// IsSensitiveKey reports whether key names a credential-bearing field or query parameter.
func IsSensitiveKey(key string) bool {
	norm := strings.ToLower(strings.TrimSpace(key))
	norm = strings.ReplaceAll(norm, "-", "")
	norm = strings.ReplaceAll(norm, "_", "")
	switch norm {
	case "apikey", "password", "passwd", "token", "secret", "authorization", "xapikey", "authtoken", "accesstoken", "tmdbapikey":
		return true
	}
	return strings.HasSuffix(norm, "apikey") ||
		strings.HasSuffix(norm, "password") ||
		strings.HasSuffix(norm, "token") ||
		strings.HasSuffix(norm, "secret")
}
