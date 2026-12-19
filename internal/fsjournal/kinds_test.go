package fsjournal_test

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
)

func TestPreserveMetaCopiesModeAndModificationTime(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	// A mode no umask gives a new file, so the preserved one is told apart.
	if err := os.Chmod(src, 0o500); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2020, 5, 17, 10, 30, 0, 123456789, time.UTC)
	if err := os.Chtimes(src, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	kept, plain := e.path("library/Movie/kept.mkv"), e.path("library/Movie/plain.mkv")
	g := e.begin()
	g.Place(src, kept, fsjournal.PlaceCopy|fsjournal.PreserveMeta)
	g.Place(src, plain, fsjournal.PlaceCopy)
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(kept)
	if err != nil {
		t.Fatal(err)
	}
	// Linux keeps the nanoseconds; macOS sets times to the microsecond,
	// rounding up.
	want := mtime
	if runtime.GOOS == "darwin" {
		want = time.Unix(0, (mtime.UnixNano()+999)/1000*1000).UTC()
	}
	if info.Mode().Perm() != 0o500 || !info.ModTime().Equal(want) {
		t.Fatalf("preserved copy has mode %v mtime %v, want 0500 %v", info.Mode().Perm(), info.ModTime(), want)
	}
	// A plain copy gets what any new file gets under the running umask.
	control := e.path("library/Movie/control")
	f, err := os.OpenFile(control, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	fresh, err := os.Stat(control)
	if err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(plain)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != fresh.Mode().Perm() || info.ModTime().Equal(mtime) || info.ModTime().Equal(want) {
		t.Fatalf("plain copy kept the source's metadata: mode %v, mtime %v", info.Mode().Perm(), info.ModTime())
	}
}

// readCounter counts the bytes read from each path through the journal.
type readCounter struct {
	fsjournal.FS
	mu   sync.Mutex
	read map[string]int64
}

func (c *readCounter) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := c.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return &countingDir{Dir: d, c: c}, nil
}

type countingDir struct {
	fsjournal.Dir
	c *readCounter
}

func (d *countingDir) Open(name string) (fsjournal.File, error) {
	f, err := d.Dir.Open(name)
	if err != nil {
		return nil, err
	}
	return &countedFile{File: f, c: d.c, path: filepath.Join(d.Name(), name)}, nil
}

func (d *countingDir) CreateExcl(name string, perm fs.FileMode) (fsjournal.File, error) {
	f, err := d.Dir.CreateExcl(name, perm)
	if err != nil {
		return nil, err
	}
	return &countedFile{File: f, c: d.c, path: filepath.Join(d.Name(), name)}, nil
}

func (d *countingDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &countingDir{Dir: next, c: d.c}, nil
}

func uncounted(d fsjournal.Dir) fsjournal.Dir {
	if c, ok := d.(*countingDir); ok {
		return c.Dir
	}
	return d
}

func (d *countingDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Link(oldName, uncounted(newDir), newName)
}

func (d *countingDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.RenameNoReplace(oldName, uncounted(newDir), newName)
}

func (d *countingDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, uncounted(newDir), newName)
}

type countedFile struct {
	fsjournal.File
	c    *readCounter
	path string
}

func (f *countedFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.count(n)
	return n, err
}

func (f *countedFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	f.count(n)
	return n, err
}

func (f *countedFile) count(n int) {
	f.c.mu.Lock()
	f.c.read[f.path] += int64(n)
	f.c.mu.Unlock()
}

