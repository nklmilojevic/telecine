package fsjournal_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
)

func sha(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func tempRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func writeOS(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readOS(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return string(b)
}

func lstat(t *testing.T, path string) fs.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestIdentityMatchesOnlyTheCapturedFile(t *testing.T) {
	ctx := context.Background()
	root := tempRoot(t)
	osfs := fsjournal.Rooted(fsjournal.OS{}, root)
	a := filepath.Join(root, "a.mkv")
	writeOS(t, a, "content")
	id, _, err := fsjournal.CaptureIdentity(ctx, osfs, a)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := id.MatchesFile(ctx, osfs, a, lstat(t, a)); err != nil || !ok {
		t.Fatalf("captured file does not match: %v %v", ok, err)
	}

	link := filepath.Join(root, "link.mkv")
	if err := os.Link(a, link); err != nil {
		t.Fatal(err)
	}
	if !id.SameInode(osfs, lstat(t, link)) {
		t.Fatal("hard link is not the same inode")
	}
	cp := filepath.Join(root, "copy.mkv")
	writeOS(t, cp, "content")
	if id.SameInode(osfs, lstat(t, cp)) {
		t.Fatal("separate copy reported as the same inode")
	}
	if ok, err := id.SameContent(ctx, osfs, cp, lstat(t, cp)); err != nil || !ok {
		t.Fatalf("copy with equal bytes: %v %v", ok, err)
	}
	if err := os.Chtimes(cp, lstat(t, a).ModTime(), lstat(t, a).ModTime()); err != nil {
		t.Fatal(err)
	}
	if ci, ai := lstat(t, cp), lstat(t, a); ci.Size() != ai.Size() || !ci.ModTime().Equal(ai.ModTime()) {
		t.Fatal("copy does not share size and mtime with the original")
	}
	if ok, err := id.MatchesFile(ctx, osfs, cp, lstat(t, cp)); ok || err != nil {
		t.Fatalf("a different inode with equal bytes, size and mtime matched: %v %v", ok, err)
	}

	before := lstat(t, a)
	writeOS(t, a, "CONTENT")
	if err := os.Chtimes(a, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if after := lstat(t, a); !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("rewrite did not keep inode, size and mtime")
	}
	if ok, err := id.MatchesFile(ctx, osfs, a, lstat(t, a)); ok || err != nil {
		t.Fatalf("same-size rewrite with the original mtime matched: %v %v", ok, err)
	}
	if ok, err := id.SameContent(ctx, osfs, a, lstat(t, a)); ok || err != nil {
		t.Fatalf("rewritten file content match = %v, %v; want false, nil", ok, err)
	}

	decoded, err := fsjournal.DecodeIdentity(id.Encode())
	if err != nil || decoded != id {
		t.Fatalf("round trip = %+v, %v", decoded, err)
	}
	if got := (fsjournal.Identity{}).Encode(); got != "{}" {
		t.Fatalf("zero identity encodes as %q", got)
	}
	noDigest, _, err := fsjournal.CaptureIdentity(ctx, osfs, cp)
	if err != nil {
		t.Fatal(err)
	}
	noDigest.ContentHash = ""
	if _, err := noDigest.MatchesFile(ctx, osfs, cp, lstat(t, cp)); err == nil {
		t.Fatal("identity without a digest authorized a match")
	}
	if _, _, err := fsjournal.CaptureIdentity(ctx, osfs, root); err == nil {
		t.Fatal("captured the identity of a directory")
	}
}

func TestCopyAtomicPublishesWithoutReplacing(t *testing.T) {
	ctx := context.Background()
	root := tempRoot(t)
	osfs := fsjournal.Rooted(fsjournal.OS{}, root)
	src := filepath.Join(root, "src.mkv")
	writeOS(t, src, "release")
	want, _, err := fsjournal.CaptureIdentity(ctx, osfs, src)
	if err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(root, "dst.mkv")
	got, err := fsjournal.CopyAtomic(ctx, osfs, src, dst, want, nil)
	if err != nil {
		t.Fatal(err)
	}
	if readOS(t, dst) != "release" || got.ContentHash != want.ContentHash || got.SysID == want.SysID {
		t.Fatalf("copy identity = %+v", got)
	}

	taken := filepath.Join(root, "taken.mkv")
	writeOS(t, taken, "someone else")
	if _, err := fsjournal.CopyAtomic(ctx, osfs, src, taken, want, nil); !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("copy onto existing file = %v", err)
	}
	if readOS(t, taken) != "someone else" {
		t.Fatal("existing destination was replaced")
	}

	stale := want
	stale.ContentHash = "full:" + strings.Repeat("0", 64)
	fresh := filepath.Join(root, "fresh.mkv")
	if _, err := fsjournal.CopyAtomic(ctx, osfs, src, fresh, stale, nil); err == nil {
		t.Fatal("copy of a changed source succeeded")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), fsjournal.TempFileSuffix) || e.Name() == "fresh.mkv" {
			t.Fatalf("left %q behind", e.Name())
		}
	}
}

