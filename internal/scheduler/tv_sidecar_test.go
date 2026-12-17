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

// subtitleConflictCheck runs the uninstalled-subtitle check of a download
// holding Show.S01E01.mkv and the subtitles subs (path in the download to
// content), with E01 imported beside the installed subtitle "first" at
// ".en.srt".
func subtitleConflictCheck(t *testing.T, subs map[string]string, prepare func(src string)) error {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	root, downloads := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	st := openInternalTestStore(t)
	series := createTVSidecarTestSeries(t, st, filepath.Join(root, "Show"))
	src := filepath.Join(downloads, "Show.S01E01")
	dest := filepath.Join(series.Path, "Season 1", "Show - S01E01.mkv")
	files := map[string]string{
		filepath.Join(src, "Show.S01E01.mkv"): "video",
		dest:                                  "video",
		strings.TrimSuffix(dest, ".mkv") + ".en.srt": "first",
	}
	for rel, body := range subs {
		files[filepath.Join(src, rel)] = body
	}
	for path, body := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if prepare != nil {
		prepare(src)
	}
	svc, err := NewService(ServiceConfig{Store: st, RootFolders: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	impRes := &importer.ImportEpisodeResult{
		AlreadyImported: true,
		ImportedFiles: []importer.ImportedEpisodeFile{{
			AlreadyImported: true, DestinationPath: dest,
			Episodes: []domain.Episode{{ID: 1, SeriesID: series.ID, SeasonNumber: 1, EpisodeNumber: 1}},
		}},
	}
	return svc.checkUninstalledTVSidecars(ctx, series, series.Path, download.DownloadItem{DownloadID: "dup", OutputPath: src}, "", []string{downloads}, loadedSettings{}, impRes)
}

// Two different subtitles whose destinations differ only in case belong at
// one file on a case-insensitive library: they are a conflict for the user,
// not one more subtitle to copy over the installed one.
func TestUninstalledSubtitleCheckReportsSubtitlesWhoseDestinationsDifferOnlyInCase(t *testing.T) {
	err := subtitleConflictCheck(t, map[string]string{
		"Show.S01E01.en.srt":      "first",
		"Subs/Show.S01E01.EN.srt": "second",
	}, nil)
	if !errors.Is(err, errUninstalledTVSidecar) || !strings.Contains(err.Error(), "both belong at") {
		t.Fatalf("subtitle check = %v; want the two subtitles for one destination reported", err)
	}
}

// Two subtitles for one destination that cannot both be read were never
// compared: the download is kept, without the advice for different ones.
func TestUninstalledSubtitleCheckDoesNotCallUnreadableSubtitlesAConflict(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	err := subtitleConflictCheck(t, map[string]string{
		"Show.S01E01.en.srt":      "first",
		"Subs/Show.S01E01.en.srt": "first",
	}, func(src string) {
		unreadable := filepath.Join(src, "Subs", "Show.S01E01.en.srt")
		if err := os.Chmod(unreadable, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o644) })
	})
	if !errors.Is(err, errUninstalledTVSidecar) || !strings.Contains(err.Error(), "could not be compared") || strings.Contains(err.Error(), "move the other out") {
		t.Fatalf("subtitle check = %v; want the comparison failure, not conflict advice", err)
	}
}

// On a case-sensitive library, .en.srt and .EN.srt are two files: two
// subtitles already installed at them, each its own, are no conflict, and
// the download has nothing left to install.
func TestUninstalledSubtitleCheckAcceptsCaseVariantsEachInstalled(t *testing.T) {
	err := subtitleConflictCheck(t, map[string]string{
		"Show.S01E01.en.srt":      "first",
		"Subs/Show.S01E01.EN.srt": "second",
	}, func(src string) {
		dir := filepath.Join(filepath.Dir(filepath.Dir(src)), "tv", "Show", "Season 1")
		if err := os.WriteFile(filepath.Join(dir, "Show - S01E01.EN.srt"), []byte("second"), 0o644); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "Show - S01E01.en.srt")); err != nil || string(b) != "first" {
			t.Skip("the library is case-insensitive")
		}
	})
	if err != nil {
		t.Fatalf("subtitle check = %v; want both installed subtitles accepted", err)
	}
}

// One subtitle in two copies whose destinations differ only in case is
// installed once one copy is: on a case-sensitive library the other copy
// would only duplicate it, so the download has nothing left to install.
func TestUninstalledSubtitleCheckAcceptsOneInstalledCopyOfCaseVariants(t *testing.T) {
	err := subtitleConflictCheck(t, map[string]string{
		"Show.S01E01.en.srt":      "first",
		"Subs/Show.S01E01.EN.srt": "first",
	}, nil)
	if err != nil {
		t.Fatalf("subtitle check = %v; want the installed copy accepted for both", err)
	}
}
