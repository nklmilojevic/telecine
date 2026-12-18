package fsjournal_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// A same-path upgrade whose old file has an ACL a recycle copy across
// filesystems cannot keep is refused before the commit, so the old file
// stays where it is and no hold is left behind.
func TestARecycleCopyThatCannotKeepAnACLIsRefusedBeforeTheCommit(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	f := &failOnce{FS: fsjournal.OS{}}
	bin := e.path("recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	f.armAlways("exdev-into", bin)
	j := fsjournal.New(e.st, f, fsjournal.WithRoots(e.root))
	old := e.write("library/M/movie.mkv", "old")
	src := e.write("downloads/R/movie.mkv", "new")
	out, err := exec.Command("/bin/chmod", "+a", "everyone allow read", old).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "not supported") {
			t.Skipf("test filesystem does not support ACLs: %s", out)
		}
		t.Fatalf("attach ACL: %v: %s", err, out)
	}
	g := beginWith(e, j)
	g.Place(src, old, fsjournal.PlaceCopy)
	g.Retire(old, old, fsjournal.RecycleTo(bin))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err == nil || !strings.Contains(err.Error(), "ACLs cannot be preserved") {
		t.Fatalf("apply = %v, want the refusal of a recycle that cannot keep the old file's ACL", err)
	}
	if report, err := g.Close(ctx); err != nil || len(report.Problems) != 0 {
		t.Fatalf("close: %v %+v", err, report.Problems)
	}
	assertContent(t, old, "old")
	assertNoJournalLeftovers(t, e.root)
	if got := strings.Join(e.statuses(), " "); strings.Contains(got, "applied") || strings.Contains(got, "done") {
		t.Fatalf("ops = %s, want the group rolled back", got)
	}
}
