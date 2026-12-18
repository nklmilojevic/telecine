package importer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestMissingFileBackupsReportsEachBackupOnceAndOnlyAVideosOwn(t *testing.T) {
	seriesDir := t.TempDir()
	var rows []sqlc.EpisodeFile
	var dirs []string
	for i, season := range []string{"Season 01", "Season 02"} {
		dir := filepath.Join(seriesDir, season)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		video := filepath.Join(dir, "Ep.mkv")
		if err := os.WriteFile(video, []byte("video"), 0o600); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, sqlc.EpisodeFile{ID: int64(i + 1), Path: video})
		dirs = append(dirs, dir)
	}
	write := func(path string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte("backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// The same backup name in both seasons; recovery already reported the
	// first.
	reported := write(filepath.Join(dirs[0], "Ep.en.srt"+BackupFileSuffix))
	second := write(filepath.Join(dirs[1], "Ep.en.srt"+BackupFileSuffix))
	// A file that only shares the suffix is not a video's backup.
	write(filepath.Join(dirs[1], "notes.txt"+BackupFileSuffix))
	// A backup whose name a released version shortened keeps no original
	// name to restore it to.
	long := "Ep.commentary." + strings.Repeat("x", 250) + ".srt"
	shortened := write(suffixedPathForDest(filepath.Join(dirs[1], long), BackupFileSuffix))
	if len(filepath.Base(shortened)) != maxTempNameLen {
		t.Fatalf("shortened backup %q is %d bytes", filepath.Base(shortened), len(filepath.Base(shortened)))
	}

	// Recovery named the first through another spelling of its folder.
	alias := filepath.Join(t.TempDir(), "season-alias")
	if err := os.Symlink(dirs[0], alias); err != nil {
		t.Fatal(err)
	}
	kept, err := missingFileBackups(rows, seriesDir, []fsjournal.Problem{{Path: filepath.Join(alias, filepath.Base(reported)), Reason: "refused"}})
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]fsjournal.Problem)
	for _, p := range kept {
		byName[resolvedBackupKey(p.Path)] = p
	}
	if len(kept) != 2 {
		t.Fatalf("kept = %+v; want the second season's backup and the shortened one", kept)
	}
	if p, ok := byName[resolvedBackupKey(second)]; !ok || !strings.Contains(p.Reason, "Ep.en.srt") {
		t.Fatalf("kept = %+v; want %q with the subtitle to restore it to", kept, second)
	}
	p, ok := byName[resolvedBackupKey(shortened)]
	if !ok {
		t.Fatalf("kept = %+v; want the shortened backup %q", kept, shortened)
	}
	stripped := strings.TrimSuffix(filepath.Base(shortened), BackupFileSuffix)
	if strings.Contains(p.Reason, stripped) || !strings.Contains(p.Reason, "not known") {
		t.Fatalf("reason %q must say the original name is not known, not name %q", p.Reason, stripped)
	}
}

// A shortened backup whose kept prefix runs on past a video's stem without
// a dot belongs to another video, not that one.
func TestMissingFileBackupsDoesNotTakeAnotherVideosShortenedBackup(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Ep1.mkv")
	if err := os.WriteFile(video, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	long := "Ep10.commentary." + strings.Repeat("x", 250) + ".srt"
	shortened := suffixedPathForDest(filepath.Join(dir, long), BackupFileSuffix)
	if err := os.WriteFile(shortened, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept, err := missingFileBackups([]sqlc.EpisodeFile{{ID: 1, Path: video}}, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 0 {
		t.Fatalf("kept = %+v; want no backup reported for %q", kept, filepath.Base(video))
	}
}

// A backup is a video's own by the case folding sidecars are matched with,
// which unifies forms that lowercasing does not, such as Greek σ and ς.
func TestMissingFileBackupsMatchesStemsByCaseFolding(t *testing.T) {
	seriesDir := t.TempDir()
	dir := filepath.Join(seriesDir, "Season 01")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "ΟΔΥΣΣΕΑΣ.mkv")
	for _, p := range []string{video, filepath.Join(dir, "οδυσσεας.el.srt"+BackupFileSuffix)} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shortened := suffixedPathForDest(filepath.Join(dir, "οδυσσεας.commentary."+strings.Repeat("x", 250)+".srt"), BackupFileSuffix)
	if err := os.WriteFile(shortened, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept, err := missingFileBackups([]sqlc.EpisodeFile{{ID: 1, Path: video}}, seriesDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 {
		t.Fatalf("kept = %+v; want both backups of %q reported", kept, filepath.Base(video))
	}
}