func TestRealRenameNoReplaceRefusesExistingTarget(t *testing.T) {
	root := tempRoot(t)
	a, b, c := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c")
	writeOS(t, a, "a")
	writeOS(t, b, "b")
	err := fsjournal.Rooted(fsjournal.OS{}, root).RenameNoReplace(a, c)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("this filesystem has no no-replace rename; the link fallback covers it")
	}
	if err != nil {
		t.Fatal(err)
	}
	if readOS(t, c) != "a" {
		t.Fatal("rename lost content")
	}
	if err := fsjournal.Rooted(fsjournal.OS{}, root).RenameNoReplace(c, b); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("rename = %v, want fs.ErrExist", err)
	}
	if readOS(t, c) != "a" || readOS(t, b) != "b" {
		t.Fatal("refused rename changed a file")
	}
}

func TestRenameFallsBackToLinkWhereNoReplaceRenameIsUnsupported(t *testing.T) {
	ffs := faultfs.New()
	ffs.NoRenameNoReplace = true
	ffs.WriteFile("/d/a", []byte("a"))
	ffs.WriteFile("/d/b", []byte("b"))
	if err := fsjournal.RenameNoReplaceOrLink(ffs, "/d/a", "/d/b"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("rename onto existing = %v", err)
	}
	if err := fsjournal.RenameNoReplaceOrLink(ffs, "/d/a", "/d/c"); err != nil {
		t.Fatal(err)
	}
	tree := ffs.Tree()
	if _, ok := tree["/d/a"]; ok || tree["/d/c"].Content != sha("a") || tree["/d/b"].Content != sha("b") {
		t.Fatalf("tree = %v", tree)
	}
}

func TestMkdirAllSyncedSurvivesCrash(t *testing.T) {
	ffs := faultfs.New()
	ffs.WriteFile("/library/.keep", nil)
	if err := fsjournal.MkdirAllSynced(ffs, "/library/Movie (2020)/Extras"); err != nil {
		t.Fatal(err)
	}
	if err := ffs.Mkdir("/library/unsynced", 0o750); err != nil {
		t.Fatal(err)
	}
	ffs.Crash()
	tree := ffs.Tree()
	if !tree["/library/Movie (2020)/Extras"].Dir {
		t.Fatalf("synced directories lost: %v", tree)
	}
	if _, ok := tree["/library/unsynced"]; ok {
		t.Fatal("unsynced directory survived the crash")
	}
	ffs.WriteFile("/library/file", nil)
	if err := fsjournal.MkdirAllSynced(ffs, "/library/file/sub"); err == nil {
		t.Fatal("created a directory under a file")
	}
}

func TestJournalNamesStayWithinTheNameLimit(t *testing.T) {
	long := "/lib/" + strings.Repeat("é", 127) + ".mkv"
	tmp := fsjournal.TempPathFor(long)
	if base := filepath.Base(tmp); len(base) > 255 || !utf8.ValidString(base) || !strings.HasSuffix(base, fsjournal.TempFileSuffix) || filepath.Dir(tmp) != "/lib" {
		t.Fatalf("temp path %q", tmp)
	}
	if got := fsjournal.TempPathFor("/lib/a.mkv"); got != "/lib/a.mkv"+fsjournal.TempFileSuffix {
		t.Fatalf("short temp path %q", got)
	}
	hold := fsjournal.HoldPathFor("group", 2, "/dl/a.mkv")
	if hold != fsjournal.HoldPathFor("group", 2, "/dl/a.mkv") || hold == fsjournal.HoldPathFor("group", 3, "/dl/a.mkv") {
		t.Fatalf("hold path is not unique per op: %q", hold)
	}
	if filepath.Base(hold) != "a.mkv" || filepath.Dir(filepath.Dir(hold)) != "/dl" || !fsjournal.IsHoldDir(filepath.Base(filepath.Dir(hold))) {
		t.Fatalf("hold path %q", hold)
	}
	for _, name := range []string{fsjournal.HoldDirPrefix + "0123456789ABCDEF", fsjournal.HoldDirPrefix + "0123", "movie"} {
		if fsjournal.IsHoldDir(name) {
			t.Fatalf("%q recognized as a hold", name)
		}
	}
}

