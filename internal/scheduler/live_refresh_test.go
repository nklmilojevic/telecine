package scheduler_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

type slowCountingDownloadClient struct {
	mockDownloadClient
	calls       atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	delay       time.Duration
	enteredCh   chan struct{}
	releaseCh   chan struct{}
}

func (c *slowCountingDownloadClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	c.calls.Add(1)
	cur := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		prev := c.maxInFlight.Load()
		if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if c.enteredCh != nil {
		select {
		case c.enteredCh <- struct{}{}:
		default:
		}
	}
	if c.releaseCh != nil {
		select {
		case <-c.releaseCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else if c.delay > 0 {
		time.Sleep(c.delay)
	}
	return c.mockDownloadClient.GetItems(ctx)
}

// Serialize pollDownloadClients and avoid running full imports inside 4s HTTP queue refresh.
func TestPollDownloadClientsSerializedAndLiveRefreshSkipsDiskImport(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Dune", 2021, 438631, "tt1160419")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srcVideo := filepath.Join(dlDir, "Dune.2021.1080p.WEB-DL.x264-GRP.mkv")
	seedFakeVideoFile(t, srcVideo, "fake-video-payload", now.Add(-2*time.Minute))

	client := &slowCountingDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		},
		delay: 40 * time.Millisecond,
	}
	client.setItems(download.DownloadItem{
		DownloadID:    "DL-SER-1",
		Title:         "Dune.2021.1080p.WEB-DL.x264-GRP",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		ClientStatus:  "downloading",
		TotalSize:     1000,
		RemainingSize: 400,
		OutputPath:    srcVideo,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return client, nil
		},
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{rootDir},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Part A: Concurrent RefreshMonitoredDownloads calls must be serialized by the poll gate
	// and all three polls must actually execute without error.
	var wg sync.WaitGroup
	pollErrs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, pollErrs[idx] = svc.RefreshMonitoredDownloads(ctx)
		}(i)
	}
	wg.Wait()
	for i, perr := range pollErrs {
		if perr != nil {
			t.Fatalf("poll %d failed: %v", i, perr)
		}
	}
	if got := client.calls.Load(); got != 3 {
		t.Fatalf("GetItems call count = %d, want 3", got)
	}
	if got := client.maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent GetItems in pollDownloadClients = %d, want 1", got)
	}

	// Part B: Transition download to Completed and call RefreshActiveDownloadsIfStale:
	// it must update tracked status/progress WITHOUT performing disk import!
	client.setItems(download.DownloadItem{
		DownloadID:    "DL-SER-1",
		Title:         "Dune.2021.1080p.WEB-DL.x264-GRP",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusCompleted,
		ClientStatus:  "completed",
		TotalSize:     1000,
		RemainingSize: 0,
		OutputPath:    srcVideo,
	})
	svc.RefreshActiveDownloadsIfStale(ctx, 0)

	files, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("RefreshActiveDownloadsIfStale must NOT import files to disk, got %d movie_files", len(files))
	}
	tracked := svc.TrackedDownloads()
	if len(tracked) != 1 || tracked[0].SizeLeft != 0 {
		t.Fatalf("expected updated live progress (SizeLeft=0), got %+v", tracked)
	}

	// Part C: While a full RefreshMonitoredDownloads holds the poll gate, RefreshActiveDownloadsIfStale
	// must skip immediately rather than blocking on the poll gate.
	client.delay = 0
	client.enteredCh = make(chan struct{}, 1)
	client.releaseCh = make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() {
		releaseOnce.Do(func() { close(client.releaseCh) })
	}
	pollDone := make(chan struct{})
	liveDone := make(chan struct{})
	var liveStarted atomic.Bool
	var pollErr error
	go func() {
		defer close(pollDone)
		_, pollErr = svc.RefreshMonitoredDownloads(ctx)
	}()
	t.Cleanup(func() {
		unblock()
		select {
		case <-pollDone:
		case <-time.After(2 * time.Second):
		}
		if liveStarted.Load() {
			select {
			case <-liveDone:
			case <-time.After(2 * time.Second):
			}
		}
	})

	select {
	case <-client.enteredCh:
	case <-pollDone:
		t.Fatalf("full poll exited before entering GetItems (err=%v)", pollErr)
	case <-time.After(2 * time.Second):
		unblock()
		t.Fatalf("timed out waiting for full poll to enter GetItems")
	}

	waitCtx, cancelWait := context.WithCancel(ctx)
	waiting := make(chan error, 1)
	go func() {
		_, err := svc.RefreshMonitoredDownloads(waitCtx)
		waiting <- err
	}()
	cancelWait()
	select {
	case err := <-waiting:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled poll waiting behind full poll = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled poll did not return while full poll held the gate")
	}

	liveStarted.Store(true)
	go func() {
		defer close(liveDone)
		svc.RefreshActiveDownloadsIfStale(ctx, 0)
	}()
	select {
	case <-liveDone:
	case <-time.After(200 * time.Millisecond):
		unblock()
		t.Fatalf("RefreshActiveDownloadsIfStale blocked for >200ms while the poll gate was held")
	}

	unblock()
	select {
	case <-pollDone:
		if pollErr != nil {
			t.Fatalf("full poll failed: %v", pollErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for full poll to complete")
	}

	// Full poll should now have completed the import.
	filesAfter, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie after full poll: %v", err)
	}
	if len(filesAfter) != 1 {
		t.Fatalf("expected 1 movie file after full RefreshMonitoredDownloads, got %d", len(filesAfter))
	}
}