func TestIdentityReadsOnlyKeepersOfAnotherFile(t *testing.T) {
	const (
		dl  = "/downloads/movie.mkv"
		lib = "/library/Movie/Movie.mkv"
		old = "/library/Movie/Movie SD.mkv"
		// tmp stands for where the place op stages a copy. A copy reads its
		// source while copying and its staged temp once more after
		// recording it, so a change made while it was recorded is not
		// published; the keeper is read at Finish when it is not the
		// removed file's inode.
		tmp = "staged temp"
		// hold stands for where a removal holds the file it removes. A
		// source pinned by stat whose keeper is a copy is read there in
		// full before it is unlinked, as the only check its bytes are the
		// ones copied.
		hold = "hold"
	)
	content := strings.Repeat("x", 4096)
	for _, tc := range []struct {
		name   string
		mounts []string
		build  func(g *fsjournal.Group)
		// reads is the number of times each path is read in full.
		reads map[string]int64
	}{
		{
			name: "hardlink move",
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
				g.RemoveSource(dl, lib)
			},
			reads: map[string]int64{dl: 0, lib: 0, tmp: 0},
		},
		{
			name:   "cross-device move",
			mounts: []string{"/downloads"},
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
				g.RemoveSource(dl, lib)
			},
			reads: map[string]int64{dl: 1, lib: 1, tmp: 1, hold: 1},
		},
		{
			name: "hardlink upgrade",
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceLink)
				g.Retire(old, lib)
			},
			reads: map[string]int64{dl: 1, lib: 1, old: 0, tmp: 0},
		},
		{
			name: "copy upgrade",
			build: func(g *fsjournal.Group) {
				g.Place(dl, lib, fsjournal.PlaceCopy)
				g.Retire(old, lib)
			},
			reads: map[string]int64{dl: 1, lib: 1, old: 0, tmp: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := openStore(t)
			ffs := faultfs.New(tc.mounts...)
			ffs.WriteFile("/library/.keep", nil)
			ffs.WriteFile(dl, []byte(content))
			ffs.WriteFile(old, []byte("old "+content))
			c := &readCounter{FS: ffs, read: make(map[string]int64)}
			lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(movieID))
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Unlock()
			g, err := fsjournal.New(st, c, fsjournal.WithRoots("/library", "/downloads")).Begin(ctx, lock, 0)
			if err != nil {
				t.Fatal(err)
			}
			tc.build(g)
			if err := g.Intend(ctx); err != nil {
				t.Fatal(err)
			}
			if err := g.Apply(ctx); err != nil {
				t.Fatal(err)
			}
			if err := g.Commit(ctx, nil); err != nil {
				t.Fatal(err)
			}
			report, err := g.Finish(ctx)
			if err != nil || len(report.Problems) != 0 {
				t.Fatalf("finish: %v %+v", err, report.Problems)
			}
			want := make(map[string]int64)
			for path, times := range tc.reads {
				size := int64(len(content))
				if path == old {
					size += 4
				}
				switch path {
				case tmp:
					path = fsjournal.OpTempPath(lib, opOfKind(t, st, "place").ID)
				case hold:
					for _, op := range fileOps(t, st) {
						if op.HoldPath != "" {
							path = op.HoldPath
						}
					}
				}
				want[path] = times * size
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			for path, got := range c.read {
				if got != want[path] {
					t.Errorf("%s read %d bytes, want %d", path, got, want[path])
				}
			}
			for path, n := range want {
				if c.read[path] != n {
					t.Errorf("%s read %d bytes, want %d", path, c.read[path], n)
				}
			}
		})
	}
}

func TestRecycleKeepsAnEarlierBinEntryAndTakesTheNextName(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"), e.path("downloads"), bin),
		fsjournal.WithClock(func() time.Time { return time.Unix(0, 42) }))
	old := e.write("library/Movie/Movie.mkv", "old")
	earlier := e.write("recycle/Movie/Movie.mkv", "recycled earlier")
	src := e.write("downloads/movie.mkv", "new")

	g := beginWith(e, j)
	g.Place(src, old, fsjournal.PlaceCopy)
	g.Retire(old, old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g, catalogEntry{Path: old, Content: "new"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, old, "new")
	assertContent(t, earlier, "recycled earlier")
	assertContent(t, e.path("recycle/Movie/Movie.42.mkv"), "old")
	if got := opOfKind(t, e.st, "retire").RecycleTo; got != e.path("recycle/Movie/Movie.42.mkv") {
		t.Fatalf("recycle_to = %q", got)
	}
}

func TestRemoveDirKeepsADirectoryThatIsNotEmpty(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	video := e.write("library/Movie/Movie.mkv", "release")
	g := e.begin()
	g.Remove(video)
	g.RemoveDir(e.path("library/Movie"))
	e.applyAndCommit(g)
	e.write("library/Movie/new.nfo", "written meanwhile")
	report, err := g.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !problemsAt(report, e.path("library/Movie")) {
		t.Fatalf("problems = %+v", report.Problems)
	}
	assertMissing(t, video)
	assertContent(t, e.path("library/Movie/new.nfo"), "written meanwhile")
	if got := strings.Join(e.statuses(), " "); got != "remove:done remove_dir:aborted" {
		t.Fatalf("ops = %s", got)
	}
}