// hookFS wraps an FS so a test can intercept single calls.
type hookFS struct {
	fsjournal.PathFS
	syncDir         func(name string) error
	renameNoReplace func(oldpath, newpath string) error
	open            func(name string) (fsjournal.File, error)
	mkdir           func(name string, perm fs.FileMode) error
	createExcl      func(name string, perm fs.FileMode) (fsjournal.File, error)
}

func (h *hookFS) CreateExcl(name string, perm fs.FileMode) (fsjournal.File, error) {
	if h.createExcl != nil {
		return h.createExcl(name, perm)
	}
	return h.PathFS.CreateExcl(name, perm)
}

func (h *hookFS) Mkdir(name string, perm fs.FileMode) error {
	if h.mkdir != nil {
		return h.mkdir(name, perm)
	}
	return h.PathFS.Mkdir(name, perm)
}

func (h *hookFS) SyncDir(name string) error {
	if h.syncDir != nil {
		return h.syncDir(name)
	}
	return h.PathFS.SyncDir(name)
}

func (h *hookFS) RenameNoReplace(oldpath, newpath string) error {
	if h.renameNoReplace != nil {
		return h.renameNoReplace(oldpath, newpath)
	}
	return h.PathFS.RenameNoReplace(oldpath, newpath)
}

func (h *hookFS) Open(name string) (fsjournal.File, error) {
	if h.open != nil {
		return h.open(name)
	}
	return h.PathFS.Open(name)
}

func TestFallbackRenameKeepsTheFileWhenOnlyTheSourceDirectoryIsSynced(t *testing.T) {
	ffs := faultfs.New()
	ffs.NoRenameNoReplace = true
	ffs.WriteFile("/a/x", []byte("x"))
	ffs.WriteFile("/b/.keep", nil)
	if err := fsjournal.RenameNoReplaceOrLink(ffs, "/a/x", "/b/x"); err != nil {
		t.Fatal(err)
	}
	if err := ffs.SyncDir("/a"); err != nil {
		t.Fatal(err)
	}
	ffs.Crash()
	tree := ffs.Tree()
	if tree["/a/x"].Content != sha("x") && tree["/b/x"].Content != sha("x") {
		t.Fatalf("file lost after a crash in the link fallback: %v", tree)
	}
}

