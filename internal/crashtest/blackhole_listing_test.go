package crashtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// A removal from a blackhole that writes no blocklist entry has nothing to
// check before it but the removal itself: the watch folder is listed and
// inspected once, not once more ahead of a write that never comes.
func TestABlackholeRemovalWithoutABlocklistListsTheClientOnce(t *testing.T) {
	for _, blocklist := range []bool{false, true} {
		var listings atomic.Int32
		sc := Scenario{
			Name: "harness/blackhole-removal-listings",
			Seed: func(ctx context.Context, w *World) error {
				return seedBlackholeWatching(ctx, w, filepath.Join(w.Dir, "watch"))
			},
			Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
			Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				w.Client.setListed(func() { listings.Add(1) })
				defer w.Client.setListed(nil)
				return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, blocklist, true)
			},
			Verify: func(context.Context, *World, *store.Store, *Step) ([]Problem, error) { return nil, nil },
		}
		out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
		if err != nil {
			t.Fatal(err)
		}
		if out.RunErr != nil || out.ClientRemovals != 1 {
			t.Fatalf("blocklist %v: run %v, removals %d; want the item removed", blocklist, out.RunErr, out.ClientRemovals)
		}
		want := int32(1)
		if blocklist {
			want = 2 // checked before the blocklist entry, then again before the removal
		}
		if got := listings.Load(); got != want {
			t.Errorf("blocklist %v: the client was listed %d times for one removal, want %d", blocklist, got, want)
		}
	}
}

// A user's removal of an imported blackhole download refused because the
// watch folder is a library root keeps saying why after the next poll,
// whether or not completed downloads are removed: the poll's own reason
// for leaving the download does not replace it.
func TestTheLibraryRefusalOfARemovalOutlastsThePoll(t *testing.T) {
	for _, removeCompleted := range []bool{false, true} {
		var messages string
		sc := Scenario{
			Name: "harness/blackhole-refusal-after-poll",
			Seed: func(ctx context.Context, w *World) error {
				if err := seedBlackholeWatching(ctx, w, w.Movies); err != nil {
					return err
				}
				w.Client.cfg.RemoveCompletedDownloads = removeCompleted
				_, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = ? WHERE id = ?`, removeCompleted, w.Client.cfg.ID)
				return err
			},
			Setup: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				if err := poll(ctx, svc); err != nil {
					return err
				}
				items, err := w.Client.GetItems(ctx)
				if err != nil {
					return err
				}
				for i := range items {
					items[i].Status, items[i].RemainingSize = download.ItemStatusCompleted, 0
				}
				w.Client.SetItems(items...)
				_, err = w.Store.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET state = 'imported'`)
				return err
			},
			Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				err := svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true)
				if !errors.Is(err, download.ErrWatchFolderInLibrary) {
					return fmt.Errorf("remove = %v, want it refused", err)
				}
				if err := poll(ctx, svc); err != nil {
					return err
				}
				return w.Store.ReaderDB().QueryRowContext(ctx, `SELECT status_messages FROM download_jobs`).Scan(&messages)
			},
			Verify: func(context.Context, *World, *store.Store, *Step) ([]Problem, error) { return nil, nil },
		}
		out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
		if err != nil {
			t.Fatal(err)
		}
		if out.RunErr != nil || out.ClientRemovals != 0 {
			t.Fatalf("remove completed %v: run %v, removals %d", removeCompleted, out.RunErr, out.ClientRemovals)
		}
		if !strings.Contains(messages, "overlaps library root") {
			t.Errorf("remove completed %v: after the poll the job says %s, want why its removal was refused", removeCompleted, messages)
		}
	}
}

