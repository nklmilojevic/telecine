package crashtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v3 "github.com/nklmilojevic/telecine/internal/api/v3"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// libraryBytes is the content of the library file the blackhole lists.
const libraryBytes = "the library's copy"

// A blackhole deletes its items from its watch folder itself, outside the
// journal: when that folder is a library root, the user's removal from the
// queue removes nothing and says why.
func TestABlackholeWatchingTheLibraryRemovesNothing(t *testing.T) {
	sc := Scenario{
		Name:  "harness/blackhole-in-library",
		Seed:  func(ctx context.Context, w *World) error { return seedBlackholeWatching(ctx, w, w.Movies) },
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true)
		},
		Verify: func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, arrival1080.id) }) {
				return []Problem{{"blackhole", "the item was removed from a watch folder that is a library root"}}, nil
			}
			if b, err := os.ReadFile(filepath.Join(w.Movies, arrival1080.title, "movie.mkv")); err != nil || string(b) != libraryBytes {
				return []Problem{{"blackhole", fmt.Sprintf("the library file under the watch folder changed: %q, %v", b, err)}}, nil
			}
			var messages string
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT status_messages FROM download_jobs WHERE download_id = ?`, strings.ToUpper(arrival1080.id)).Scan(&messages); err != nil {
				return nil, err
			}
			if !strings.Contains(messages, "overlaps library root") {
				return []Problem{{"blackhole", "the job does not say why it was kept: " + messages}}, nil
			}
			return nil, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 || len(out.Violations) != 0 || !errors.Is(out.RunErr, download.ErrWatchFolderInLibrary) {
		t.Fatalf("removals %d, violations %v, run %v; want the item kept and the removal refused", out.ClientRemovals, out.Violations, out.RunErr)
	}
}

// seedBlackholeWatching makes the world's client a blackhole watching
// watch, in the stored row as in the fake, and lists Arrival as a folder
// there holding a library file.
func seedBlackholeWatching(ctx context.Context, w *World, watch string) error {
	settings := domain.BlackholeSettings{Folder: watch, WatchFolder: watch, Protocol: domain.ProtocolTorrent}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	// Serving and the fake agree on the client: the stored row is the
	// blackhole too.
	if _, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_clients SET kind = ?, settings_json = ? WHERE id = ?`,
		string(domain.DownloadClientKindBlackhole), string(raw), w.Client.cfg.ID); err != nil {
		return err
	}
	w.Client.cfg.Kind = domain.DownloadClientKindBlackhole
	w.Client.cfg.Settings = settings
	if _, err := addArrival(ctx, w); err != nil {
		return err
	}
	if err := w.WriteFile(filepath.Join(watch, arrival1080.title, "movie.mkv"), libraryBytes); err != nil {
		return err
	}
	added := w.Now
	w.Client.SetItems(download.DownloadItem{
		DownloadID: arrival1080.id, Title: arrival1080.title, Category: "movies", Protocol: w.Client.Protocol(),
		Status: download.ItemStatusDownloading, OutputPath: filepath.Join(watch, arrival1080.title), AddedAt: &added,
		TotalSize: 1000, RemainingSize: 600,
	})
	return nil
}

// A root the catalog still names is the library even once it is no longer
// registered. The user's removal with a blocklist is refused before
// anything is recorded, and the job keeps the messages it had.
func TestABlackholeWatchingAnUnregisteredCatalogRootRemovesNothing(t *testing.T) {
	var old string
	sc := Scenario{
		Name: "harness/blackhole-in-unregistered-root",
		Seed: func(ctx context.Context, w *World) error {
			old = filepath.Join(w.Dir, "old-movies")
			if err := seedBlackholeWatching(ctx, w, old); err != nil {
				return err
			}
			// Only the root moves: the movie's own folder stays under the
			// registered root, so the catalog's root alone guards the watch.
			_, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE movies SET root_folder_path = ?`, old)
			return err
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			if _, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET status_messages = '[{"title":"Earlier","messages":["still here"]}]'`); err != nil {
				return err
			}
			return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, true, false)
		},
		Verify: func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
			var problems []Problem
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			if len(items) != 1 {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("the client lists %v, want Arrival kept", items)})
			}
			if b, err := os.ReadFile(filepath.Join(old, arrival1080.title, "movie.mkv")); err != nil || string(b) != libraryBytes {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("the file under the unregistered root changed: %q, %v", b, err)})
			}
			var state, messages string
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT state, status_messages FROM download_jobs`).Scan(&state, &messages); err != nil {
				return nil, err
			}
			if state != "downloading" || !strings.Contains(messages, "still here") || !strings.Contains(messages, "overlaps library root") {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("job %s with %s, want it downloading with both messages", state, messages)})
			}
			var blocked int
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM blocklist`).Scan(&blocked); err != nil {
				return nil, err
			}
			if blocked != 0 {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("a refused removal blocklisted %d releases", blocked)})
			}
			return problems, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 || len(out.Violations) != 0 || !errors.Is(out.RunErr, download.ErrWatchFolderInLibrary) {
		t.Fatalf("removals %d, violations %v, run %v; want the item kept and the removal refused", out.ClientRemovals, out.Violations, out.RunErr)
	}
}

