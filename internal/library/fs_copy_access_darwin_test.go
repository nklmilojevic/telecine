package library_test

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/library"
)

func TestCrossDeviceMoveRefusesToDropMacOSACL(t *testing.T) {
	e := newMoveEnv(t, crossDevice)
	video := filepath.Join(e.src, "Arrival (2016).mkv")
	out, err := exec.Command("/bin/chmod", "+a", "everyone allow read", video).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "not supported") {
			t.Skipf("test filesystem does not support ACLs: %s", out)
		}
		t.Fatalf("attach ACL: %v: %s", err, out)
	}
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	if _, err := e.move(dest); !errors.Is(err, library.ErrMovieMoveFailed) || !strings.Contains(err.Error(), "ACLs cannot be preserved") {
		t.Fatalf("move with source ACL = %v, want ACL refusal", err)
	}
	e.assertUnmoved(dest)
}

// A recycle bin on another filesystem gets a copy that cannot carry the
// file's ACL, so the file is kept where it was rather than unlinked.
func TestDeleteMovieFileKeepsAFileWhoseACLARecycleCopyCannotCarry(t *testing.T) {
	e := newMoveEnv(t, func(rootB string) fsjournal.FS {
		return hookfs.CrossDevice(filepath.Join(filepath.Dir(rootB), "recycle"), nil)
	})
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	video := e.cataloguedFile()
	out, err := exec.Command("/bin/chmod", "+a", "everyone allow read", video).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "not supported") {
			t.Skipf("test filesystem does not support ACLs: %s", out)
		}
		t.Fatalf("attach ACL: %v: %s", err, out)
	}
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err == nil || !strings.Contains(err.Error(), "ACLs cannot be preserved") {
		t.Fatalf("DeleteMovieFile = %v, want the refusal of a recycle copy that would lose the ACL", err)
	}
	assertContent(t, video, "video")
	assertGone(t, filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv"))
	// Refused before the commit, so the file keeps its catalog row.
	if got := e.cataloguedFile(); got != video {
		t.Fatalf("catalogued file = %q, want %q", got, video)
	}
}
