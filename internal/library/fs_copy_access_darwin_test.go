package library_test

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