// A movie whose path was changed without moving its files still has them
// catalogued where they were: a blackhole watching that old root, no
// longer registered or named by any movie, removes nothing.
func TestABlackholeWatchingWhereCataloguedFilesStayedRemovesNothing(t *testing.T) {
	var old, kept string
	sc := Scenario{
		Name: "harness/blackhole-over-catalogued-files",
		Seed: func(ctx context.Context, w *World) error {
			old = filepath.Join(w.Dir, "old-movies")
			if err := seedBlackholeWatching(ctx, w, old); err != nil {
				return err
			}
			// Inside the item the client would delete.
			kept = filepath.Join(old, arrival1080.title, "Arrival.mkv")
			if err := w.WriteFile(kept, libraryBytes); err != nil {
				return err
			}
			// The edit moved the movie, not its file.
			if _, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE movies SET root_folder_path = ?, path = ?`, w.Movies, filepath.Join(w.Movies, "Arrival (2016)")); err != nil {
				return err
			}
			_, err := w.Store.WriterDB().ExecContext(ctx, `INSERT INTO movie_files (movie_id, relative_path, path, size, date_added, quality_json, languages_json)
				SELECT id, 'Arrival.mkv', ?, ?, 't', '{}', '[]' FROM movies`, kept, len(libraryBytes))
			return err
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true)
		},
		Verify: func(ctx context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
			var problems []Problem
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			if len(items) != 1 {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("the client lists %v, want Arrival kept", items)})
			}
			for _, p := range []string{kept, filepath.Join(old, arrival1080.title, "movie.mkv")} {
				if b, err := os.ReadFile(p); err != nil || string(b) != libraryBytes {
					problems = append(problems, Problem{"blackhole", fmt.Sprintf("%s changed: %q, %v", p, b, err)})
				}
			}
			return problems, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 || len(out.Violations) != 0 || !errors.Is(out.RunErr, download.ErrWatchFolderInLibrary) {
		t.Fatalf("removals %d, violations %v, run %v; want the item kept and the removal refused", out.ClientRemovals, out.Violations, out.RunErr)
	}
}

// A movie's folder is the library whatever it holds: a blackhole watching
// where a movie's folder is, with no file catalogued there and its root
// elsewhere, removes nothing.
func TestABlackholeWatchingAMovieFolderRemovesNothing(t *testing.T) {
	var old string
	sc := Scenario{
		Name: "harness/blackhole-over-movie-folder",
		Seed: func(ctx context.Context, w *World) error {
			old = filepath.Join(w.Dir, "old-movies")
			if err := seedBlackholeWatching(ctx, w, old); err != nil {
				return err
			}
			_, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE movies SET root_folder_path = ?, path = ?`, w.Movies, filepath.Join(old, "Arrival (2016)"))
			return err
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true)
		},
		Verify: func(ctx context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			if len(items) != 1 {
				return []Problem{{"blackhole", fmt.Sprintf("the client lists %v, want Arrival kept", items)}}, nil
			}
			return nil, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 || len(out.Violations) != 0 || !errors.Is(out.RunErr, download.ErrWatchFolderInLibrary) {
		t.Fatalf("removals %d, violations %v, run %v; want the item kept and the removal refused", out.ClientRemovals, out.Violations, out.RunErr)
	}
}

