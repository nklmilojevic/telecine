package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
)

// Telling qBittorrent an import finished moves the torrent to its
// post-import category, out of the listing that proves the removal. With
// completed-download removal on, the removal is tried first; an item that
// is removed is never marked.
func TestAnImportedDownloadIsRemovedBeforeItIsMarkedImported(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			w.client.markMovesOut = true
			w.removals(true, false)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			if removed := w.client.snapshotRemoved(); len(removed) != 1 {
				t.Fatalf("removed %v, want the imported download removed", removed)
			}
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v, want a removed download left unmarked", marked)
			}
			if got := w.rows(`SELECT state FROM download_jobs`); len(got) != 1 || fmt.Sprint(got[0]["state"]) != "removed" {
				t.Fatalf("jobs %v, want removed", got)
			}
		})
	}
}

// An imported download that stays in its client is marked imported once.
func TestAnImportedDownloadThatStaysIsMarkedOnce(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			for range 2 {
				if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
					t.Fatal(err)
				}
			}
			if marked, removed := w.client.snapshotMarked(), w.client.snapshotRemoved(); len(marked) != 1 || len(removed) != 0 {
				t.Fatalf("marked %v, removed %v; want marked once and kept", marked, removed)
			}
		})
	}
}

// A TV import that commits its episode but leaves a video it could not
// match keeps the download and says why. Its episode's import is announced
// all the same, and the warning survives the unknown-generation notice.
func TestATVImportKeptForAnUnmatchedVideoAnnouncesItsEpisodeAndKeepsItsWarning(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	w.removals(true, false)
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, title); err != nil {
		t.Fatal(err)
	}
	w.video(title)
	seedFakeVideoFile(t, filepath.Join(w.dl, title, "Fallout.S03E09.1080p.WEB-DL.x264-GRP.mkv"), "no such episode", w.time().Add(-time.Minute))
	w.list(w.item(title, download.ItemStatusCompleted, nil))
	for range 2 {
		if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.rows(`SELECT relative_path FROM episode_files`); len(got) != 1 {
		t.Fatalf("episode files %v, want the episode committed", got)
	}
	var downloads int
	for _, n := range w.notes.take() {
		if n["type"] == "download" {
			downloads++
		}
	}
	if downloads != 1 {
		t.Fatalf("%d download notifications, want the committed episode announced once", downloads)
	}
	queue := w.svc.ListTVQueue()
	if len(queue) != 1 {
		t.Fatalf("queue %+v, want the kept download", queue)
	}
	var titles []string
	for _, msg := range queue[0].StatusMessages {
		titles = append(titles, msg.Title)
	}
	if strings.Join(titles, ",") != "Import blocked,Download kept in client" {
		t.Fatalf("messages %+v, want the import warning and the unknown-generation notice", queue[0].StatusMessages)
	}
	if removed := w.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v", removed)
	}
}

