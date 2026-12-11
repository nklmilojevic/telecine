package v3

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCrossDeviceCopyRefusesToDropMacOSACL(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	video := filepath.Join(src, "movie.mkv")
	if err := os.WriteFile(video, []byte("movie"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/chmod", "+a", "everyone allow read", video).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "not supported") {
			t.Skipf("test filesystem does not support ACLs: %s", out)
		}
		t.Fatalf("attach ACL: %v: %s", err, out)
	}
	dst := filepath.Join(t.TempDir(), "movie")
	if err := copyDirPreservingModes(context.Background(), src, dst); err == nil || !strings.Contains(err.Error(), "ACLs cannot be preserved") {
		t.Fatalf("copy with source ACL = %v, want ACL refusal", err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination after copy refusal: %v, want absent", err)
	}
	if data, err := os.ReadFile(video); err != nil || string(data) != "movie" {
		t.Fatalf("source was not retained: data=%q err=%v", data, err)
	}
}
