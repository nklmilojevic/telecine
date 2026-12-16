package scheduler_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A subtitle transfer planned before subtitles joined their video's journal
// group, and never installed, keeps a failed download in its client until
// the subtitle is installed, without a restart.
func TestFailedTVDownloadWithUninstalledLegacySubtitleStaysInClientUntilItIsInstalled(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	client := seedMockDownloadClientRow(t, st, "qbit")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_failed_downloads = 1 WHERE id = ?`, client.ID); err != nil {
		t.Fatal(err)
	}

	const title = "Severance.S01E01.1080p.WEB-DL"
	source := filepath.Join(dlDir, title, title+".en.srt")
	if err := os.MkdirAll(filepath.Dir(source), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("english"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("english"))
	dest := filepath.Join(tvRoot, "Severance", "Season 01", "Severance - S01E01.en.srt")
	payload, err := json.Marshal([]map[string]string{{
		"sourcePath": source, "destPath": dest,
		"sourceSha256": hex.EncodeToString(sum[:]),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    fmt.Sprintf("tv:pending_sidecars:%d:%d:TV-LEGACY", client.ID, series.ID),
		PayloadJson: string(payload), FetchedAt: time.Now().Format(time.RFC3339), ExpiresAt: "9999-12-31T23:59:59Z",
	}); err != nil {
		t.Fatal(err)
	}
	seedTVGrab(t, st, series.ID, client.ID, "TV-LEGACY", title, episodes[0].ID)

	imp := importer.New(st, nil, nil, importer.Config{RootFolders: []string{tvRoot}})
	recovered, err := importer.RecoverAtStartup(ctx, imp, tmp)
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	if len(recovered.Problems) != 1 || recovered.Problems[0].Path != dest {
		t.Fatalf("startup problems = %+v, want the uninstalled subtitle at %q", recovered.Problems, dest)
	}

	addedAt := time.Now().Add(-time.Hour)
	dlClient := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: client.ID, Name: client.Name, Enabled: true, RemoveFailedDownloads: true}}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-LEGACY", Title: title, OutputPath: filepath.Dir(source), Category: "tv",
		Protocol: domain.ProtocolTorrent, Status: download.ItemStatusFailed, Message: "CRC error", CanBeRemoved: true, AddedAt: &addedAt,
	})
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:                 st,
		DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return dlClient, nil },
		AllowedDownloadDirs:   []string{dlDir},
		RootFolders:           []string{tvRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
		t.Fatalf("failed download removed while its legacy subtitle is uninstalled: %v", removed)
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("legacy subtitle source: %v", err)
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("english"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("poll after install: %v", err)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("failed download removed after its legacy subtitle was installed: %v, want once", removed)
	}
}

// A subtitle replaced in the download while the journal moves it is kept
// there, and the download that holds it stays in the client, on that poll
// and every later one, by the journal's refusal alone, until the kept
// subtitle is taken out.
func TestTVMoveKeepsADownloadWhoseReplacedSubtitleTheJournalRefusedToRemove(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot, dlDir := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openTestStore(t, tmp)
	_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	client := seedMockDownloadClientRow(t, st, "qbit")
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_completed_downloads = 1 WHERE id = ?`, client.ID); err != nil {
		t.Fatal(err)
	}
	const title = "Severance.S01E01.1080p.WEB-DL"
	seedTVGrab(t, st, series.ID, client.ID, "TV-REFUSED", title, episodes[0].ID)

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	relDir := filepath.Join(dlDir, title)
	seedFakeVideoFile(t, filepath.Join(relDir, title+".mkv"), "episode", now.Add(-time.Minute))
	seedFakeVideoFile(t, filepath.Join(relDir, title+".en.srt"), "english", now.Add(-time.Minute))
	resolved, err := filepath.EvalSymlinks(relDir)
	if err != nil {
		t.Fatal(err)
	}
	subSrc := filepath.Join(resolved, title+".en.srt")
	replaced := false
	cfg := importer.DefaultConfig()
	cfg.ReadinessAge, cfg.SampleMinDuration = 5*time.Second, time.Second
	cfg.Clock = func() time.Time { return now }
	// The replacement is a new file renamed over the subtitle, with the same
	// size and modification time: only its identity tells it apart.
	const replacement = "ENGLISH"
	cfg.FS = hookfs.CrossDevice(resolved, func(op, from, _ string) error {
		if op == "rename" && from == subSrc && !replaced {
			replaced = true
			info, err := os.Stat(subSrc)
			if err != nil {
				return err
			}
			tmpSub := subSrc + ".replacement"
			if err := os.WriteFile(tmpSub, []byte(replacement), 0o644); err != nil {
				return err
			}
			if err := os.Chtimes(tmpSub, info.ModTime(), info.ModTime()); err != nil {
				return err
			}
			return os.Rename(tmpSub, subSrc)
		}
		return nil
	})

	addedAt := now.Add(-time.Hour)
	dlClient := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: client.ID, Name: client.Name, Enabled: true, RemoveCompletedDownloads: true}}
	dlClient.setItems(download.DownloadItem{
		DownloadID: "TV-REFUSED", Title: title, OutputPath: relDir, Category: "tv", Protocol: domain.ProtocolUsenet,
		Status: download.ItemStatusCompleted, CanMoveFiles: true, CanBeRemoved: true, AddedAt: &addedAt,
	})
	newService := func() *scheduler.Service {
		t.Helper()
		svc, err := scheduler.NewService(scheduler.ServiceConfig{
			Store:                 st,
			DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return dlClient, nil },
			Prober:                &stubSchedulerProber{},
			Importer:              importer.New(st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
			AllowedDownloadDirs:   []string{dlDir},
			RootFolders:           []string{tvRoot},
			ReadinessAge:          5 * time.Second,
			SampleMinDuration:     time.Second,
			Clock:                 func() time.Time { return now },
		}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	for poll := range 2 {
		if poll == 1 {
			// The installed subtitle now matches the kept one, so only the
			// journal's refusal can keep the download.
			installed, err := filepath.Glob(filepath.Join(tvRoot, "Severance", "*", "*.en.srt"))
			if err != nil || len(installed) != 1 {
				t.Fatalf("installed subtitles = %v, %v", installed, err)
			}
			if err := os.WriteFile(installed[0], []byte(replacement), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := newService().RefreshMonitoredDownloads(ctx); err != nil {
			t.Fatalf("poll %d: %v", poll, err)
		}
		if !replaced {
			t.Fatal("the subtitle was never moved")
		}
		if removed := dlClient.snapshotRemoved(); len(removed) != 0 {
			t.Fatalf("poll %d removed the download holding the kept subtitle: %v", poll, removed)
		}
		if got, err := os.ReadFile(subSrc); err != nil || string(got) != replacement {
			t.Fatalf("poll %d: kept subtitle = %q, %v", poll, got, err)
		}
	}

	if err := os.Rename(subSrc, filepath.Join(tmp, "kept.en.srt")); err != nil {
		t.Fatal(err)
	}
	if _, err := newService().RefreshMonitoredDownloads(ctx); err != nil {
		t.Logf("poll after the kept subtitle was taken out: %v", err)
	}
	if removed := dlClient.snapshotRemoved(); len(removed) != 1 {
		t.Fatalf("removals once the kept subtitle is out = %v, want one", removed)
	}
}
