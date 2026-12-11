package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// Regression test for Local P1 #3:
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

// Regression test for Local P0 #2:
// After a move-mode EXDEV fallback copy, retry sidecar cleanup must verify regular-file identity
// and destination presence before removing sidecarSrc, refusing to unlink if sidecarSrc was
// replaced or mutated during transfer.
func TestTransferSidecarWithHooksVerifiesSourceIdentityBeforeMoveDelete(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	t.Run("refuses_delete_when_source_mutated_during_exdev_copy", func(t *testing.T) {
		tmp := t.TempDir()
		root := filepath.Join(tmp, "tv")
		dlDir := filepath.Join(tmp, "dl")
		for _, d := range []string{root, dlDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		src := filepath.Join(dlDir, "Show.S01E01.en.srt")
		dst := filepath.Join(root, "Show", "Season 01", "Show - S01E01.en.srt")
		if err := os.WriteFile(src, []byte("original-subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}

		hooks := importer.TransferHooks{
			Rename: func(oldp, newp string) error {
				if oldp == src {
					return &os.LinkError{Op: "rename", Err: syscall.EXDEV}
				}
				if err := os.Rename(oldp, newp); err != nil {
					return err
				}
				// Simulate a concurrent replacement of sidecarSrc during EXDEV copy.
				if werr := os.WriteFile(src, []byte("brand-new-file-written-concurrently"), 0o644); werr != nil {
					return werr
				}
				future := time.Now().Add(5 * time.Second)
				return os.Chtimes(src, future, future)
			},
		}

		err := svc.transferSidecarWithHooks(ctx, src, dst, root, importer.TransferModeMove, "", "", hooks)
		if err == nil || !strings.Contains(err.Error(), "file identity changed") {
			t.Fatalf("expected identity mismatch error, got %v", err)
		}

		// The replaced source MUST still exist intact!
		gotSrc, rerr := os.ReadFile(src)
		if rerr != nil {
			t.Fatalf("expected replaced sidecarSrc preserved, read error: %v", rerr)
		}
		if string(gotSrc) != "brand-new-file-written-concurrently" {
			t.Fatalf("sidecarSrc content = %q, want concurrently written content preserved", string(gotSrc))
		}
	})

	t.Run("refuses_delete_when_source_replaced_same_size_and_mtime", func(t *testing.T) {
		tmp := t.TempDir()
		root := filepath.Join(tmp, "tv")
		dlDir := filepath.Join(tmp, "dl")
		for _, d := range []string{root, dlDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		src := filepath.Join(dlDir, "Show.S01E01.same.en.srt")
		dst := filepath.Join(root, "Show", "Season 01", "Show - S01E01.same.en.srt")
		origContent := "original-subtitle"
		replacedContent := "REPLACED-SUBTITLE" // exact same length as origContent
		if len(origContent) != len(replacedContent) {
			t.Fatalf("test setup error: content lengths differ")
		}
		if err := os.WriteFile(src, []byte(origContent), 0o644); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Lstat(src)
		if err != nil {
			t.Fatal(err)
		}
		origMod := origInfo.ModTime()
		if sidecarSourceSysID(src, origInfo) == "" {
			t.Skip("filesystem does not expose a stable file ID")
		}

		hooks := importer.TransferHooks{
			Rename: func(oldp, newp string) error {
				if oldp == src {
					return &os.LinkError{Op: "rename", Err: syscall.EXDEV}
				}
				if err := os.Rename(oldp, newp); err != nil {
					return err
				}
				// Atomically replace src with a new file having the EXACT same size and mtime,
				// testing inode/file-ID detection independently of metadata changes.
				replacement := filepath.Join(dlDir, "replacement.tmp")
				if werr := os.WriteFile(replacement, []byte(replacedContent), 0o644); werr != nil {
					return werr
				}
				if cerr := os.Chtimes(replacement, origMod, origMod); cerr != nil {
					return cerr
				}
				return os.Rename(replacement, src)
			},
		}

		err = svc.transferSidecarWithHooks(ctx, src, dst, root, importer.TransferModeMove, "", "", hooks)
		if err == nil || !strings.Contains(err.Error(), "file identity changed") {
			t.Fatalf("expected identity mismatch error for same-size/same-mtime inode replacement, got %v", err)
		}

		gotSrc, rerr := os.ReadFile(src)
		if rerr != nil {
			t.Fatalf("expected replaced sidecarSrc preserved, read error: %v", rerr)
		}
		if string(gotSrc) != replacedContent {
			t.Fatalf("sidecarSrc content = %q, want %q", string(gotSrc), replacedContent)
		}
	})

	t.Run("preserves_source_when_destination_is_missing", func(t *testing.T) {
		dir := t.TempDir()
		src, dest := filepath.Join(dir, "source.srt"), filepath.Join(dir, "destination.srt")
		if err := os.WriteFile(src, []byte("subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}
		identity, err := captureSidecarFileIdentity(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := removeMovedSidecarSourceIfVerified(src, dest, identity); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleanup without destination = %v, want missing destination", err)
		}
		if got, err := os.ReadFile(src); err != nil || string(got) != "subtitle" {
			t.Fatalf("source after incomplete transfer = %q, %v", got, err)
		}
	})

	t.Run("deletes_unmodified_source_after_exdev_copy", func(t *testing.T) {
		tmp := t.TempDir()
		root := filepath.Join(tmp, "tv")
		dlDir := filepath.Join(tmp, "dl")
		for _, d := range []string{root, dlDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		src := filepath.Join(dlDir, "Show.S01E02.en.srt")
		dst := filepath.Join(root, "Show", "Season 01", "Show - S01E02.en.srt")
		if err := os.WriteFile(src, []byte("clean-subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}

		hooks := importer.TransferHooks{
			Rename: func(oldp, newp string) error {
				// Force EXDEV only on direct src->dst rename; allow temp->dst atomic promote.
				if oldp == src {
					return &os.LinkError{Op: "rename", Err: syscall.EXDEV}
				}
				return os.Rename(oldp, newp)
			},
		}

		if err := svc.transferSidecarWithHooks(ctx, src, dst, root, importer.TransferModeMove, "", "", hooks); err != nil {
			t.Fatalf("transferSidecarWithHooks unmodified EXDEV: %v", err)
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Fatalf("expected unmodified sidecarSrc removed after EXDEV copy, stat err=%v", err)
		}
		gotDst, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("read transferred dst: %v", err)
		}
		if string(gotDst) != "clean-subtitle" {
			t.Fatalf("dst content = %q, want clean-subtitle", string(gotDst))
		}
	})
}

func TestRetryPendingTVSidecarsPropagatesLegacyDirectoryReadError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX directory permission test requires non-root Unix")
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
	err = svc.retryPendingTVSidecars(ctx, 1, series, series.Path, item, "", []string{downloadDir}, loadedSettings{}, impRes, time.Now(), time.Time{})
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "read sidecar directory") {
		t.Fatalf("legacy subtitle retry = %v; want read sidecar directory permission error", err)
	}
}