// A committed import whose cleanup did not finish is found unfinished from
// its media's file journal, not from the job's message alone: when that
// message was never written, the next poll still retries the cleanup and
// keeps the download until it finishes.
func TestUnfinishedImportCleanupIsFoundFromTheJournal(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot, dlDir := filepath.Join(tmp, "movies"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	row := seedMockDownloadClientRow(t, st, "nzbget")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	relDir := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	srcVid := filepath.Join(relDir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	seedFakeVideoFile(t, srcVid, "arrival", now.Add(-2*time.Minute))
	resolved, err := filepath.EvalSymlinks(relDir)
	if err != nil {
		t.Fatal(err)
	}
	blocked := true
	cfg := importer.DefaultConfig()
	cfg.ReadinessAge, cfg.SampleMinDuration = 5*time.Second, time.Second
	cfg.Clock = func() time.Time { return now }
	cfg.FS = hookfs.CrossDevice(resolved, func(op, from, _ string) error {
		if op == "remove" && filepath.Base(from) == filepath.Base(srcVid) && blocked {
			return &os.PathError{Op: "remove", Path: from, Err: os.ErrPermission}
		}
		return nil
	})
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Name: row.Name, Enabled: true}}
	added := now.Add(-time.Hour)
	client.setItems(download.DownloadItem{
		DownloadID: "ARRIVAL-1", AddedAt: &added, Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", Category: "movies",
		Protocol: domain.ProtocolUsenet, Status: download.ItemStatusCompleted, TotalSize: 2000, OutputPath: relDir, CanMoveFiles: true,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		Prober: &stubSchedulerProber{}, Importer: importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
		AllowedDownloadDirs: []string{dlDir}, RootFolders: []string{movieRoot}, ReadinessAge: 5 * time.Second,
		SampleMinDuration: time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 1 {
		t.Fatalf("first poll = %+v, %v; want the cleanup blocked", res, err)
	}
	// The cleanup message was lost: the commit made the job imported, and
	// the write after it did not happen.
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET status_messages = '[]'`); err != nil {
		t.Fatal(err)
	}
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 1 {
		t.Fatalf("poll without the message = %+v, %v; want the cleanup still blocked", res, err)
	}
	if q := svc.TrackedDownloads(); len(q) != 1 || len(q[0].StatusMessages) != 1 || q[0].StatusMessages[0].Title != "Import cleanup unfinished" {
		t.Fatalf("queue %+v, want the unfinished cleanup shown again", q)
	}
	blocked = false
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 0 {
		t.Fatalf("poll after the fault = %+v, %v; want the cleanup finished", res, err)
	}
	if _, err := os.Stat(srcVid); !os.IsNotExist(err) {
		t.Fatalf("source after the cleanup: %v, want it gone", err)
	}
}

// A download the client lists as queued shows as queued, though its job is
// bound to the item and counts as downloading.
func TestAQueuedClientItemShowsQueued(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			it := w.item(title, download.ItemStatusQueued, w.at(0))
			w.list(it)
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			var states []domain.TrackedDownloadState
			if m.name == "movie" {
				for _, td := range w.svc.TrackedDownloads() {
					states = append(states, td.State)
				}
			} else {
				for _, td := range w.svc.ListTVQueue() {
					states = append(states, td.State)
				}
			}
			if len(states) != 1 || states[0] != domain.TrackedDownloadStateQueued {
				t.Fatalf("queue states %v, want queued", states)
			}
		})
	}
}

// A TV import that committed but whose source cleanup keeps failing stays
// blocked on later polls, and its download is neither marked nor removed;
// once the cleanup can run, the next poll finishes it and removes the
// proven download once.
func TestATVImportsUnfinishedCleanupIsRetriedUntilItFinishes(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	row := seedMockDownloadClientRow(t, st, "nzbget")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, row.ID); err != nil {
		t.Fatal(err)
	}
	const title = "Severance.S01E01.1080p.WEB-DL.x264-GRP"
	seedTVGrab(t, st, series.ID, row.ID, "SEV-1", title, episodes[0].ID)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	relDir := filepath.Join(dlDir, title)
	srcVid := filepath.Join(relDir, title+".mkv")
	seedFakeVideoFile(t, srcVid, "severance", now.Add(-2*time.Minute))
	resolved, err := filepath.EvalSymlinks(relDir)
	if err != nil {
		t.Fatal(err)
	}
	blocked := true
	cfg := importer.DefaultConfig()
	cfg.ReadinessAge, cfg.SampleMinDuration = 5*time.Second, time.Second
	cfg.Clock = func() time.Time { return now }
	cfg.FS = hookfs.CrossDevice(resolved, func(op, from, _ string) error {
		if op == "remove" && filepath.Base(from) == filepath.Base(srcVid) && blocked {
			return &os.PathError{Op: "remove", Path: from, Err: os.ErrPermission}
		}
		return nil
	})
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Name: row.Name, Enabled: true, RemoveCompletedDownloads: true}}
	added := now.Add(-time.Hour)
	client.setItems(download.DownloadItem{
		DownloadID: "SEV-1", AddedAt: &added, Title: title, Category: "tv", Protocol: domain.ProtocolUsenet,
		Status: download.ItemStatusCompleted, TotalSize: 2000, OutputPath: relDir, CanMoveFiles: true, CanBeRemoved: true,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
		Prober: &stubSchedulerProber{}, Importer: importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
		AllowedDownloadDirs: []string{dlDir}, RootFolders: []string{tvRoot}, ReadinessAge: 5 * time.Second,
		SampleMinDuration: time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	for poll := 1; poll <= 2; poll++ {
		if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 1 || res.Imported != 0 {
			t.Fatalf("poll %d with the cleanup failing = %+v, %v; want it blocked", poll, res, err)
		}
		if marked, removed := client.snapshotMarked(), client.snapshotRemoved(); len(marked) != 0 || len(removed) != 0 {
			t.Fatalf("poll %d: marked %v, removed %v; want the client untouched", poll, marked, removed)
		}
		if q := svc.ListTVQueue(); len(q) != 1 || !slices.ContainsFunc(q[0].StatusMessages, func(m domain.TrackedDownloadStatusMessage) bool {
			return m.Title == "Import cleanup unfinished"
		}) {
			t.Fatalf("poll %d: queue %+v, want the unfinished cleanup shown", poll, q)
		}
	}
	blocked = false
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 || res.Blocked != 0 {
		t.Fatalf("poll after the fault = %+v, %v; want the import finished", res, err)
	}
	if removed := client.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removed %v, want the proven download removed once", removed)
	}
	if _, err := os.Stat(srcVid); !os.IsNotExist(err) {
		t.Fatalf("source after the cleanup: %v, want it gone", err)
	}
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	if removed := client.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removed %v after another poll, want one removal", removed)
	}
}

// Movies and TV each follow their own completed-download handling: with
// one on and the other off, one poll imports only the enabled media's
// download and leaves the other's job completed.
func TestCompletedDownloadHandlingIsPerMedia(t *testing.T) {
	for _, movieOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("movies=%v", movieOn), func(t *testing.T) {
			w := newGoldenWorld(t, goldenMovie)
			_, series, _ := seedTestSeriesAndEpisodes(t, w.st, filepath.Join(w.base, "tv"), "Fallout", 424823, 1, 1)
			w.series = series
			for key, on := range map[string]bool{"mediamanagement": movieOn, "tv_mediamanagement": !movieOn} {
				w.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, ?, 't')
					ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, key, fmt.Sprintf(`{"enableCompletedDownloadHandling":%v}`, on))
			}
			movie, episode := goldenMovie.title("1080p.WEB-DL.x264", 1), goldenTV.title("1080p.WEB-DL.x264", 1)
			if err := goldenMovie.grab(w, movie); err != nil {
				t.Fatal(err)
			}
			if err := goldenTV.grab(w, episode); err != nil {
				t.Fatal(err)
			}
			w.video(movie)
			w.video(episode)
			tvItem := w.item(episode, download.ItemStatusCompleted, w.at(time.Minute))
			tvItem.Category = "tv"
			w.list(w.item(movie, download.ItemStatusCompleted, w.at(0)), tvItem)
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			states := map[string]string{}
			for _, r := range w.rows(`SELECT media_type, state FROM download_jobs`) {
				states[fmt.Sprint(r["media_type"])] = fmt.Sprint(r["state"])
			}
			want := map[bool]string{true: "imported", false: "completed"}
			if states["movie"] != want[movieOn] || states["series"] != want[!movieOn] {
				t.Fatalf("job states %v, want movie %s and series %s", states, want[movieOn], want[!movieOn])
			}
		})
	}
}

// A removal the client refuses for now leaves the job authorised, and the
// item unmarked: marking a qBittorrent item moves it out of the listing the
// next poll retries the removal from.
func TestAFailedRemovalOfAFreshImportIsRetriedNotMarked(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			w.client.markMovesOut = true
			w.client.removeErr = errors.New("connection reset")
			w.removals(true, false)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			_, _ = w.svc.RefreshMonitoredDownloads(w.ctx)
			if marked := w.client.snapshotMarked(); len(marked) != 0 {
				t.Fatalf("marked %v after the removal failed, want the item left listed", marked)
			}
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			if removed := w.client.snapshotRemoved(); len(removed) != 1 {
				t.Fatalf("removed %v, want the retried removal to reach the item", removed)
			}
			if got := w.rows(`SELECT state FROM download_jobs`); len(got) != 1 || fmt.Sprint(got[0]["state"]) != "removed" {
				t.Fatalf("jobs %v, want removed", got)
			}
		})
	}
}

// unfinishedCleanupWorld is a client listing completed TV downloads, one
// per episode, whose source removal fails while blocked[downloadID].
type unfinishedCleanupWorld struct {
	st      *store.Store
	svc     *scheduler.Service
	client  *mockDownloadClient
	srcs    map[string]string
	blocked map[string]bool
	// removing, when set, runs as the cleanup removes a download's source.
	removing func(id string)
}

func newUnfinishedCleanupWorld(t *testing.T, removeCompleted bool, ids ...string) *unfinishedCleanupWorld {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, len(ids))
	row := seedMockDownloadClientRow(t, st, "nzbget")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = ? WHERE id = ?`, removeCompleted, row.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dlDir)
	if err != nil {
		t.Fatal(err)
	}
	w := &unfinishedCleanupWorld{st: st, srcs: map[string]string{}, blocked: map[string]bool{}}
	var items []download.DownloadItem
	added := now.Add(-time.Hour)
	for i, id := range ids {
		title := fmt.Sprintf("Severance.S01E%02d.1080p.WEB-DL.x264-GRP", i+1)
		seedTVGrab(t, st, series.ID, row.ID, id, title, episodes[i].ID)
		relDir := filepath.Join(dlDir, title)
		w.srcs[id] = filepath.Join(relDir, title+".mkv")
		seedFakeVideoFile(t, w.srcs[id], "severance"+id, now.Add(-2*time.Minute))
		items = append(items, download.DownloadItem{
			DownloadID: id, AddedAt: &added, Title: title, Category: "tv", Protocol: domain.ProtocolUsenet,
			Status: download.ItemStatusCompleted, TotalSize: 2000, OutputPath: relDir, CanMoveFiles: true, CanBeRemoved: true,
		})
	}
	cfg := importer.DefaultConfig()
	cfg.ReadinessAge, cfg.SampleMinDuration = 5*time.Second, time.Second
	cfg.Clock = func() time.Time { return now }
	cfg.FS = hookfs.CrossDevice(resolved, func(op, from, _ string) error {
		for id, src := range w.srcs {
			if op == "remove" && filepath.Base(from) == filepath.Base(src) && w.blocked[id] {
				return &os.PathError{Op: "remove", Path: from, Err: os.ErrPermission}
			}
			if op == "remove" && filepath.Base(from) == filepath.Base(src) && w.removing != nil {
				w.removing(id)
			}
		}
		return nil
	})
	w.client = &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Name: row.Name, Enabled: true, RemoveCompletedDownloads: removeCompleted}}
	w.client.setItems(items...)
	w.svc, err = scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return w.client, nil },
		Prober: &stubSchedulerProber{}, Importer: importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
		AllowedDownloadDirs: []string{dlDir}, RootFolders: []string{tvRoot}, ReadinessAge: 5 * time.Second,
		SampleMinDuration: time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// An import whose cleanup commit was recorded but whose warning was not
