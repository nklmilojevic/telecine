package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestRetryPendingTVSidecarsPropagatesLegacyDirectoryReadFailure(t *testing.T) {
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
	err = svc.retryPendingTVSidecars(ctx, 1, series, series.Path, item, "", []string{downloads}, loadedSettings{}, impRes, time.Now(), time.Time{})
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
	if err := svc.transferSidecarSafely(context.Background(), src, dest, tmp, importer.TransferModeHardlink, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale backup was not reconciled: %v", err)
	}
	if same, err := importer.SameFile(src, dest); err != nil || !same {
		t.Fatalf("same-file no-op replaced the destination: %v, %v", same, err)
	}
}

func TestPlanTVPendingSidecarsUsesImporterAssessment(t *testing.T) {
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
	videoDest := filepath.Join(series.Path, "Season 01", "Show - S01E01.mkv")
	assessment := importer.EpisodeCandidateAssessment{
		SourcePath:      video,
		DestinationPath: videoDest,
		Episodes:        []domain.Episode{{ID: 1, SeasonNumber: 1, EpisodeNumber: 1}},
	}
	naming := domain.DefaultTVNamingConfig()
	naming.RenameEpisodes = true
	for _, single := range []bool{false, true} {
		assessment.SingleVideo = single
		plan, err := svc.planTVPendingSidecars(ctx, series, series.Path, loadedSettings{tvNaming: naming}, importer.TransferModeCopy, domain.ProtocolTorrent, false, []importer.EpisodeCandidateAssessment{assessment}, importer.EpisodeSidecarCandidates{Paths: []string{subtitle, sampleSubtitle}, DownloadDir: downloads})
		if err != nil {
			t.Fatal(err)
		}
		if !single {
			if len(plan) != 0 {
				t.Fatalf("unexpected sidecar matches with importer SingleVideo=false: %+v", plan)
			}
			continue
		}
		wantSubtitle := filepath.Join(filepath.Dir(videoDest), "Show - S01E01.srt")
		if len(plan) != 1 || plan[0].SourcePath != subtitle || plan[0].VideoDest != videoDest || plan[0].DestPath != wantSubtitle {
			t.Fatalf("planned sidecars = %+v, want %q alongside %q", plan, wantSubtitle, videoDest)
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
	fixture := []byte("subtitle")
	if err := os.WriteFile(entry.SourcePath, fixture, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.saveTVPendingSidecars(ctx, 1, 2, "download", []tvPendingSidecarEntry{entry}, now); err != nil {
		t.Fatal(err)
	}
	if err := entry.recordMoveSource(tmp); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.persistPlannedTVPendingSidecars(ctx, 1, 2, "download", []tvPendingSidecarEntry{entry}, now); err != nil {
		t.Fatal(err)
	}
	pending, err := svc.loadTVPendingSidecars(ctx, 1, 2, "download")
	digest := sha256.Sum256(fixture)
	if err != nil || len(pending) != 1 || pending[0].MoveSourceSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("replanned legacy move was not backfilled with fixture digest %x: %+v, %v", digest, pending, err)
	}
}

func TestPersistPlannedTVPendingSidecarsRejectsChangedBoundIntent(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	svc, err := NewService(ServiceConfig{Store: openInternalTestStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	saved := tvPendingSidecarEntry{
		VideoSource:  filepath.Join(tmp, "download.mkv"),
		VideoDest:    filepath.Join(tmp, "library.mkv"),
		SourcePath:   filepath.Join(tmp, "download.srt"),
		DestPath:     filepath.Join(tmp, "library.srt"),
		Mode:         string(importer.TransferModeCopy),
		SourceSHA256: "saved-digest",
	}
	if err := svc.saveTVPendingSidecars(ctx, 1, 2, "download", []tvPendingSidecarEntry{saved}, now); err != nil {
		t.Fatal(err)
	}
	changed := saved
	changed.SourceSHA256 = "new-digest"
	if _, err := svc.persistPlannedTVPendingSidecars(ctx, 1, 2, "download", []tvPendingSidecarEntry{changed}, now); !errors.Is(err, importer.ErrUnboundEpisodeSidecar) {
		t.Fatalf("changed pending intent was accepted before video commit: %v", err)
	}
	pending, err := svc.loadTVPendingSidecars(ctx, 1, 2, "download")
	if err != nil || len(pending) != 1 || pending[0].intent() != saved.intent() {
		t.Fatalf("saved pending intent changed: %+v, %v", pending, err)
	}
}

func TestPendingSidecarCompletedMoveRejectsIdenticalPreexistingDestination(t *testing.T) {
	dir := t.TempDir()
	entry := tvPendingSidecarEntry{
		SourcePath: filepath.Join(dir, "download.srt"),
		DestPath:   filepath.Join(dir, "library.srt"),
		Mode:       string(importer.TransferModeMove),
	}
	for _, path := range []string{entry.SourcePath, entry.DestPath} {
		if err := os.WriteFile(path, []byte("identical subtitle"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := entry.recordMoveSource(dir); err != nil {
		t.Fatal(err)
	}
	if want := scanTargetFileIdentity(entry.DestPath); entry.PriorMatchingDestID == nil || *entry.PriorMatchingDestID != want {
		t.Fatalf("planning did not record identity %q for the identical subtitle destination", want)
	}
	if entry.completedMoveAt(entry.DestPath) {
		t.Fatal("a preexisting destination with identical contents is not a completed move")
	}
}

// A moved subtitle whose source is still linked to the installed file is done:
// the importer's cleanup journal removes the source, and replaying the move
// would keep completion blocked forever.
func TestPruneCompletedTVPendingSidecarsRetiresVerifiedMoveWithRemainingSource(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	svc, err := NewService(ServiceConfig{Store: openInternalTestStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	entry := tvPendingSidecarEntry{
		VideoSource: filepath.Join(tmp, "download.mkv"), VideoDest: filepath.Join(tmp, "library.mkv"),
		SourcePath: filepath.Join(tmp, "download.en.srt"), DestPath: filepath.Join(tmp, "library.en.srt"),
		Mode: string(importer.TransferModeMove),
	}
	if err := os.WriteFile(entry.SourcePath, []byte("subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := entry.recordMoveSource(tmp); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := svc.saveTVPendingSidecars(ctx, 1, 2, "download", []tvPendingSidecarEntry{entry}, now); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(entry.SourcePath, entry.DestPath); err != nil {
		t.Skipf("hardlinks unavailable: %v", err)
	}
	impRes := &importer.ImportEpisodeResult{ImportedFiles: []importer.ImportedEpisodeFile{{ExtraFiles: []string{entry.DestPath}}}}
	if err := svc.pruneCompletedTVPendingSidecars(ctx, 1, 2, "download", impRes, now); err != nil {
		t.Fatal(err)
	}
	if pending, err := svc.loadTVPendingSidecars(ctx, 1, 2, "download"); err != nil || len(pending) != 0 {
		t.Fatalf("verified move stayed pending: %+v, %v", pending, err)
	}
}
