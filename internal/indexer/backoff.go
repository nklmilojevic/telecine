package indexer

import (
	"sync"
	"time"
)

const (
	defaultInitialBackoff = 5 * time.Minute
	defaultMaxBackoff     = 24 * time.Hour
)

// BackoffState reports the current failure and block state for an indexer.
type BackoffState struct {
	IndexerID      int64         `json:"indexerId"`
	Blocked        bool          `json:"blocked"`
	FailureCount   int           `json:"failureCount"`
	BlockedUntil   time.Time     `json:"blockedUntil,omitempty"`
	LastFailureAt  time.Time     `json:"lastFailureAt,omitempty"`
	LastSuccessAt  time.Time     `json:"lastSuccessAt,omitempty"`
	CurrentBackoff time.Duration `json:"currentBackoff,omitempty"`
}

// BackoffOption configures a BackoffTracker.
type BackoffOption func(*BackoffTracker)

// WithInitialBackoff sets the first failure backoff duration (default 5m).
func WithInitialBackoff(d time.Duration) BackoffOption {
	return func(b *BackoffTracker) {
		if d > 0 {
			b.initial = d
		}
	}
}

// WithMaxBackoff sets the exponential backoff cap (default 24h).
func WithMaxBackoff(d time.Duration) BackoffOption {
	return func(b *BackoffTracker) {
		if d > 0 {
			b.max = d
		}
	}
}

// WithBackoffClock overrides the clock used by BackoffTracker.
func WithBackoffClock(now func() time.Time) BackoffOption {
	return func(b *BackoffTracker) {
		if now != nil {
			b.nowFn = now
		}
	}
}

// BackoffTracker tracks per-indexer exponential backoff state across concurrent requests.
type BackoffTracker struct {
	mu      sync.RWMutex
	initial time.Duration
	max     time.Duration
	nowFn   func() time.Time
	states  map[int64]BackoffState
}

// NewBackoffTracker constructs a thread-safe per-indexer BackoffTracker.
func NewBackoffTracker(opts ...BackoffOption) *BackoffTracker {
	b := &BackoffTracker{
		initial: defaultInitialBackoff,
		max:     defaultMaxBackoff,
		nowFn:   func() time.Time { return time.Now().UTC() },
		states:  make(map[int64]BackoffState),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	if b.max < b.initial {
		b.max = b.initial
	}
	return b
}

// IsBlocked reports whether indexerID is currently blocked and when the block expires.
func (b *BackoffTracker) IsBlocked(indexerID int64) (bool, time.Time) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	st, ok := b.states[indexerID]
	if !ok || st.BlockedUntil.IsZero() {
		return false, time.Time{}
	}
	now := b.nowFn()
	if now.Before(st.BlockedUntil) {
		return true, st.BlockedUntil
	}
	return false, time.Time{}
}

// RecordSuccess resets the failure counter and clears any active block for indexerID.
func (b *BackoffTracker) RecordSuccess(indexerID int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.nowFn()
	b.states[indexerID] = BackoffState{
		IndexerID:     indexerID,
		LastSuccessAt: now,
	}
}

// RecordFailure increments the failure count for indexerID and returns the new block-until timestamp.
// Exponential backoff doubles from initial (5m) up to max (24h), or uses retryAfter if larger.
func (b *BackoffTracker) RecordFailure(indexerID int64, retryAfter time.Duration) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.nowFn()
	st := b.states[indexerID]
	st.IndexerID = indexerID
	st.FailureCount++
	st.LastFailureAt = now

	backoff := b.computeBackoff(st.FailureCount)
	if retryAfter > backoff {
		backoff = retryAfter
	}

	until := now.Add(backoff)
	st.Blocked = true
	st.BlockedUntil = until
	st.CurrentBackoff = backoff
	b.states[indexerID] = st
	return until
}

// Status returns a snapshot of the current backoff state for indexerID.
func (b *BackoffTracker) Status(indexerID int64) BackoffState {
	b.mu.RLock()
	defer b.mu.RUnlock()

	st, ok := b.states[indexerID]
	if !ok {
		return BackoffState{IndexerID: indexerID}
	}
	now := b.nowFn()
	st.Blocked = !st.BlockedUntil.IsZero() && now.Before(st.BlockedUntil)
	return st
}

func (b *BackoffTracker) computeBackoff(failureCount int) time.Duration {
	if failureCount <= 1 {
		return b.initial
	}
	d := b.initial
	for i := 1; i < failureCount; i++ {
		if d >= b.max {
			return b.max
		}
		if d > b.max/2 {
			return b.max
		}
		d *= 2
	}
	if d > b.max {
		return b.max
	}
	return d
}
