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

// Unicode case-folded stem matching must handle characters whose case-fold changes UTF-8 byte
// length (such as Kelvin sign 'K' U+212A vs ASCII 'k') without panicking on byte-offset slicing.
func TestTrimCaseFoldStemPrefixHandlesKelvinSignWithoutPanic(t *testing.T) {
	cases := []struct {
		name        string
		sidecarStem string
		srcStem     string
		wantSuffix  string
		wantOK      bool
	}{
		{
			name:        "kelvin_in_src_ascii_exact",
			sidecarStem: "Show.S01E01.4k",
			srcStem:     "Show.S01E01.4\u212A", // 3-byte 'K' vs 1-byte 'k'
			wantSuffix:  "",
			wantOK:      true,
		},
		{
			name:        "kelvin_in_src_ascii_with_lang",
			sidecarStem: "Show.S01E01.4k.en.forced",
			srcStem:     "Show.S01E01.4\u212A",
			wantSuffix:  ".en.forced",
			wantOK:      true,
		},
		{
			name:        "ascii_in_src_kelvin_in_sidecar",
			sidecarStem: "Show.S01E01.4\u212A.eng",
			srcStem:     "Show.S01E01.4k",
			wantSuffix:  ".eng",
			wantOK:      true,
		},
		{
			name:        "non_dot_boundary_rejected",
			sidecarStem: "Show.S01E01.4k2.en",
			srcStem:     "Show.S01E01.4\u212A",
			wantSuffix:  "",
			wantOK:      false,
		},
		{
			name:        "empty_src_rejected",
			sidecarStem: "Show.S01E01.en",
			srcStem:     "",
			wantSuffix:  "",
			wantOK:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotSuffix, gotOK := importer.TrimCaseFoldStemPrefix(tc.sidecarStem, tc.srcStem)
			if gotOK != tc.wantOK || gotSuffix != tc.wantSuffix {
				t.Fatalf("importer.TrimCaseFoldStemPrefix(%q, %q) = (%q, %v), want (%q, %v)",
					tc.sidecarStem, tc.srcStem, gotSuffix, gotOK, tc.wantSuffix, tc.wantOK)
			}
			if has := tvSidecarHasStemPrefix(tc.sidecarStem+".srt", tc.srcStem); has != tc.wantOK {
				t.Fatalf("tvSidecarHasStemPrefix(%q, %q) = %v, want %v",
					tc.sidecarStem+".srt", tc.srcStem, has, tc.wantOK)
			}
		})
	}
}

func TestUninstalledSubtitleCheckPropagatesDirectoryReadError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permission test requires a non-root user")
	}
	ctx := context.Background()
	root, downloadDir := t.TempDir(), t.TempDir()
	st := openInternalTestStore(t)
	series := createTVSidecarTestSeries(t, st, filepath.Join(root, "Show"))
	if err := os.Mkdir(series.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	item := download.DownloadItem{DownloadID: "legacy", OutputPath: filepath.Join(downloadDir, "Show.S01E01.mkv")}
	if err := os.WriteFile(item.OutputPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(downloadDir, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(downloadDir, 0o755) })
	svc, err := NewService(ServiceConfig{Store: st, RootFolders: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	impRes := &importer.ImportEpisodeResult{
		AlreadyImported: true,
		ImportedFiles: []importer.ImportedEpisodeFile{{
			AlreadyImported: true,
			Episodes:        []domain.Episode{{ID: 1, SeriesID: series.ID, SeasonNumber: 1, EpisodeNumber: 1}},
		}},
	}
	err = svc.checkUninstalledTVSidecars(ctx, series, series.Path, item, "", []string{downloadDir}, loadedSettings{}, impRes)
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "read sidecar directory") {
		t.Fatalf("subtitle check = %v; want read sidecar directory permission error", err)
	}
}

// Two different subtitles in the download that belong at the same place
// beside an imported episode are reported as a conflict for the user to
// resolve, even once one of them is installed: telling the user to copy
// one and then the other would only trade which one keeps the download.
func TestUninstalledSubtitleCheckReportsTwoSubtitlesForOneDestination(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	root, downloads := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openInternalTestStore(t)
	series := createTVSidecarTestSeries(t, st, filepath.Join(root, "Show"))
	src := filepath.Join(downloads, "Show.S01E01")
	for _, p := range []string{series.Path, src} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dest := filepath.Join(series.Path, "Season 1", "Show - S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "Subs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(src, "Show.S01E01.mkv"):            "video",
		filepath.Join(src, "Show.S01E01.en.srt"):         "first",
		filepath.Join(src, "Subs", "Show.S01E01.en.srt"): "second",
		dest: "video",
		strings.TrimSuffix(dest, ".mkv") + ".en.srt": "first",
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := NewService(ServiceConfig{Store: st, RootFolders: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	item := download.DownloadItem{DownloadID: "dup", OutputPath: src}
	impRes := &importer.ImportEpisodeResult{
		AlreadyImported: true,
		ImportedFiles: []importer.ImportedEpisodeFile{{
			AlreadyImported: true, DestinationPath: dest,
			Episodes: []domain.Episode{{ID: 1, SeriesID: series.ID, SeasonNumber: 1, EpisodeNumber: 1}},
		}},
	}
	err = svc.checkUninstalledTVSidecars(ctx, series, series.Path, item, "", []string{downloads}, loadedSettings{}, impRes)
	if !errors.Is(err, errUninstalledTVSidecar) || !strings.Contains(err.Error(), "both belong at") {
		t.Fatalf("subtitle check = %v; want the two subtitles for one destination reported", err)
	}
}
