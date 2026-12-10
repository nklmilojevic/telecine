package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
)

func TestRetryPendingTVSidecarsPropagatesLegacyDirectoryReadFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	root, downloads := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	series := domain.Series{ID: 1, Path: filepath.Join(root, "Show"), RootFolderPath: root}
	for _, p := range []string{series.Path, downloads} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := NewService(ServiceConfig{Store: openInternalTestStore(t), RootFolders: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	item := download.DownloadItem{DownloadID: "finished", OutputPath: filepath.Join(downloads, "missing-dir", "Show.S01E01.mkv")}
	impRes := &importer.ImportEpisodeResult{AlreadyImported: true, ImportedFiles: []importer.ImportedEpisodeFile{{AlreadyImported: true}}}
	err = svc.retryPendingTVSidecars(ctx, 1, series, series.Path, item, "", []string{downloads}, loadedSettings{}, impRes, time.Now())
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "read sidecar directory") {
		t.Fatalf("retry with missing subtitle directory: %v", err)
	}
}

func TestTransferSidecarReconcilesBackupBeforeSameFileNoOp(t *testing.T) {
	tmp := t.TempDir()
	src, dest := filepath.Join(tmp, "source.srt"), filepath.Join(tmp, "library.srt")
	if err := os.WriteFile(src, []byte("replacement"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, dest); err != nil {
		t.Fatal(err)
	}
	backup := sidecarSuffixedPath(dest, importer.BackupFileSuffix)
	if err := os.WriteFile(backup, []byte("old subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(ServiceConfig{Store: openInternalTestStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.transferSidecarSafely(context.Background(), src, dest, tmp, importer.TransferModeHardlink, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale backup was not reconciled: %v", err)
	}
	if same, err := importer.SameFile(src, dest); err != nil || !same {
		t.Fatalf("same-file no-op replaced the destination: %v, %v", same, err)
	}
}

func TestPlanTVPendingSidecarsUsesImporterSingleVideoAssessment(t *testing.T) {
	ctx := context.Background()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, downloads := filepath.Join(tmp, "tv"), filepath.Join(tmp, "downloads")
	series := domain.Series{ID: 1, Path: filepath.Join(root, "Show"), RootFolderPath: root}
	for _, dir := range []string{series.Path, downloads} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	video := filepath.Join(downloads, "Show.S01E01.mkv")
	subtitle := filepath.Join(downloads, "Sampled English.srt")
	sampleSubtitle := filepath.Join(downloads, "Sample English.srt")
	for _, p := range []string{video, subtitle, sampleSubtitle, filepath.Join(downloads, "behind-the-scenes.mkv")} {
		if err := os.WriteFile(p, []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := NewService(ServiceConfig{Store: openInternalTestStore(t), RootFolders: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	assessment := importer.EpisodeCandidateAssessment{
		SourcePath: video, Episodes: []domain.Episode{{ID: 1, SeasonNumber: 1, EpisodeNumber: 1}},
		EpisodeFile: domain.EpisodeFile{OriginalFilePath: filepath.Base(video)},
	}
	naming := domain.DefaultTVNamingConfig()
	naming.RenameEpisodes = true
	for _, single := range []bool{false, true} {
		assessment.SingleVideo = single
		plan, err := svc.planTVPendingSidecars(ctx, series, series.Path, loadedSettings{tvNaming: naming}, importer.TransferModeCopy, domain.ProtocolTorrent, false, []importer.EpisodeCandidateAssessment{assessment}, importer.EpisodeSidecarCandidates{Paths: []string{subtitle, sampleSubtitle}, DownloadDir: downloads})
		if err != nil {
			t.Fatal(err)
		}
		if (single && (len(plan) != 1 || filepath.Base(plan[0].SourcePath) != filepath.Base(subtitle))) || (!single && len(plan) != 0) {
			t.Fatalf("sidecar matches with importer SingleVideo=%t: %+v", single, plan)
		}
	}
}

func TestPersistPlannedTVPendingSidecarsBackfillsLegacyMove(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	svc, err := NewService(ServiceConfig{Store: openInternalTestStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	entry := tvPendingSidecarEntry{
		SourcePath: filepath.Join(tmp, "download.srt"),
		DestPath:   filepath.Join(tmp, "library.srt"),
		Mode:       string(importer.TransferModeMove),
	}
	if err := os.WriteFile(entry.SourcePath, []byte("subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.saveTVPendingSidecars(ctx, 1, 2, "download", []tvPendingSidecarEntry{entry}, now); err != nil {
		t.Fatal(err)
	}
	if err := entry.recordMoveSource(tmp); err != nil {
		t.Fatal(err)
	}
	if err := svc.persistPlannedTVPendingSidecars(ctx, 1, 2, "download", []tvPendingSidecarEntry{entry}, now); err != nil {
		t.Fatal(err)
	}
	pending, err := svc.loadTVPendingSidecars(ctx, 1, 2, "download")
	if err != nil || len(pending) != 1 || pending[0].MoveSourceSHA256 != entry.MoveSourceSHA256 {
		t.Fatalf("replanned legacy move was not backfilled: %+v, %v", pending, err)
	}
}

func TestPendingSidecarCompletedMoveRejectsIdenticalPreexistingDestination(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "library.srt")
	if err := os.WriteFile(dest, []byte("identical subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	digest, err := regularSidecarSHA256(dest)
	if err != nil {
		t.Fatal(err)
	}
	id := scanTargetFileIdentity(dest)
	entry := tvPendingSidecarEntry{Mode: string(importer.TransferModeMove), MoveSourceSHA256: digest, PriorMatchingDestID: &id}
	if entry.completedMoveAt(dest) {
		t.Fatal("a preexisting destination with identical contents is not a completed move")
	}
}
