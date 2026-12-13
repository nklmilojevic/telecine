package library_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// mountImage attaches a new disk image at dir, which must be empty, until
// the test ends.
func mountImage(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("hdiutil"); err != nil {
		t.Skip("needs hdiutil to mount a filesystem")
	}
	img := filepath.Join(t.TempDir(), "movie.dmg")
	if out, err := exec.Command("hdiutil", "create", "-quiet", "-size", "8m", "-fs", "APFS", "-volname", "movie", img).CombinedOutput(); err != nil {
		t.Skipf("cannot create a disk image: %v\n%s", err, out)
	}
	if out, err := exec.Command("hdiutil", "attach", "-quiet", "-nobrowse", "-mountpoint", dir, img).CombinedOutput(); err != nil {
		t.Skipf("cannot mount a disk image: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("hdiutil", "detach", "-force", dir).Run() })
}

func TestUpdateMovieWithMoveRefusesToCopyAMovieFolderThatIsAMountPoint(t *testing.T) {
	e := newMoveEnv(t, crossDevice)
	video := e.cataloguedFile()
	if err := os.Remove(video); err != nil {
		t.Fatal(err)
	}
	mountImage(t, e.src)
	e.write("Arrival (2016).mkv", "video", 0o640)
	dest := filepath.Join(e.rootB, "Arrival (2016)")

	if _, err := e.move(dest); err == nil {
		t.Fatal("moved a movie folder that is a mount point by copying it")
	}
	e.assertUnmoved(dest)
}