// A blackhole item a downloader writes to again is refused before the
// user's request records anything: no blocklist entry, no authorised
// removal, nothing deleted, however often the user asks. The item is the
// one a real blackhole lists for the folder being written to, by the ID
// it derives from that folder.
func TestARemovalOfABlackholeItemNotReadyRecordsNothing(t *testing.T) {
	var states []string
	var blocklisted int
	var itemID, video, marker string
	sc := Scenario{
		Name: "harness/blackhole-not-ready-records-nothing",
		Seed: func(ctx context.Context, w *World) error {
			watch := filepath.Join(w.Dir, "watch")
			if err := seedBlackholeWatching(ctx, w, watch); err != nil {
				return err
			}
			// The listed item's folder, being written to again.
			video = filepath.Join(watch, arrival1080.title, "movie.mkv")
			marker = filepath.Join(watch, arrival1080.title, "Subs", "en.srt.part")
			if err := w.WriteFile(marker, ""); err != nil {
				return err
			}
			real, err := download.NewClient(w.Client.cfg)
			if err != nil {
				return err
			}
			items, err := real.GetItems(ctx)
			if err != nil {
				return err
			}
			if len(items) != 1 || items[0].Status != download.ItemStatusDownloading {
				return fmt.Errorf("a blackhole over the watch folder lists %+v, want the one folder, downloading", items)
			}
			itemID = items[0].DownloadID
			w.Client.SetItems(items[0])
			return nil
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			for range 2 {
				err := svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, itemID), true, true, true)
				if !errors.Is(err, download.ErrItemNotReady) {
					return fmt.Errorf("remove = %v, want it refused as not ready", err)
				}
				var state, removal string
				if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT state, removal FROM download_jobs`).Scan(&state, &removal); err != nil {
					return err
				}
				states = append(states, state+"/"+removal)
			}
			return w.Store.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM blocklist`).Scan(&blocklisted)
		},
		Verify: func(context.Context, *World, *store.Store, *Step) ([]Problem, error) {
			var problems []Problem
			for p, want := range map[string]string{video: libraryBytes, marker: ""} {
				if b, err := os.ReadFile(p); err != nil || string(b) != want {
					problems = append(problems, Problem{"blackhole", fmt.Sprintf("%s after the refusals: %q, %v; want it kept as it was", p, b, err)})
				}
			}
			return problems, nil
		},
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Violations) != 0 {
		t.Fatalf("violations: %v", out.Violations)
	}
	if out.RunErr != nil || out.ClientRemovals != 0 || blocklisted != 0 {
		t.Fatalf("run %v, removals %d, blocklist entries %d; want the request refused with nothing recorded", out.RunErr, out.ClientRemovals, blocklisted)
	}
	if len(states) != 2 {
		t.Fatalf("job after each refusal %v, want two refusals", states)
	}
	for _, s := range states {
		if s != "downloading/" {
			t.Fatalf("job after each refusal %v, want it downloading with no removal", states)
		}
	}
}

