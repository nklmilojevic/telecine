package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Wire per-series free space into TV scheduler evaluation and honor explicit zero reserve.
func TestTVFreeSpaceLimitRejectsInsufficientSpaceAndHonorsZeroReserve(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	const releaseSize = int64(50 * 1024 * 1024) // 50 MiB
	var backendURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test.org4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-SPACE</title>
  <guid>guid-space-1</guid>
  <enclosure url="%s/download/space.torrent" length="%d" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="1"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="dddddddddddddddddddddddddddddddddddddddd"/>
</item>
</channel></rss>`, backendURL, releaseSize))
	}))
	defer backend.Close()
	backendURL = backend.URL
	seedTorznabIndexer(t, st, "space-idx", backendURL, 25)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	// Start with 60 MiB available (< 50 MiB release + 100 MiB default reserve,
	// >= 50 MiB release + 0 MiB reserve) and verify the probe targets seriesRow.Path.
	var availBytes atomic.Int64
	availBytes.Store(60 * 1024 * 1024)
	var (
		probedMu    sync.Mutex
		probedPaths []string
	)
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			RootFolders: []string{tvRoot},
			Clock:       func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(path string) (int64, error) {
			probedMu.Lock()
			probedPaths = append(probedPaths, path)
			probedMu.Unlock()
			return availBytes.Load(), nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default 100 MiB reserve with 60 MiB available for a 50 MiB release: remaining (10 MiB) < 100 MiB -> rejected.
	grabbed, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries default reserve: %v", err)
	}
	if grabbed != 0 {
		t.Fatalf("expected 0 grabs with default 100 MiB reserve and 60 MiB free for 50 MiB release, got %d", grabbed)
	}
	probedMu.Lock()
	gotPaths := append([]string(nil), probedPaths...)
	probedMu.Unlock()
	wantSeriesPath := filepath.Clean(seriesRow.Path)
	if len(gotPaths) == 0 {
		t.Fatalf("expected free-space provider to be invoked for series %q", wantSeriesPath)
	}
	for _, p := range gotPaths {
		if p != wantSeriesPath {
			t.Fatalf("free-space probe path = %q, want selected series path %q", p, wantSeriesPath)
		}
	}

	// 2. Explicit zero reserve (minimumFreeSpaceWhenImporting=0) must STILL reject when available
	// space is below releaseSize (distinguishing zero reserve from skipping the space check),
	// then approve once 60 MiB is restored (remaining 10 MiB >= 0).
	tvZeroReserve, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenImporting": false,
		"minimumFreeSpaceWhenImporting":   0,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvZeroReserve),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	availBytes.Store(releaseSize - 1024*1024) // 49 MiB < 50 MiB release
	grabbedTooSmall, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries zero reserve insufficient space: %v", err)
	}
	if grabbedTooSmall != 0 {
		t.Fatalf("expected 0 grabs with explicit zero reserve when available (%d) < releaseSize (%d), got %d", availBytes.Load(), releaseSize, grabbedTooSmall)
	}

	availBytes.Store(60 * 1024 * 1024)
	grabbedZero, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries zero reserve: %v", err)
	}
	if grabbedZero != 1 {
		t.Fatalf("expected 1 grab with explicit zero reserve and 60 MiB free for 50 MiB release, got %d (reason=%s)", grabbedZero, decision.RejectionMinimumFreeSpace)
	}
}

func TestTVSearchUsesGrabFreeSpaceSwitchSeparatelyFromImportSwitch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	const releaseSize = 50 * 1024 * 1024 // 50 MiB
	var backendURL string
	var guidSeq atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test/ann4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
			return
		}
		n := guidSeq.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-GRABSW%d</title>
  <guid>guid-grabsw-%d</guid>
  <enclosure url="%s/download/grabsw-%d.torrent" length="%d" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="1"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="%040d"/>
</item>
</channel></rss>`, n, n, backendURL, n, releaseSize, n)
	}))
	defer backend.Close()
	backendURL = backend.URL
	seedTorznabIndexer(t, st, "grabsw-idx", backendURL, 25)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	// Only 10 MiB free (< 50 MiB release size).
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			RootFolders: []string{tvRoot},
			Clock:       func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			return 10 * 1024 * 1024, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Combination 1: skipFreeSpaceCheckWhenGrabbing=false, skipFreeSpaceCheckWhenImporting=true
	// -> grab-time check is ENABLED, so low space must REJECT the grab.
	cfgRejectGrab, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenGrabbing":  false,
		"skipFreeSpaceCheckWhenImporting": true,
		"minimumFreeSpaceWhenImporting":   100,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(cfgRejectGrab),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	grabbed1, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries (grab=false, import=true): %v", err)
	}
	if grabbed1 != 0 {
		t.Fatalf("expected 0 grabs when skipFreeSpaceCheckWhenGrabbing=false and skipFreeSpaceCheckWhenImporting=true, got %d", grabbed1)
	}

	// Combination 2: skipFreeSpaceCheckWhenGrabbing=true, skipFreeSpaceCheckWhenImporting=false
	// -> grab-time check is SKIPPED, so low space must APPROVE the grab.
	cfgAllowGrab, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenGrabbing":  true,
		"skipFreeSpaceCheckWhenImporting": false,
		"minimumFreeSpaceWhenImporting":   100,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(cfgAllowGrab),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	grabbed2, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries (grab=true, import=false): %v", err)
	}
	if grabbed2 != 1 {
		t.Fatalf("expected 1 grab when skipFreeSpaceCheckWhenGrabbing=true and skipFreeSpaceCheckWhenImporting=false, got %d", grabbed2)
	}
}

