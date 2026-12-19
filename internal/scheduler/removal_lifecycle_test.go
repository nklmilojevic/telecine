package scheduler_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// The lifecycle of a user's removal of an item its client names no
// generation for, as a blackhole's: one that cannot be told from a later
// item under its ID, so nothing replays a removal of it.
//
// What the client reports. Its listing shows an item ready (completed),
// partial (downloading: a downloader writes to it again; the blackhole
// lists such a folder, never leaves it out) or not at all (absent). Its
// RemoveItem deletes the item (nil), finds none (ErrNotFound), refuses
// one it deletes nothing of (ErrItemNotReady for a partial item,
// ErrWatchFolderInLibrary for a blackhole that would reach the library),
// fails part-way, some files gone and the rest kept (another error), or
// is read-only (ErrReadOnly).
//
//	    from                  what happens                        to                          request  later polls
//	L0  queued                delete of a blackhole item listed   unchanged, nothing          409      as before
//	                          partial (CheckRemovalReady)         recorded, no blocklist
//	L1  queued                delete, client deletes it           removed                     200      -
//	L2  queued                delete, client finds none           removed                     200      -
//	L3  queued                delete, client: not ready           failed, or imported if an   409      partial or ready: kept as is,
//	                                                              import committed; message            nothing removed; the user
//	                                                                                                   deletes again (L1) or
//	                                                                                                   dismisses (L8)
//	L4  queued                delete, client: watch folder        as L3, library message      409      as L3
//	                          reaches the library
//	L5  queued                delete fails part-way               removal_authorised (user)   500      listed, partial or ready:
//	                                                                                                   refused, as L3 with "cut
//	                                                                                                   short", never replayed
//	L6  removal_authorised    the rest is absent from polls       removed                     -        -
//	L7  queued                delete, client read-only            ignored (leaves the queue)  200      -
//	L8  refused (L3, L4, L5)  user dismisses from the queue       ignored, nothing removed    200      -
//	L9  refused (L3, L4, L5)  item absent from polls              gone                        -        a ready item listed later
//	                                                                                                   is a new queue entry
//
// L0 is TestARemovalOfABlackholeItemNotReadyRecordsNothing in
// internal/crashtest, which has a blackhole's watch folder on disk; L3 is
// the same refusal when the item turns partial after that check.
//
// removal_refused is the event of L3, L4 and L5's poll: it ends the
// removal's authority and returns the job to what it was left as. It is
// never removed: an authorised removal whose item a poll stops listing is
// one that happened (L6), and a refused one would read as that.

// errNotReady is the refusal of a blackhole item a downloader writes to again.
var errNotReady = fmt.Errorf("blackhole item: %w", download.ErrItemNotReady)

// removalWorld is a world whose client lists one item of unknown
// generation, ready, tracked by one job, and the item's queue ID.
func removalWorld(t *testing.T) (*goldenWorld, string, int64) {
	t.Helper()
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	w.mustPoll()
	return w, title, scheduler.QueueItemID(w.clientID, goldenHash(title))
}

// mustPoll polls once, failing the test if the poll fails.
func (w *goldenWorld) mustPoll() {
	w.t.Helper()
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

// failNextRemoval makes the client's next RemoveItem fail with err.
func (w *goldenWorld) failNextRemoval(err error) {
	w.client.mu.Lock()
	w.client.removeErr = err
	w.client.mu.Unlock()
}

// job is the one job's state and removal authority, and whether a removal
// time is recorded.
func (w *goldenWorld) job() string {
	w.t.Helper()
	rows := w.rows(`SELECT state, removal, removed_at IS NOT NULL AS stamped FROM download_jobs`)
	if len(rows) != 1 {
		w.t.Fatalf("jobs %v, want one", rows)
	}
	return fmt.Sprintf("%v removal=%q removed_at=%v", rows[0]["state"], rows[0]["removal"], rows[0]["stamped"])
}

func (w *goldenWorld) wantJob(want string) {
	w.t.Helper()
	if got := w.job(); got != want {
		w.t.Fatalf("job %s, want %s", got, want)
	}
}

func (w *goldenWorld) wantRemoved(n int) {
	w.t.Helper()
	if removed := w.client.snapshotRemoved(); len(removed) != n {
		w.t.Fatalf("client removed %v, want %d removals", removed, n)
	}
}

func (w *goldenWorld) wantQueued(id int64) {
	w.t.Helper()
	if queue := w.svc.TrackedDownloads(); len(queue) != 1 || queue[0].QueueID != id {
		w.t.Fatalf("queue %+v, want the job under %d", queue, id)
	}
}

// L1: the client deletes the item; the job is removed.
func TestRemovalLifecycleL1ADeletedItemIsRemoved(t *testing.T) {
	w, _, id := removalWorld(t)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); err != nil {
		t.Fatal(err)
	}
	w.wantRemoved(1)
	w.wantJob(`removed removal="user" removed_at=1`)
}