// A root registered after the queue's check but before the removal is
// still the library: the check once the client is listed refuses, and the
// user's request gets that refusal, not a reported deletion. Nothing of the
// request is recorded: no blocklist entry, and the job stays queued as it
// was, with the refusal, through the next poll.
func TestARootRegisteredDuringTheRemovalStillRefusesIt(t *testing.T) {
	for _, blocklist := range []bool{false, true} {
		t.Run(fmt.Sprintf("blocklist=%v", blocklist), func(t *testing.T) {
			var later string
			sc := Scenario{
				Name: "harness/blackhole-root-registered-mid-removal",
				Seed: func(ctx context.Context, w *World) error {
					later = filepath.Join(w.Dir, "later-movies")
					return seedBlackholeWatching(ctx, w, later)
				},
				Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
				Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
					var once sync.Once
					var regErr error
					w.Client.setListed(func() {
						once.Do(func() {
							_, regErr = w.Store.WriterDB().ExecContext(ctx, `INSERT INTO root_folders (path, media_type, created_at, updated_at) VALUES (?, 'movie', 't', 't')`, later)
						})
					})
					defer w.Client.setListed(nil)
					err := svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, blocklist, true)
					if regErr != nil {
						return regErr
					}
					if !errors.Is(err, download.ErrWatchFolderInLibrary) {
						return fmt.Errorf("removal: %w, want it refused", err)
					}
					// The next poll keeps the refused job as it was.
					return poll(ctx, svc)
				},
				Verify: func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
					var problems []Problem
					items, err := w.Client.GetItems(ctx)
					if err != nil {
						return nil, err
					}
					if len(items) != 1 {
						problems = append(problems, Problem{"blackhole", fmt.Sprintf("the client lists %v, want Arrival kept", items)})
					}
					if b, err := os.ReadFile(filepath.Join(later, arrival1080.title, "movie.mkv")); err != nil || string(b) != libraryBytes {
						problems = append(problems, Problem{"blackhole", fmt.Sprintf("the file under the new root changed: %q, %v", b, err)})
					}
					var live int
					if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM download_jobs WHERE state NOT IN ('ignored', 'removed', 'gone')`).Scan(&live); err != nil {
						return nil, err
					}
					if live != 1 {
						problems = append(problems, Problem{"blackhole", fmt.Sprintf("%d live jobs, want the refused one still queued", live)})
					}
					var state, removal, messages string
					if err := st.ReaderDB().QueryRowContext(ctx, `SELECT state, removal, status_messages FROM download_jobs`).Scan(&state, &removal, &messages); err != nil {
						return nil, err
					}
					if state != "downloading" || removal != "" || !strings.Contains(messages, "Download kept in library") || !strings.Contains(messages, "library") {
						problems = append(problems, Problem{"blackhole", fmt.Sprintf("job %s, removal %q, messages %s; want it downloading, no removal authorised, and the refusal shown", state, removal, messages)})
					}
					var blocked int
					if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM blocklist`).Scan(&blocked); err != nil {
						return nil, err
					}
					if blocked != 0 {
						problems = append(problems, Problem{"blackhole", fmt.Sprintf("%d blocklist entries for a refused removal", blocked)})
					}
					return problems, nil
				},
			}
			out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
			if err != nil {
				t.Fatal(err)
			}
			if out.ClientRemovals != 0 || len(out.Violations) != 0 || out.RunErr != nil {
				t.Fatalf("removals %d, violations %v, run %v; want the item kept and the removal refused", out.ClientRemovals, out.Violations, out.RunErr)
			}
		})
	}
}

