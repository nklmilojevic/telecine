package notify

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

const defaultMaxConcurrency = 4

// NotifierError records a failure from a single notifier during dispatch.
type NotifierError struct {
	NotifierID   int64
	NotifierName string
	Kind         domain.NotificationKind
	Err          error
}

func (e NotifierError) Error() string {
	if e.NotifierName != "" {
		return fmt.Sprintf("notifier %q (%s): %v", e.NotifierName, e.Kind, e.Err)
	}
	return fmt.Sprintf("notifier #%d (%s): %v", e.NotifierID, e.Kind, e.Err)
}

func (e NotifierError) Unwrap() error {
	return e.Err
}

// DispatchError aggregates one or more per-notifier failures from a single dispatch call.
type DispatchError struct {
	Errors []NotifierError
}

func (e *DispatchError) Error() string {
	if len(e.Errors) == 0 {
		return ""
	}
	parts := make([]string, len(e.Errors))
	for i, ne := range e.Errors {
		parts[i] = ne.Error()
	}
	return fmt.Sprintf("%d notification(s) failed: %s", len(e.Errors), strings.Join(parts, "; "))
}

// Unwrap allows errors.Is and errors.As to inspect all underlying failures.
func (e *DispatchError) Unwrap() []error {
	errs := make([]error, len(e.Errors))
	for i := range e.Errors {
		errs[i] = e.Errors[i]
	}
	return errs
}

// DispatcherOption configures a Dispatcher.
type DispatcherOption func(*Dispatcher)

// WithMaxConcurrency sets the maximum number of concurrent notifier calls.
func WithMaxConcurrency(n int) DispatcherOption {
	return func(d *Dispatcher) {
		if n > 0 {
			d.maxConcurrency = n
		}
	}
}

// WithDispatcherRedactor sets a fallback secret redactor on the Dispatcher.
func WithDispatcherRedactor(r *config.Redactor) DispatcherOption {
	return func(d *Dispatcher) {
		d.redactor = r
	}
}

// Dispatcher routes lifecycle events to enabled, matching notifiers concurrently.
type Dispatcher struct {
	notifiers      []Notifier
	maxConcurrency int
	redactor       *config.Redactor
}

// NewDispatcher creates a Dispatcher for the given notifiers.
func NewDispatcher(notifiers []Notifier, opts ...DispatcherOption) *Dispatcher {
	copied := make([]Notifier, 0, len(notifiers))
	for _, n := range notifiers {
		if n != nil {
			copied = append(copied, n)
		}
	}
	d := &Dispatcher{
		notifiers:      copied,
		maxConcurrency: defaultMaxConcurrency,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

// Dispatch evaluates enabled, trigger, and tag filters and invokes all matching notifiers
// with bounded concurrency. Errors from individual notifiers are collected without halting others.
func (d *Dispatcher) Dispatch(ctx context.Context, event Event) error {
	var eligible []Notifier
	for _, n := range d.notifiers {
		if ShouldNotify(n.Config(), event) {
			eligible = append(eligible, n)
		}
	}
	if len(eligible) == 0 {
		return nil
	}

	limit := d.maxConcurrency
	if limit <= 0 {
		limit = defaultMaxConcurrency
	}
	if limit > len(eligible) {
		limit = len(eligible)
	}

	sem := make(chan struct{}, limit)
	errs := make([]error, len(eligible))
	var wg sync.WaitGroup

	for i, n := range eligible {
		wg.Add(1)
		go func(idx int, notifier Notifier) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}
			defer func() { <-sem }()

			errs[idx] = notifier.Notify(ctx, event)
		}(i, n)
	}
	wg.Wait()

	var failures []NotifierError
	for i, err := range errs {
		if err == nil {
			continue
		}
		cfg := eligible[i].Config()
		if d.redactor != nil {
			err = d.redactor.RedactError(err)
		}
		failures = append(failures, NotifierError{
			NotifierID:   cfg.ID,
			NotifierName: cfg.Name,
			Kind:         cfg.Kind,
			Err:          err,
		})
	}
	if len(failures) == 0 {
		return nil
	}
	return &DispatchError{Errors: failures}
}

// ShouldNotify reports whether a configured notifier should receive event based on
// its Enabled flag, MediaScope, NotificationTriggers, and Tags.
func ShouldNotify(cfg domain.NotificationConfig, event Event) bool {
	if !cfg.Enabled {
		return false
	}
	if !matchesMediaScope(cfg.MediaScope, event) {
		return false
	}
	if !matchesTrigger(cfg.Triggers, event) {
		return false
	}
	return matchesTags(cfg.Tags, event)
}

func matchesMediaScope(scope domain.MediaType, event Event) bool {
	if scope == "" {
		return true
	}
	switch event.Type {
	case EventTest, EventHealthIssue, EventHealthRestored, EventApplicationUpdate:
		return true
	}
	switch scope {
	case domain.MediaTypeMovie:
		return event.Series == nil && !event.isSeriesEvent()
	case domain.MediaTypeSeries:
		return event.Movie == nil && !event.isMovieEvent()
	default:
		return false
	}
}

func matchesTrigger(t domain.NotificationTriggers, event Event) bool {
	switch event.Type {
	case EventGrab:
		return t.OnGrab
	case EventDownload:
		if event.IsUpgrade {
			return t.OnUpgrade
		}
		return t.OnDownload
	case EventUpgrade:
		return t.OnUpgrade
	case EventRename:
		return t.OnRename
	case EventMovieAdded, EventSeriesAdd:
		return t.OnMovieAdded
	case EventMovieDelete, EventSeriesDelete:
		return t.OnMovieDelete
	case EventMovieFileDelete, EventEpisodeFileDelete:
		if event.IsUpgrade {
			return t.OnMovieFileDeleteForUpgrade
		}
		return t.OnMovieFileDelete
	case EventEpisodeFileDeleteForUpgrade:
		return t.OnMovieFileDeleteForUpgrade
	case EventApplicationUpdate:
		return t.OnApplicationUpdate
	case EventHealthIssue:
		if !t.OnHealthIssue {
			return false
		}
		if isHealthWarning(event.HealthLevel) {
			return t.IncludeHealthWarnings
		}
		return true
	case EventHealthRestored:
		return t.OnHealthRestored
	case EventManualInteractionRequired:
		return t.OnManualInteractionRequired
	default:
		return false
	}
}

func isHealthWarning(level string) bool {
	norm := strings.ToLower(strings.TrimSpace(level))
	return norm == "warning" || norm == "warn"
}

func matchesTags(notifierTags []int64, event Event) bool {
	if len(notifierTags) == 0 {
		return true
	}
	// System-level events are not associated with a movie or series.
	if event.Type == EventHealthIssue || event.Type == EventHealthRestored || event.Type == EventApplicationUpdate {
		return true
	}
	mediaTags := event.mediaTags()
	if len(mediaTags) == 0 {
		return false
	}
	tagSet := make(map[int64]struct{}, len(notifierTags))
	for _, id := range notifierTags {
		tagSet[id] = struct{}{}
	}
	for _, id := range mediaTags {
		if _, ok := tagSet[id]; ok {
			return true
		}
	}
	return false
}
