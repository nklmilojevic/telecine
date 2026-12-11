package fsjournal

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/store"
)

func TestLockMediaExcludesSameMediaOfSameDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	held, err := LockMedia(ctx, st, Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	other, err := LockMedia(ctx, st, Movie(2))
	if err != nil {
		t.Fatalf("a different movie must not wait: %v", err)
	}
	other.Unlock()
	series, err := LockMedia(ctx, st, Series(1))
	if err != nil {
		t.Fatalf("a series with the same id must not wait: %v", err)
	}
	series.Unlock()

	acquired := make(chan *MediaLock, 1)
	go func() {
		l, err := LockMedia(ctx, st, Movie(1))
		if err != nil {
			t.Error(err)
		}
		acquired <- l
	}()
	if err := sharedLocks.waitForContention(ctx, lockKey{storeScope: storeScope(st), media: Movie(1)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-acquired:
		t.Fatal("second holder acquired a held lock")
	default:
	}
	held.Unlock()
	held.Unlock()
	if l := <-acquired; l != nil {
		l.Unlock()
	}
}

func TestLockMediaGivesUpWhenContextEnds(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	held, err := LockMedia(ctx, st, Series(3))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Unlock()
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := LockMedia(short, st, Series(3)); err == nil {
		t.Fatal("acquired a held lock")
	}
	if _, err := LockMedia(ctx, st, Media{Type: MediaMovie}); err == nil {
		t.Fatal("locked an invalid media")
	}
}
