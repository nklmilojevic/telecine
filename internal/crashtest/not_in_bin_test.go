package crashtest

import (
	"os"
	"path/filepath"
	"testing"
)

// A recycle bin file the check cannot read may be a stray copy: the check
// fails rather than pass without having looked. A bin that is not there
// holds nothing.
func TestTheRecycleBinCheckFailsOnAFileItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without read permission")
	}
	dir := t.TempDir()
	w := &World{RecycleBin: filepath.Join(dir, "recycle")}
	if problems, err := notInBin(w, "video", "content"); err != nil || len(problems) != 0 {
		t.Fatalf("absent bin: problems %v, err %v; want nothing", problems, err)
	}
	stray := filepath.Join(w.RecycleBin, "Arrival", "other-name.mkv")
	if err := os.MkdirAll(filepath.Dir(stray), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stray, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stray, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stray, 0o600) })
	if _, err := notInBin(w, "video", "content"); err == nil {
		t.Fatal("the check passed over a bin file it could not read")
	}
}
