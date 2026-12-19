package library_test

import (
	"os/exec"
	"testing"
)

// setImmutable sets the immutable attribute, which needs CAP_LINUX_IMMUTABLE.
func setImmutable(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("chattr", "+i", path).CombinedOutput(); err != nil {
		t.Skipf("set the immutable attribute: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("chattr", "-i", path).Run() })
}
