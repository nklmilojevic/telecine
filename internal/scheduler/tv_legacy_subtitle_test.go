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
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A subtitle transfer planned before subtitles joined their video's journal
// group, and never installed, keeps a failed download in its client.
func TestFailedTVDownloadWithUninstalledLegacySubtitleStaysInClient(t *testing.T) {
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
	payload, err := json.Marshal([]map[string]string{{
		"sourcePath": source, "destPath": filepath.Join(tvRoot, "Severance", "Season 01", "Severance - S01E01.en.srt"),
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
	if len(recovered.Problems) != 1 {
		t.Fatalf("startup problems = %+v, want the uninstalled subtitle", recovered.Problems)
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
}