//   - TV import space check is enforced independently of skipFreeSpaceCheckWhenGrabbing.
//   - A disk-space measurement error fails closed with ErrInsufficientDiskSpace instead of
//     silently bypassing the reserve.
func TestTVImportFreeSpaceFailsClosedOnMeasurementErrorAndEnforcesReserveWhenGrabChecksDisabled(t *testing.T) {
	t.Run("enforces import reserve when grab checks are disabled", func(t *testing.T) {
		ctx := context.Background()
		tmp := t.TempDir()
		tvRoot := filepath.Join(tmp, "tv")
		dlDir := filepath.Join(tmp, "downloads")
		for _, d := range []string{tvRoot, dlDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		st := openTestStore(t, tmp)
		_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
		dlRow := seedMockDownloadClientRow(t, st, "qbit")

		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		tvMM, _ := json.Marshal(map[string]any{
			"copyUsingHardlinks":              false,
			"skipFreeSpaceCheckWhenGrabbing":  true,
			"skipFreeSpaceCheckWhenImporting": false,
			"minimumFreeSpaceWhenImporting":   100, // 100 MiB reserve
		})
		if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
			Key:       "tv_mediamanagement",
			ValueJson: string(tvMM),
			UpdatedAt: now.Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}

		epSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-LOWSPACE.mkv")
		seedFakeVideoFile(t, epSrc, "video-bytes", now.Add(-2*time.Minute))

		dlClient := &mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		}
		dlClient.setItems(download.DownloadItem{
			DownloadID: "TV-LOWSPACE-1",
			Title:      "Severance.S01E01.1080p.WEB-DL.x264-LOWSPACE",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1000,
			OutputPath: epSrc,
		})

		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			return 50 << 20, nil // 50 MiB < 100 MiB reserve
		}))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := svc.DownloadedEpisodesScan(ctx, epSrc, 0); !errors.Is(err, scheduler.ErrInsufficientDiskSpace) {
			t.Fatalf("DownloadedEpisodesScan err = %v, want ErrInsufficientDiskSpace", err)
		}
		pollRes, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("RefreshMonitoredDownloads: %v", err)
		}
		if pollRes.Imported != 0 || pollRes.Blocked != 1 {
			t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1", pollRes)
		}
	})

	t.Run("fails closed when free-space measurement returns an error", func(t *testing.T) {
		ctx := context.Background()
		tmp := t.TempDir()
		tvRoot := filepath.Join(tmp, "tv")
		dlDir := filepath.Join(tmp, "downloads")
		for _, d := range []string{tvRoot, dlDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		st := openTestStore(t, tmp)
		_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
		dlRow := seedMockDownloadClientRow(t, st, "qbit")

		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		epSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-STATERR.mkv")
		seedFakeVideoFile(t, epSrc, "video-bytes", now.Add(-2*time.Minute))

		dlClient := &mockDownloadClient{
			cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
		}
		dlClient.setItems(download.DownloadItem{
			DownloadID: "TV-STATERR-1",
			Title:      "Severance.S01E01.1080p.WEB-DL.x264-STATERR",
			Category:   "tv",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			TotalSize:  1000,
			OutputPath: epSrc,
		})

		probeErr := errors.New("statfs permission denied")
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			return 0, probeErr
		}))
		if err != nil {
			t.Fatal(err)
		}

		_, scanErr := svc.DownloadedEpisodesScan(ctx, epSrc, 0)
		if !errors.Is(scanErr, scheduler.ErrInsufficientDiskSpace) || !errors.Is(scanErr, probeErr) {
			t.Fatalf("DownloadedEpisodesScan err = %v, want wrapping ErrInsufficientDiskSpace and probeErr", scanErr)
		}

		pollRes, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			t.Fatalf("RefreshMonitoredDownloads: %v", err)
		}
		if pollRes.Imported != 0 || pollRes.Blocked != 1 {
			t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1 on free-space probe error", pollRes)
		}
	})
}

