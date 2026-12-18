package scheduler

import (
	"os"
	"path/filepath"
	"testing"
)

// On a filesystem that tells case apart, a name differing from the video's
// only in case is no alias of it: absent, or a separate hard link spelled
// so, a rename to it would break a link to the video.
func TestACaseOnlyNameIsAnotherEntryWhereCaseCounts(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "arrival.mkv"), filepath.Join(dir, "Arrival.mkv")
	if err := os.WriteFile(from, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(to); err == nil {
		if !sameEntryInAnotherCase(from, to) {
			t.Fatal("on a filesystem that ignores case, the other case is the same entry")
		}
		t.Skip("the filesystem ignores case")
	}
	if sameEntryInAnotherCase(from, to) {
		t.Fatal("an absent name in another case is taken for the video's entry")
	}
	if err := os.Link(from, to); err != nil {
		t.Fatal(err)
	}
	if sameEntryInAnotherCase(from, to) {
		t.Fatal("a separate hard link spelled in another case is taken for the video's entry")
	}
}