func TestPlaceModesKeepTheirValuesAndStoredNames(t *testing.T) {
	if fsjournal.PlaceLink != 0 || fsjournal.PlaceCopy != 1 || fsjournal.PreserveMeta != 2 {
		t.Fatalf("place modes are %d, %d, %d; want 0, 1, 2", fsjournal.PlaceLink, fsjournal.PlaceCopy, fsjournal.PreserveMeta)
	}
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/movie.mkv", "release")
	modes := []fsjournal.PlaceMode{fsjournal.PlaceLink, fsjournal.PlaceCopy, fsjournal.PlaceLink | fsjournal.PreserveMeta, fsjournal.PlaceCopy | fsjournal.PreserveMeta}
	g := e.begin()
	for i, mode := range modes {
		g.Place(src, e.path("library/Movie/"+strconv.Itoa(i)+".mkv"), mode)
	}
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := e.st.ReaderDB().QueryContext(ctx, `SELECT dst, place_mode FROM file_ops WHERE kind = 'place' ORDER BY dst`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var dst, mode string
		if err := rows.Scan(&dst, &mode); err != nil {
			t.Fatal(err)
		}
		got = append(got, filepath.Base(dst)+"="+mode)
	}
	if want := "0.mkv=link 1.mkv=copy 2.mkv=link 3.mkv=copy"; strings.Join(got, " ") != want {
		t.Fatalf("stored place modes = %v, want %s", got, want)
	}
	_, _ = g.Close(ctx)
}

func TestRecycleTakesTheNextFreeTimestampedName(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"), e.path("downloads"), bin),
		fsjournal.WithClock(func() time.Time { return time.Unix(0, 42) }))
	old := e.write("library/Movie/Movie.mkv", "old")
	e.write("recycle/Movie/Movie.mkv", "earlier")
	e.write("recycle/Movie/Movie.42.mkv", "earlier at the same instant")
	src := e.write("downloads/movie.mkv", "new")
	g := beginWith(e, j)
	g.Place(src, old, fsjournal.PlaceCopy)
	g.Retire(old, old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g, catalogEntry{Path: old, Content: "new"})
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	assertContent(t, e.path("recycle/Movie/Movie.43.mkv"), "old")
}

func TestRecycleNeverNamesABinEntryLikeAStaleTemp(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"), bin),
		fsjournal.WithClock(func() time.Time { return time.Unix(0, 42) }))
	old := e.write("library/Movie/extra"+fsjournal.TempFileSuffix, "user file")
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	g := beginWith(e, j)
	g.Remove(old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fsjournal.Recover(ctx, e.st, []string{e.path("library"), bin}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(e.path("recycle/Movie"))
	if err != nil || len(entries) != 1 || strings.HasSuffix(entries[0].Name(), fsjournal.TempFileSuffix) {
		t.Fatalf("bin entries = %v, %v; want one entry not named as a temp", entries, err)
	}
	assertContent(t, e.path("recycle/Movie/"+entries[0].Name()), "user file")
}

func TestRecycleFitsATimestampedNameWithinTheNameLimit(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"), e.path("downloads"), bin),
		fsjournal.WithClock(func() time.Time { return time.Unix(0, 42) }))
	name := strings.Repeat("é", 125) + ".mkv" // 254 bytes
	old := e.write("library/Movie/"+name, "old")
	e.write("recycle/Movie/"+name, "earlier")
	src := e.write("downloads/movie.mkv", "new")
	g := beginWith(e, j)
	g.Place(src, old, fsjournal.PlaceCopy)
	g.Retire(old, old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g, catalogEntry{Path: old, Content: "new"})
	report, err := g.Finish(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("finish: %v %+v", err, report.Problems)
	}
	entries, err := os.ReadDir(e.path("recycle/Movie"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("bin = %v, %v", entries, err)
	}
	for _, entry := range entries {
		if n := entry.Name(); n != name {
			if len(n) > 255 || !strings.HasSuffix(n, ".mkv") || !strings.Contains(n, ".42") {
				t.Fatalf("recycled name %q (%d bytes)", n, len(n))
			}
			assertContent(t, filepath.Join(e.path("recycle/Movie"), n), "old")
		}
	}
}

func TestRecycleFitsATimestampedNameWhoseExtensionFillsTheLimit(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	bin := e.path("recycle")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.path("library"), e.path("downloads"), bin),
		fsjournal.WithClock(func() time.Time { return time.Unix(0, 42) }))
	name := "." + strings.Repeat("e", 254) // all extension, 255 bytes
	old := e.write("library/Movie/"+name, "old")
	e.write("recycle/Movie/"+name, "earlier")
	keeper := e.write("library/Movie/Movie.mkv", "new")
	g := beginWith(e, j)
	g.Remove(old, fsjournal.RecycleTo(bin))
	e.applyAndCommit(g, catalogEntry{Path: keeper, Content: "new"})
	report, err := g.Finish(ctx)
	if err != nil || len(report.Problems) != 0 {
		t.Fatalf("finish: %v %+v", err, report.Problems)
	}
	entries, err := os.ReadDir(e.path("recycle/Movie"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("bin = %v, %v", entries, err)
	}
	for _, entry := range entries {
		if n := entry.Name(); n != name {
			if len(n) > 255 || !strings.Contains(n, ".42") {
				t.Fatalf("recycled name %q (%d bytes)", n, len(n))
			}
			assertContent(t, filepath.Join(e.path("recycle/Movie"), n), "old")
		}
	}
}

