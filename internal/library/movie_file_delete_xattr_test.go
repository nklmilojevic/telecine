package library_test

import (
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
)

// A recycle bin on another filesystem gets a copy of the deleted file: the
// copy must keep the file's extended attributes, or the delete must leave
// the file and its catalog row as they were.
func TestDeleteMovieFileKeepsExtendedAttributesInARecycleBinOnAnotherFilesystem(t *testing.T) {
	e := newMoveEnv(t, func(rootB string) fsjournal.FS {
		return hookfs.CrossDevice(filepath.Join(filepath.Dir(rootB), "recycle"), nil)
	})
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	video := e.cataloguedFile()
	const attr, value = "user.telecine-test", "movie label"
	if err := unix.Setxattr(video, attr, []byte(value), 0); errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		t.Skipf("test filesystem does not support user extended attributes: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	hasAttr := func(path string) bool {
		buf := make([]byte, 64)
		n, err := unix.Getxattr(path, attr, buf)
		return err == nil && string(buf[:n]) == value
	}

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		if e.cataloguedFile() != video {
			t.Fatalf("delete refused (%v) but the file was forgotten", err)
		}
		assertContent(t, video, "video")
		if !hasAttr(video) {
			t.Fatalf("delete refused (%v) but %q lost its extended attribute", err, video)
		}
		return
	}
	e.assertForgotten()
	assertGone(t, video)
	recycled := filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv")
	assertContent(t, recycled, "video")
	if !hasAttr(recycled) {
		t.Fatalf("%q reached the bin without the extended attribute %s", recycled, attr)
	}
}
