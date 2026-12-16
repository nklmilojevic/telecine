package fsjournal

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/nklmilojevic/telecine/internal/store"
)

// MediaType names the kind of catalog entity a group changes.
type MediaType string

const (
	MediaMovie  MediaType = "movie"
	MediaSeries MediaType = "series"
)

// Media identifies the movie or series whose files a group changes.
type Media struct {
	Type MediaType
	ID   int64
}

// Movie returns the Media for a movie id.
func Movie(id int64) Media { return Media{Type: MediaMovie, ID: id} }

// Series returns the Media for a series id.
func Series(id int64) Media { return Media{Type: MediaSeries, ID: id} }

func (m Media) String() string { return fmt.Sprintf("%s %d", m.Type, m.ID) }

func (m Media) validate() error {
	if (m.Type != MediaMovie && m.Type != MediaSeries) || m.ID <= 0 {
		return fmt.Errorf("invalid media %s", m)
	}
	return nil
}

// MediaLock is an exclusive in-process lock on one movie or series of one
// database. Every journal group runs under one. Imports, rescans, the
// library's path updates and deletes, the API's movie moves and file
// deletes, and TV completion and removal hold it too. The scheduler's movie
// file renames do not yet; they move onto the journal in a later step.
type MediaLock struct {
	key     lockKey
	release func()
	mu      sync.Mutex
	held    bool
	// active counts admitted journal steps; Unlock defers the release of
	// the shared lock until the last one returns.
	active int
	// owner is the unfinished group opened with this lock, if any.
	owner *Group
}

// ErrLockReleased is returned when a group is used after its lock was released.
var ErrLockReleased = errors.New("media lock released")

// ErrGroupActive is returned by Begin while another group opened with the
// same lock is unfinished.
var ErrGroupActive = errors.New("another group holds this media lock")

// LockMedia blocks until media is free for st, or ctx ends.
func LockMedia(ctx context.Context, st *store.Store, media Media) (*MediaLock, error) {
	if err := media.validate(); err != nil {
		return nil, err
	}
	key := lockKey{storeScope: storeScope(st), media: media}
	release, err := sharedLocks.acquire(ctx, key)
	if err != nil {
		return nil, err
	}
	return &MediaLock{key: key, release: release, held: true}, nil
}

// Media returns the locked media.
func (l *MediaLock) Media() Media { return l.key.media }

// Unlock releases the lock. It is safe to call more than once. Steps not
// yet started fail at once; the lock passes to another holder only after
// steps already running return.
func (l *MediaLock) Unlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held {
		l.held = false
		if l.active == 0 {
			l.release()
		}
	}
}

func (l *MediaLock) reserve(g *Group) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owner != nil {
		return ErrGroupActive
	}
	l.owner = g
	return nil
}

// unreserve frees the lock for another group if g still holds it.
func (l *MediaLock) unreserve(g *Group) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owner == g {
		l.owner = nil
	}
}

// pin admits one journal step on st while the lock is held. The returned
// unpin ends the step.
func (l *MediaLock) pin(st *store.Store) (unpin func(), _ error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return nil, ErrLockReleased
	}
	if l.key.storeScope != storeScope(st) {
		return nil, fmt.Errorf("media lock for %s belongs to another database", l.key.media)
	}
	l.active++
	var once sync.Once
	return func() { once.Do(l.unpin) }, nil
}

func (l *MediaLock) unpin() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	if l.active == 0 && !l.held {
		l.release()
	}
}

type lockKey struct {
	storeScope string
	media      Media
}

type lockEntry struct {
	refs    int
	waiters int
	ch      chan struct{}
}

// lockTable is shared by every Journal and lock holder in the process, so
// separate instances over the same database exclude each other.
type lockTable struct {
	mu           sync.Mutex
	entries      map[lockKey]*lockEntry
	waiterChange chan struct{}
}

var sharedLocks = &lockTable{entries: make(map[lockKey]*lockEntry)}

func storeScope(st *store.Store) string {
	if st == nil {
		return ""
	}
	p := st.Path()
	if p == "" {
		return fmt.Sprintf("store:%p", st)
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
}

func (t *lockTable) acquire(ctx context.Context, key lockKey) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	t.mu.Lock()
	entry, ok := t.entries[key]
	if !ok {
		entry = &lockEntry{ch: make(chan struct{}, 1)}
		t.entries[key] = entry
	}
	entry.refs++
	t.mu.Unlock()

	release := func() {
		<-entry.ch
		t.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(t.entries, key)
		}
		t.mu.Unlock()
	}
	var once sync.Once
	unlock := func() { once.Do(release) }

	acquired := func() (func(), error) {
		if err := ctx.Err(); err != nil {
			unlock()
			return nil, err
		}
		return unlock, nil
	}

	select {
	case entry.ch <- struct{}{}:
		return acquired()
	default:
	}

	t.mu.Lock()
	entry.waiters++
	if t.waiterChange != nil {
		close(t.waiterChange)
		t.waiterChange = nil
	}
	t.mu.Unlock()

	select {
	case entry.ch <- struct{}{}:
		t.mu.Lock()
		entry.waiters--
		t.mu.Unlock()
		return acquired()
	case <-ctx.Done():
		t.mu.Lock()
		entry.waiters--
		entry.refs--
		if entry.refs == 0 {
			delete(t.entries, key)
		}
		t.mu.Unlock()
		return nil, ctx.Err()
	}
}

// WaitForContention returns once another caller is blocked waiting for
// media's lock on st. It exists for tests, which use it to order a holder and
// a waiter without sleeping; production code must not call it.
func WaitForContention(ctx context.Context, st *store.Store, media Media) error {
	if err := media.validate(); err != nil {
		return err
	}
	return sharedLocks.waitForContention(ctx, lockKey{storeScope: storeScope(st), media: media})
}

func (t *lockTable) waitForContention(ctx context.Context, key lockKey) error {
	for {
		t.mu.Lock()
		if entry, ok := t.entries[key]; ok && entry.waiters > 0 {
			t.mu.Unlock()
			return nil
		}
		if t.waiterChange == nil {
			t.waiterChange = make(chan struct{})
		}
		ch := t.waiterChange
		t.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
