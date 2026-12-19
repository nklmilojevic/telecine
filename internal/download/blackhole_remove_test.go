package download

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"golang.org/x/sys/unix"
)

// pinnedWorld is a blackhole watching dir/watch, a link to dir/downloads,
// whose item Arrival.2016.1080p is ready, beside a library holding a folder
// of the same name, each with one file.
type pinnedWorld struct {
	dir, watch, downloads, library string
	client                         Client
}

const pinnedItem = "Arrival.2016.1080p"

func newPinnedWorld(t *testing.T) pinnedWorld {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := pinnedWorld{dir: dir, watch: filepath.Join(dir, "watch"), downloads: filepath.Join(dir, "downloads"), library: filepath.Join(dir, "library")}
	for _, d := range []string{w.downloads, w.library} {
		if err := os.MkdirAll(filepath.Join(d, pinnedItem), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, pinnedItem, "movie.mkv"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(w.downloads, w.watch); err != nil {
		t.Fatal(err)
	}
	w.client, err = NewClient(domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: w.watch, WatchFolder: w.watch, Protocol: domain.ProtocolTorrent}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { afterRemovalChecked = func() {} })
	return w
}

func (w pinnedWorld) wantKept(t *testing.T, folder string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(folder, pinnedItem, "movie.mkv")); err != nil {
		t.Errorf("%s: %v, want the file kept", folder, err)
	}
}

