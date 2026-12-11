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
	"testing"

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
	osfs := fsjournal.OS{}
	root := tempRoot(t)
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
	if ok, _ := id.MatchesFile(ctx, osfs, cp, lstat(t, cp)); ok {
		t.Fatal("a different inode matched the identity")
	}

	writeOS(t, a, "CONTENT")
	if ok, _ := id.MatchesFile(ctx, osfs, a, lstat(t, a)); ok {
		t.Fatal("rewritten file still matches")
	}
	if ok, _ := id.SameContent(ctx, osfs, a, lstat(t, a)); ok {
		t.Fatal("rewritten file has the same content")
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
	osfs := fsjournal.OS{}
	root := tempRoot(t)
	src := filepath.Join(root, "src.mkv")
	writeOS(t, src, "release")
	want, _, err := fsjournal.CaptureIdentity(ctx, osfs, src)
	if err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(root, "dst.mkv")
	got, err := fsjournal.CopyAtomic(ctx, osfs, src, dst, want)
	if err != nil {
		t.Fatal(err)
	}
	if readOS(t, dst) != "release" || got.ContentHash != want.ContentHash || got.SysID == want.SysID {
		t.Fatalf("copy identity = %+v", got)
	}

	taken := filepath.Join(root, "taken.mkv")
	writeOS(t, taken, "someone else")
	if _, err := fsjournal.CopyAtomic(ctx, osfs, src, taken, want); !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("copy onto existing file = %v", err)
	}
	if readOS(t, taken) != "someone else" {
		t.Fatal("existing destination was replaced")
	}

	stale := want
	stale.ContentHash = "full:" + strings.Repeat("0", 64)
	fresh := filepath.Join(root, "fresh.mkv")
	if _, err := fsjournal.CopyAtomic(ctx, osfs, src, fresh, stale); err == nil {
		t.Fatal("copy of a changed source succeeded")
	}
	entries, _ := os.ReadDir(root)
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
	if err := (fsjournal.OS{}).RenameNoReplace(a, b); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("rename = %v, want fs.ErrExist", err)
	}
	if readOS(t, a) != "a" || readOS(t, b) != "b" {
		t.Fatal("refused rename changed a file")
	}
	if err := (fsjournal.OS{}).RenameNoReplace(a, c); err != nil {
		t.Fatal(err)
	}
	if readOS(t, c) != "a" {
		t.Fatal("rename lost content")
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
	if base := filepath.Base(tmp); len(base) > 255 || !strings.HasSuffix(base, fsjournal.TempFileSuffix) || filepath.Dir(tmp) != "/lib" {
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
