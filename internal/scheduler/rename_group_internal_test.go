package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestARenameRollbackReportsASubtitleItLeftAtItsNewName(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	if _, err := st.WriterDB().ExecContext(ctx, `
		INSERT INTO quality_profiles (id, name, cutoff, items_json) VALUES (1, 'Any', 1, '[]');
		INSERT INTO movies (id, tmdb_id, title, quality_profile_id, added_at) VALUES (1, 1, 'Movie', 1, '2026-01-01T00:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "Movie")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	from, to := filepath.Join(dir, "old.mkv"), filepath.Join(dir, "new.mkv")
	sub, newSub := filepath.Join(dir, "old.en.srt"), filepath.Join(dir, "new.en.srt")
	for path, data := range map[string]string{from: "video", sub: "subtitle"} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Unlock)
	j := fsjournal.New(st, fsjournal.OS{}, fsjournal.WithRoots(root))
	failed := errors.New("catalog write failed")
	committed, err := renameWithSubtitles(ctx, j, lock, from, to, []ownedSubtitle{{path: sub, tail: ".en.srt"}}, func(*sqlc.Queries) error {
		// Something takes the subtitle's old name before the commit fails.
		if err := os.WriteFile(sub, []byte("another"), 0o644); err != nil {
			t.Fatal(err)
		}
		return failed
	})
	if committed || !errors.Is(err, failed) {
		t.Fatalf("rename = %v, %v; want the commit failure", committed, err)
	}
	if !strings.Contains(err.Error(), newSub) {
		t.Fatalf("error %q does not say the subtitle was left at %q", err, newSub)
	}
	for path, want := range map[string]string{from: "video", sub: "another", newSub: "subtitle"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want %q", path, got, err, want)
		}
	}
}
