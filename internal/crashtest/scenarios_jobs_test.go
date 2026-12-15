package crashtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// offerDownloading writes r's files and makes the client report it still
// downloading, part way through.
func offerDownloading(w *World, r release, category string) error {
	if err := r.write(w); err != nil {
		return err
	}
	added := w.Now.Add(r.addedAt)
	left := 30 * time.Minute
	w.Client.SetItems(download.DownloadItem{
		DownloadID: r.id, Title: r.title, Category: category, Protocol: w.Client.Protocol(),
		Status: download.ItemStatusDownloading, OutputPath: r.dir(w), AddedAt: &added,
		TotalSize: 1000, RemainingSize: 600, RemainingTime: &left, ClientStatus: "downloading",
	})
	return nil
}

// keptInClient is the postcondition of a download that must stay: the
// client still lists it and its files are all there.
func keptInClient(r release) verifyFunc {
	return func(ctx context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
		items, err := w.Client.GetItems(ctx)
		if err != nil {
			return nil, err
		}
		var problems []Problem
		if !slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, r.id) }) {
			problems = append(problems, Problem{"kept " + r.id, "no longer listed by the client"})
		}
		for name, content := range r.videos {
			if b, err := os.ReadFile(filepath.Join(r.dir(w), name)); err != nil || string(b) != content {
				problems = append(problems, Problem{"kept " + name, fmt.Sprintf("not in the download: %v", err)})
			}
		}
		return problems, nil
	}
}

// swappedMarker records, in the world's directory, that the client reused
// the download's id while Telecine was down. Replays of one scenario run in
// parallel, each in its own world, so the world is where it is kept.
const swappedMarker = "client-reused-id"