func TestCopyLeavesAnUnownedEntryAtItsTempPathAlone(t *testing.T) {
	ctx := context.Background()
	root := tempRoot(t)
	src, dst := filepath.Join(root, "src.mkv"), filepath.Join(root, "dst.mkv")
	writeOS(t, src, "release")
	tmp := fsjournal.TempPathFor(dst)
	writeOS(t, tmp, "not ours")
	want, _, err := fsjournal.CaptureIdentity(ctx, fsjournal.Rooted(fsjournal.OS{}, root), src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsjournal.CopyAtomic(ctx, fsjournal.Rooted(fsjournal.OS{}, root), src, dst, want, nil); err == nil {
		t.Fatal("copy over an occupied temp path succeeded")
	}
	if readOS(t, tmp) != "not ours" {
		t.Fatal("copy replaced an entry it did not create")
	}
}

func TestMkdirRetrySyncsDirectoriesAFailedAttemptCreated(t *testing.T) {
	ffs := faultfs.New()
	ffs.WriteFile("/lib/.keep", nil)
	failed := false
	h := &hookFS{PathFS: ffs, syncDir: func(name string) error {
		if name == "/lib" && !failed {
			failed = true
			return errors.New("injected sync failure")
		}
		return ffs.SyncDir(name)
	}}
	if err := fsjournal.MkdirAllSynced(h, "/lib/Movie/Extras"); err == nil {
		t.Fatal("first attempt hid the sync failure")
	}
	if err := fsjournal.MkdirAllSynced(h, "/lib/Movie/Extras"); err != nil {
		t.Fatal(err)
	}
	ffs.Crash()
	if !ffs.Tree()["/lib/Movie/Extras"].Dir {
		t.Fatalf("retried directories lost: %v", ffs.Tree())
	}
}

func TestCopyRefusesAPublishedEntryThatIsNotItsCopy(t *testing.T) {
	ctx := context.Background()
	ffs := faultfs.New()
	ffs.WriteFile("/d/src", []byte("release"))
	h := &hookFS{PathFS: ffs, renameNoReplace: func(oldpath, newpath string) error {
		if err := ffs.RenameNoReplace(oldpath, newpath); err != nil {
			return err
		}
		if err := ffs.Remove(newpath); err != nil {
			return err
		}
		return writeVia(ffs, newpath, "swapped")
	}}
	want, _, err := fsjournal.CaptureIdentity(ctx, ffs, "/d/src")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsjournal.CopyAtomic(ctx, h, "/d/src", "/d/dst", want, nil); err == nil {
		t.Fatal("copy reported success for a destination it did not write")
	}
}

type countingFile struct {
	fsjournal.File
	read *int64
}

func (c countingFile) Read(p []byte) (int, error) {
	n, err := c.File.Read(p)
	*c.read += int64(n)
	return n, err
}

func TestCopyStopsReadingAtTheRecordedSize(t *testing.T) {
	ctx := context.Background()
	ffs := faultfs.New()
	ffs.WriteFile("/d/.keep", nil)
	w, err := ffs.CreateExcl("/d/src", 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("release")); err != nil {
		t.Fatal(err)
	}
	want, _, err := fsjournal.CaptureIdentity(ctx, ffs, "/d/src")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(strings.Repeat("x", 3<<20))); err != nil {
		t.Fatal(err)
	}
	var read int64
	h := &hookFS{PathFS: ffs, open: func(name string) (fsjournal.File, error) {
		f, err := ffs.Open(name)
		return countingFile{File: f, read: &read}, err
	}}
	if _, err := fsjournal.CopyAtomic(ctx, h, "/d/src", "/d/dst", want, nil); err == nil {
		t.Fatal("copied a source that grew")
	}
	if read > want.Size+1 {
		t.Fatalf("read %d bytes of a source recorded at %d", read, want.Size)
	}
	if _, ok := ffs.Tree()["/d/dst"]; ok {
		t.Fatal("published a grown source")
	}
}

// writeVia creates path through ordinary FS calls, so faultfs tracks it as
// any other pending change.
func writeVia(fsys fsjournal.PathFS, path, content string) error {
	f, err := fsys.CreateExcl(path, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(content)); err != nil {
		return err
	}
	return f.Close()
}