// A root registered while a blackhole removal deletes cannot commit
// between the removal's last look at the roots and its delete: it waits
// for the delete. Every root either commits before that look, and refuses
// the removal, or after the item is gone.
func TestARootCannotBeRegisteredWhileABlackholeRemovalDeletes(t *testing.T) {
	var later string
	sc := Scenario{
		Name: "harness/blackhole-root-registered-during-delete",
		Seed: func(ctx context.Context, w *World) error {
			later = filepath.Join(w.Dir, "later-movies")
			return seedBlackholeWatching(ctx, w, later)
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			var once sync.Once
			var registered <-chan error
			var during error
			w.Client.setRemoving(func() {
				once.Do(func() { registered, during = registerRootDuringDelete(ctx, w, later) })
			})
			defer w.Client.setRemoving(nil)
			if err := svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true); err != nil {
				return fmt.Errorf("removal: %w", err)
			}
			if registered == nil {
				return errors.New("the removal never reached the client's delete")
			}
			if during != nil {
				return during
			}
			if err := <-registered; err != nil {
				return fmt.Errorf("registering the root: %w", err)
			}
			return nil
		},
		Verify: func(ctx context.Context, _ *World, st *store.Store, _ *Step) ([]Problem, error) {
			var roots int
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM root_folders WHERE path = ?`, later).Scan(&roots); err != nil {
				return nil, err
			}
			if roots != 1 {
				return []Problem{{"blackhole", fmt.Sprintf("%d roots registered once the removal finished, want 1", roots)}}, nil
			}
			return nil, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 1 || len(out.Violations) != 0 || out.RunErr != nil {
		t.Fatalf("removals %d, violations %v, run %v; want the item removed before the root registered", out.ClientRemovals, out.Violations, out.RunErr)
	}
}

// registerRootDuringDelete, called from inside the client's delete,
// starts registering root as a library root and returns once that write
// is seen waiting for the store's one writer connection. It returns an
// error if the write commits while the delete is still running, or if
// the write is never seen waiting. The returned channel yields the
// write's result once the delete lets it through.
func registerRootDuringDelete(ctx context.Context, w *World, root string) (<-chan error, error) {
	db := w.Store.WriterDB()
	waits := db.Stats().WaitCount
	registered := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx, `INSERT INTO root_folders (path, media_type, created_at, updated_at) VALUES (?, 'movie', 't', 't')`, root)
		registered <- err
	}()
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-registered:
			done := make(chan error, 1)
			done <- err
			return done, fmt.Errorf("root %s registered while the removal was deleting the item: %v", root, err)
		case <-deadline:
			return registered, fmt.Errorf("registering root %s never waited for the store's writer while the removal deleted", root)
		case <-tick.C:
			if db.Stats().WaitCount > waits {
				return registered, nil
			}
		}
	}
}

// A removal whose request is cancelled while the blackhole deletes still
// holds the store's writes until the delete returns: the blackhole does
// not stop for the request, so a root must not commit beside it.
func TestACancelledRemovalHoldsRootsOffUntilTheDeleteReturns(t *testing.T) {
	var later string
	sc := Scenario{
		Name: "harness/blackhole-root-registered-during-cancelled-delete",
		Seed: func(ctx context.Context, w *World) error {
			later = filepath.Join(w.Dir, "later-movies")
			return seedBlackholeWatching(ctx, w, later)
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			var once sync.Once
			var registered <-chan error
			var during error
			w.Client.setRemoving(func() {
				once.Do(func() {
					// The request goes away while the delete runs.
					cancel()
					registered, during = registerRootDuringDelete(ctx, w, later)
				})
			})
			defer w.Client.setRemoving(nil)
			removal := svc.RemoveTrackedDownload(request, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true)
			if registered == nil {
				return fmt.Errorf("the removal never reached the client's delete: %v", removal)
			}
			// The request's own outcome may be its cancellation.
			if removal != nil && !errors.Is(removal, context.Canceled) {
				return fmt.Errorf("removal: %w", removal)
			}
			if during != nil {
				return during
			}
			if err := <-registered; err != nil {
				return fmt.Errorf("registering the root: %w", err)
			}
			return nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.RunErr != nil {
		t.Fatalf("run %v; want the root to wait for the delete", out.RunErr)
	}
}

// A blackhole item that stops being listed as ready while the user's
// blocklist entry is written, as one whose downloader marks it partial
// again, is not deleted: the removal lists the client again after the
// entry and finds nothing to remove.
func TestABlackholeItemThatLeavesTheListingDuringTheBlocklistWriteIsKept(t *testing.T) {
	var later string
	sc := Scenario{
		Name: "harness/blackhole-item-leaves-listing-mid-removal",
		Seed: func(ctx context.Context, w *World) error {
			later = filepath.Join(w.Dir, "later-movies")
			return seedBlackholeWatching(ctx, w, later)
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			var once sync.Once
			w.Client.setListed(func() { once.Do(func() { w.Client.SetItems() }) })
			defer w.Client.setListed(nil)
			var asked []string
			w.Client.setRemoving(func() { asked = append(asked, arrival1080.id) })
			defer w.Client.setRemoving(nil)
			if err := svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, true, true); err != nil {
				return fmt.Errorf("removal: %w", err)
			}
			if len(asked) != 0 {
				// A blackhole deletes by the ID's folder whether it lists it or not.
				return fmt.Errorf("the client was asked to remove %v, which it no longer listed as ready", asked)
			}
			return nil
		},
		Verify: func(ctx context.Context, _ *World, st *store.Store, _ *Step) ([]Problem, error) {
			var problems []Problem
			if b, err := os.ReadFile(filepath.Join(later, arrival1080.title, "movie.mkv")); err != nil || string(b) != libraryBytes {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("the item's file changed: %q, %v", b, err)})
			}
			var blocked int
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM blocklist`).Scan(&blocked); err != nil {
				return nil, err
			}
			if blocked != 1 {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("%d blocklist entries, want the user's one", blocked)})
			}
			return problems, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 || len(out.Violations) != 0 || out.RunErr != nil {
		t.Fatalf("removals %d, violations %v, run %v; want nothing removed", out.ClientRemovals, out.Violations, out.RunErr)
	}
}

