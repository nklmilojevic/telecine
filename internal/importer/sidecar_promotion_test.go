package importer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store"
)

func TestSidecarPromotionDoesNotReplaceOccupiedDestination(t *testing.T) {
	dir := t.TempDir()
	stage, dest := filepath.Join(dir, "stage.srt"), filepath.Join(dir, "dest.srt")
	for path, contents := range map[string]string{stage: "staged subtitle", dest: "existing subtitle"} {
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stageInfo, err := os.Lstat(stage)
	if err != nil {
		t.Fatal(err)
	}
	for _, hooks := range []TransferHooks{{}, {RenameNoReplace: func(string, string) error { return errors.ErrUnsupported }}} {
		if err := moveSidecarFileNoReplace(stage, dest, stageInfo, hooks); !errors.Is(err, os.ErrExist) {
			t.Fatalf("occupied destination should reject promotion: %v", err)
		}
		for path, want := range map[string]string{stage: "staged subtitle", dest: "existing subtitle"} {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Fatalf("%q = %q, want %q: %v", path, got, want, err)
			}
		}
	}
}

func TestEpisodeSidecarPromotionRecoveryAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		name          string
		interruptedAt string
		want          string
	}{
		{"promote staged subtitle", "before promotion", "new subtitle"},
		{"restore old subtitle when staging is unavailable", "stage missing", "old subtitle"},
		{"finish journaling the already promoted subtitle", "after promotion", "new subtitle"},
		{"leave the old subtitle if not yet backed up", "before backup", "old subtitle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, downloads := t.TempDir(), t.TempDir()
			seriesDir := filepath.Join(root, "Show")
			if err := os.Mkdir(seriesDir, 0o755); err != nil {
				t.Fatal(err)
			}
			seriesDir, err := filepath.EvalSymlinks(seriesDir)
			if err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			var cfg Config
			switch runtime.GOOS {
			case "linux", "darwin", "windows":
				cfg.TransferHooks.Link = func(string, string) error { return errors.ErrUnsupported }
			}
			imp := New(st, nil, nil, cfg)
			dest := filepath.Join(seriesDir, "Show.S01E01.en.srt")
			stage, backup := sidecarStagePath(dest), sidecarBackupPath(dest)
			source := filepath.Join(downloads, "Show.S01E01.en.srt")
			write := func(name, contents string) fileIdentity {
				t.Helper()
				if err := os.WriteFile(name, []byte(contents), 0o644); err != nil {
					t.Fatal(err)
				}
				id, err := captureFileIdentity(t.Context(), name)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			oldID, stageID, sourceID := write(dest, "old subtitle"), write(stage, "new subtitle"), write(source, "new subtitle")
			if tc.interruptedAt != "before backup" {
				if err := os.Rename(dest, backup); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.interruptedAt {
			case "stage missing":
				if err := os.Remove(stage); err != nil {
					t.Fatal(err)
				}
			case "after promotion":
				if err := os.Rename(stage, dest); err != nil {
					t.Fatal(err)
				}
			}
			const seriesID int64 = 1
			const clientID int64 = 42
			const downloadID = "episode-download"
			episodes := []int64{1}
			replaced := newPendingCleanupAction(pendingCleanupKindReplaced, downloadID, clientID, episodes, backup, dest, oldID)
			move := newPendingCleanupAction(pendingCleanupKindSource, downloadID, clientID, episodes, source, dest, sourceID)
			actions := []pendingCleanupAction{replaced, move}
			for i := range actions {
				actions[i].IsSidecar = true
				actions[i].KeepIdentity = &stageID
				actions[i].SidecarStagePath = stage
			}
			key := seriesPendingCleanupKey(seriesID)
			if err := imp.updatePendingCleanup(ctx, key, nil, actions, time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := CleanupStaleTempFiles(ctx, []string{root}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := imp.reconcileSidecarPromotions(ctx, seriesID, seriesDir, root); err != nil {
					t.Fatal(err)
				}
				if _, err := imp.reconcilePendingEpisodeCleanup(ctx, seriesID, downloadID, clientID, []domain.Episode{{ID: 1}}, "", seriesDir, root, []string{downloads}, nil); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := os.ReadFile(dest); err != nil || string(got) != tc.want {
				t.Fatalf("retained subtitle = %q, want %q: %v", got, tc.want, err)
			}
			for _, path := range []string{stage, backup} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("unexpected leftover %q: %v", path, err)
				}
			}
			if tc.want == "old subtitle" {
				if got, err := os.ReadFile(source); err != nil || string(got) != "new subtitle" {
					t.Fatalf("aborted move must preserve its source: %q, %v", got, err)
				}
			} else if _, err := os.Lstat(source); !os.IsNotExist(err) {
				t.Fatalf("completed move must clean up its source: %v", err)
			}
			if pending, err := imp.loadPendingCleanup(ctx, key); len(pending) != 0 || err != nil {
				t.Fatalf("unexpected pending actions: %+v, %v", pending, err)
			}
		})
	}
}