// validateTVImportFreeSpace must charge video bytes for copies (explicit copy mode or cross-device
// EXDEV fallback), not for same-filesystem hardlinks/renames, while retaining the reserve for all modes.
func TestTVImportFreeSpaceChargesCopiesNotSameFilesystemHardlinksOrRenames(t *testing.T) {
	const (
		fileSizeBytes = 4 << 20   // 4 MiB media file
		availBytes    = 2 << 20   // 2 MiB free (< 4 MiB file, > 1 MiB reserve)
		lowAvailBytes = 512 << 10 // 512 KiB free (< 1 MiB reserve)
		reserveMB     = 1         // 1 MiB reserve
	)
	payload := strings.Repeat("A", fileSizeBytes)

	cases := []struct {
		name            string
		hardlinkEnabled bool
		canMoveFiles    bool
		sameFS          bool
		avail           int64
		wantImported    int
		wantBlocked     int
	}{
		{
			name:            "same-filesystem hardlink charges 0 media bytes and succeeds",
			hardlinkEnabled: true,
			canMoveFiles:    false,
			sameFS:          true,
			avail:           availBytes,
			wantImported:    1,
			wantBlocked:     0,
		},
		{
			name:            "same-filesystem move charges 0 media bytes and succeeds",
			hardlinkEnabled: false,
			canMoveFiles:    true,
			sameFS:          true,
			avail:           availBytes,
			wantImported:    1,
			wantBlocked:     0,
		},
		{
			name:            "cross-filesystem hardlink EXDEV fallback charges copy bytes and blocks",
			hardlinkEnabled: true,
			canMoveFiles:    false,
			sameFS:          false,
			avail:           availBytes,
			wantImported:    0,
			wantBlocked:     1,
		},
		{
			name:            "explicit copy mode on same filesystem charges copy bytes and blocks",
			hardlinkEnabled: false,
			canMoveFiles:    false,
			sameFS:          true,
			avail:           availBytes,
			wantImported:    0,
			wantBlocked:     1,
		},
		{
			name:            "same-filesystem hardlink still enforces reserve when avail < reserve",
			hardlinkEnabled: true,
			canMoveFiles:    false,
			sameFS:          true,
			avail:           lowAvailBytes,
			wantImported:    0,
			wantBlocked:     1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			tvRoot := filepath.Join(tmp, "tv")
			dlDir := filepath.Join(tmp, "downloads")
			for _, d := range []string{tvRoot, dlDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			st := openTestStore(t, tmp)
			_, _, _ = seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
			dlRow := seedMockDownloadClientRow(t, st, "qbit")

			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			tvMM, _ := json.Marshal(map[string]any{
				"copyUsingHardlinks":              tc.hardlinkEnabled,
				"skipFreeSpaceCheckWhenImporting": false,
				"minimumFreeSpaceWhenImporting":   reserveMB,
			})
			if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
				Key:       "tv_mediamanagement",
				ValueJson: string(tvMM),
				UpdatedAt: now.Format(time.RFC3339),
			}); err != nil {
				t.Fatal(err)
			}

			epSrc := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-FSPLAN.mkv")
			seedFakeVideoFile(t, epSrc, payload, now.Add(-2*time.Minute))

			dlClient := &mockDownloadClient{
				cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
			}
			dlClient.setItems(download.DownloadItem{
				DownloadID:   "TV-FSPLAN-1",
				Title:        "Severance.S01E01.1080p.WEB-DL.x264-FSPLAN",
				Category:     "tv",
				Protocol:     domain.ProtocolTorrent,
				Status:       download.ItemStatusCompleted,
				TotalSize:    fileSizeBytes,
				OutputPath:   epSrc,
				CanMoveFiles: tc.canMoveFiles,
			})

			svc, err := scheduler.NewService(
				scheduler.ServiceConfig{
					Store: st,
					DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
						return dlClient, nil
					},
					Prober:              &stubSchedulerProber{},
					AllowedDownloadDirs: []string{dlDir},
					RootFolders:         []string{tvRoot},
					ReadinessAge:        5 * time.Second,
					SampleMinDuration:   1 * time.Second,
					Clock:               func() time.Time { return now },
				},
				scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
					return tc.avail, nil
				}),
				scheduler.WithSameFilesystemProvider(func(_, _ string) (bool, error) {
					return tc.sameFS, nil
				}),
			)
			if err != nil {
				t.Fatal(err)
			}

			pollRes, err := svc.RefreshMonitoredDownloads(ctx)
			if err != nil {
				t.Fatalf("RefreshMonitoredDownloads: %v", err)
			}
			if pollRes.Imported != tc.wantImported || pollRes.Blocked != tc.wantBlocked {
				t.Fatalf("pollRes = %+v, want Imported=%d Blocked=%d (queue=%+v)", pollRes, tc.wantImported, tc.wantBlocked, svc.ListTVQueue())
			}
		})
	}
}