// A blackhole removal deletes the tree it checked against the library, not
// whatever its path names when it deletes: the watch link is not followed
// again, a watch folder, category folder or item replaced meanwhile is
// refused with nothing deleted, and an item deleted meanwhile is not found.
func TestABlackholeRemovalDeletesOnlyTheTreeItChecked(t *testing.T) {
	t.Run("watch folder relinked to the library", func(t *testing.T) {
		w := newPinnedWorld(t)
		afterRemovalChecked = func() {
			if err := os.Remove(w.watch); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(w.library, w.watch); err != nil {
				t.Fatal(err)
			}
		}
		// The item checked, in the folder the link named then, is the one
		// deleted.
		if err := RemoveItemOutsideRoots(context.Background(), w.client, pinnedItem, []string{w.library}); err != nil {
			t.Errorf("removal: %v", err)
		}
		w.wantKept(t, w.library)
		if _, err := os.Lstat(filepath.Join(w.downloads, pinnedItem)); !os.IsNotExist(err) {
			t.Errorf("checked item: %v, want it removed", err)
		}
	})
	t.Run("item replaced by a link to the library", func(t *testing.T) {
		w := newPinnedWorld(t)
		afterRemovalChecked = func() {
			item := filepath.Join(w.downloads, pinnedItem)
			if err := os.Rename(item, item+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(w.library, pinnedItem), item); err != nil {
				t.Fatal(err)
			}
		}
		err := RemoveItemOutsideRoots(context.Background(), w.client, pinnedItem, []string{w.library})
		if !RemovalRefused(err) {
			t.Errorf("removal: %v, want it refused", err)
		}
		w.wantKept(t, w.library)
	})
	t.Run("folder added to the item", func(t *testing.T) {
		w := newPinnedWorld(t)
		afterRemovalChecked = func() {
			if err := os.Mkdir(filepath.Join(w.downloads, pinnedItem, "extras"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		err := RemoveItemOutsideRoots(context.Background(), w.client, pinnedItem, []string{w.library})
		if !RemovalRefused(err) {
			t.Errorf("removal: %v, want it refused", err)
		}
		w.wantKept(t, w.downloads)
	})
	t.Run("resolved watch folder replaced", func(t *testing.T) {
		w := newPinnedWorld(t)
		afterRemovalChecked = func() {
			if err := os.Rename(w.downloads, w.downloads+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(w.downloads, pinnedItem), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		err := RemoveItemOutsideRoots(context.Background(), w.client, pinnedItem, []string{w.library})
		if !RemovalRefused(err) {
			t.Errorf("removal: %v, want it refused", err)
		}
		w.wantKept(t, w.downloads+".old")
	})
	t.Run("category folder replaced by a link to the library", func(t *testing.T) {
		w := newPinnedWorld(t)
		category := filepath.Join(w.downloads, "movies")
		if err := os.Mkdir(category, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(w.downloads, pinnedItem), filepath.Join(category, pinnedItem)); err != nil {
			t.Fatal(err)
		}
		afterRemovalChecked = func() {
			if err := os.Rename(category, category+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(w.library, category); err != nil {
				t.Fatal(err)
			}
		}
		err := RemoveItemOutsideRoots(context.Background(), w.client, blackholeEntryID("movies/"+pinnedItem), []string{w.library})
		if !RemovalRefused(err) {
			t.Errorf("removal: %v, want it refused", err)
		}
		w.wantKept(t, w.library)
		w.wantKept(t, category+".old")
	})
	t.Run("item deleted meanwhile", func(t *testing.T) {
		w := newPinnedWorld(t)
		afterRemovalChecked = func() {
			if err := os.RemoveAll(filepath.Join(w.downloads, pinnedItem)); err != nil {
				t.Fatal(err)
			}
		}
		err := RemoveItemOutsideRoots(context.Background(), w.client, pinnedItem, []string{w.library})
		if !errors.Is(err, ErrNotFound) || RemovalRefused(err) {
			t.Errorf("removal: %v, want the item not found", err)
		}
		w.wantKept(t, w.library)
	})
	t.Run("file item", func(t *testing.T) {
		w := newPinnedWorld(t)
		file := filepath.Join(w.downloads, "Dune.2021.1080p.mkv")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RemoveItemOutsideRoots(context.Background(), w.client, "Dune.2021.1080p.mkv", []string{w.library}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(file); !os.IsNotExist(err) {
			t.Errorf("file item: %v, want it removed", err)
		}
		w.wantKept(t, w.library)
	})
	t.Run("unchanged", func(t *testing.T) {
		w := newPinnedWorld(t)
		if err := RemoveItemOutsideRoots(context.Background(), w.client, pinnedItem, []string{w.library}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(w.downloads, pinnedItem)); !os.IsNotExist(err) {
			t.Errorf("item: %v, want it removed", err)
		}
		w.wantKept(t, w.library)
	})
}

// resetRemovalSeams restores every seam a removal test changes.
func resetRemovalSeams(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		afterRemovalChecked = func() {}
		betweenRemovalPasses = func() {}
		beforeStaging = func(string) {}
		afterStaging = func(string) {}
		afterGraveMade = func(string) {}
		openHeld = openEntry
		beforeUnlink = func(string) {}
		renameExcl = renameNoReplace
		openDirAt = unix.Openat
		mountBoundary = systemMountBoundary
		readMountInfo = systemMountInfo
	})
}

func (w pinnedWorld) item(parts ...string) string {
	return filepath.Join(append([]string{w.downloads, pinnedItem}, parts...)...)
}

// live is the path of an entry of the item wherever the removal has it
// now: where it was, or, once the item was moved into the private folder
// to be deleted, there.
func (w pinnedWorld) live(t *testing.T, parts ...string) string {
	t.Helper()
	if _, err := os.Lstat(w.item()); err == nil {
		return w.item(parts...)
	}
	for _, g := range w.graves(t) {
		if _, err := os.Lstat(filepath.Join(g, pinnedItem)); err == nil {
			return filepath.Join(append([]string{g, pinnedItem}, parts...)...)
		}
	}
	return w.item(parts...)
}

func (w pinnedWorld) remove() error {
	return RemoveItemOutsideRoots(context.Background(), w.client, pinnedItem, []string{w.library})
}

func wantContent(t *testing.T, path, want string) {
	t.Helper()
	if b, err := os.ReadFile(path); err != nil || string(b) != want {
		t.Errorf("%s: %q, %v; want %q kept", path, b, err, want)
	}
}

// noGrave fails the test when a removal left its private folder behind.
func (w pinnedWorld) noGrave(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(w.downloads)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".telecine-removing-") {
			t.Errorf("private folder %s left behind", e.Name())
		}
	}
}

// A file a downloader adds to the item after the check, a partial one
// above all, refuses the removal before anything is deleted.
func TestAFileAddedToAnItemAfterItsCheckRefusesTheRemoval(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	afterRemovalChecked = func() { writeTestFile(t, w.item("movie.mkv.part"), "partial") }
	if err := w.remove(); !errors.Is(err, ErrItemNotReady) {
		t.Fatalf("removal: %v, want it refused", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
	wantContent(t, w.item("movie.mkv.part"), "partial")
	w.noGrave(t)
}

// A file added once the check passed, while the item is deleted, is never
// deleted, and nothing in its folder is: the removal is refused, keeping
// it and what the folder held, a partial file above all.
func TestAFileAddedWhileTheItemIsDeletedIsKept(t *testing.T) {
	for _, added := range []string{"sample.nfo", "movie.mkv.part"} {
		t.Run(added, func(t *testing.T) {
			w := newPinnedWorld(t)
			resetRemovalSeams(t)
			betweenRemovalPasses = func() { writeTestFile(t, w.item(added), "new") }
			err := w.remove()
			if !errors.Is(err, ErrItemNotReady) || !errors.Is(err, ErrNothingRemoved) {
				t.Fatalf("removal: %v, want it refused with nothing removed", err)
			}
			wantContent(t, w.item(added), "new")
			wantContent(t, w.item("movie.mkv"), "x")
			w.noGrave(t)
		})
	}
}

// A file written to again after the check, in place, is not the file
// inspected: the removal is refused and the file kept.
func TestAFileWrittenToAgainAfterTheCheckIsKept(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	afterRemovalChecked = func() {
		f, err := os.OpenFile(w.item("movie.mkv"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("more")
		_ = f.Close()
	}
	if err := w.remove(); !errors.Is(err, ErrItemNotReady) {
		t.Fatalf("removal: %v, want it refused", err)
	}
	wantContent(t, w.item("movie.mkv"), "xmore")
}

// An entry replaced at its name after the first check, before the item is
// moved into the private folder, is found there, and the item goes back
// where it was with the replacement, nothing deleted; the same for the item
// itself when it is a single file. A folder replaced by another, even one a
// filesystem gives the freed identity again (ext4 does), differs in time:
// the replacement is made a clock tick or more after the original, which
// the setup's wait ensures.
func TestAnEntryReplacedJustBeforeItsDeleteIsPutBack(t *testing.T) {
	replace := func(t *testing.T, path, content string) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path, content)
	}
	t.Run("file in the item", func(t *testing.T) {
		w := newPinnedWorld(t)
		resetRemovalSeams(t)
		beforeStaging = func(string) { replace(t, w.item("movie.mkv"), "replacement") }
		err := w.remove()
		if !errors.Is(err, ErrItemNotReady) || !errors.Is(err, ErrNothingRemoved) {
			t.Fatalf("removal: %v, want it refused with nothing removed", err)
		}
		wantContent(t, w.item("movie.mkv"), "replacement")
		w.noGrave(t)
	})
	t.Run("single-file item", func(t *testing.T) {
		w := newPinnedWorld(t)
		resetRemovalSeams(t)
		file := filepath.Join(w.downloads, "Dune.2021.1080p.mkv")
		writeTestFile(t, file, "dune")
		beforeStaging = func(string) { replace(t, file, "replacement") }
		if err := RemoveItemOutsideRoots(context.Background(), w.client, "Dune.2021.1080p.mkv", []string{w.library}); !errors.Is(err, ErrItemNotReady) {
			t.Fatalf("removal: %v, want it refused", err)
		}
		wantContent(t, file, "replacement")
		w.noGrave(t)
	})
	t.Run("empty folder", func(t *testing.T) {
		w := newPinnedWorld(t)
		resetRemovalSeams(t)
		if err := os.Mkdir(w.item("extras"), 0o755); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		var replaced os.FileInfo
		beforeStaging = func(string) {
			extras := w.item("extras")
			if err := os.Remove(extras); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(extras, 0o755); err != nil {
				t.Fatal(err)
			}
			var err error
			if replaced, err = os.Stat(extras); err != nil {
				t.Fatal(err)
			}
		}
		err := w.remove()
		if err == nil || !errors.Is(err, ErrNothingRemoved) {
			t.Fatalf("removal of a replaced folder: %v, want it refused with nothing removed", err)
		}
		if now, serr := os.Stat(w.item("extras")); serr != nil || !os.SameFile(now, replaced) {
			t.Errorf("replacement folder: %v, want it kept", serr)
		}
		w.noGrave(t)
	})
}

// A mount at or in the item, of the same filesystem or another, is never
// deleted through: one the system lists is refused by the check, one seen
// by the removal's own walk too, before anything is deleted, and one
// mounted while the item is deleted keeps what it shows.
func TestAMountInTheItemIsNeverDeletedThrough(t *testing.T) {
	withExtras := func(t *testing.T) pinnedWorld {
		w := newPinnedWorld(t)
		resetRemovalSeams(t)
		if err := os.Mkdir(w.item("extras"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, w.item("extras", "source.mkv"), "elsewhere")
		return w
	}
	t.Run("listed by the system, same device", func(t *testing.T) {
		w := withExtras(t)
		readMountInfo = func() ([]byte, error) {
			return []byte("1 0 8:1 / / rw - ext4 /dev/sda1 rw\n30 1 8:1 /srv/other " + w.item("extras") + " rw - ext4 /dev/sda1 rw\n"), nil
		}
		if err := w.remove(); !errors.Is(err, ErrWatchFolderInLibrary) {
			t.Fatalf("removal: %v, want it refused", err)
		}
		wantContent(t, w.item("extras", "source.mkv"), "elsewhere")
		wantContent(t, w.item("movie.mkv"), "x")
	})
	t.Run("seen by the walk", func(t *testing.T) {
		w := withExtras(t)
		mountBoundary = func(dirfd int, name string, dev uint64) (bool, error) {
			if name == "extras" {
				return true, nil
			}
			return systemMountBoundary(dirfd, name, dev)
		}
		if err := w.remove(); !errors.Is(err, ErrWatchFolderInLibrary) {
			t.Fatalf("removal: %v, want it refused", err)
		}
		wantContent(t, w.item("extras", "source.mkv"), "elsewhere")
		wantContent(t, w.item("movie.mkv"), "x")
		w.noGrave(t)
	})
	t.Run("the item itself", func(t *testing.T) {
		w := withExtras(t)
		mountBoundary = func(dirfd int, name string, dev uint64) (bool, error) {
			if name == pinnedItem {
				return true, nil
			}
			return systemMountBoundary(dirfd, name, dev)
		}
		if err := w.remove(); !errors.Is(err, ErrWatchFolderInLibrary) {
			t.Fatalf("removal: %v, want it refused", err)
		}
		wantContent(t, w.item("extras", "source.mkv"), "elsewhere")
	})
	t.Run("mounted while the item is deleted", func(t *testing.T) {
		w := withExtras(t)
		mounted := false
		betweenRemovalPasses = func() { mounted = true }
		mountBoundary = func(dirfd int, name string, dev uint64) (bool, error) {
			if mounted && name == "extras" {
				return true, nil
			}
			return systemMountBoundary(dirfd, name, dev)
		}
		if err := w.remove(); err == nil {
			t.Fatal("removal through a mount succeeded")
		}
		wantContent(t, w.item("extras", "source.mkv"), "elsewhere")
		w.noGrave(t)
	})
	t.Run("undecidable", func(t *testing.T) {
		w := withExtras(t)
		mountBoundary = func(int, string, uint64) (bool, error) { return false, errors.New("statx: not supported") }
		if err := w.remove(); !RemovalRefused(err) {
			t.Fatalf("removal: %v, want it refused", err)
		}
		wantContent(t, w.item("extras", "source.mkv"), "elsewhere")
	})
}

// An item named partial in the tree the check inspected is not ready.
func TestAnItemInspectedPartialIsNotReady(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	writeTestFile(t, w.item("movie.mkv.part"), "partial")
	if err := w.remove(); !errors.Is(err, ErrItemNotReady) {
		t.Fatalf("removal: %v, want it refused as not ready", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A removal whose first delete fails, before anything of the item is
// gone, says it removed nothing; one stopped after deleting part of the
// item does not.
func TestARemovalSaysWhetherItRemovedAnything(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root deletes from a folder it may not write")
	}
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	locked := w.item()
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	err := w.remove()
	if err == nil || !errors.Is(err, ErrNothingRemoved) {
		t.Fatalf("removal from a folder it cannot change: %v, want it marked as removing nothing", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
	w.noGrave(t)

	w = newPinnedWorld(t)
	writeTestFile(t, w.item("a.nfo"), "a")
	// A downloader holding the item open from before adds an entry to it
	// once the deletes started: the item cannot be removed, goes back
	// where it was, and the removal stops part-way.
	handle, err := os.Open(w.item())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Close() }()
	unlinks := 0
	beforeUnlink = func(string) {
		if unlinks++; unlinks == 2 {
			fd, err := unix.Openat(int(handle.Fd()), "z.new", unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			_ = unix.Close(fd)
		}
	}
	if err := w.remove(); err == nil || errors.Is(err, ErrNothingRemoved) || RemovalRefused(err) {
		t.Fatalf("removal stopped part-way: %v, want a failure that removed part of the item", err)
	}
	// The entry added stays, its folder back where it was.
	if _, err := os.Lstat(w.item("z.new")); err != nil {
		t.Errorf("added entry: %v, want it kept", err)
	}
	w.noGrave(t)
}

// graves lists the private folders a removal left in the watch folder.
func (w pinnedWorld) graves(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(w.downloads)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".telecine-removing-") {
			out = append(out, filepath.Join(w.downloads, e.Name()))
		}
	}
	return out
}

// An entry that cannot be moved aside because the private folder was
// removed meanwhile is still there: the removal is refused, not taken for
// an item someone else deleted.
func TestARemovalWhosePrivateFolderVanishesKeepsTheItem(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	beforeStaging = func(string) {
		for _, g := range w.graves(t) {
			if err := os.Remove(g); err != nil {
				t.Fatal(err)
			}
		}
	}
	err := w.remove()
	if errors.Is(err, ErrNotFound) || !errors.Is(err, ErrNothingRemoved) || !RemovalRefused(err) {
		t.Fatalf("removal: %v, want it refused with nothing removed", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
}

// An item replaced at its name before its move, whose name is taken again
// before the replacement can go back, keeps the replacement in the private
// folder, which is kept and named by the error; the newer entry keeps the
// name.
func TestAReplacementWhoseNameIsTakenAgainIsKeptInThePrivateFolder(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	file := filepath.Join(w.downloads, "Dune.2021.1080p.mkv")
	writeTestFile(t, file, "dune")
	beforeStaging = func(string) {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, file, "replacement")
	}
	afterStaging = func(string) { writeTestFile(t, file, "newer") }
	err := RemoveItemOutsideRoots(context.Background(), w.client, "Dune.2021.1080p.mkv", []string{w.library})
	if !errors.Is(err, ErrNothingRemoved) || !RemovalRefused(err) {
		t.Fatalf("removal: %v, want it refused with nothing removed", err)
	}
	wantContent(t, file, "newer")
	graves := w.graves(t)
	if len(graves) != 1 {
		t.Fatalf("private folders %v, want the one kept", graves)
	}
	kept := filepath.Join(graves[0], "Dune.2021.1080p.mkv")
	wantContent(t, kept, "replacement")
	if !strings.Contains(err.Error(), kept) {
		t.Errorf("error %q does not name %s", err, kept)
	}
}

// What the removal's identity check rests on, on every platform: while an
// entry is held open its inode is not freed, so an entry made in its place
// never has its identity, even on a filesystem that gives a freed inode
// number out again at once (ext4 does).
func TestAnEntryHeldOpenKeepsItsIdentityFromAReplacement(t *testing.T) {
	dir := t.TempDir()
	parent, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = parent.Close() }()
	for _, folder := range []bool{true, false} {
		name := "entry"
		make := func() {
			if folder {
				if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
					t.Fatal(err)
				}
				return
			}
			writeTestFile(t, filepath.Join(dir, name), "")
		}
		make()
		var st unix.Stat_t
		if err := unix.Fstatat(int(parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			t.Fatal(err)
		}
		held, err := openEntry(parent, name, &st)
		if err != nil {
			t.Fatal(err)
		}
		fp := fingerprintOfStat(&st)
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		make()
		var now unix.Stat_t
		if err := unix.Fstatat(int(parent.Fd()), name, &now, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			t.Fatal(err)
		}
		if isHeld(held, fp, &now) {
			t.Errorf("folder %v: the replacement %s matches the entry held open", folder, statID(&now))
		}
		_ = held.Close()
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// A private folder replaced between being made and being opened (by
// another service that may change the folder holding the item) is not
// used: nothing is moved into it or deleted, and it stays.
func TestAPrivateFolderReplacedBeforeItIsOpenedIsNotUsed(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	var replaced string
	afterGraveMade = func(path string) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
		replaced = path
	}
	err := w.remove()
	if !errors.Is(err, ErrNothingRemoved) || !RemovalRefused(err) {
		t.Fatalf("removal: %v, want it refused with nothing removed", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
	if entries, err := os.ReadDir(replaced); err != nil || len(entries) != 0 {
		t.Fatalf("replacement folder: %v, %v; want it kept, empty", entries, err)
	}
}

// A folder in the item the service may not write cannot be moved aside to
// be deleted: the removal is refused before anything is deleted, a
// removable entry beside it included.
func TestAFolderTheServiceCannotChangeRefusesTheRemovalFirst(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root changes any folder")
	}
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	locked := w.item("locked")
	if err := os.Mkdir(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	err := w.remove()
	if !errors.Is(err, ErrNothingRemoved) || !RemovalRefused(err) {
		t.Fatalf("removal: %v, want it refused with nothing removed", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
	w.noGrave(t)
}

// A file the service may not read is removable on Linux: pinning it with
// O_PATH needs no permission on it, and deleting it only the folder's.
// macOS opens nothing it may not read, so there the item is refused.
func TestAFileTheServiceCannotReadIsRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	if runtime.GOOS == "darwin" {
		t.Skip("macOS cannot hold open a file it may not read")
	}
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	if err := os.Chmod(w.item("movie.mkv"), 0o200); err != nil {
		t.Fatal(err)
	}
	if err := w.remove(); err != nil {
		t.Fatalf("removal: %v", err)
	}
	if _, err := os.Lstat(w.item()); !os.IsNotExist(err) {
		t.Errorf("item: %v, want it removed", err)
	}
	w.noGrave(t)
}

// A folder of the item moved away between the passes, into the library
// say, with a new entry made at its name, is not emptied where it went:
// the removal moves the entry at the name aside first, finds it is not the
// folder it pinned, and touches nothing in the folder moved away.
func TestAFolderMovedAwayMidRemovalIsNotEmptied(t *testing.T) {
	for name, folder := range map[string][]string{"the item": nil, "a folder in it": {"extras"}} {
		t.Run(name, func(t *testing.T) {
			w := newPinnedWorld(t)
			resetRemovalSeams(t)
			if err := os.Mkdir(w.item("extras"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, w.item("extras", "featurette.mkv"), "extra")
			moved := filepath.Join(w.library, "Moved")
			from := w.item(folder...)
			betweenRemovalPasses = func() {
				if err := os.Rename(from, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(from, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The item itself is checked before anything is deleted; a
			// folder in it, once entries beside it may have gone.
			err := w.remove()
			if err == nil || (folder == nil && !errors.Is(err, ErrNothingRemoved)) {
				t.Fatalf("removal: %v, want it stopped", err)
			}
			want := filepath.Join(moved, "featurette.mkv")
			if folder == nil {
				want = filepath.Join(moved, "extras", "featurette.mkv")
				wantContent(t, filepath.Join(moved, "movie.mkv"), "x")
			}
			wantContent(t, want, "extra")
			w.noGrave(t)
		})
	}
}

// A removal that runs out of file descriptors holding the item open is a
// failure of the service that removed nothing, not an item that changed.
func TestARemovalOutOfDescriptorsIsAFailureThatRemovedNothing(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	openHeld = func(*os.File, string, *unix.Stat_t) (*os.File, error) { return nil, unix.EMFILE }
	err := w.remove()
	if !errors.Is(err, ErrRequestFailed) || !errors.Is(err, ErrNothingRemoved) || RemovalRefused(err) {
		t.Fatalf("removal: %v, want a failure that removed nothing", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
}

// Running out of descriptors while telling whether a folder of the item is
// a mount (opening /proc/self/fdinfo or the folder where statx is denied)
// is a failure that removed nothing, as any other open is, not a refusal
// of the item.
func TestOutOfDescriptorsTellingAMountIsAFailureThatRemovedNothing(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	mountBoundary = func(int, string, uint64) (bool, error) {
		return false, fmt.Errorf("mount of %q: read /proc/self/fdinfo/9: %w", pinnedItem, unix.EMFILE)
	}
	err := w.remove()
	if !errors.Is(err, ErrRequestFailed) || !errors.Is(err, ErrNothingRemoved) || RemovalRefused(err) {
		t.Fatalf("removal: %v, want a failure that removed nothing", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
}

// An item the removal stopped in, inside the private folder, which cannot
// go back because its name was taken meanwhile, stays in the private
// folder, and the error says where.
func TestAStoppedFolderWhoseNameIsTakenIsReportedWhereItIsKept(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	afterStaging = func(string) {
		// The item is in the private folder: something is added to it
		// through a handle held from before (here, by its path there), and
		// a new folder takes its name in the watch folder.
		writeTestFile(t, w.live(t, "new.part"), "partial")
		if err := os.Mkdir(w.item(), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	err := w.remove()
	if err == nil {
		t.Fatal("removal succeeded")
	}
	graves := w.graves(t)
	if len(graves) != 1 {
		t.Fatalf("private folders %v, want the one kept", graves)
	}
	kept := filepath.Join(graves[0], pinnedItem)
	wantContent(t, filepath.Join(kept, "new.part"), "partial")
	wantContent(t, filepath.Join(kept, "movie.mkv"), "x")
	if !strings.Contains(err.Error(), kept) {
		t.Errorf("error %q does not name %s", err, kept)
	}
}

// On a filesystem without a no-replace rename (NFS, CIFS), an item the
// removal stopped in is not moved back by a plain rename, which would
// replace an empty folder made at its name meanwhile: it stays in the
// private folder, and the error says where.
func TestAStoppedFolderIsKeptWithoutANoReplaceRename(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	renameExcl = func(int, string, int, string) error { return errors.ErrUnsupported }
	afterStaging = func(string) { writeTestFile(t, w.live(t, "new.part"), "partial") }
	err := w.remove()
	if err == nil {
		t.Fatal("removal succeeded")
	}
	graves := w.graves(t)
	if len(graves) != 1 {
		t.Fatalf("private folders %v, want the one kept", graves)
	}
	kept := filepath.Join(graves[0], pinnedItem)
	wantContent(t, filepath.Join(kept, "new.part"), "partial")
	wantContent(t, filepath.Join(kept, "movie.mkv"), "x")
	if !strings.Contains(err.Error(), kept) {
		t.Errorf("error %q does not name %s", err, kept)
	}
}

// Folders named alike at every depth are removed, with a no-replace
// rename or without one: only the item itself is moved into the private
// folder, which holds nothing else, so no name there clashes.
func TestEntriesWhoseNamesClashInThePrivateFolderAreRemoved(t *testing.T) {
	for name, unsupported := range map[string]bool{"no-replace rename": false, "plain rename": true} {
		t.Run(name, func(t *testing.T) {
			w := newPinnedWorld(t)
			resetRemovalSeams(t)
			if unsupported {
				renameExcl = func(int, string, int, string) error { return errors.ErrUnsupported }
			}
			deep := w.item("Q.0", "Q", "Q", pinnedItem)
			if err := os.MkdirAll(deep, 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(deep, "f"), "f")
			if err := w.remove(); err != nil {
				t.Fatalf("removal: %v", err)
			}
			if _, err := os.Lstat(w.item()); !os.IsNotExist(err) {
				t.Errorf("item: %v, want it removed", err)
			}
			w.noGrave(t)
		})
	}
}

// A folder and its child that share a name as long as a filesystem allows
// are removed: the child's clash with its folder at the private folder's
// top is resolved by a short name of the removal's own, never by one
// longer than the original.
func TestEntriesWithClashingNamesOfTheLongestLengthAreRemoved(t *testing.T) {
	for name, unsupported := range map[string]bool{"no-replace rename": false, "plain rename": true} {
		t.Run(name, func(t *testing.T) {
			w := newPinnedWorld(t)
			resetRemovalSeams(t)
			if unsupported {
				renameExcl = func(int, string, int, string) error { return errors.ErrUnsupported }
			}
			long := strings.Repeat("n", 255)
			deep := w.item(long, long)
			if err := os.MkdirAll(deep, 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(deep, "f"), "f")
			if err := w.remove(); err != nil {
				t.Fatalf("removal: %v", err)
			}
			if _, err := os.Lstat(w.item()); !os.IsNotExist(err) {
				t.Errorf("item: %v, want it removed", err)
			}
			w.noGrave(t)
		})
	}
}

// openDescriptors counts the process's open file descriptors.
func openDescriptors(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// A wide item is removed holding open at once only a few folders, however
// many entries it has: one per level, the item, and the watch folder and
// private folder, not one per entry.
func TestAWideItemIsRemovedWithFewDescriptors(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	for i := range 3 {
		dir := w.item(fmt.Sprintf("disc%d", i), "VIDEO_TS")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for j := range 300 {
			writeTestFile(t, filepath.Join(dir, fmt.Sprintf("VTS_%03d.VOB", j)), "v")
		}
	}
	before := openDescriptors(t)
	most := 0
	beforeUnlink = func(string) { most = max(most, openDescriptors(t)-before) }
	if err := w.remove(); err != nil {
		t.Fatalf("removal: %v", err)
	}
	if most == 0 || most > 10 {
		t.Fatalf("held %d more descriptors at most while deleting 900 files, want a few", most)
	}
	if _, err := os.Lstat(w.item()); !os.IsNotExist(err) {
		t.Errorf("item: %v, want it removed", err)
	}
}

// Running out of file descriptors opening the private folder is a failure
// of the service that removed nothing, and leaves no private folder.
func TestOutOfDescriptorsOpeningThePrivateFolderRemovesNothing(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	openDirAt = func(int, string, int, uint32) (int, error) { return -1, unix.EMFILE }
	err := w.remove()
	if !errors.Is(err, ErrRequestFailed) || !errors.Is(err, ErrNothingRemoved) || RemovalRefused(err) {
		t.Fatalf("removal: %v, want a failure that removed nothing", err)
	}
	wantContent(t, w.item("movie.mkv"), "x")
	w.noGrave(t)
}

// A process holding a handle on the item from before the removal can still
// change it once it is in the private folder. It cannot get anything
// outside the item deleted that way: a folder it moves out, into the
// library say, is not emptied where it went, and a library file it moves
// in at a recorded name is not deleted.
func TestAHandleHeldOnTheItemGetsNothingOutsideItDeleted(t *testing.T) {
	setup := func(t *testing.T) (pinnedWorld, *os.File) {
		w := newPinnedWorld(t)
		resetRemovalSeams(t)
		if err := os.Mkdir(w.item("extras"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, w.item("extras", "featurette.mkv"), "extra")
		handle, err := os.Open(w.item())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = handle.Close() })
		return w, handle
	}
	t.Run("a folder moved out", func(t *testing.T) {
		w, handle := setup(t)
		moved := filepath.Join(w.library, "Moved")
		beforeStaging = func(name string) {
			if name == "extras" {
				if err := unix.Renameat(int(handle.Fd()), "extras", unix.AT_FDCWD, moved); err != nil {
					t.Fatal(err)
				}
			}
		}
		_ = w.remove()
		wantContent(t, filepath.Join(moved, "featurette.mkv"), "extra")
	})
	t.Run("a library file moved in", func(t *testing.T) {
		w, handle := setup(t)
		outside := filepath.Join(w.library, pinnedItem, "movie.mkv")
		writeTestFile(t, outside, "library file")
		beforeStaging = func(name string) {
			if name == "movie.mkv" {
				if err := unix.Renameat(unix.AT_FDCWD, outside, int(handle.Fd()), "movie.mkv"); err != nil {
					t.Fatal(err)
				}
			}
		}
		err := w.remove()
		if err == nil {
			t.Fatal("removal of an item holding a file moved in succeeded")
		}
		// The library file is wherever the item now is, intact.
		found := false
		_ = filepath.WalkDir(w.downloads, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if b, rerr := os.ReadFile(p); rerr == nil && string(b) == "library file" {
					found = true
				}
			}
			return nil
		})
		if !found {
			t.Fatal("the library file moved into the item was deleted")
		}
	})
}

// Running out of file descriptors once part of the item is deleted is a
// removal cut short, not one that removed nothing.
func TestOutOfDescriptorsAfterADeleteIsAPartialRemoval(t *testing.T) {
	w := newPinnedWorld(t)
	resetRemovalSeams(t)
	for _, d := range []string{"a", "b"} {
		if err := os.Mkdir(w.item(d), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, w.item(d, "f"), d)
	}
	deletes := 0
	beforeUnlink = func(string) { deletes++ }
	opens := 0
	afterStaging = func(string) {
		// From here every folder open fails once a delete happened.
		prev := openDirAt
		openDirAt = func(fd int, path string, flags int, mode uint32) (int, error) {
			if deletes > 0 {
				opens++
				return -1, unix.EMFILE
			}
			return prev(fd, path, flags, mode)
		}
	}
	err := w.remove()
	if err == nil || errors.Is(err, ErrNothingRemoved) || RemovalRefused(err) {
		t.Fatalf("removal: %v, want one cut short", err)
	}
	if opens == 0 {
		t.Fatal("no folder open failed after a delete")
	}
}
