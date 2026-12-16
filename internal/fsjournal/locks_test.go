package fsjournal

import (
	"context"
	"errors"
	"os"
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

	// A second handle on the same database must contend for the same lock.
	st2, err := store.Open(ctx, st.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	acquired := make(chan *MediaLock, 1)
	go func() {
		l, err := LockMedia(ctx, st2, Movie(1))
		if err != nil {
			t.Error(err)
		}
		acquired <- l
	}()
	if err := WaitForContention(ctx, st, Movie(1)); err != nil {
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

type blockingLinkFS struct {
	OS
	entered, release chan struct{}
}

func (b blockingLinkFS) OpenDir(root, rel string) (Dir, error) {
	d, err := b.OS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return blockingLinkDir{Dir: d, b: b}, nil
}

type blockingLinkDir struct {
	Dir
	b blockingLinkFS
}

func (d blockingLinkDir) Link(oldName string, newDir Dir, newName string) error {
	close(d.b.entered)
	<-d.b.release
	if w, ok := newDir.(blockingLinkDir); ok {
		newDir = w.Dir
	}
	return d.Dir.Link(oldName, newDir, newName)
}

func (d blockingLinkDir) RenameNoReplace(oldName string, newDir Dir, newName string) error {
	if w, ok := newDir.(blockingLinkDir); ok {
		newDir = w.Dir
	}
	return d.Dir.RenameNoReplace(oldName, newDir, newName)
}

func TestUnlockWaitsForAnAdmittedStep(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	src := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(src, []byte("release"), 0o644); err != nil {
		t.Fatal(err)
	}
	fsys := blockingLinkFS{entered: make(chan struct{}), release: make(chan struct{})}
	j := New(st, fsys, WithRoots(dir))
	lock, err := LockMedia(ctx, st, Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, filepath.Join(dir, "lib", "movie.mkv"), PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	applied := make(chan error, 1)
	go func() { applied <- g.Apply(ctx) }()
	select {
	case <-fsys.entered:
	case err := <-applied:
		t.Fatalf("apply returned before it reached the link: %v", err)
	case <-ctx.Done():
		t.Fatalf("apply never reached the link: %v", ctx.Err())
	}
	lock.Unlock()

	acquired := make(chan *MediaLock, 1)
	go func() {
		l, err := LockMedia(ctx, st, Movie(1))
		if err != nil {
			t.Error(err)
		}
		acquired <- l
	}()
	contended := make(chan error, 1)
	go func() {
		contended <- sharedLocks.waitForContention(ctx, lockKey{storeScope: storeScope(st), media: Movie(1)})
	}()
	select {
	case l := <-acquired:
		close(fsys.release)
		if err := <-applied; err != nil {
			t.Error(err)
		}
		if l != nil {
			l.Unlock()
		}
		t.Fatal("a new holder took the lock while an admitted Apply was still running")
	case err := <-contended:
		if err != nil {
			t.Fatal(err)
		}
	}
	close(fsys.release)
	if err := <-applied; err != nil {
		t.Fatalf("apply = %v", err)
	}
	if l := <-acquired; l != nil {
		l.Unlock()
	}
}

func TestLockMediaScopesByResolvedDatabasePath(t *testing.T) {
	ctx, cancelTest := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelTest()
	dir := t.TempDir()
	open := func(path string) *store.Store {
		t.Helper()
		st, err := store.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	normal := open(filepath.Join(dir, "telecine.db"))
	spaced := open(filepath.Join(dir, "telecine.db "))
	if err := os.Symlink(filepath.Join(dir, "telecine.db "), filepath.Join(dir, "alias.db")); err != nil {
		t.Fatal(err)
	}
	alias := open(filepath.Join(dir, "alias.db"))

	held, err := LockMedia(ctx, spaced, Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Unlock()

	other, err := LockMedia(ctx, normal, Movie(1))
	if err != nil {
		t.Fatalf("a database whose name differs only by trailing whitespace must not share the lock: %v", err)
	}
	other.Unlock()

	// The alias waits on the held lock's own entry, and gets it once freed.
	type result struct {
		lock *MediaLock
		err  error
	}
	got := make(chan result, 1)
	go func() {
		l, err := LockMedia(ctx, alias, Movie(1))
		got <- result{l, err}
	}()
	if err := WaitForContention(ctx, spaced, Movie(1)); err != nil {
		t.Fatalf("a symlink to the same database did not wait on its lock: %v", err)
	}
	held.Unlock()
	r := <-got
	if r.err != nil {
		t.Fatalf("alias did not get the released lock: %v", r.err)
	}
	r.lock.Unlock()
}

func TestWaitForContentionRefusesAnInvalidMediaKeyAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, media := range []Media{Movie(0), Movie(-1), {Type: "album", ID: 1}} {
		if err := WaitForContention(ctx, st, media); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitForContention(%v) = %v, want a key error", media, err)
		}
	}
}