// A user's removal with a blocklist of a blackhole item that a downloader
// starts writing to again during the request is refused and records no
// blocklist entry: the entry is recorded only with a removal (one that goes
// ahead is blocklisted, as TestABlackholeDeleteThatRefusesRecordsNoBlocklistEntry
// shows).
func TestABlocklistEntryIsRecordedOnlyWithTheBlackholeRemoval(t *testing.T) {
	var blocklisted int
	var removeErr error
	sc := Scenario{
		Name: "harness/blackhole-blocklist-with-removal",
		Seed: func(ctx context.Context, w *World) error {
			watch := filepath.Join(w.Dir, "watch")
			if err := seedBlackholeWatching(ctx, w, watch); err != nil {
				return err
			}
			return w.WriteFile(filepath.Join(watch, arrival1080.id, "movie.mkv"), "video")
		},
		Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
		Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
			// From the request's second listing on, the item is written to
			// again.
			var listings atomic.Int32
			w.Client.setListed(func() {
				if listings.Add(1) == 2 {
					if err := w.WriteFile(filepath.Join(w.Dir, "watch", arrival1080.id, "movie.mkv.part"), ""); err != nil {
						panic(err)
					}
				}
			})
			defer w.Client.setListed(nil)
			removeErr = svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, true, true)
			return w.Store.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM blocklist`).Scan(&blocklisted)
		},
		Verify: func(context.Context, *World, *store.Store, *Step) ([]Problem, error) { return nil, nil },
	}
	out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.RunErr != nil {
		t.Fatal(out.RunErr)
	}
	if out.ClientRemovals != 0 || !errors.Is(removeErr, download.ErrItemNotReady) || blocklisted != 0 {
		t.Fatalf("remove = %v, removals %d, blocklist entries %d; want the removal refused and no entry", removeErr, out.ClientRemovals, blocklisted)
	}
}

// A refusal raised by the blackhole's delete itself, after the request's
// own checks passed, records no blocklist entry either, and leaves the job
// failed with no removal, as a refused removal leaves any job never
// imported; a removal that goes ahead records the entry.
func TestABlackholeDeleteThatRefusesRecordsNoBlocklistEntry(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		var blocklisted int
		var state, removal string
		var removeErr error
		sc := Scenario{
			Name: "harness/blackhole-delete-refuses-blocklist",
			Seed: func(ctx context.Context, w *World) error {
				watch := filepath.Join(w.Dir, "watch")
				if err := seedBlackholeWatching(ctx, w, watch); err != nil {
					return err
				}
				return w.WriteFile(filepath.Join(watch, arrival1080.id, "movie.mkv"), "video")
			},
			Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
			Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				if refuse {
					w.Client.setRefuseRemoval(fmt.Errorf("delete: %w", download.ErrItemNotReady))
				}
				removeErr = svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, true, true)
				if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT state, removal FROM download_jobs`).Scan(&state, &removal); err != nil {
					return err
				}
				return w.Store.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM blocklist`).Scan(&blocklisted)
			},
			Verify: func(context.Context, *World, *store.Store, *Step) ([]Problem, error) { return nil, nil },
		}
		out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
		if err != nil {
			t.Fatal(err)
		}
		if out.RunErr != nil {
			t.Fatal(out.RunErr)
		}
		if refuse {
			if !download.RemovalRefused(removeErr) || out.ClientRemovals != 0 || blocklisted != 0 || state+"/"+removal != "failed/" {
				t.Fatalf("refused delete: remove = %v, removals %d, blocklist entries %d, job %s/%s; want it refused, nothing recorded, the job failed as left", removeErr, out.ClientRemovals, blocklisted, state, removal)
			}
			continue
		}
		if removeErr != nil || out.ClientRemovals != 1 || blocklisted != 1 {
			t.Fatalf("delete: remove = %v, removals %d, blocklist entries %d; want it removed and blocklisted", removeErr, out.ClientRemovals, blocklisted)
		}
	}
}

// A blackhole delete that fails before removing anything (its first unlink
// denied, say) records no blocklist entry; one that removed part of the
// item before failing records the user's entry.
func TestABlackholeDeleteThatRemovedNothingRecordsNoBlocklistEntry(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"nothing removed": {download.NothingRemoved(fmt.Errorf("%w: remove blackhole item: permission denied", download.ErrRequestFailed)), 0},
		"part removed":    {fmt.Errorf("%w: remove blackhole item: stopped part-way", download.ErrRequestFailed), 1},
	} {
		t.Run(name, func(t *testing.T) {
			var blocklisted int
			var removeErr error
			sc := Scenario{
				Name: "harness/blackhole-delete-outcome-blocklist",
				Seed: func(ctx context.Context, w *World) error {
					watch := filepath.Join(w.Dir, "watch")
					if err := seedBlackholeWatching(ctx, w, watch); err != nil {
						return err
					}
					return w.WriteFile(filepath.Join(watch, arrival1080.id, "movie.mkv"), "video")
				},
				Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
				Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
					w.Client.setRefuseRemoval(tc.err)
					removeErr = svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, true, true)
					return w.Store.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM blocklist`).Scan(&blocklisted)
				},
				Verify: func(context.Context, *World, *store.Store, *Step) ([]Problem, error) { return nil, nil },
			}
			out, _, err := Run(context.Background(), t.TempDir(), sc, 0)
			if err != nil {
				t.Fatal(err)
			}
			if out.RunErr != nil {
				t.Fatal(out.RunErr)
			}
			if removeErr == nil || blocklisted != tc.want {
				t.Fatalf("remove = %v, blocklist entries %d; want the failure and %d entries", removeErr, blocklisted, tc.want)
			}
		})
	}
}
