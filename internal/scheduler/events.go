package scheduler

import (
	"sync"
	"sync/atomic"
	"time"
)

// EventType identifies live server-sent event streams exposed by the scheduler.
type EventType string

const (
	EventCommand         EventType = "command"
	EventQueue           EventType = "queue"
	EventQueueUpdated    EventType = "queueUpdated"
	EventMovie           EventType = "movie"
	EventMovieFile       EventType = "movieFile"
	EventSeries          EventType = "series"
	EventSeriesUpdated   EventType = "seriesUpdated"
	EventEpisode         EventType = "episode"
	EventEpisodeFile     EventType = "episodeFile"
	EventEpisodeGrabbed  EventType = "episodeGrabbed"
	EventEpisodeImported EventType = "episodeImported"
	EventHealth          EventType = "health"
)

// EventAction describes the mutation associated with a live Event.
type EventAction string

const (
	EventActionCreated EventAction = "created"
	EventActionUpdated EventAction = "updated"
	EventActionDeleted EventAction = "deleted"
	EventActionSync    EventAction = "sync"
)

// Event represents a typed live event broadcast to subscribers such as /api/v3/events.
type Event struct {
	ID        int64       `json:"id"`
	Type      EventType   `json:"type"`
	Action    EventAction `json:"action,omitempty"`
	Resource  any         `json:"resource,omitempty"`
	Timestamp time.Time   `json:"timestamp"`
}

const defaultSubscriberBuffer = 64

type subscriber struct {
	id uint64
	ch chan Event
}

// EventBus is a thread-safe, non-blocking pub/sub hub for live application events.
type EventBus struct {
	mu          sync.RWMutex
	closed      bool
	nextSubID   uint64
	nextEventID atomic.Int64
	subs        map[uint64]subscriber
	nowFn       func() time.Time
}

// EventBusOption configures an EventBus.
type EventBusOption func(*EventBus)

// WithEventBusClock overrides the clock used to stamp published events.
func WithEventBusClock(now func() time.Time) EventBusOption {
	return func(b *EventBus) {
		if now != nil {
			b.nowFn = now
		}
	}
}

// NewEventBus constructs a thread-safe EventBus.
func NewEventBus(opts ...EventBusOption) *EventBus {
	b := &EventBus{
		subs:  make(map[uint64]subscriber),
		nowFn: func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// Subscribe registers a subscriber channel with the given buffer capacity and returns
// the receive-only channel along with an idempotent unsubscribe function.
func (b *EventBus) Subscribe(buffer int) (<-chan Event, func()) {
	if buffer <= 0 {
		buffer = defaultSubscriberBuffer
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		ch := make(chan Event)
		close(ch)
		return ch, func() {}
	}

	b.nextSubID++
	subID := b.nextSubID
	ch := make(chan Event, buffer)
	b.subs[subID] = subscriber{id: subID, ch: ch}

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if sub, ok := b.subs[subID]; ok {
				delete(b.subs, subID)
				close(sub.ch)
			}
		})
	}
	return ch, unsubscribe
}

// Publish broadcasts ev to all active subscribers without blocking on slow consumers.
func (b *EventBus) Publish(ev Event) {
	if ev.ID == 0 {
		ev.ID = b.nextEventID.Add(1)
	}
	if ev.Timestamp.IsZero() && b.nowFn != nil {
		ev.Timestamp = b.nowFn().UTC()
	}

	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.closed {
		return
	}
	for _, sub := range b.subs {
		select {
		case sub.ch <- ev:
		default:
		}
	}
}

// Close terminates the EventBus and closes all active subscriber channels.
func (b *EventBus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return
	}
	b.closed = true
	for id, sub := range b.subs {
		delete(b.subs, id)
		close(sub.ch)
	}
}