// Targeted SearchSeries must probe free space only ONCE per series (relying on the per-series
// cache in evaluateAndGrabTVReleases rather than probing again in buildTVEvalContext).
func TestTVSearchSeriesProbesFreeSpaceOncePerSeries(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET air_date_utc = ? WHERE series_id = ?`, now.AddDate(0, 0, -1).Format(time.RFC3339), seriesRow.ID); err != nil {
		t.Fatal(err)
	}

	var backendURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			payload, err := indexer.BuildTorrent(filepath.Base(r.URL.Path), []byte("probe fixture"), "http://test/ann")
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(payload)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-PROBE1</title>
  <guid>guid-probe-1</guid>
  <enclosure url="%s/download/probe-1.torrent" length="10485760" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="1"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="1111111111111111111111111111111111111111"/>
</item>
<item>
  <title>Severance.S01E02.1080p.WEB-DL.x264-PROBE2</title>
  <guid>guid-probe-2</guid>
  <enclosure url="%s/download/probe-2.torrent" length="10485760" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="2"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="2222222222222222222222222222222222222222"/>
</item>
</channel></rss>`, backendURL, backendURL)
	}))
	defer backend.Close()
	backendURL = backend.URL
	seedTorznabIndexer(t, st, "probe-once-idx", backendURL, 25)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	var probeCalls atomic.Int32
	probeFailure := errors.New("disk probe unavailable")
	probeErr := probeFailure
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			RootFolders: []string{tvRoot},
			Clock:       func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			probeCalls.Add(1)
			return 100 << 30, probeErr
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if grabbed, err := svc.SearchEpisodes(ctx, []int64{episodes[0].ID}); grabbed != 0 || !errors.Is(err, probeFailure) {
		t.Fatalf("SearchEpisodes with failed disk probe: grabbed=%d, err=%v", grabbed, err)
	}
	if grabbed, err := svc.MissingEpisodeSearch(ctx, seriesRow.ID); grabbed != 0 || !errors.Is(err, probeFailure) {
		t.Fatalf("MissingEpisodeSearch with failed disk probe: grabbed=%d, err=%v", grabbed, err)
	}
	probeErr = nil
	probeCalls.Store(0)

	grabbed, err := svc.SearchSeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatalf("SearchSeries: %v", err)
	}
	if grabbed != 2 || len(dlClient.snapshotAdded()) != 2 {
		t.Fatalf("expected both episode releases to be grabbed, got %d grabs and %d client submissions", grabbed, len(dlClient.snapshotAdded()))
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("freeSpaceProvider called %d times during targeted SearchSeries, want 1", got)
	}
}