// RefreshActiveDownloadsIfStale must poll clients first and update already-linked tracked items
// without loading unrelated movie_files rows (a corrupted movie_files row must not break progress updates).
func TestRefreshActiveDownloadsIfStaleSkipsUnrelatedMovieFileReads(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	movieRoot := filepath.Join(tmp, "movies")
	for _, d := range []string{tvRoot, movieRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "TV-LIVE-FASTPATH-1",
		Title:         "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 800,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{tvRoot, movieRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Full poll links the TV download.
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("initial RefreshMonitoredDownloads: %v", err)
	}

	// Insert an unrelated movie_files row with corrupt quality_json; loadAllMovies would fail on it.
	if _, err := st.WriterDB().ExecContext(ctx, `
		INSERT INTO movie_files (movie_id, relative_path, path, size, date_added, quality_json, media_info_json, languages_json)
		VALUES (?, 'Arrival.mkv', ?, 100, ?, '{not-valid-json', '{}', '[]')
	`, movieRow.ID, filepath.Join(movieRoot, "Arrival (2016)", "Arrival.mkv"), baseNow.Format(time.RFC3339)); err != nil {
		t.Fatalf("insert corrupt movie_files row: %v", err)
	}

	// Advance client download progress and invoke lightweight refresh.
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "TV-LIVE-FASTPATH-1",
		Title:         "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 200,
	})
	nowNano.Store(baseNow.Add(10 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 {
		t.Fatalf("tvQueue len = %d, want 1", len(tvQueue))
	}
	if tvQueue[0].SizeLeft != 200 {
		t.Fatalf("expected live progress updated to SizeLeft=200 despite corrupt movie_files row, got %d", tvQueue[0].SizeLeft)
	}
}

// If ListEpisodesBySeries fails for a newly discovered external TV download during live refresh,
// refresh must NOT commit incomplete linkage (positive SeriesID with empty EpisodeIDs) and must
// NOT cache the failed read; once episodes can be read again, linkage completes cleanly.
func TestRefreshActiveDownloadsIfStaleDoesNotCommitIncompleteEpisodeLinkageOnQueryFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	movieRoot := filepath.Join(tmp, "movies")
	for _, d := range []string{tvRoot, movieRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	_, _ = seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	activeMovieItem := download.DownloadItem{
		DownloadID:    "MOVIE-KEEP-ACTIVE-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-GRP",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 700,
	}
	newTVItem := download.DownloadItem{
		DownloadID:    "TV-EP-ERR-1",
		Title:         "Severance.S01E01.1080p.WEB-DL.x264-GRP",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 500,
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(activeMovieItem)

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{tvRoot, movieRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Track activeMovieItem so HasActiveDownloads() is true and RefreshActiveDownloadsIfStale runs.
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("initial RefreshMonitoredDownloads: %v", err)
	}

	// Now a new external TV download appears while ListEpisodesBySeries fails.
	dlClient.setItems(activeMovieItem, newTVItem)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET season_number = 'corrupt' WHERE id = ?`, epRows[0].ID); err != nil {
		t.Fatalf("corrupt episodes.season_number: %v", err)
	}

	nowNano.Store(baseNow.Add(5 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	// Must NOT have committed a tracked entry with SeriesID > 0 and empty EpisodeIDs.
	for _, q := range svc.ListTVQueue() {
		if q.ID == "TV-EP-ERR-1" {
			t.Fatalf("must not commit incomplete episode linkage after ListEpisodesBySeries failure: %+v", q)
		}
	}

	// Restore valid season_number and retry live refresh: linkage must now succeed with both SeriesID and EpisodeIDs.
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET season_number = 1 WHERE id = ?`, epRows[0].ID); err != nil {
		t.Fatalf("restore episodes.season_number: %v", err)
	}
	nowNano.Store(baseNow.Add(15 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 {
		t.Fatalf("expected 1 linked TV queue item after recovery, got %+v", tvQueue)
	}
	if tvQueue[0].SeriesID != seriesRow.ID || len(tvQueue[0].EpisodeIDs) != 1 || tvQueue[0].EpisodeIDs[0] != epRows[0].ID {
		t.Fatalf("expected SeriesID=%d EpisodeIDs=[%d], got %+v", seriesRow.ID, epRows[0].ID, tvQueue[0])
	}
}

// Live refresh must apply progress from a responsive first client immediately rather than
// buffering it until a slow second client exhausts the refresh context deadline.
func TestRefreshActiveDownloadsAppliesHealthyClientDespiteSlowClient(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(movieRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, _ = seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	fastRow := seedMockDownloadClientRow(t, st, "fast-client")
	slowRow := seedMockDownloadClientRow(t, st, "slow-client")

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	fastClient := &blockingMockDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: fastRow.ID, Name: fastRow.Name, Enabled: true, Priority: 1},
		},
	}
	fastClient.setItems(download.DownloadItem{
		DownloadID:    "FAST-DL-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-GRP",
		Category:      "movies",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 800,
	})

	var blockSlow atomic.Bool
	slowEntered := make(chan struct{})
	releaseSlow := make(chan struct{})
	slowClient := &blockingMockDownloadClient{
		mockDownloadClient: mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: slowRow.ID, Name: slowRow.Name, Enabled: true, Priority: 2},
		},
	}
	slowClient.onGetItems = func(callCtx context.Context) ([]download.DownloadItem, error) {
		if blockSlow.Load() {
			select {
			case <-slowEntered:
			default:
				close(slowEntered)
			}
			select {
			case <-releaseSlow:
				return nil, nil
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
		}
		return nil, nil
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			if cfg.ID == fastRow.ID {
				return fastClient, nil
			}
			return slowClient, nil
		},
		RootFolders: []string{movieRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		t.Fatal(err)
	}

	// Seed queue with initial RemainingSize=800.
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("seed poll: %v", err)
	}

	// Advance progress on fast client to RemainingSize=200 while slow client blocks until released.
	fastClient.setItems(download.DownloadItem{
		DownloadID:    "FAST-DL-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-GRP",
		Category:      "movies",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 200,
	})
	blockSlow.Store(true)
	nowNano.Store(baseNow.Add(15 * time.Second).UnixNano())

	shortCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		svc.RefreshActiveDownloadsIfStale(shortCtx, 2*time.Second)
	}()

	// Wait until slowClient is confirmed blocked inside GetItems.
	select {
	case <-slowEntered:
	case <-time.After(2 * time.Second):
		close(releaseSlow)
		t.Fatalf("timed out waiting for slowClient.GetItems to block")
	}

	// Observe fast-client progress strictly WHILE slowClient is still blocked.
	deadline := time.Now().Add(2 * time.Second)
	observed := false
	for time.Now().Before(deadline) {
		queue := svc.TrackedDownloads()
		if len(queue) == 1 && queue[0].ID == "FAST-DL-1" && queue[0].SizeLeft == 200 {
			observed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-refreshDone:
		t.Fatalf("RefreshActiveDownloadsIfStale returned before slowClient was unblocked")
	default:
	}
	close(releaseSlow)
	select {
	case <-refreshDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for RefreshActiveDownloadsIfStale to finish after releasing slowClient")
	}
	if !observed {
		t.Fatalf("expected fast client SizeLeft=200 to be observable while slowClient was still blocked; final queue=%+v", svc.TrackedDownloads())
	}

	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET priority = 2 WHERE id = ?`, fastRow.ID); err != nil {
		t.Fatal(err)
	}
	slowClient.onGetItems = func(callCtx context.Context) ([]download.DownloadItem, error) {
		<-callCtx.Done()
		return nil, callCtx.Err()
	}
	fastClient.setItems(download.DownloadItem{
		DownloadID: "FAST-DL-1", Category: "movies", Status: download.ItemStatusDownloading,
		TotalSize: 1000, RemainingSize: 100,
	})
	nowNano.Store(baseNow.Add(30 * time.Second).UnixNano())
	refreshCtx, cancelRefresh := context.WithTimeout(ctx, 2*time.Second)
	defer cancelRefresh()
	svc.RefreshActiveDownloadsIfStale(refreshCtx, 2*time.Second)
	if queue := svc.TrackedDownloads(); len(queue) != 1 || queue[0].SizeLeft != 100 {
		t.Fatalf("first client's timeout prevented the later client from updating progress: %+v", queue)
	}
}

// RefreshActiveDownloadsIfStale must update tracked TV download progress
// without rebuilding the full TV decision state (quality profiles, custom formats, blocklist).
func TestRefreshActiveDownloadsIfStaleRefreshesTVWithoutRebuildingDecisionState(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	qp, seriesRow, epRows := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	var nowNano atomic.Int64
	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowNano.Store(baseNow.UnixNano())

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "TV-LIVE-PROG-1",
		Title:         "Severance.S01E01.1080p.WEB-DL.x264-LIVE",
		Category:      "tv",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     1000,
		RemainingSize: 600,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{tvRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Seed the active download via an initial full poll so HasActiveDownloads() is true.
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("initial RefreshMonitoredDownloads: %v", err)
	}

	// Now corrupt quality_profiles.items_json so loadTVDecisionState would fail if called,
	// proving refreshActiveDownloadStatus does not rebuild the full TV decision state.
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE quality_profiles SET items_json = '{corrupt' WHERE id = ?`, qp.ID); err != nil {
		t.Fatalf("corrupt quality_profiles: %v", err)
	}

	// Update existing download progress and introduce a second untracked TV download.
	dlClient.setItems(
		download.DownloadItem{
			DownloadID:    "TV-LIVE-PROG-1",
			Title:         "Severance.S01E01.1080p.WEB-DL.x264-LIVE",
			Category:      "tv",
			Protocol:      domain.ProtocolTorrent,
			Status:        download.ItemStatusDownloading,
			TotalSize:     1000,
			RemainingSize: 250,
		},
		download.DownloadItem{
			DownloadID:    "TV-LIVE-PROG-2",
			Title:         "Severance.S01E02.1080p.WEB-DL.x264-LIVE2",
			Category:      "tv",
			Protocol:      domain.ProtocolTorrent,
			Status:        download.ItemStatusDownloading,
			TotalSize:     2000,
			RemainingSize: 1500,
		},
	)
	nowNano.Store(baseNow.Add(5 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 2 {
		t.Fatalf("expected 2 tracked TV queue items after lightweight refresh, got %d (%+v)", len(tvQueue), tvQueue)
	}
	byID := make(map[string]scheduler.TrackedTVDownload, len(tvQueue))
	for _, item := range tvQueue {
		byID[item.ID] = item
	}
	if got := byID["TV-LIVE-PROG-1"]; got.SizeLeft != 250 {
		t.Fatalf("TV-LIVE-PROG-1 SizeLeft = %d, want 250", got.SizeLeft)
	}
	if got := byID["TV-LIVE-PROG-2"]; got.SeriesID != seriesRow.ID || len(got.EpisodeIDs) != 1 || got.EpisodeIDs[0] != epRows[1].ID || got.SizeLeft != 1500 {
		t.Fatalf("unexpected TV-LIVE-PROG-2 linkage/progress: %+v (want series=%d ep=%d sizeLeft=1500)", got, seriesRow.ID, epRows[1].ID)
	}
}

// RefreshActiveDownloadsIfStale must NOT transition a failed client item
// to terminal TrackedDownloadStateFailed; terminal failure handling (state transition, blocklist,
// failed history) belongs to the full RefreshMonitoredDownloads poll.
func TestRefreshActiveDownloadsIfStaleLeavesTerminalFailureToFullPoll(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	movieRoot := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(movieRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, movieRoot, "Arrival", 2016, 329865, "tt2543164")
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	var nowNano atomic.Int64
	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowNano.Store(baseNow.UnixNano())

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "MOVIE-FAIL-DEFER-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-FAIL",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusDownloading,
		TotalSize:     2000,
		RemainingSize: 1000,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			return dlClient, nil
		},
		RootFolders: []string{movieRoot},
		Clock:       func() time.Time { return time.Unix(0, nowNano.Load()).UTC() },
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("initial RefreshMonitoredDownloads: %v", err)
	}

	// Client reports failure before the next full poll.
	dlClient.setItems(download.DownloadItem{
		DownloadID:    "MOVIE-FAIL-DEFER-1",
		Title:         "Arrival.2016.1080p.WEB-DL.x264-FAIL",
		Protocol:      domain.ProtocolTorrent,
		Status:        download.ItemStatusFailed,
		Message:       "CRC check failed",
		TotalSize:     2000,
		RemainingSize: 1000,
	})
	nowNano.Store(baseNow.Add(5 * time.Second).UnixNano())
	svc.RefreshActiveDownloadsIfStale(ctx, 2*time.Second)

	if !svc.HasActiveDownloads() {
		t.Fatalf("expected HasActiveDownloads() == true before full poll handles failure")
	}
	tracked := svc.TrackedDownloads()
	if len(tracked) != 1 {
		t.Fatalf("tracked len = %d, want 1", len(tracked))
	}
	if tracked[0].State.IsTerminal() {
		t.Fatalf("lightweight refresh must not transition to terminal state %q", tracked[0].State)
	}
	if tracked[0].ClientStatus != string(download.ItemStatusFailed) {
		t.Fatalf("expected ClientStatus=%q propagated on lightweight refresh, got %q", download.ItemStatusFailed, tracked[0].ClientStatus)
	}

	// Verify no failed history or blocklist written yet.
	histBefore, err := st.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: movieRow.ID, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(histBefore) != 0 {
		t.Fatalf("expected 0 history events before full poll, got %d", len(histBefore))
	}
	blBefore, err := st.ReadQueries().ListBlocklistByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(blBefore) != 0 {
		t.Fatalf("expected 0 blocklist entries before full poll, got %+v", blBefore)
	}

	// Full poll now executes terminal failure handling: Failed state + failed history + blocklist.
	nowNano.Store(baseNow.Add(10 * time.Second).UnixNano())
	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("full RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Failed != 1 {
		t.Fatalf("pollRes.Failed = %d, want 1", pollRes.Failed)
	}
	trackedAfter := svc.TrackedDownloads()
	if len(trackedAfter) != 1 || trackedAfter[0].State != domain.TrackedDownloadStateFailed {
		t.Fatalf("expected TrackedDownloadStateFailed after full poll, got %+v", trackedAfter)
	}
	histAfter, err := st.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: movieRow.ID, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	foundFailed := false
	for _, h := range histAfter {
		if h.EventType == string(domain.HistoryEventFailed) {
			foundFailed = true
		}
	}
	if !foundFailed {
		t.Fatalf("expected HistoryEventFailed recorded by full poll, got %+v", histAfter)
	}
	blAfter, err := st.ReadQueries().ListBlocklistByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	matchedBlocklist := 0
	for _, b := range blAfter {
		if b.SourceTitle == "Arrival.2016.1080p.WEB-DL.x264-FAIL" {
			matchedBlocklist++
		}
	}
	if matchedBlocklist != 1 {
		t.Fatalf("expected 1 matching blocklist entry after full poll, got %d (%+v)", matchedBlocklist, blAfter)
	}
}

// A new item in the client's movie category becomes a movie job on live
// refresh even when the TV catalog cannot be read: its category places it.
func TestLiveRefreshTracksAMovieCategoryItemWithoutTheTVCatalog(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	seedTestProfileAndMovie(t, w.st, filepath.Join(w.base, "movies"), "Dune", 2021, 438631, "tt1160419")
	tvTitle := goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, tvTitle); err != nil {
		t.Fatal(err)
	}
	movie := w.item("Dune.2021.1080p.WEB-DL.x264-GRP", download.ItemStatusDownloading, w.at(0))
	movie.Category = "movies"
	w.list(w.item(tvTitle, download.ItemStatusDownloading, w.at(0)), movie)
	w.exec(`UPDATE series SET genres_json = '{'`)

	w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0)
	rows := w.rows(`SELECT media_type FROM download_jobs WHERE download_id = '` + goldenHash(movie.Title) + `'`)
	if len(rows) != 1 || rows[0]["media_type"] != "movie" {
		t.Fatalf("jobs of the movie item = %v, want one movie job", rows)
	}
}