// written, and whose cleanup then finishes at the next poll, counts as
// imported and is marked once, as any import that finishes.
func TestARecoveredCleanupWithoutItsWarningFinishesTheImport(t *testing.T) {
	ctx := context.Background()
	w := newUnfinishedCleanupWorld(t, false, "SEV-1")
	w.blocked["SEV-1"] = true
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 1 {
		t.Fatalf("first poll = %+v, %v; want the cleanup blocked", res, err)
	}
	if _, err := w.st.WriterDB().ExecContext(ctx, `UPDATE download_jobs SET status_messages = '[]'`); err != nil {
		t.Fatal(err)
	}
	w.blocked["SEV-1"] = false
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 || res.Blocked != 0 {
		t.Fatalf("poll after the fault = %+v, %v; want the import finished", res, err)
	}
	if marked := w.client.snapshotMarked(); len(marked) != 1 {
		t.Fatalf("marked %v, want the finished import marked once", marked)
	}
	if _, err := os.Stat(w.srcs["SEV-1"]); !os.IsNotExist(err) {
		t.Fatalf("source after the cleanup: %v, want it gone", err)
	}
}

// One download's unfinished cleanup is not another's: an earlier import of
// the same series still listed in the client shows no warning, is not
// counted blocked, and is not counted or marked again when the later
// download's cleanup finishes.
func TestAnotherDownloadsUnfinishedCleanupIsNotThisImports(t *testing.T) {
	ctx := context.Background()
	w := newUnfinishedCleanupWorld(t, false, "SEV-1", "SEV-2")
	w.blocked["SEV-2"] = true
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 || res.Blocked != 1 {
		t.Fatalf("first poll = %+v, %v; want SEV-1 imported and SEV-2's cleanup blocked", res, err)
	}
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 0 || res.Blocked != 1 {
		t.Fatalf("second poll = %+v, %v; want only SEV-2 blocked", res, err)
	}
	for _, q := range w.svc.ListTVQueue() {
		warned := slices.ContainsFunc(q.StatusMessages, func(m domain.TrackedDownloadStatusMessage) bool { return m.Title == "Import cleanup unfinished" })
		if warned != (q.ID == "SEV-2") {
			t.Fatalf("queue entry %s warns of unfinished cleanup: %v; want only SEV-2", q.ID, warned)
		}
	}
	w.blocked["SEV-2"] = false
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 || res.Blocked != 0 {
		t.Fatalf("poll after the fault = %+v, %v; want only SEV-2 finished", res, err)
	}
	if marked := w.client.snapshotMarked(); !slices.Equal(marked, []string{"SEV-1", "SEV-2"}) {
		t.Fatalf("marked %v, want each download marked once", marked)
	}
}

