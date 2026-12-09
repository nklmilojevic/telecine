package metadata

import (
	"context"
	"math"
	"sync"
	"time"
)

const defaultRequestsPerSecond = 20.0

// RateLimiter enforces a token-bucket request rate with configurable burst capacity.
type RateLimiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	nowFn  func() time.Time
}

// NewRateLimiter constructs a token-bucket RateLimiter.
// If requestsPerSecond <= 0, it defaults to 20 req/s.
// If burst <= 0, it defaults to ceil(requestsPerSecond) (at least 1).
func NewRateLimiter(requestsPerSecond float64, burst int) *RateLimiter {
	if requestsPerSecond <= 0 {
		requestsPerSecond = defaultRequestsPerSecond
	}
	if burst <= 0 {
		burst = max(1, int(math.Ceil(requestsPerSecond)))
	}
	now := time.Now()
	return &RateLimiter{
		rate:   requestsPerSecond,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   now,
		nowFn:  time.Now,
	}
}

// Wait blocks until one token is available or ctx is cancelled.
func (l *RateLimiter) Wait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	l.mu.Lock()
	now := l.nowFn()
	if now.After(l.last) {
		elapsed := now.Sub(l.last).Seconds()
		l.tokens = min(l.burst, l.tokens+elapsed*l.rate)
		l.last = now
	}

	l.tokens -= 1.0
	if l.tokens >= 0 {
		l.mu.Unlock()
		return nil
	}

	wait := time.Duration((-l.tokens / l.rate) * float64(time.Second))
	if wait <= 0 {
		wait = time.Nanosecond
	}
	waitUntil := now.Add(wait)
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline && waitUntil.After(deadline) {
		l.tokens = min(l.burst, l.tokens+1.0)
		l.mu.Unlock()
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return context.DeadlineExceeded
		}
	}
	l.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		l.mu.Lock()
		if l.nowFn().Before(waitUntil) {
			l.tokens = min(l.burst, l.tokens+1.0)
		}
		l.mu.Unlock()
		return ctx.Err()
	}
}
