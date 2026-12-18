package subtitle

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A subtitle delete of a movie whose delete committed but whose files
// could not be removed yet reports the movie not found rather than the
// recovery that still fails.
func TestASubtitleDeleteOfADeletedMovieWithAnUnsettledRemovalIsNotFound(t *testing.T) {
	var removeFails atomic.Bool
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, _ string) error {
		if op == "remove" && strings.Contains(from, fsjournal.HoldDirPrefix) && removeFails.Load() {
			return errors.New("injected remove failure")
		}
		return nil
	})))
	sub := filepath.Join(e.movieDir, "Arrival (2016).en.srt")
	e.write(sub, "subtitle")
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(e.movieID))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(e.video)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(q *sqlc.Queries) error { return q.DeleteMovie(e.ctx, e.movieID) }); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	removeFails.Store(true)

	if err := e.svc.DeleteMovieSubtitle(e.ctx, e.movieID, sub); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteMovieSubtitle of a deleted movie = %v; want ErrNotFound", err)
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) == 0 {
		t.Fatalf("open ops = %d, %v; want the removal still pending", len(open), err)
	}
}

// A subtitle delete seen waiting on the series lock read its episode
// before the series was deleted; once the lock is free it reports the
// episode not found rather than the recovery that still fails.
func TestAnEpisodeSubtitleDeleteThatWaitedOutASeriesDeleteIsNotFound(t *testing.T) {
	var removeFails atomic.Bool
	e := newSubEnv(t, WithFS(hookfs.New(func(op, from, _ string) error {
		if op == "remove" && strings.Contains(from, fsjournal.HoldDirPrefix) && removeFails.Load() {
			return errors.New("injected remove failure")
		}
		return nil
	})))
	sub := strings.TrimSuffix(e.epVideo, filepath.Ext(e.epVideo)) + ".en.srt"
	e.write(sub, "subtitle")
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Series(e.seriesID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Unlock)
	deleted := make(chan error, 1)
	go func() { deleted <- e.svc.DeleteEpisodeSubtitle(e.ctx, e.epID, sub) }()
	waitCtx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	if err := fsjournal.WaitForContention(waitCtx, e.st, fsjournal.Series(e.seriesID)); err != nil {
		t.Fatalf("the delete did not wait for the series lock: %v", err)
	}
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.root))
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(e.epVideo)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(e.ctx, func(q *sqlc.Queries) error { return q.DeleteSeries(e.ctx, e.seriesID) }); err != nil {
		t.Fatal(err)
	}
	removeFails.Store(true)
	lock.Unlock()

	select {
	case err := <-deleted:
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("DeleteEpisodeSubtitle after its series was deleted = %v; want ErrNotFound", err)
		}
	case <-waitCtx.Done():
		t.Fatal("the delete did not finish")
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) == 0 {
		t.Fatalf("open ops = %d, %v; want the removal still pending", len(open), err)
	}
}
