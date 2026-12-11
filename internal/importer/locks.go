package importer

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/nklmilojevic/telecine/internal/store"
)

type mediaLockKind string

const (
	mediaLockKindMovie  mediaLockKind = "movie"
	mediaLockKindSeries mediaLockKind = "series"
)

type mediaLockKey struct {
	storeScope string
	kind       mediaLockKind
	id         int64
}

type mediaLockEntry struct {
	refs    int
	waiters int
	ch      chan struct{}
}

// mediaLockTable coordinates per-movie and per-series exclusive locks across all Importer
// instances sharing the same backing store (including ephemeral scheduler/API instances).
type mediaLockTable struct {
	mu           sync.Mutex
	entries      map[mediaLockKey]*mediaLockEntry
	waiterChange chan struct{}
}

var sharedMediaLocks = &mediaLockTable{
	entries: make(map[mediaLockKey]*mediaLockEntry),
}

func storeLockScope(st *store.Store) string {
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

func (t *mediaLockTable) acquire(ctx context.Context, key mediaLockKey) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	t.mu.Lock()
	if t.entries == nil {
		t.entries = make(map[mediaLockKey]*mediaLockEntry)
	}
	entry, ok := t.entries[key]
	if !ok {
		entry = &mediaLockEntry{ch: make(chan struct{}, 1)}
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
	unlock := func() {
		once.Do(release)
	}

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

func (t *mediaLockTable) waitForContention(ctx context.Context, key mediaLockKey) error {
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

func (imp *Importer) lockMovie(ctx context.Context, movieID int64) (func(), error) {
	if imp.cfg.MovieLocker != nil {
		return imp.cfg.MovieLocker(ctx, movieID)
	}
	return LockMovie(ctx, imp.store, movieID)
}

// LockMovie serializes movie path changes, imports, and rescans for the same store.
func LockMovie(ctx context.Context, st *store.Store, movieID int64) (func(), error) {
	if movieID <= 0 {
		return func() {}, nil
	}
	return sharedMediaLocks.acquire(ctx, mediaLockKey{
		storeScope: storeLockScope(st),
		kind:       mediaLockKindMovie,
		id:         movieID,
	})
}

func (imp *Importer) lockSeries(ctx context.Context, seriesID int64) (func(), error) {
	return LockSeries(ctx, imp.store, seriesID)
}

// LockSeries serializes series path changes, imports, and rescans for the same store.
func LockSeries(ctx context.Context, st *store.Store, seriesID int64) (func(), error) {
	return sharedMediaLocks.acquire(ctx, mediaLockKey{
		storeScope: storeLockScope(st),
		kind:       mediaLockKindSeries,
		id:         seriesID,
	})
}