// When grab-space checks are enabled and the disk probe fails, SearchSeries must refuse to grab
// and report the probe error; when skipFreeSpaceCheckWhenGrabbing=true, the probe is skipped and
// the release is grabbed.
func TestTVGrabFreeSpaceProbeFailureBlocksGrabsUnlessCheckDisabled(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	if err := os.MkdirAll(tvRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	var backendURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce15:http://test.org4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-PROBEERR</title>
  <guid>probe-err-guid-1</guid>
  <enclosure url="%s/download/probe.torrent" length="%d" type="application/x-bittorrent"/>
  <torznab:attr name="tvdbid" value="371980"/>
  <torznab:attr name="season" value="1"/>
  <torznab:attr name="episode" value="1"/>
  <torznab:attr name="seeders" value="25"/>
  <torznab:attr name="infohash" value="eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"/>
</item>
</channel></rss>`, backendURL, int64(50*1024*1024))
	}))
	defer backend.Close()
	backendURL = backend.URL
	seedTorznabIndexer(t, st, "probe-idx", backendURL, 25)

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}

	probeErr := errors.New("simulated statfs I/O failure")
	var probeCalls atomic.Int32
	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			RootFolders: []string{tvRoot},
			Clock:       func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(string) (int64, error) {
			probeCalls.Add(1)
			return 0, probeErr
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default (skipFreeSpaceCheckWhenGrabbing=false): probe failure must block grab and return error.
	probeCalls.Store(0)
	grabbed, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err == nil || !errors.Is(err, probeErr) {
		t.Fatalf("SearchSeries with failing disk probe err = %v, want wrapped %v", err, probeErr)
	}
	if grabbed != 0 {
		t.Fatalf("expected 0 grabs when disk probe fails and grab-space check is enabled, got %d", grabbed)
	}
	if probeCalls.Load() == 0 {
		t.Fatalf("expected FreeSpaceProvider to be invoked when skipFreeSpaceCheckWhenGrabbing=false")
	}

	// 2. Explicit skipFreeSpaceCheckWhenGrabbing=true: probe is bypassed and grab succeeds.
	skipCfg, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenGrabbing": true,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(skipCfg),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	probeCalls.Store(0)
	grabbedSkipped, err := svc.SearchSeries(ctx, seriesRow.ID, true)
	if err != nil {
		t.Fatalf("SearchSeries with skipFreeSpaceCheckWhenGrabbing=true: %v", err)
	}
	if grabbedSkipped != 1 {
		t.Fatalf("expected 1 grab when skipFreeSpaceCheckWhenGrabbing=true, got %d", grabbedSkipped)
	}
	if calls := probeCalls.Load(); calls != 0 {
		t.Fatalf("expected FreeSpaceProvider NOT to be invoked when skipFreeSpaceCheckWhenGrabbing=true, got %d calls", calls)
	}
}

// When Season 02 sits on a separate mount from the series directory, validateTVImportFreeSpace
// must evaluate available space on Season 02's filesystem rather than the series directory mount.
func TestTVImportFreeSpaceChecksPerDestinationFilesystem(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 2, 1)
	dlRow := seedMockDownloadClientRow(t, st, "qbit-season-mount")

	season2Dir := filepath.Join(seriesRow.Path, "Season 02")
	if err := os.MkdirAll(season2Dir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seedSimpleTVNaming(t, st, now)
	relDir := filepath.Join(dlDir, "Severance.S02E01.1080p.WEB-DL.x264-MOUNT")
	seedFakeVideoFile(t, filepath.Join(relDir, "Severance.S02E01.1080p.WEB-DL.x264-MOUNT.mkv"), "season2-ep1", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-SEASON2-MOUNT-1",
		Title:      "Severance.S02E01.1080p.WEB-DL.x264-MOUNT",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  1000,
		OutputPath: relDir,
	})

	var seriesMountAvail, season2MountAvail atomic.Int64
	resolvedSeason2Dir, _ := filepath.EvalSymlinks(season2Dir)
	isSeason2Path := func(p string) bool {
		clean := filepath.Clean(p)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			clean = resolved
		}
		for _, base := range []string{filepath.Clean(season2Dir), filepath.Clean(resolvedSeason2Dir)} {
			if base != "" && base != "." && (clean == base || strings.HasPrefix(clean, base+string(filepath.Separator))) {
				return true
			}
		}
		return false
	}

	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		},
		scheduler.WithSameFilesystemProvider(func(a, b string) (bool, error) {
			return isSeason2Path(a) == isSeason2Path(b), nil
		}),
		scheduler.WithFreeSpaceProvider(func(path string) (int64, error) {
			if isSeason2Path(path) {
				return season2MountAvail.Load(), nil
			}
			return seriesMountAvail.Load(), nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Series mount has 500 MiB free, but Season 02 mount only has 10 MiB (< 100 MiB default reserve) -> MUST block.
	seriesMountAvail.Store(500 * 1024 * 1024)
	season2MountAvail.Store(10 * 1024 * 1024)
	poll1, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll1: %v", err)
	}
	if poll1.Imported != 0 || poll1.Blocked != 1 {
		t.Fatalf("poll1 = %+v, want Imported=0 Blocked=1 when Season 02 mount is below reserve", poll1)
	}

	// Case 2: Series mount has only 10 MiB free, but Season 02 mount has 500 MiB free -> MUST succeed!
	seriesMountAvail.Store(10 * 1024 * 1024)
	season2MountAvail.Store(500 * 1024 * 1024)
	poll2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll2: %v", err)
	}
	if poll2.Imported != 1 || poll2.Blocked != 0 {
		t.Fatalf("poll2 = %+v, want Imported=1 Blocked=0 when Season 02 mount has ample free space", poll2)
	}
}

// TV import paths (both RefreshMonitoredDownloads and DownloadedEpisodesScan)
// must enforce skipFreeSpaceCheckWhenImporting and minimumFreeSpaceWhenImporting.
func TestTVFreeSpaceSettingEnforcedDuringCompletedImportAndEpisodeScan(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 2)
	dlRow := seedMockDownloadClientRow(t, st, "qbit")

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Configure TV import free-space check enabled with 100 MiB reserve while only 20 MiB is free.
	enforceCfg, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenImporting": false,
		"minimumFreeSpaceWhenImporting":   100,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(enforceCfg),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	ep1File := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-SPACE.mkv")
	ep2File := filepath.Join(dlDir, "Severance.S01E02.1080p.WEB-DL.x264-SPACE.mkv")
	seedFakeVideoFile(t, ep1File, "ep1-space", now.Add(-2*time.Minute))
	seedFakeVideoFile(t, ep2File, "ep2-space", now.Add(-2*time.Minute))

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{ID: dlRow.ID, Name: dlRow.Name, Enabled: true, Priority: 1},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-LOWSPACE-1",
		Title:      "Severance.S01E01.1080p.WEB-DL.x264-SPACE",
		Category:   "tv",
		Protocol:   domain.ProtocolTorrent,
		Status:     download.ItemStatusCompleted,
		TotalSize:  1024,
		OutputPath: ep1File,
	})

	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store: st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
				return dlClient, nil
			},
			Prober:              &stubSchedulerProber{},
			AllowedDownloadDirs: []string{dlDir},
			RootFolders:         []string{tvRoot},
			ReadinessAge:        5 * time.Second,
			SampleMinDuration:   1 * time.Second,
			Clock:               func() time.Time { return now },
		},
		scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
			return 20 * 1024 * 1024, nil // 20 MiB < 100 MiB reserve
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. RefreshMonitoredDownloads must block the import due to insufficient free space.
	pollRes, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if pollRes.Imported != 0 || pollRes.Blocked != 1 {
		t.Fatalf("pollRes = %+v, want Imported=0 Blocked=1", pollRes)
	}
	tvQueue := svc.ListTVQueue()
	if len(tvQueue) != 1 || tvQueue[0].State != domain.TrackedDownloadStateImportBlocked || len(tvQueue[0].StatusMessages) == 0 || !strings.Contains(strings.ToLower(strings.Join(tvQueue[0].StatusMessages[0].Messages, " ")), "insufficient disk space") {
		t.Fatalf("expected ImportBlocked with insufficient disk space message, got %+v", tvQueue)
	}

	// 2. DownloadedEpisodesScan must also fail with ErrInsufficientDiskSpace.
	if _, err := svc.DownloadedEpisodesScan(ctx, ep2File, 0); !errors.Is(err, scheduler.ErrInsufficientDiskSpace) {
		t.Fatalf("DownloadedEpisodesScan err = %v, want ErrInsufficientDiskSpace", err)
	}

	// 3. Setting skipFreeSpaceCheckWhenImporting=true allows both imports with the same 20 MiB free.
	skipCfg, _ := json.Marshal(map[string]any{
		"skipFreeSpaceCheckWhenImporting": true,
		"minimumFreeSpaceWhenImporting":   100,
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(skipCfg),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	if importedCount, err := svc.DownloadedEpisodesScan(ctx, ep2File, 0); err != nil || importedCount != 1 {
		t.Fatalf("DownloadedEpisodesScan with skip=true: (%d, %v), want (1, nil)", importedCount, err)
	}
	pollRes2, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads with skip=true: %v", err)
	}
	if pollRes2.Imported != 1 || pollRes2.Blocked != 0 {
		t.Fatalf("pollRes2 = %+v, want Imported=1 Blocked=0", pollRes2)
	}
	efRows, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(efRows) != 2 {
		t.Fatalf("expected 2 imported episode files after skipping free space check, got %d", len(efRows))
	}
}

// After a hardlink import, changing TV naming settings changes the organized destination path
// while the old hardlink still shares the source inode. Validators must compare against the
// NEW organized destination path rather than exempting the candidate as a same-file no-op.
func TestTVImportNoOpCheckUsesActualOrganizedDestinationAfterNamingChange(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{tvRoot, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, seriesRow, _ := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// Step 1: Hardlink-import E01 under default naming with ample space.
	srcPath := filepath.Join(dlDir, "Severance.S01E01.1080p.WEB-DL.x264-LINK.mkv")
	seedFakeVideoFile(t, srcPath, strings.Repeat("x", 64*1024), now.Add(-2*time.Minute))

	var reportedFree atomic.Int64
	reportedFree.Store(100 << 30) // 100 GiB initially

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:               st,
		Prober:              &stubSchedulerProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{tvRoot},
		ReadinessAge:        5 * time.Second,
		SampleMinDuration:   1 * time.Second,
		Clock:               func() time.Time { return now },
	}, scheduler.WithFreeSpaceProvider(func(_ string) (int64, error) {
		return reportedFree.Load(), nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.DownloadedEpisodesScan(ctx, srcPath, 0); err != nil {
		t.Fatalf("initial hardlink import: %v", err)
	}
	efBefore, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efBefore) != 1 {
		t.Fatalf("expected 1 episode file after initial import, got %d (err=%v)", len(efBefore), err)
	}
	sameInode, err := importer.SameFile(srcPath, efBefore[0].Path)
	if err != nil || !sameInode {
		t.Fatalf("expected initial import to hardlink %q <-> %q (same=%v err=%v)", srcPath, efBefore[0].Path, sameInode, err)
	}

	// Step 2: Change tv_naming so organized destination path changes, switch to copy mode,
	// and set reportedFree == reserve (1 MiB) so ANY non-zero copy charge fails free-space check.
	newNaming, _ := json.Marshal(map[string]any{
		"renameEpisodes":        true,
		"standardEpisodeFormat": "{Series Title} - S{season:00}E{episode:00} - RENAMED - {Episode Title}",
		"seasonFolderFormat":    "Season {season:00}",
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(newNaming),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}
	tvMMCopy, _ := json.Marshal(map[string]any{
		"copyUsingHardlinks":              false,
		"skipFreeSpaceCheckWhenImporting": false,
		"minimumFreeSpaceWhenImporting":   1, // 1 MiB reserve
	})
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: string(tvMMCopy),
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatal(err)
	}

	reportedFree.Store(1 << 20) // Exactly 1 MiB free -> 1 MiB - 64 KiB < 1 MiB reserve!
	_, err = svc.DownloadedEpisodesScan(ctx, srcPath, 0)
	if !errors.Is(err, scheduler.ErrInsufficientDiskSpace) {
		t.Fatalf("changed naming + copy mode must NOT exempt old hardlink as no-op; err = %v, want ErrInsufficientDiskSpace", err)
	}

	// With ample space, re-import succeeds at the newly named destination path.
	reportedFree.Store(100 << 30)
	if _, err := svc.DownloadedEpisodesScan(ctx, srcPath, 0); err != nil {
		t.Fatalf("re-import with ample space failed: %v", err)
	}
	efAfter, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, seriesRow.ID)
	if err != nil || len(efAfter) != 1 || !strings.Contains(efAfter[0].Path, "RENAMED") {
		t.Fatalf("expected file moved to RENAMED path, got %+v (err=%v)", efAfter, err)
	}
}