// L2: the client has no such item any more; the job is removed.
func TestRemovalLifecycleL2AnItemTheClientNoLongerHasIsRemoved(t *testing.T) {
	w, _, id := removalWorld(t)
	w.failNextRemoval(download.ErrNotFound)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); err != nil {
		t.Fatal(err)
	}
	w.wantJob(`removed removal="user" removed_at=1`)
}

// L3: an item the client refuses as not ready stays, its job back in the
// queue as failed with no removal; polls that list it partial, then ready,
// leave both as they are, and the user's next request removes it.
func TestRemovalLifecycleL3ANotReadyItemIsKeptAndRemovedOnRequest(t *testing.T) {
	w, title, id := removalWorld(t)
	w.failNextRemoval(errNotReady)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); !errors.Is(err, download.ErrItemNotReady) {
		t.Fatalf("remove = %v, want it refused as not ready", err)
	}
	w.wantJob(`failed removal="" removed_at=0`)
	w.list(w.item(title, download.ItemStatusDownloading, nil))
	w.mustPoll()
	w.mustPoll()
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	w.mustPoll()
	w.wantRemoved(0)
	w.wantJob(`failed removal="" removed_at=0`)
	w.wantQueued(id)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); err != nil {
		t.Fatalf("remove again = %v", err)
	}
	w.wantRemoved(1)
	w.wantJob(`removed removal="user" removed_at=1`)
}

// L3, imported: a refused removal of an imported job leaves it imported.
func TestRemovalLifecycleL3ARefusedRemovalOfAnImportLeavesItImported(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	if err := goldenMovie.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	w.mustPoll()
	w.wantJob(`imported removal="" removed_at=0`)
	queue := w.svc.TrackedDownloads()
	if len(queue) != 1 {
		t.Fatalf("queue %+v, want the import", queue)
	}
	w.failNextRemoval(errNotReady)
	if err := w.svc.RemoveTrackedDownload(w.ctx, queue[0].QueueID, true, false, true); !errors.Is(err, download.ErrItemNotReady) {
		t.Fatalf("remove = %v, want it refused as not ready", err)
	}
	w.wantJob(`imported removal="" removed_at=0`)
	w.wantRemoved(0)
}

// L4: a blackhole that would reach the library is refused as L3 is, with
// the library's reason.
func TestRemovalLifecycleL4ALibraryRefusalAfterAuthorisingKeepsTheJob(t *testing.T) {
	w, _, id := removalWorld(t)
	w.failNextRemoval(fmt.Errorf("check: %w", download.ErrWatchFolderInLibrary))
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); !errors.Is(err, download.ErrWatchFolderInLibrary) {
		t.Fatalf("remove = %v, want it refused", err)
	}
	w.wantJob(`failed removal="" removed_at=0`)
	w.wantQueued(id)
	if rows := w.rows(`SELECT status_messages FROM download_jobs WHERE status_messages LIKE '%Download kept in library%'`); len(rows) != 1 {
		t.Fatalf("jobs %v, want the library's reason", w.rows(`SELECT status_messages FROM download_jobs`))
	}
}

// L5: a delete that fails part-way leaves the user's removal authorised;
// the next poll, listing what is left, ends it refused and never replays
// it, and the user's next request removes the rest.
func TestRemovalLifecycleL5APartWayDeleteIsRefusedOnTheNextPoll(t *testing.T) {
	w, title, id := removalWorld(t)
	w.failNextRemoval(errors.New("remove blackhole item: permission denied"))
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); err == nil {
		t.Fatal("a removal that failed part-way reported success")
	}
	w.wantJob(`removal_authorised removal="user" removed_at=0`)
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	w.mustPoll()
	w.wantRemoved(0)
	w.wantJob(`failed removal="" removed_at=0`)
	if rows := w.rows(`SELECT 1 FROM download_jobs WHERE status_messages LIKE '%was cut short%'`); len(rows) != 1 {
		t.Fatalf("jobs %v, want the cut-short reason", w.rows(`SELECT status_messages FROM download_jobs`))
	}
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); err != nil {
		t.Fatalf("remove again = %v", err)
	}
	w.wantRemoved(1)
}

// L6: an authorised removal whose item the client stops listing happened.
func TestRemovalLifecycleL6AnAuthorisedRemovalWhoseItemIsGoneIsRemoved(t *testing.T) {
	w, _, id := removalWorld(t)
	denied := errors.New("remove blackhole item: permission denied")
	w.failNextRemoval(denied)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); !errors.Is(err, denied) {
		t.Fatalf("remove = %v, want the client's failure", err)
	}
	w.wantJob(`removal_authorised removal="user" removed_at=0`)
	w.list()
	w.mustPoll()
	w.mustPoll()
	w.wantJob(`removed removal="user" removed_at=1`)
}

