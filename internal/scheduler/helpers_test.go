package scheduler_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func fixedAmpleFreeSpaceProvider(_ string) (int64, error) {
	return 100 << 30, nil // 100 GiB
}

func seedFakeVideoFile(t *testing.T, p string, content string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("MkdirAll %q: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %q: %v", p, err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatalf("Chtimes %q: %v", p, err)
	}
}

func seedMockDownloadClientRow(t *testing.T, st interface{ WriteQueries() *sqlc.Queries }, name string) sqlc.DownloadClient {
	t.Helper()
	row, err := st.WriteQueries().CreateDownloadClient(context.Background(), sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindQBittorrent),
		Name:                     name,
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 0,
		RemoveFailedDownloads:    0,
		SettingsJson:             `{"host":"localhost","port":8080,"category":"movies","tvCategory":"tv"}`,
		TagsJson:                 "[]",
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	return row
}

func seedSimpleTVNaming(t *testing.T, st *store.Store, now time.Time) {
	t.Helper()
	tvNamingJSON, err := json.Marshal(map[string]any{
		"renameEpisodes":        true,
		"standardEpisodeFormat": "{Series Title} - S{season:00}E{episode:00} - {Episode Title}",
		"seasonFolderFormat":    "Season {season:00}",
	})
	if err != nil {
		t.Fatalf("marshal tv_naming: %v", err)
	}
	if _, err := st.WriteQueries().UpsertSetting(context.Background(), sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(tvNamingJSON),
		UpdatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("UpsertSetting tv_naming: %v", err)
	}
}

type blockingMockDownloadClient struct {
	mockDownloadClient
	onGetItems func(ctx context.Context) ([]download.DownloadItem, error)
}

func (b *blockingMockDownloadClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	if b.onGetItems != nil {
		return b.onGetItems(ctx)
	}
	return b.mockDownloadClient.GetItems(ctx)
}