func TestOpenRefusesFIFOsAndSymlinksWithoutBlocking(t *testing.T) {
	root := tempRoot(t)
	fifo := filepath.Join(root, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	target := filepath.Join(root, "target")
	writeOS(t, target, "x")
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fifo, link} {
		done := make(chan error, 1)
		go func() {
			f, err := fsjournal.Rooted(fsjournal.OS{}, root).Open(p)
			if err == nil {
				_ = f.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("opened %q as a journal input", p)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("opening %q blocked", p)
		}
	}
}

func TestCopyLeavesATempReplacedWhileStagingAlone(t *testing.T) {
	ctx := context.Background()
	ffs := faultfs.New()
	ffs.WriteFile("/d/src", []byte("release"))
	want, _, err := fsjournal.CaptureIdentity(ctx, ffs, "/d/src")
	if err != nil {
		t.Fatal(err)
	}
	tmp := fsjournal.TempPathFor("/d/dst")
	swap := func(fail bool) func(fsjournal.Identity) error {
		return func(fsjournal.Identity) error {
			if err := ffs.Remove(tmp); err != nil {
				return err
			}
			if err := writeVia(ffs, tmp, "someone else"); err != nil {
				return err
			}
			if fail {
				return errors.New("staging failed")
			}
			return nil
		}
	}
	if _, err := fsjournal.CopyAtomic(ctx, ffs, "/d/src", "/d/dst", want, swap(true)); err == nil {
		t.Fatal("copy succeeded although staging failed")
	}
	if data, err := ffs.ReadFile(tmp); err != nil || string(data) != "someone else" {
		t.Fatalf("cleanup removed a temp entry it no longer owned: %q %v", data, err)
	}
	if err := ffs.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if _, err := fsjournal.CopyAtomic(ctx, ffs, "/d/src", "/d/dst", want, swap(false)); err == nil {
		t.Fatal("copy published a temp entry replaced while staging")
	}
	if _, ok := ffs.Tree()["/d/dst"]; ok {
		t.Fatal("a replaced temp entry was moved to the destination")
	}
}

func TestOSSyncDirRefusesAFile(t *testing.T) {
	root := tempRoot(t)
	file := filepath.Join(root, "f")
	writeOS(t, file, "x")
	osfs := fsjournal.Rooted(fsjournal.OS{}, root)
	if err := osfs.SyncDir(file); err == nil {
		t.Fatal("SyncDir accepted a regular file")
	}
	if err := osfs.SyncDir(root); err != nil {
		t.Fatal(err)
	}
}

func TestMkdirAllSyncedRefusesAFileCreatedInItsPlace(t *testing.T) {
	ffs := faultfs.New()
	ffs.WriteFile("/lib/.keep", nil)
	h := &hookFS{PathFS: ffs, mkdir: func(name string, perm fs.FileMode) error {
		if err := writeVia(ffs, name, "not a directory"); err != nil {
			return err
		}
		return ffs.Mkdir(name, perm)
	}}
	if err := fsjournal.MkdirAllSynced(h, "/lib/Movie"); err == nil {
		t.Fatal("reported a directory that is a file")
	}
}

type failingProbe struct {
	fsjournal.File
	left int64
	err  error
}

func (f *failingProbe) Read(p []byte) (int, error) {
	if f.left == 0 {
		return 0, f.err
	}
	if int64(len(p)) > f.left {
		p = p[:f.left]
	}
	n, err := f.File.Read(p)
	f.left -= int64(n)
	return n, err
}

func TestCopyReportsAFailedTrailingReadAsSuch(t *testing.T) {
	ctx := context.Background()
	ffs := faultfs.New()
	ffs.WriteFile("/d/src", []byte("release"))
	want, _, err := fsjournal.CaptureIdentity(ctx, ffs, "/d/src")
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("injected read failure")
	h := &hookFS{PathFS: ffs, open: func(name string) (fsjournal.File, error) {
		f, err := ffs.Open(name)
		return &failingProbe{File: f, left: want.Size, err: boom}, err
	}}
	_, err = fsjournal.CopyAtomic(ctx, h, "/d/src", "/d/dst", want, nil)
	if !errors.Is(err, boom) {
		t.Fatalf("copy = %v, want the read failure", err)
	}
}

func TestCopyRefusesAStagedTempRewrittenInPlace(t *testing.T) {
	ctx := context.Background()
	root := tempRoot(t)
	src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
	writeOS(t, src, "release")
	osfs := fsjournal.Rooted(fsjournal.OS{}, root)
	want, _, err := fsjournal.CaptureIdentity(ctx, osfs, src)
	if err != nil {
		t.Fatal(err)
	}
	tmp := fsjournal.TempPathFor(dst)
	rewritten := false
	rewrite := func(fsjournal.Identity) error {
		before, err := os.Lstat(tmp)
		if err != nil {
			return err
		}
		if err := os.WriteFile(tmp, []byte("RELEASE"), 0o644); err != nil {
			return err
		}
		if err := os.Chtimes(tmp, before.ModTime(), before.ModTime()); err != nil {
			return err
		}
		rewritten = true
		return nil
	}
	if _, err := fsjournal.CopyAtomic(ctx, osfs, src, dst, want, rewrite); err == nil {
		t.Fatal("published a staged temp whose bytes were rewritten")
	}
	if !rewritten {
		t.Fatal("the staged temp was never rewritten, so the rejection proves nothing")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("destination exists: %v", err)
	}
}

func TestMkdirAllSyncedFollowsASymlinkedAncestorOfItsRoot(t *testing.T) {
	base := tempRoot(t)
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "link")
	if err := fsjournal.MkdirAllSyncedBelow(fsjournal.Rooted(fsjournal.OS{}, root), root, filepath.Join(root, "Movie", "Extras")); err != nil {
		t.Fatalf("mkdir under a symlinked root = %v", err)
	}
	if info, err := os.Stat(filepath.Join(real, "Movie", "Extras")); err != nil || !info.IsDir() {
		t.Fatalf("directory not created in the symlink target: %v", err)
	}
	file := filepath.Join(real, "file")
	writeOS(t, file, "x")
	if err := os.Symlink(file, filepath.Join(real, "filelink")); err != nil {
		t.Fatal(err)
	}
	if err := fsjournal.MkdirAllSyncedBelow(fsjournal.Rooted(fsjournal.OS{}, root), root, filepath.Join(root, "filelink", "sub")); err == nil {
		t.Fatal("created a directory under a symlink to a file")
	}
}

