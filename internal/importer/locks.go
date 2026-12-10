package importer

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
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
	refs int
	ch   chan struct{}
}

// mediaLockTable coordinates per-movie and per-series exclusive locks across all Importer
// instances sharing the same backing store (including ephemeral scheduler/API instances).
type mediaLockTable struct {
	mu      sync.Mutex
	entries map[mediaLockKey]*mediaLockEntry
}

var sharedMediaLocks = &mediaLockTable{
	entries: make(map[mediaLockKey]*mediaLockEntry),
}

func storeLockScope(st *store.Store) string {
	if st == nil {
		return ""
	}
	p := strings.TrimSpace(st.Path())
	if p == "" {
		return fmt.Sprintf("store:%p", st)
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
}

func (t *mediaLockTable) acquire(ctx context.Context, key mediaLockKey) (func(), error) {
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

	select {
	case entry.ch <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.ch
				t.mu.Lock()
				entry.refs--
				if entry.refs == 0 {
					delete(t.entries, key)
				}
				t.mu.Unlock()
			})
		}, nil
	case <-ctx.Done():
		t.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(t.entries, key)
		}
		t.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (imp *Importer) lockMovie(ctx context.Context, movieID int64) (func(), error) {
	return sharedMediaLocks.acquire(ctx, mediaLockKey{
		storeScope: storeLockScope(imp.store),
		kind:       mediaLockKindMovie,
		id:         movieID,
	})
}

func (imp *Importer) lockSeries(ctx context.Context, seriesID int64) (func(), error) {
	return sharedMediaLocks.acquire(ctx, mediaLockKey{
		storeScope: storeLockScope(imp.store),
		kind:       mediaLockKindSeries,
		id:         seriesID,
	})
}