// L7: a read-only client deletes nothing; the request is dropped and the
// job leaves the queue.
func TestRemovalLifecycleL7AReadOnlyClientsItemIsIgnored(t *testing.T) {
	w, _, id := removalWorld(t)
	w.failNextRemoval(download.ErrReadOnly)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); err != nil {
		t.Fatalf("remove = %v", err)
	}
	w.wantJob(`ignored removal="" removed_at=0`)
}

// L8: the user dismisses a refused job from the queue: it is ignored, and
// nothing is removed.
func TestRemovalLifecycleL8ARefusedJobIsDismissed(t *testing.T) {
	w, _, id := removalWorld(t)
	w.failNextRemoval(errNotReady)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); !errors.Is(err, download.ErrItemNotReady) {
		t.Fatalf("remove = %v, want it refused as not ready", err)
	}
	w.wantJob(`failed removal="" removed_at=0`)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, false, false, true); err != nil {
		t.Fatalf("dismiss = %v", err)
	}
	w.wantJob(`ignored removal="" removed_at=0`)
	w.wantRemoved(0)
}

// L9: a refused job whose item the client stops listing is gone, never
// removed. A ready item listed again later is tracked again, as a new
// queue entry, which nothing removes until the user asks.
func TestARefusedRemovalOfAnItemListedAgainCanBeRemovedAgain(t *testing.T) {
	w, title, id := removalWorld(t)
	w.failNextRemoval(errNotReady)
	if err := w.svc.RemoveTrackedDownload(w.ctx, id, true, false, true); !errors.Is(err, download.ErrItemNotReady) {
		t.Fatalf("remove = %v, want it refused as not ready", err)
	}
	w.list()
	w.mustPoll()
	w.mustPoll()
	w.wantJob(`gone removal="" removed_at=0`)
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	w.mustPoll()
	w.wantRemoved(0)
	queue := w.svc.TrackedDownloads()
	if len(queue) != 1 {
		t.Fatalf("queue = %+v, want the ready item tracked again", queue)
	}
	// A new queue entry: a stale request for the refused job names nothing.
	if queue[0].QueueID == id {
		t.Fatalf("the item listed again kept the refused job's queue ID %d", id)
	}
	if _, ok := w.svc.TrackedDownloadByQueueID(id); ok {
		t.Fatalf("the refused job's queue ID %d still names an entry", id)
	}
	if err := w.svc.RemoveTrackedDownload(w.ctx, queue[0].QueueID, true, false, true); err != nil {
		t.Fatalf("remove the ready item again = %v", err)
	}
	w.wantRemoved(1)
}

// L5, imported: the refusal's reason outlasts later polls, whose own
// reason for keeping an imported download does not replace it.
func TestRemovalLifecycleL5TheRefusalOfAnImportsRemovalOutlastsPolls(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	w.removals(true, false)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	if err := goldenMovie.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	w.mustPoll()
	queue := w.svc.TrackedDownloads()
	if len(queue) != 1 {
		t.Fatalf("queue %+v, want the import", queue)
	}
	w.failNextRemoval(errors.New("remove blackhole item: permission denied"))
	_ = w.svc.RemoveTrackedDownload(w.ctx, queue[0].QueueID, true, false, true)
	w.mustPoll()
	w.mustPoll()
	w.wantJob(`imported removal="" removed_at=0`)
	if rows := w.rows(`SELECT 1 FROM download_jobs WHERE status_messages LIKE '%was cut short%'`); len(rows) != 1 {
		t.Fatalf("jobs %v after two polls, want the cut-short reason kept", w.rows(`SELECT status_messages FROM download_jobs`))
	}
}

// A refusal of an import's removal that cannot be recorded is a failure of
// the poll, not a refusal it keeps quiet about: the job stays authorised,
// the client is told nothing, and the next poll proves the import again
// and carries out the removal.
func TestARefusalThatCannotBeRecordedFailsThePoll(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	w.removals(true, false)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	if err := goldenMovie.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	w.failNextRemoval(errNotReady)
	w.exec(`CREATE TRIGGER refuse_refusal BEFORE UPDATE OF state ON download_jobs
		WHEN OLD.state = 'removal_authorised' AND NEW.removal = '' BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("poll = %v, want the unrecorded refusal reported", err)
	}
	w.wantJob(`removal_authorised removal="import" removed_at=0`)
	w.wantRemoved(0)
	if marked := w.client.snapshotMarked(); len(marked) != 0 {
		t.Fatalf("marked %v, want the client told nothing", marked)
	}
	// The next poll proves the import again and removes the item it was
	// authorised to, now ready.
	w.exec(`DROP TRIGGER refuse_refusal`)
	w.mustPoll()
	w.wantJob(`removed removal="import" removed_at=1`)
	w.wantRemoved(1)
}