type trailingErrFile struct {
	fsjournal.File
	size, read int64
	err        error
}

func (f *trailingErrFile) Read(p []byte) (int, error) {
	if f.read >= f.size {
		return 0, f.err
	}
	n, err := f.File.Read(p)
	f.read += int64(n)
	return n, err
}

func TestIdentityReportsAReadErrorAfterTheLastByte(t *testing.T) {
	ctx := context.Background()
	ffs := faultfs.New()
	ffs.WriteFile("/d/f", []byte("release"))
	eio := errors.New("input/output error")
	h := &hookFS{PathFS: ffs, open: func(name string) (fsjournal.File, error) {
		f, err := ffs.Open(name)
		if err != nil {
			return nil, err
		}
		return &trailingErrFile{File: f, size: int64(len("release")), err: eio}, nil
	}}
	if _, _, err := fsjournal.CaptureIdentity(ctx, h, "/d/f"); !errors.Is(err, eio) {
		t.Fatalf("identity read error = %v, want the I/O error", err)
	}
}

// lastBytesErrFile returns its final bytes together with err, then EOF.
type lastBytesErrFile struct {
	fsjournal.File
	size, read int64
	err        error
}

func (f *lastBytesErrFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.read += int64(n)
	if n > 0 && f.read >= f.size {
		return n, f.err
	}
	return n, err
}

func TestIdentityReportsAReadErrorReturnedWithTheLastBytes(t *testing.T) {
	ctx := context.Background()
	ffs := faultfs.New()
	ffs.WriteFile("/d/f", []byte("release"))
	eio := errors.New("input/output error")
	h := &hookFS{PathFS: ffs, open: func(name string) (fsjournal.File, error) {
		f, err := ffs.Open(name)
		if err != nil {
			return nil, err
		}
		return &lastBytesErrFile{File: f, size: int64(len("release")), err: eio}, nil
	}}
	if _, _, err := fsjournal.CaptureIdentity(ctx, h, "/d/f"); !errors.Is(err, eio) {
		t.Fatalf("identity read error = %v, want the I/O error", err)
	}
}

type syncHookFile struct {
	fsjournal.File
	onSync func()
}

func (f syncHookFile) Sync() error {
	f.onSync()
	return f.File.Sync()
}

func TestCopyIsNotPublishedAfterCancellationDuringItsSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ffs := faultfs.New()
	ffs.WriteFile("/d/src", []byte("release"))
	want, _, err := fsjournal.CaptureIdentity(ctx, ffs, "/d/src")
	if err != nil {
		t.Fatal(err)
	}
	h := &hookFS{PathFS: ffs, createExcl: func(name string, perm fs.FileMode) (fsjournal.File, error) {
		f, err := ffs.CreateExcl(name, perm)
		if err != nil {
			return nil, err
		}
		return syncHookFile{File: f, onSync: cancel}, nil
	}}
	if _, err := fsjournal.CopyAtomic(ctx, h, "/d/src", "/d/dst", want, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("copy cancelled during its sync = %v", err)
	}
	if got := ffs.Tree(); len(got) != 2 {
		t.Fatalf("cancelled copy left %v", got)
	}
}