// swapWhenAuthorised reuses old's id for next while Telecine is down, but
// only if the crash came after old's removal was authorised and before it
// finished: the client replaced the item Telecine was about to remove.
func swapWhenAuthorised(old, next release, category string) func(context.Context, *World) error {
	return func(ctx context.Context, w *World) error {
		var authorised bool
		if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM download_jobs
			WHERE download_id = ? AND state = 'removal_authorised')`, strings.ToUpper(old.id)).Scan(&authorised); err != nil {
			return err
		}
		if !authorised {
			return nil
		}
		items, err := w.Client.GetItems(ctx)
		if err != nil || !slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, old.id) }) {
			return err
		}
		if err := os.WriteFile(filepath.Join(w.Dir, swappedMarker), nil, 0o600); err != nil {
			return err
		}
		w.Now = w.Now.Add(generationGap)
		return next.offer(w, category, true)
	}
}

// reusedOnlyIfSwapped is the postcondition of swapWhenAuthorised's scenario:
// whichever release the client ended up with is imported and removed.
func reusedOnlyIfSwapped(old, next release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		r := old
		if _, err := os.Stat(filepath.Join(w.Dir, swappedMarker)); err == nil {
			r = next
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return all(imported(r), removedFromClient(r))(ctx, w, st, crashedAt)
	}
}

const (
	queueBeforeFile     = "queue-before.json"
	liveQueueBeforeFile = "live-queue-before.json"
)

// pollAndSnapshotQueue polls and keeps the queue serving shows then.
func pollAndSnapshotQueue(ctx context.Context, w *World, svc *scheduler.Service) error {
	if err := poll(ctx, svc); err != nil {
		return err
	}
	snap, err := w.QueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		return err
	}
	if len(snap.Movies)+len(snap.TV) == 0 {
		return errors.New("the queue is empty after the poll")
	}
	live, err := w.LiveQueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		return err
	}
	for name, v := range map[string]QueueSnapshot{queueBeforeFile: snap, liveQueueBeforeFile: live} {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(w.Dir, name), b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// readQueue reads a snapshot pollAndSnapshotQueue wrote.
func readQueue(w *World, name string) (QueueSnapshot, error) {
	var q QueueSnapshot
	b, err := os.ReadFile(filepath.Join(w.Dir, name))
	if err != nil {
		return q, err
	}
	return q, json.Unmarshal(b, &q)
}

// asJSON is q as the API returns it, for comparing with a snapshot read
// back from a file.
func asJSON(q QueueSnapshot) (QueueSnapshot, error) {
	var out QueueSnapshot
	b, err := json.Marshal(q)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(b, &out)
}

// progressFallbacks reports the records whose progress fields are not the
// fallbacks a queue without client progress shows: what is left is the
// whole size, and no time is left or estimated.
func progressFallbacks(q QueueSnapshot) []Problem {
	var problems []Problem
	check := func(kind string, records []map[string]any, sizeLeft, timeLeft string) {
		for _, r := range records {
			if r[sizeLeft] != r["size"] || r[timeLeft] != nil || r["estimatedCompletionTime"] != nil {
				problems = append(problems, Problem{"queue after restart", fmt.Sprintf("%s record %v shows progress the client did not report since the restart", kind, r["title"])})
			}
		}
	}
	check("movie", q.Movies, "sizeleft", "timeleft")
	check("TV", q.TV, "sizeLeft", "timeLeft")
	return problems
}

// sameQueueAfterRestart: after a run that completed, a service on the
// restarted store, whose client cannot be reached, shows the same queue as
// before the restart, with no progress (design §5). With the client back,
// one refresh shows the queue as it was before the restart, progress and
// all.
func sameQueueAfterRestart(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
	if crashedAt != nil {
		return nil, nil
	}
	before, err := readQueue(w, queueBeforeFile)
	if err != nil {
		return nil, err
	}
	liveBefore, err := readQueue(w, liveQueueBeforeFile)
	if err != nil {
		return nil, err
	}
	w.Client.SetUnreachable(true)
	defer w.Client.SetUnreachable(false)
	svc, err := w.serviceOn(st, Scenario{}, NewCrasher(w.Dir, 0))
	if err != nil {
		return nil, err
	}
	defer svc.Stop()
	after, err := w.QueueSnapshot(ctx, st, svc)
	if err != nil {
		return nil, err
	}
	if after, err = asJSON(after); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(before, after) {
		return []Problem{{"queue after restart", fmt.Sprintf("before %v, after %v", before, after)}}, nil
	}
	unreachable, err := w.LiveQueueSnapshot(ctx, st, svc)
	if err != nil {
		return nil, err
	}
	if unreachable, err = asJSON(unreachable); err != nil {
		return nil, err
	}
	if problems := progressFallbacks(unreachable); len(problems) > 0 {
		return problems, nil
	}

	w.Client.SetUnreachable(false)
	svc.RefreshActiveDownloadsIfStale(ctx, 0)
	back, err := w.LiveQueueSnapshot(ctx, st, svc)
	if err != nil {
		return nil, err
	}
	if back, err = asJSON(back); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(liveBefore, back) {
		return []Problem{{"queue with the client back", fmt.Sprintf("before %v, after %v", liveBefore, back)}}, nil
	}
	return nil, nil
}

// importedOrSwapped is reusedOnlyIfSwapped for TV: the client reused the id
// for content nothing grabbed, which is imported but cannot be proven a
// whole grabbed download, so it stays; without the reuse the grabbed
// download is imported and removed.
func importedOrSwapped(old, next release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		if _, err := os.Stat(filepath.Join(w.Dir, swappedMarker)); err == nil {
			return imported(next)(ctx, w, st, crashedAt)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return all(imported(old), removedFromClient(old))(ctx, w, st, crashedAt)
	}
}

// importedEpisodes is imported for some of r's videos: those whose names
// carry one of the episode tags.
func importedEpisodes(r release, tags ...string) verifyFunc {
	part := release{id: r.id, title: r.title, addedAt: r.addedAt, videos: map[string]string{}}
	for name, content := range r.videos {
		if slices.Contains(tags, episodeTag(name)) {
			part.videos[name] = content
		}
	}
	return imported(part)
}
