package importer_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/importer"
)

// A sidecar whose name can never fit beside the episode's does not cost an
// ordinary subtitle its place: the video's name is shortened to leave room
// for the longest sidecar name that can fit.
func TestASidecarThatCannotFitDoesNotUnplaceOneThatCan(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	dir := filepath.Join(env.downloadDir, "Severance.S01E01.1080p.WEB-DL.x264-GRP")
	generateTestVideo(t, filepath.Join(dir, "v.mkv"), 2, env.now.Add(-time.Minute))
	english := filepath.Join(dir, "v.en.srt")
	writeAged(t, env, english, "english")
	long := filepath.Join(dir, "v."+strings.Repeat("x", 245)+".srt")
	writeAged(t, env, long, "commentary")

	req := grabbedRequest(env, dir, "MIXED", 0, importer.TransferModeCopy)
	req.Episodes = append(req.Episodes[:0:0], req.Episodes...)
	req.Episodes[0].Title = strings.TrimSpace(strings.Repeat("Long ", 60))
	res, err := importEpisode(t, env.store, newTVTestImporter(env), ctx, req)
	if err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("import = %+v, %v", res, err)
	}
	extras := res.ImportedFiles[0].ExtraFiles
	if len(extras) != 1 || !strings.HasSuffix(extras[0], ".en.srt") {
		t.Fatalf("installed sidecars = %q; want only the English subtitle", extras)
	}
	if len(res.Unplaced) != 1 || filepath.Base(res.Unplaced[0].Path) != filepath.Base(long) {
		t.Fatalf("unplaced = %+v; want only %q", res.Unplaced, filepath.Base(long))
	}
	if reason := res.Unplaced[0].Reason; !strings.Contains(reason, "file name") || !strings.Contains(reason, "full path") {
		t.Fatalf("unplaced reason %q must name both the file name and the full path limits", reason)
	}
	video := res.ImportedFiles[0].DestinationPath
	if want := strings.TrimSuffix(video, ".mkv") + ".en.srt"; extras[0] != want {
		t.Fatalf("subtitle installed at %q, want %q", extras[0], want)
	}
}