func TestMakeDirGivesItsDirectoryTheRequestedModeWhateverTheUmask(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	shared := e.path("library/Shared")
	g := e.begin()
	// The default umask clears group write; the requested mode keeps it.
	g.MakeDir(shared, fsjournal.DirMode(0o775|os.ModeSetgid))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(shared)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := info.Mode()&(os.ModePerm|os.ModeSetgid), 0o775|os.ModeSetgid; got != want {
		t.Fatalf("mode = %s, want %s", got, want)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, shared)
}

func TestMakeDirRefusesAModeTheOwnerCannotReadWriteAndSearch(t *testing.T) {
	for _, mode := range []os.FileMode{0o555, 0o300} {
		e := newRealEnv(t)
		g := e.begin()
		g.MakeDir(e.path("library/Restricted"), fsjournal.DirMode(mode))
		if err := g.Intend(context.Background()); err == nil || !strings.Contains(err.Error(), "owner must read, write and search") {
			t.Fatalf("intend with mode %s = %v, want a refused mode", mode, err)
		}
		_, _ = g.Close(context.Background())
		assertMissing(t, e.path("library/Restricted"))
	}
}

func TestMakeDirAcceptsASetgidBitTheKernelDeclines(t *testing.T) {
	// macOS gives a new directory its parent's group, so one in the system
	// temp directory belongs to wheel; Linux likewise below a setgid parent.
	// A caller outside that group keeps no setgid bit, and chmod still
	// succeeds.
	tmp, err := os.MkdirTemp("/private/tmp", "telecine-setgid-")
	if err != nil {
		t.Skipf("no /private/tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	if tmp, err = filepath.EvalSymlinks(tmp); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(tmp, "probe")
	if err := os.Mkdir(probe, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(probe, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(probe); err != nil || info.Mode()&os.ModeSetgid != 0 {
		t.Skipf("the kernel kept the setgid bit here (%v)", err)
	}
	e := newRealEnv(t)
	ctx := context.Background()
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(tmp))
	made := filepath.Join(tmp, "Movie")
	g := beginWith(e, j)
	g.MakeDir(made, fsjournal.DirMode(0o750|os.ModeSetgid))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("apply = %v, want the directory made without the declined setgid bit", err)
	}
	info, err := os.Lstat(made)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode() & (os.ModePerm | os.ModeSetgid); got != 0o750 {
		t.Fatalf("mode = %s, want %s", got, os.FileMode(0o750))
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAdoptedDirectoryRemovalsRemoveOnlyEmptyDirectories(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	empty, full := e.path("library/.telecine-moving-a"), e.path("library/.telecine-moving-b")
	replaced := e.path("library/.telecine-moving-c")
	for _, d := range []string{empty, full, replaced} {
		if err := os.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	left := e.write("library/.telecine-moving-b/left.mkv", "left")
	idOf := func(dir string) fsjournal.Identity {
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		return fsjournal.Identity{SysID: fsjournal.OS{}.SysID(info), Size: info.Size(), ModTimeUnix: info.ModTime().UnixNano()}
	}
	if _, err := e.j.Adopt(ctx, fsjournal.Movie(movieID), nil, []fsjournal.LegacyOp{
		{Kind: fsjournal.KindRemoveDir, Src: empty, SrcID: idOf(empty)},
		{Kind: fsjournal.KindRemoveDir, Src: full, SrcID: idOf(full)},
		{Kind: fsjournal.KindRemoveDir, Src: replaced, SrcID: idOf(replaced)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	// Another empty directory now stands where the adopted one was.
	if err := os.Rename(replaced, replaced+"-aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(replaced, 0o750); err != nil {
		t.Fatal(err)
	}
	e.lock.Unlock()
	r, err := e.j.Recover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !problemsAt(r, full, replaced) {
		t.Fatalf("problems = %+v, want the full and the replaced directory kept", r.Problems)
	}
	assertMissing(t, empty)
	assertContent(t, left, "left")
	if info, err := os.Lstat(replaced); err != nil || !info.IsDir() {
		t.Fatalf("replacement directory = %v, %v", info, err)
	}
}

func TestMakeDirModeSurvivesACrashOnceApplied(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	ffs := faultfs.New()
	ffs.WriteFile("/library/.keep", nil)
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	g, err := fsjournal.New(st, ffs, fsjournal.WithRoots("/library")).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.MakeDir("/library/Shared", fsjournal.DirMode(0o770|os.ModeSetgid))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	ffs.Crash()
	info, err := ffs.Lstat("/library/Shared")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := info.Mode()&(os.ModePerm|os.ModeSetgid), 0o770|os.ModeSetgid; got != want {
		t.Fatalf("mode after crash = %s, want %s", got, want)
	}
}

func TestMakeDirGivesItsModeUnderAUmaskThatHidesTheDirectoryFromItsOwner(t *testing.T) {
	const child = "FSJOURNAL_UMASK_CHILD"
	if os.Getenv(child) != "1" {
		if os.Geteuid() == 0 {
			t.Skip("root reads any directory")
		}
		// The umask is process-wide, so the test runs in a process of its own.
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	e := newRealEnv(t)
	ctx := context.Background()
	shared := e.path("library/Shared")
	syscall.Umask(0o477)
	g := e.begin()
	g.MakeDir(shared, fsjournal.DirMode(0o750))
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(shared)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o750 {
		t.Fatalf("mode = %s, want 0750", got)
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// createModes records the mode each file is created with below a root.
type createModes struct {
	fsjournal.FS
	mu    *sync.Mutex
	modes map[string]os.FileMode
}

type createModesDir struct {
	fsjournal.Dir
	c createModes
}

func (c createModes) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := c.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return createModesDir{Dir: d, c: c}, nil
}

func (d createModesDir) OpenDir(name string) (fsjournal.Dir, error) {
	sub, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return createModesDir{Dir: sub, c: d.c}, nil
}

func (d createModesDir) CreateExcl(name string, perm os.FileMode) (fsjournal.File, error) {
	d.c.mu.Lock()
	d.c.modes[filepath.Join(d.Name(), name)] = perm
	d.c.mu.Unlock()
	return d.Dir.CreateExcl(name, perm)
}

func bareDir(d fsjournal.Dir) fsjournal.Dir {
	if c, ok := d.(createModesDir); ok {
		return c.Dir
	}
	return d
}

func (d createModesDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Link(oldName, bareDir(newDir), newName)
}

func (d createModesDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.RenameNoReplace(oldName, bareDir(newDir), newName)
}

func (d createModesDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, bareDir(newDir), newName)
}

func TestACopyKeepingItsSourceMetadataIsPrivateUntilItHasIt(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/secret.mkv", "private bytes")
	if err := os.Chmod(src, 0o600); err != nil {
		t.Fatal(err)
	}
	c := createModes{FS: fsjournal.OS{}, mu: &sync.Mutex{}, modes: map[string]os.FileMode{}}
	e.j = fsjournal.New(e.st, c, fsjournal.WithRoots(e.root))
	g := e.begin()
	g.Place(src, e.path("library/secret.mkv"), fsjournal.PlaceCopy|fsjournal.PreserveMeta)
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if len(c.modes) == 0 {
		t.Fatal("no file was created")
	}
	for path, mode := range c.modes {
		if mode&0o077 != 0 {
			t.Errorf("%s was created with mode %s before it had its source's", path, mode)
		}
	}
}

func TestACopyKeepsItsSourcesModificationTimeAsPreciselyAsThePlatformSetsIt(t *testing.T) {
	e := newRealEnv(t)
	ctx := context.Background()
	src := e.write("downloads/a.mkv", "bytes")
	mtime := time.Unix(1_700_000_000, 123_456_789)
	if err := os.Chtimes(src, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(src); err != nil || !info.ModTime().Equal(mtime) {
		t.Skip("the filesystem does not keep nanosecond times")
	}
	dst := e.path("library/a.mkv")
	g := e.begin()
	g.Place(src, dst, fsjournal.PlaceCopy|fsjournal.PreserveMeta)
	e.applyAndCommit(g)
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	// macOS sets times on an open file only to the microsecond.
	var precision time.Duration
	if runtime.GOOS == "darwin" {
		precision = time.Microsecond
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if d := info.ModTime().Sub(mtime).Abs(); d > precision {
		t.Fatalf("copy's modification time = %s, want %s", info.ModTime().Format(time.RFC3339Nano), mtime.Format(time.RFC3339Nano))
	}
}