func TestPublishedCopySurvivesACrashOnceItsDirectoryIsSynced(t *testing.T) {
	ctx := context.Background()
	ffs := faultfs.New()
	ffs.WriteFile("/d/src", []byte("release"))
	ffs.WriteFile("/lib/.keep", nil)
	want, _, err := fsjournal.CaptureIdentity(ctx, ffs, "/d/src")
	if err != nil {
		t.Fatal(err)
	}
	var staged *fsjournal.Identity
	got, err := fsjournal.CopyAtomic(ctx, ffs, "/d/src", "/lib/dst", want, func(id fsjournal.Identity) error {
		if _, err := ffs.Lstat("/lib/dst"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("destination before publication: %v, want ErrNotExist", err)
		}
		staged = &id
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if staged == nil || *staged != got {
		t.Fatalf("staged identity %+v, published %+v", staged, got)
	}
	if err := ffs.SyncDir("/lib"); err != nil {
		t.Fatal(err)
	}
	ffs.Crash()
	data, err := ffs.ReadFile("/lib/dst")
	if err != nil || string(data) != "release" {
		t.Fatalf("copy after crash = %q, %v", data, err)
	}
	info, err := ffs.Lstat("/lib/dst")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := got.MatchesFile(ctx, ffs, "/lib/dst", info); !ok || err != nil {
		t.Fatalf("returned identity does not match the surviving copy: %v, %v", ok, err)
	}
}

func TestMkdirAllSyncedPassesAnUnreadableExistingAncestor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	root := tempRoot(t)
	srv := filepath.Join(root, "srv")
	lib := filepath.Join(srv, "library")
	if err := os.MkdirAll(lib, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(srv, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(srv, 0o750) })
	if err := fsjournal.MkdirAllSyncedBelow(fsjournal.Rooted(fsjournal.OS{}, lib), lib, filepath.Join(lib, "Movie", "Extras")); err != nil {
		t.Fatalf("mkdir below an unreadable ancestor = %v", err)
	}
	if info, err := os.Stat(filepath.Join(lib, "Movie", "Extras")); err != nil || !info.IsDir() {
		t.Fatalf("directory not created: %v", err)
	}
}

func TestRemoveDirNeverRemovesAFile(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "now-a-file")
	writeOS(t, file, "data")
	empty := filepath.Join(root, "empty")
	if err := os.Mkdir(empty, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, fsys := range []fsjournal.PathFS{fsjournal.Rooted(fsjournal.OS{}, root), func() fsjournal.PathFS {
		f := faultfs.New()
		f.WriteFile(file, []byte("data"))
		f.WriteFile(empty+"/.keep", nil)
		_ = f.Remove(empty + "/.keep")
		return f
	}()} {
		if err := fsys.RemoveDir(file); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("%T: RemoveDir of a file = %v, want ENOTDIR", fsys, err)
		}
		if _, err := fsys.Lstat(file); err != nil {
			t.Fatalf("%T: the file: %v", fsys, err)
		}
		if err := fsys.RemoveDir(empty); err != nil {
			t.Fatalf("%T: RemoveDir of an empty directory: %v", fsys, err)
		}
		if _, err := fsys.Lstat(empty); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%T: empty directory after RemoveDir: %v, want ErrNotExist", fsys, err)
		}
	}
}

// A file another program puts at the old name while the link fallback
// renames is not the renamed file: it stays, and so does the new name.
func TestFallbackRenameKeepsAFileThatReplacedTheOldName(t *testing.T) {
	ffs := faultfs.New()
	ffs.NoRenameNoReplace = true
	ffs.WriteFile("/d/a", []byte("a"))
	h := &hookFS{PathFS: ffs}
	h.syncDir = func(name string) error {
		if name == "/d" {
			if err := ffs.Remove("/d/a"); err != nil {
				return err
			}
			ffs.WriteFile("/d/a", []byte("replacement"))
		}
		return ffs.SyncDir(name)
	}
	if err := fsjournal.RenameNoReplaceOrLink(h, "/d/a", "/d/c"); err == nil {
		t.Fatal("the fallback unlinked a name that no longer named the renamed file")
	}
	tree := ffs.Tree()
	if tree["/d/a"].Content != sha("replacement") || tree["/d/c"].Content != sha("a") {
		t.Fatalf("tree = %v", tree)
	}
}