// A queued blackhole item already gone from a watch folder overlapping the
// library has nothing to delete: removing it, with a blocklist entry, ends
// its job and records the entry rather than refusing over the overlap.
func TestAVanishedItemOfABlackholeOverTheLibraryLeavesTheQueue(t *testing.T) {
	sc := Scenario{
		Name:  "harness/blackhole-in-library-vanished-item",
		Seed:  func(ctx context.Context, w *World) error { return seedBlackholeWatching(ctx, w, w.Movies) },
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			w.Client.SetItems()
			return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, true, true)
		},
		Verify: func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
			var problems []Problem
			if b, err := os.ReadFile(filepath.Join(w.Movies, arrival1080.title, "movie.mkv")); err != nil || string(b) != libraryBytes {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("the library file changed: %q, %v", b, err)})
			}
			var live, blocked int
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM download_jobs WHERE state NOT IN ('ignored', 'removed', 'gone')`).Scan(&live); err != nil {
				return nil, err
			}
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM blocklist`).Scan(&blocked); err != nil {
				return nil, err
			}
			if live != 0 || blocked != 1 {
				problems = append(problems, Problem{"blackhole", fmt.Sprintf("%d live jobs and %d blocklist entries, want the job ended and the entry recorded", live, blocked)})
			}
			return problems, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 || len(out.Violations) != 0 || out.RunErr != nil {
		t.Fatalf("removals %d, violations %v, run %v; want the job ended without a removal", out.ClientRemovals, out.Violations, out.RunErr)
	}
}

// The Radarr queue answers a removal the library overlap refuses with a
// conflict naming why, not a server error, for one item and in bulk.
func TestTheQueueAPIAnswersALibraryOverlapRefusalWithAConflict(t *testing.T) {
	var single, bulk *httptest.ResponseRecorder
	sc := Scenario{
		Name:  "harness/blackhole-in-library-api",
		Seed:  func(ctx context.Context, w *World) error { return seedBlackholeWatching(ctx, w, w.Movies) },
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			cfg := config.Default()
			cfg.APIKey = snapshotAPIKey
			srv, err := v3.NewServer(v3.ServerConfig{Config: &cfg, Store: w.Store, Service: svc, Now: w.clock})
			if err != nil {
				return err
			}
			id := scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id)
			serve := func(method, target, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
				req.Header.Set("X-Api-Key", snapshotAPIKey)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				return rec
			}
			single = serve(http.MethodDelete, fmt.Sprintf("/api/v3/queue/%d?removeFromClient=true", id), "")
			bulk = serve(http.MethodDelete, "/api/v3/queue/bulk?removeFromClient=true", fmt.Sprintf(`{"ids":[%d,%d]}`, id, id+1))
			return nil
		},
		Verify: func(ctx context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
			items, err := w.Client.GetItems(ctx)
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, arrival1080.id) }) {
				return []Problem{{"blackhole", "the item was removed from a watch folder that is a library root"}}, nil
			}
			return nil, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.ClientRemovals != 0 || len(out.Violations) != 0 || out.RunErr != nil {
		t.Fatalf("removals %d, violations %v, run %v; want the item kept", out.ClientRemovals, out.Violations, out.RunErr)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{"single": single, "bulk": bulk} {
		if rec == nil || rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "library") {
			t.Errorf("%s delete: %v", name, rec)
		}
	}
}

