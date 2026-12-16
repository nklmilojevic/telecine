package scheduler_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A subtitle backup a released version left beside a catalogued video,
// whose subtitle is missing, is reported by the rescan command even when
// the catalog does not change.
func TestRescanSeriesCommandReportsALegacySubtitleBackup(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	st := openTestStore(t, tmp)
	_, series, episodes := seedTestSeriesAndEpisodes(t, st, tvRoot, "Severance", 371980, 1, 1)
	now := time.Now().Add(-time.Hour)
	video := filepath.Join(series.Path, "Season 01", "Severance - S01E01 - Episode 1.mkv")
	seedFakeVideoFile(t, video, "video-bytes", now)
	info, err := os.Stat(video)
	if err != nil {
		t.Fatal(err)
	}
	ef, err := st.WriteQueries().CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: series.ID, SeasonNumber: 1, Path: video, Size: info.Size(), DateAdded: now.Format(time.RFC3339),
		RelativePath: filepath.ToSlash(filepath.Join("Season 01", filepath.Base(video))),
		QualityJson:  `{"quality":{"id":3,"name":"WEBDL-1080p"}}`, LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE episodes SET episode_file_id = ? WHERE id = ?`, ef.ID, episodes[0].ID); err != nil {
		t.Fatal(err)
	}
	backup := strings.TrimSuffix(video, ".mkv") + ".en.srt" + importer.BackupFileSuffix
	if err := os.WriteFile(backup, []byte("english"), 0o644); err != nil {
		t.Fatal(err)
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{Store: st, Prober: &stubSchedulerProber{}, RootFolders: []string{tvRoot}})
	if err != nil {
		t.Fatal(err)
	}
	runner := scheduler.NewCommandRunner(st, svc.EventBus(), scheduler.WithWorkerCount(1))
	runner.RegisterServiceHandlers(svc)
	if err := runner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runner.Stop()
	cmd, err := runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{Name: scheduler.CommandRescanSeries, Body: scheduler.RescanSeriesBody{SeriesID: series.ID}})
	if err != nil {
		t.Fatal(err)
	}
	final := waitCommandTerminal(t, runner, cmd.ID)
	if !strings.Contains(final.Exception+final.Message, filepath.Base(backup)) {
		t.Fatalf("rescan command = %s %q %q; want the subtitle backup reported", final.Status, final.Message, final.Exception)
	}
	if got, err := os.ReadFile(backup); err != nil || string(got) != "english" {
		t.Fatalf("backup after rescan = %q, %v", got, err)
	}
}
