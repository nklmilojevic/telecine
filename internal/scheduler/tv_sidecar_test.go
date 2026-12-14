package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func createTVSidecarTestSeries(t *testing.T, st *store.Store, path string) domain.Series {
	t.Helper()
	ctx := context.Background()
	root := filepath.Dir(path)
	profile, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]"})
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID: 1, Title: "Show", Path: path, RootFolderPath: root, QualityProfileID: profile.ID,
		Status: "continuing", SeriesType: "standard", GenresJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	return domain.Series{ID: row.ID, Title: row.Title, Path: row.Path, RootFolderPath: row.RootFolderPath}
}

func TestUninstalledSubtitleCheckPropagatesMissingDirectory(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	root, downloads := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openInternalTestStore(t)
	series := createTVSidecarTestSeries(t, st, filepath.Join(root, "Show"))
	for _, p := range []string{series.Path, downloads} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := NewService(ServiceConfig{Store: st, RootFolders: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	item := download.DownloadItem{DownloadID: "finished", OutputPath: filepath.Join(downloads, "missing-dir", "Show.S01E01.mkv")}
	impRes := &importer.ImportEpisodeResult{AlreadyImported: true, ImportedFiles: []importer.ImportedEpisodeFile{{AlreadyImported: true}}}
	err = svc.checkUninstalledTVSidecars(ctx, series, series.Path, item, "", []string{downloads}, loadedSettings{}, impRes)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "read sidecar directory") {
		t.Fatalf("subtitle check with missing directory: %v", err)
	}
}