// makeBlackholeOverDownloads makes the world's client a blackhole watching
// the downloads folder, which removes failed downloads.
func makeBlackholeOverDownloads(ctx context.Context, w *World) error {
	settings := domain.BlackholeSettings{Folder: w.Downloads, WatchFolder: w.Downloads, Protocol: domain.ProtocolTorrent}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	if _, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_clients SET kind = ?, settings_json = ?, remove_failed_downloads = 1 WHERE id = ?`,
		string(domain.DownloadClientKindBlackhole), string(raw), w.Client.cfg.ID); err != nil {
		return err
	}
	w.Client.cfg.Kind = domain.DownloadClientKindBlackhole
	w.Client.cfg.Settings = settings
	return nil
}

// A poll never removes an item from a blackhole, and does not fail over
// it: after an import, after a failure, or resuming a user's removal. A
// blackhole names no generation, so the poll cannot tell its item from a
// later one under the same ID and keeps it, saying so.
func TestAPollKeepsABlackholeItemOfUnknownGeneration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(ctx context.Context, w *World, svc *scheduler.Service) error
		state   string
		message string
		reason  string
	}{
		{
			name: "imported",
			setup: func(_ context.Context, w *World, _ *scheduler.Service) error {
				return arrival1080.offer(w, "movies", true)
			},
			state: "imported", message: "Download kept in client", reason: "no way to tell this download from a later one",
		},
		{
			name: "failed",
			setup: func(_ context.Context, w *World, _ *scheduler.Service) error {
				if err := arrival1080.write(w); err != nil {
					return err
				}
				item := w.CompletedItem(arrival1080.id, arrival1080.title, arrival1080.dir(w), w.Now.Add(arrival1080.addedAt), "movies", true)
				item.Status = download.ItemStatusFailed
				w.Client.SetItems(item)
				return nil
			},
			state: "failed", message: "Download kept in client", reason: "no way to tell this download from a later one",
		},
		{
			name: "user removal resumed",
			setup: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				added := w.Now.Add(arrival1080.addedAt)
				w.Client.SetItems(download.DownloadItem{
					DownloadID: arrival1080.id, Title: arrival1080.title, Category: "movies", Protocol: w.Client.Protocol(),
					Status: download.ItemStatusDownloading, OutputPath: arrival1080.dir(w), AddedAt: &added,
					TotalSize: 1000, RemainingSize: 600,
				})
				if err := poll(ctx, svc); err != nil {
					return err
				}
				// A user's removal cut short after it was authorised.
				_, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET state = 'removal_authorised', removal = 'user'`)
				return err
			},
			// Of unknown generation, it is never replayed: it ends refused,
			// the job in the queue as it was left, and the user asks again.
			state: "failed", message: "Download kept in client", reason: "is not retried by itself",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := Scenario{
				Name: "harness/blackhole-poll-" + tc.name,
				Seed: func(ctx context.Context, w *World) error {
					if _, err := addArrival(ctx, w); err != nil {
						return err
					}
					return makeBlackholeOverDownloads(ctx, w)
				},
				Configure: hardlinks(true),
				Setup:     tc.setup,
				Run: func(ctx context.Context, _ *World, svc *scheduler.Service) error {
					_, err := svc.RefreshMonitoredDownloads(ctx)
					return err
				},
				Verify: func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
					var problems []Problem
					items, err := w.Client.GetItems(ctx)
					if err != nil {
						return nil, err
					}
					if !slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, arrival1080.id) }) {
						problems = append(problems, Problem{"blackhole", "the poll removed a blackhole item of unknown generation"})
					}
					var state, messages string
					if err := st.ReaderDB().QueryRowContext(ctx, `SELECT state, status_messages FROM download_jobs`).Scan(&state, &messages); err != nil {
						return nil, err
					}
					if state != tc.state || !strings.Contains(messages, tc.message) || !strings.Contains(messages, tc.reason) {
						problems = append(problems, Problem{"blackhole", fmt.Sprintf("job %s with %s, want %s with %q saying %q", state, messages, tc.state, tc.message, tc.reason)})
					}
					return problems, nil
				},
			}
			out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
			if err != nil {
				t.Fatal(err)
			}
			if out.ClientRemovals != 0 || len(out.Violations) != 0 || out.RunErr != nil {
				t.Fatalf("removals %d, violations %v, run %v; want the item kept and the poll to succeed", out.ClientRemovals, out.Violations, out.RunErr)
			}
		})
	}
}
