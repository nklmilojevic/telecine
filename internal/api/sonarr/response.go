package sonarr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
)

const maxJSONBodyBytes int64 = 16 << 20

// ErrorResource represents a standard Sonarr API error payload.
type ErrorResource struct {
	Message     string `json:"message"`
	Description string `json:"description,omitempty"`
}

// ValidationFailure mirrors Sonarr's FluentValidation 400 error element.
type ValidationFailure struct {
	PropertyName   string `json:"propertyName"`
	ErrorMessage   string `json:"errorMessage"`
	AttemptedValue any    `json:"attemptedValue,omitempty"`
	Severity       string `json:"severity"`
	IsWarning      bool   `json:"isWarning"`
}

// PagingParams holds parsed pagination and sorting parameters.
type PagingParams struct {
	Page          int
	PageSize      int
	SortKey       string
	SortDirection string
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"failed to encode response"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, status int, msg string, redactor *config.Redactor) {
	safeMsg := strings.TrimSpace(msg)
	if safeMsg == "" {
		safeMsg = http.StatusText(status)
	}
	if redactor != nil {
		safeMsg = redactor.RedactString(safeMsg)
	}
	writeJSON(w, status, ErrorResource{Message: safeMsg})
}

func writeValidationErrors(w http.ResponseWriter, status int, failures []ValidationFailure, redactor *config.Redactor) {
	out := make([]ValidationFailure, len(failures))
	for i, f := range failures {
		if f.Severity == "" {
			if f.IsWarning {
				f.Severity = "warning"
			} else {
				f.Severity = "error"
			}
		}
		if redactor != nil {
			f.ErrorMessage = redactor.RedactString(f.ErrorMessage)
			if s, ok := f.AttemptedValue.(string); ok {
				f.AttemptedValue = redactor.RedactString(s)
			}
		}
		out[i] = f
	}
	writeJSON(w, status, out)
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is empty")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if int64(len(body)) > maxJSONBodyBytes {
		return fmt.Errorf("request body exceeds %d bytes", maxJSONBodyBytes)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return errors.New("request body is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing tokens after JSON value")
	}
	return nil
}

func readJSONBodyBytes(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("request body is empty")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}
	if int64(len(body)) > maxJSONBodyBytes {
		return nil, fmt.Errorf("request body exceeds %d bytes", maxJSONBodyBytes)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("request body is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var anyVal any
	if err := dec.Decode(&anyVal); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens after JSON value")
	}
	return trimmed, nil
}

func parseIDParam(r *http.Request, name string) (int64, error) {
	raw := strings.TrimSpace(r.PathValue(name))
	if raw == "" {
		return 0, fmt.Errorf("missing path parameter %q", name)
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid %s %q", name, raw)
	}
	return id, nil
}

func parseBoolQuery(r *http.Request, key string, def bool) bool {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return def
	}
	return b
}

func parseInt64SliceQuery(r *http.Request, key string) []int64 {
	vals := r.URL.Query()[key]
	if len(vals) == 0 {
		return nil
	}
	var out []int64
	for _, raw := range vals {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if id, err := strconv.ParseInt(trimmed, 10, 64); err == nil && id > 0 {
				out = append(out, id)
			}
		}
	}
	return out
}

func parsePagingParams(r *http.Request) PagingParams {
	q := r.URL.Query()
	page := 1
	if raw := strings.TrimSpace(q.Get("page")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 {
			page = v
		}
	}
	pageSize := 20
	if raw := strings.TrimSpace(q.Get("pageSize")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 {
			pageSize = min(v, 1000)
		}
	}

	sortKey := strings.TrimSpace(q.Get("sortKey"))
	sortDir := normalizeSortDirection(q.Get("sortDirection"))

	return PagingParams{
		Page:          page,
		PageSize:      pageSize,
		SortKey:       sortKey,
		SortDirection: sortDir,
	}
}

func normalizeSortDirection(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "asc", "ascending":
		return "ascending"
	case "desc", "descending":
		return "descending"
	default:
		return "default"
	}
}

func paginateSlice[T any](items []T, p PagingParams) PagingResource[T] {
	page := max(1, p.Page)
	pageSize := max(1, p.PageSize)
	total := len(items)
	if total == 0 || page-1 > (total-1)/pageSize {
		return PagingResource[T]{
			Page:          page,
			PageSize:      pageSize,
			SortKey:       p.SortKey,
			SortDirection: p.SortDirection,
			TotalRecords:  total,
			Records:       []T{},
		}
	}
	start := (page - 1) * pageSize
	end := min(start+pageSize, total)
	recs := make([]T, end-start)
	copy(recs, items[start:end])
	return PagingResource[T]{
		Page:          page,
		PageSize:      pageSize,
		SortKey:       p.SortKey,
		SortDirection: p.SortDirection,
		TotalRecords:  total,
		Records:       recs,
	}
}

func formatTimeSpan(d time.Duration) string {
	if d <= 0 {
		return "00:00:00"
	}
	totalTicks := d.Nanoseconds() / 100
	const ticksPerSecond = 10_000_000
	const ticksPerMinute = 60 * ticksPerSecond
	const ticksPerHour = 60 * ticksPerMinute
	const ticksPerDay = 24 * ticksPerHour

	days := totalTicks / ticksPerDay
	rem := totalTicks % ticksPerDay
	hours := rem / ticksPerHour
	rem %= ticksPerHour
	mins := rem / ticksPerMinute
	rem %= ticksPerMinute
	secs := rem / ticksPerSecond
	fracTicks := rem % ticksPerSecond

	var sb strings.Builder
	if days > 0 {
		fmt.Fprintf(&sb, "%d.", days)
	}
	fmt.Fprintf(&sb, "%02d:%02d:%02d", hours, mins, secs)
	if fracTicks > 0 {
		fmt.Fprintf(&sb, ".%07d", fracTicks)
	}
	return sb.String()
}

func formatTimeUTC(t time.Time) string {
	if t.IsZero() {
		return time.Time{}.UTC().Format(time.RFC3339)
	}
	return t.UTC().Format(time.RFC3339)
}

func formatTimePtrUTC(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
