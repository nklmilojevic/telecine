package fsjournal_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
)

func TestALinkTheFilesystemRefusesCopiesNoMoreReadableThanItsSource(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}
	fsys := hookfs.New(func(op, from, to string) error {
		if op == "link" && from == src {
			return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EPERM}
		}
		return nil
	})
	j := fsjournal.New(e.st, fsys, fsjournal.WithRoots(e.root))
	dst := e.path("library/M/movie.mkv")
	g := beginWith(e, j)
	g.Place(src, dst, fsjournal.PlaceLink)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		t.Fatalf("fallback copy has mode %s; the source gave others nothing", info.Mode().Perm())
	}
	if s, _ := os.Lstat(src); os.SameFile(s, info) {
		t.Fatal("the hook did not force a copy")
	}
	assertContent(t, dst, "release")
}

func TestALinkFallbackCopyGivesAnotherGroupNoAccess(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/R/movie.mkv", "release")
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Lstat(src)
	if err != nil {
		t.Fatal(err)
	}
	srcStat, ok := srcInfo.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no stat_t")
	}
	srcGID := srcStat.Gid
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	other := -1
	for _, gid := range groups {
		if uint32(gid) != srcGID {
			other = gid
			break
		}
	}
	if other < 0 {
		t.Skip("the user is in no second group")
	}
	dir := e.path("library/M")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	// New files in dir take its group, as below a setgid directory.
	if err := os.Chown(dir, -1, other); err != nil {
		t.Skipf("cannot give the directory another group: %v", err)
	}
	if err := os.Chmod(dir, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(dir, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if gid, ok := gidOf(probe); !ok || gid != uint32(other) {
		t.Skipf("a new file in the directory does not take its group %d", other)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	fsys := hookfs.New(func(op, from, to string) error {
		if op == "link" && from == src {
			return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EPERM}
		}
		return nil
	})
	j := fsjournal.New(e.st, fsys, fsjournal.WithRoots(e.root))
	dst := e.path("library/M/movie.mkv")
	g := beginWith(e, j)
	g.Place(src, dst, fsjournal.PlaceLink)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	dstStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no stat_t for the copy")
	}
	// The service is in the source's group, so the copy takes it back from
	// the directory's and keeps what the source gave that group.
	if gid := dstStat.Gid; gid != srcGID || info.Mode().Perm() != 0o640 {
		t.Fatalf("fallback copy has group %d and mode %s, want the source's group %d and mode 0640; group %d must get no access", gid, info.Mode().Perm(), srcGID, other)
	}
	assertContent(t, dst, "release")
}

func TestALinkFallbackCopyGivesNoAccessToAGroupThatIsNotTheSources(t *testing.T) {
	// macOS gives a new file its directory's group, so a source in the
	// system temp directory belongs to wheel, which the user cannot give.
	tmp, err := os.MkdirTemp("/private/tmp", "telecine-group-")
	if err != nil {
		t.Skipf("no /private/tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	if tmp, err = filepath.EvalSymlinks(tmp); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(tmp, "movie.mkv")
	if err := os.WriteFile(src, []byte("release"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}
	srcGID, ok := gidOf(src)
	if !ok {
		t.Skip("no stat_t")
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getegid() == int(srcGID) || slices.Contains(groups, int(srcGID)) || os.Geteuid() == 0 {
		t.Skipf("the user may give a file the source's group %d", srcGID)
	}
	e := newRealEnv(t)
	ctx := context.Background()
	fsys := hookfs.New(func(op, from, to string) error {
		if op == "link" && from == src {
			return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EPERM}
		}
		return nil
	})
	j := fsjournal.New(e.st, fsys, fsjournal.WithRoots(e.root, tmp))
	dst := e.path("library/M/movie.mkv")
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatal(err)
	}
	g := beginWith(e, j)
	g.Place(src, dst, fsjournal.PlaceLink)
	e.applyAndCommit(g, catalogEntry{Path: dst, Content: "release"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if gid, _ := gidOf(dst); gid == srcGID || info.Mode().Perm() != 0o600 {
		t.Fatalf("fallback copy has group %d and mode %s; the source gave only its own group %d access", gid, info.Mode().Perm(), srcGID)
	}
	assertContent(t, dst, "release")
}

// A place checks BeforeCopy only when it copies: a link the filesystem
// makes is not checked, a refused link or a copy mode is, and a check that
// refuses the copy stops the op before anything is placed. The check is
// given the size Intend recorded, which is what the copy places, though
// the source grew after the op was named.
func TestABeforeCopyCheckRunsOnlyForTheCopyWithTheRecordedSize(t *testing.T) {
	ctx := context.Background()
	refuse := errors.New("no room for a copy")
	for _, tc := range []struct {
		name    string
		mode    fsjournal.PlaceMode
		linkErr syscall.Errno
	}{{"link made", fsjournal.PlaceLink, 0}, {"link refused", fsjournal.PlaceLink, syscall.EMLINK}, {"copy", fsjournal.PlaceCopy, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t)
			src := e.write("downloads/R/movie.mkv", "release")
			fsys := hookfs.New(func(op, from, to string) error {
				if op == "link" && from == src && tc.linkErr != 0 {
					return &os.LinkError{Op: op, Old: from, New: to, Err: tc.linkErr}
				}
				return nil
			})
			j := fsjournal.New(e.st, fsys, fsjournal.WithRoots(e.root))
			dst := e.path("library/M/movie.mkv")
			g := beginWith(e, j)
			var sizes []int64
			g.Place(src, dst, tc.mode, fsjournal.BeforeCopy(func(_ context.Context, size int64) error {
				sizes = append(sizes, size)
				return refuse
			}))
			const grown = "release, grown since it was scanned"
			if err := os.WriteFile(src, []byte(grown), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := g.Intend(ctx); err != nil {
				t.Fatal(err)
			}
			err := g.Apply(ctx)
			if tc.linkErr == 0 && tc.mode == fsjournal.PlaceLink {
				if err != nil || len(sizes) != 0 {
					t.Fatalf("apply = %v after checks %v, want the link made unchecked", err, sizes)
				}
				srcInfo, serr := os.Lstat(src)
				dstInfo, derr := os.Lstat(dst)
				if serr != nil || derr != nil || !os.SameFile(srcInfo, dstInfo) {
					t.Fatalf("destination %v (%v) is not a link to the source %v (%v)", dstInfo, derr, srcInfo, serr)
				}
				if _, err := g.Close(ctx); err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, refuse) || len(sizes) != 1 || sizes[0] != int64(len(grown)) {
				t.Fatalf("apply = %v after checks %v, want the copy refused by its one check of %d bytes", err, sizes, len(grown))
			}
			if _, err := os.Lstat(dst); !os.IsNotExist(err) {
				t.Fatalf("destination after the refusal: %v, want nothing placed before any rollback", err)
			}
			if _, err := g.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(dst); !os.IsNotExist(err) {
				t.Fatalf("destination: %v, want nothing placed", err)
			}
			assertContent(t, src, grown)
		})
	}
}

func gidOf(path string) (uint32, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return st.Gid, true
}