// A source cleanup that failed and is retried is unfinished cleanup, not a
// file kept: once the retry finishes, the queue says nothing was kept.
func TestARetriedSourceCleanupIsNotReportedAsAFileKept(t *testing.T) {
	ctx := context.Background()
	w := newUnfinishedCleanupWorld(t, false, "SEV-1")
	w.blocked["SEV-1"] = true
	if _, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	w.blocked["SEV-1"] = false
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 {
		t.Fatalf("poll after the fault = %+v, %v; want the import finished", res, err)
	}
	queue := w.svc.ListTVQueue()
	if len(queue) != 1 || queue[0].ID != "SEV-1" {
		t.Fatalf("queue %+v, want the recovered download", queue)
	}
	for _, q := range queue {
		if len(q.StatusMessages) != 0 {
			t.Fatalf("queue entry %s says %+v once its cleanup finished, want nothing", q.ID, q.StatusMessages)
		}
	}
}

// movieCleanupWorld is a client listing one completed movie download whose
// source removal fails while blocked.
type movieCleanupWorld struct {
	svc     *scheduler.Service
	client  *mockDownloadClient
	src     string
	item    download.DownloadItem
	blocked bool
}

func newMovieCleanupWorld(t *testing.T, removeCompleted bool) *movieCleanupWorld {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot, dlDir := filepath.Join(tmp, "movies"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	row := seedMockDownloadClientRow(t, st, "nzbget")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = ? WHERE id = ?`, removeCompleted, row.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	relDir := filepath.Join(dlDir, "Arrival.2016.1080p.WEB-DL.x264-GRP")
	w := &movieCleanupWorld{src: filepath.Join(relDir, "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv"), blocked: true}
	seedFakeVideoFile(t, w.src, "arrival", now.Add(-2*time.Minute))
	resolved, err := filepath.EvalSymlinks(relDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := importer.DefaultConfig()
	cfg.ReadinessAge, cfg.SampleMinDuration = 5*time.Second, time.Second
	cfg.Clock = func() time.Time { return now }
	cfg.FS = hookfs.CrossDevice(resolved, func(op, from, _ string) error {
		if op == "remove" && filepath.Base(from) == filepath.Base(w.src) && w.blocked {
			return &os.PathError{Op: "remove", Path: from, Err: os.ErrPermission}
		}
		return nil
	})
	w.client = &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Name: row.Name, Enabled: true, RemoveCompletedDownloads: removeCompleted}}
	added := now.Add(-time.Hour)
	w.item = download.DownloadItem{
		DownloadID: "ARRIVAL-1", AddedAt: &added, Title: "Arrival.2016.1080p.WEB-DL.x264-GRP", Category: "movies",
		Protocol: domain.ProtocolUsenet, Status: download.ItemStatusCompleted, TotalSize: 2000, OutputPath: relDir,
		CanMoveFiles: true, CanBeRemoved: true,
	}
	w.client.setItems(w.item)
	w.svc, err = scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return w.client, nil },
		Prober: &stubSchedulerProber{}, Importer: importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
		AllowedDownloadDirs: []string{dlDir}, RootFolders: []string{movieRoot}, ReadinessAge: 5 * time.Second,
		SampleMinDuration: time.Second, Clock: func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// A movie import's unfinished cleanup is retried from the journal's own
// record, even when the client now lists the download somewhere it may not
// be imported from: the cleanup finishes, and the download, unproven where
// the client lists it, stays.
func TestAMovieCleanupFinishesWhateverPathTheClientListsNow(t *testing.T) {
	ctx := context.Background()
	w := newMovieCleanupWorld(t, true)
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 1 {
		t.Fatalf("first poll = %+v, %v; want the cleanup blocked", res, err)
	}
	w.blocked = false
	moved := w.item
	moved.OutputPath = "/elsewhere/Arrival.2016.1080p.WEB-DL.x264-GRP"
	w.client.setItems(moved)
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 0 || res.Imported != 1 {
		t.Fatalf("poll with the item listed elsewhere = %+v, %v; want the cleanup finished", res, err)
	}
	if _, err := os.Stat(w.src); !os.IsNotExist(err) {
		t.Fatalf("source after the cleanup: %v, want it gone", err)
	}
	if removed := w.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v, want the download unproven where the client lists it kept", removed)
	}
}

// A source removal recovery refused, because the file there is no longer
// the one the import placed, is not cleanup left to retry: the import
// finishes, and the refusal keeps the download.
func TestARefusedMovieSourceRemovalKeepsTheDownloadButFinishesTheImport(t *testing.T) {
	ctx := context.Background()
	w := newMovieCleanupWorld(t, true)
	if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 1 {
		t.Fatalf("first poll = %+v, %v; want the cleanup blocked", res, err)
	}
	w.blocked = false
	// The source waits for its removal set aside in the download; a
	// different file there now is not the one the import placed.
	held, err := filepath.Glob(filepath.Join(filepath.Dir(w.src), ".telecine-source-*", filepath.Base(w.src)))
	if err != nil || len(held) != 1 {
		t.Fatalf("held source = %v, %v; want one", held, err)
	}
	if err := os.WriteFile(held[0], []byte("a different file, put there since the import"), 0o644); err != nil {
		t.Fatal(err)
	}
	for poll := 1; poll <= 2; poll++ {
		res, err := w.svc.RefreshMonitoredDownloads(ctx)
		if err != nil || res.Blocked != 0 {
			t.Fatalf("poll %d after the refusal = %+v, %v; want nothing blocked", poll, res, err)
		}
		if want := map[int]int{1: 1, 2: 0}[poll]; res.Imported != want {
			t.Fatalf("poll %d imported %d, want %d", poll, res.Imported, want)
		}
	}
	kept := false
	for _, p := range []string{held[0], w.src} {
		if got, err := os.ReadFile(p); err == nil && string(got) == "a different file, put there since the import" {
			kept = true
		}
	}
	if !kept {
		t.Fatal("the refused source is gone, want it kept in the download")
	}
	if removed := w.client.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("removed %v, want the download kept for the refused source", removed)
	}
	q := w.svc.TrackedDownloads()
	if len(q) != 1 || !slices.ContainsFunc(q[0].StatusMessages, func(m domain.TrackedDownloadStatusMessage) bool { return m.Title == "Download kept in client" }) ||
		slices.ContainsFunc(q[0].StatusMessages, func(m domain.TrackedDownloadStatusMessage) bool {
			return m.Title == "Import cleanup unfinished" || m.Title == "Post-commit cleanup failed"
		}) {
		t.Fatalf("queue %+v, want the download kept in its client and no unfinished cleanup", q)
	}
}

// A recovered import whose download the client replaced under the same ID
// while the cleanup finished is not marked imported: marking it (a
// qBittorrent post-import category) would take the replacement out of the
// listing. Removal on or off, the item is rechecked before it is marked.
func TestARecoveredImportIsNotMarkedOnAReplacementOfItsDownload(t *testing.T) {
	for _, removeCompleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("removal %v", removeCompleted), func(t *testing.T) {
			ctx := context.Background()
			w := newUnfinishedCleanupWorld(t, removeCompleted, "SEV-1")
			w.blocked["SEV-1"] = true
			if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Blocked != 1 {
				t.Fatalf("first poll = %+v, %v; want the cleanup blocked", res, err)
			}
			w.blocked["SEV-1"] = false
			w.removing = func(string) {
				w.client.mu.Lock()
				defer w.client.mu.Unlock()
				readded := time.Now().Add(time.Minute)
				w.client.items[0].AddedAt = &readded
			}
			if res, err := w.svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 {
				t.Fatalf("recovery poll = %+v, %v; want the import finished", res, err)
			}
			if marked, removed := w.client.snapshotMarked(), w.client.snapshotRemoved(); len(marked) != 0 || len(removed) != 0 {
				t.Fatalf("marked %v, removed %v; want the replacement untouched", marked, removed)
			}
		})
	}
}
