package scheduler_test

import (
	"context"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// recategorisingClient moves an item marked imported into a category the
// poll does not list, as qBittorrent's post-import category does.
type recategorisingClient struct {
	*mockDownloadClient
}

func (c *recategorisingClient) MarkItemAsImported(ctx context.Context, id string) error {
	_ = c.mockDownloadClient.MarkItemAsImported(ctx, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.items[:0]
	for _, it := range c.items {
		if it.DownloadID != id {
			kept = append(kept, it)
		}
	}
	c.items = kept
	return nil
}

// A completed download the poll removes is removed before it would take
// a post-import category that hides it from the listing the removal
// rechecks.
func TestACompletedDownloadIsRemovedBeforeItsPostImportCategory(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			w.removals(true, false)
			c := &recategorisingClient{mockDownloadClient: w.client.mockDownloadClient}
			svc, err := scheduler.NewService(scheduler.ServiceConfig{
				Store: w.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return c, nil },
				RootFolders: []string{w.base + "/movies", w.base + "/tv"}, AllowedDownloadDirs: []string{w.dl}, Prober: &stubSchedulerProber{},
				ReadinessAge: 5 * time.Second, Clock: w.time,
			}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.Stop)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if _, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			if removed := c.snapshotRemoved(); len(removed) != 1 {
				t.Fatalf("removed = %v, want the imported download removed", removed)
			}
			if rows := w.rows(`SELECT state FROM download_jobs`); len(rows) != 1 || rows[0]["state"] != "removed" {
				t.Fatalf("jobs = %v, want removed", rows)
			}
		})
	}
}
