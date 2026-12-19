package download

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestABlackholeWatchingALibraryRootRemovesNothing(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	library := filepath.Join(dir, "movies")
	watch := filepath.Join(dir, "watch")
	for _, d := range []string{library, watch} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(library, alias); err != nil {
		t.Fatal(err)
	}
	cfg := func(w string) domain.DownloadClientConfig {
		return domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
			Settings: domain.BlackholeSettings{Folder: w, WatchFolder: w, Protocol: domain.ProtocolTorrent}}
	}
	for name, w := range map[string]string{
		"the root":            library,
		"inside the root":     filepath.Join(library, "Arrival (2016)"),
		"holding the root":    dir,
		"aliased to the root": alias,
	} {
		if err := CheckRemovalOutsideRoots(cfg(w), "", []string{library}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("watch folder %s: %v, want it refused", name, err)
		}
	}
	if err := CheckRemovalOutsideRoots(cfg(watch), "", []string{library}); err != nil {
		t.Errorf("a watch folder beside the library: %v", err)
	}
	if err := CheckRemovalOutsideRoots(cfg(filepath.Join(dir, "movies-watch")), "", []string{library}); err != nil {
		t.Errorf("a watch folder sharing a name prefix: %v", err)
	}
	other := domain.DownloadClientConfig{Kind: domain.DownloadClientKindQBittorrent}
	if err := CheckRemovalOutsideRoots(other, "", []string{library}); err != nil {
		t.Errorf("a qBittorrent client: %v", err)
	}
}

// A watch folder spelled relative to the working directory, or with
// another case on a case-insensitive volume, is still the library.
func TestABlackholeWatchingTheLibraryUnderAnotherSpellingRemovesNothing(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	library := filepath.Join(dir, "Movies")
	if err := os.MkdirAll(filepath.Join(library, "Arrival (2016)"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := func(w string) domain.DownloadClientConfig {
		return domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
			Settings: domain.BlackholeSettings{Folder: w, WatchFolder: w, Protocol: domain.ProtocolTorrent}}
	}
	t.Chdir(dir)
	for _, w := range []string{"Movies", "Movies/Arrival (2016)", "."} {
		if err := CheckRemovalOutsideRoots(cfg(w), "", []string{library}); !errors.Is(err, ErrWatchFolderInLibrary) {
			t.Errorf("relative watch folder %q: %v, want it refused", w, err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "watch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckRemovalOutsideRoots(cfg("watch"), "", []string{library}); err != nil {
		t.Errorf("a relative watch folder beside the library: %v", err)
	}
	lower := filepath.Join(dir, "movies")
	a, errA := os.Stat(lower)
	b, errB := os.Stat(library)
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		t.Skip("the volume is case-sensitive")
	}
	for _, w := range []string{lower, filepath.Join(lower, "Arrival (2016)")} {
		if err := CheckRemovalOutsideRoots(cfg(w), "", []string{library}); !errors.Is(err, ErrWatchFolderInLibrary) {
			t.Errorf("watch folder %q spelled in another case: %v, want it refused", w, err)
		}
	}
}

// A read-only blackhole deletes nothing, so watching the library does not
// stop its items leaving the queue: its removal is refused as read-only.
func TestAReadOnlyBlackholeWatchingTheLibraryIsNotRefused(t *testing.T) {
	library := t.TempDir()
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: library, WatchFolder: library, Protocol: domain.ProtocolTorrent, ReadOnly: true}}
	if err := CheckRemovalOutsideRoots(cfg, "", []string{library}); err != nil {
		t.Fatalf("a read-only blackhole watching the library: %v, want no refusal", err)
	}
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveItem(t.Context(), "anything", true); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("removing from a read-only blackhole: %v, want ErrReadOnly", err)
	}
}

// A library root mounted from a folder inside a watched item shares no
// path with the watch folder: removing the item deletes the library's
// files all the same, so it is refused.
func TestABlackholeWhoseItemHoldsAMountedLibraryRootRemovesNothing(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	inside := filepath.Join(watch, "Arrival.2016.1080p", "library")
	library := filepath.Join(dir, "movies")
	for _, d := range []string{inside, library} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The mount: the library root is, on disk, the folder in the item.
	statPath = func(p string) (os.FileInfo, error) {
		if p == library {
			p = inside
		}
		return os.Stat(p)
	}
	t.Cleanup(func() { statPath = os.Stat })
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: watch, WatchFolder: watch, Protocol: domain.ProtocolTorrent}}
	const item = "Arrival.2016.1080p"
	if err := CheckRemovalOutsideRoots(cfg, item, []string{library}); !errors.Is(err, ErrWatchFolderInLibrary) {
		t.Fatalf("a library root mounted from inside a watched item: %v, want it refused", err)
	}
	if err := CheckRemovalOutsideRoots(cfg, item, []string{filepath.Join(library, "Arrival (2016)")}); !errors.Is(err, ErrWatchFolderInLibrary) {
		t.Fatalf("a folder under that mounted root: %v, want it refused", err)
	}
	// Another item's removal does not delete that tree.
	if err := os.Mkdir(filepath.Join(watch, "Dune.2021.1080p"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckRemovalOutsideRoots(cfg, "Dune.2021.1080p", []string{library}); err != nil {
		t.Fatalf("removing another item of the watch folder: %v", err)
	}
	statPath = os.Stat
	if err := CheckRemovalOutsideRoots(cfg, item, []string{library}); err != nil {
		t.Fatalf("the same library root not mounted there: %v", err)
	}
}

// Only the tree a removal deletes is inspected: an unreadable folder
// elsewhere in the watch folder does not stop another item's removal, but
// an unreadable folder inside the item does.
func TestAnUnreadableFolderBlocksOnlyTheRemovalThatDeletesIt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	locked := filepath.Join(watch, ".partial", "locked")
	lockedInItem := filepath.Join(watch, "Arrival.2016.1080p", "locked")
	for _, d := range []string{locked, lockedInItem, filepath.Join(watch, "Dune.2021.1080p"), filepath.Join(dir, "movies")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{locked, lockedInItem} {
		if err := os.Chmod(d, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(d, 0o755) })
	}
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: watch, WatchFolder: watch, Protocol: domain.ProtocolTorrent}}
	roots := []string{filepath.Join(dir, "movies")}
	if err := CheckRemovalOutsideRoots(cfg, "Dune.2021.1080p", roots); err != nil {
		t.Fatalf("removing an item beside an unreadable folder: %v", err)
	}
	err = CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", roots)
	if !errors.Is(err, ErrWatchFolderInLibrary) {
		t.Fatalf("removing an item holding an unreadable folder: %v, want it refused", err)
	}
	// Refused for what it is: unreadable, not an overlap.
	if msg := err.Error(); strings.Contains(msg, "overlaps") || !strings.Contains(msg, "could not be inspected") || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("refusal %q, want it to say the item could not be inspected", msg)
	}
}

// A watch folder not yet created holds nothing a removal could reach.
func TestABlackholeWithoutItsWatchFolderYetIsNotRefused(t *testing.T) {
	dir := t.TempDir()
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: filepath.Join(dir, "watch"), WatchFolder: filepath.Join(dir, "watch"), Protocol: domain.ProtocolTorrent}}
	if err := CheckRemovalOutsideRoots(cfg, "", []string{filepath.Join(dir, "movies")}); err != nil {
		t.Fatalf("a watch folder that does not exist yet: %v", err)
	}
}

// A library root mounted from a category folder of the watch folder holds
// every item below it: removing one of them deletes files the root shows,
// though the item's own tree holds no root.
func TestABlackholeItemBelowAMountedCategoryRootRemovesNothing(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	category := filepath.Join(watch, "movies")
	library := filepath.Join(dir, "library")
	for _, d := range []string{filepath.Join(category, "Arrival.2016.1080p"), library} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	id := blackholeEntryID("movies/Arrival.2016.1080p")
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: watch, WatchFolder: watch, Protocol: domain.ProtocolTorrent}}
	if err := CheckRemovalOutsideRoots(cfg, id, []string{library}); err != nil {
		t.Fatalf("a library root apart from the watch folder: %v", err)
	}
	// The mount: the library root is, on disk, the category folder.
	statPath = func(p string) (os.FileInfo, error) {
		if p == library {
			p = category
		}
		return os.Stat(p)
	}
	t.Cleanup(func() { statPath = os.Stat })
	if err := CheckRemovalOutsideRoots(cfg, id, []string{library}); !errors.Is(err, ErrWatchFolderInLibrary) {
		t.Fatalf("an item below a library root mounted from its category: %v, want it refused", err)
	}
}

// A watch folder mounted from a folder of a library root, which nothing
// catalogued names, shares no path or ancestor with the root on this
// side: the mounts say both show one filesystem, the watch folder inside
// the root, so its items are not removed. So is an item holding a mount
// of the library.
func TestABlackholeWatchingAMountedFolderOfTheLibraryRemovesNothing(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "black hole")
	library := filepath.Join(dir, "library")
	inItem := filepath.Join(watch, "Dune.2021.1080p", "extras")
	for _, d := range []string{filepath.Join(watch, "Arrival.2016.1080p"), inItem, library} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	esc := func(p string) string { return strings.ReplaceAll(p, " ", `\040`) }
	table := func(watchDev, watchRoot string, more ...string) func() ([]byte, error) {
		lines := []string{
			"1 0 0:30 / / rw - overlay overlay rw",
			"20 1 8:1 /data/media/movies " + esc(library) + " rw - ext4 /dev/sda1 rw",
			"21 1 " + watchDev + " " + watchRoot + " " + esc(watch) + " rw - ext4 /dev/sda1 rw",
		}
		return func() ([]byte, error) { return []byte(strings.Join(append(lines, more...), "\n") + "\n"), nil }
	}
	t.Cleanup(func() { readMountInfo = systemMountInfo })
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: watch, WatchFolder: watch, Protocol: domain.ProtocolTorrent}}
	roots := []string{library}

	readMountInfo = table("8:1", "/data/media/movies/incoming")
	for _, id := range []string{"Arrival.2016.1080p", ""} {
		if err := CheckRemovalOutsideRoots(cfg, id, roots); !errors.Is(err, ErrWatchFolderInLibrary) {
			t.Errorf("item %q of a watch folder mounted from inside the library root: %v, want it refused", id, err)
		}
	}
	readMountInfo = table("8:1", "/data/media")
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", roots); !errors.Is(err, ErrWatchFolderInLibrary) {
		t.Errorf("a watch folder mounted from the folder holding the library root: %v, want it refused", err)
	}
	for name, read := range map[string]func() ([]byte, error){
		"from a folder beside the library":   table("8:1", "/data/downloads"),
		"from another filesystem":            table("8:2", "/data/media/movies/incoming"),
		"from a folder sharing a name start": table("8:1", "/data/media/movies-incoming"),
	} {
		readMountInfo = read
		if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", roots); err != nil {
			t.Errorf("a watch folder mounted %s: %v", name, err)
		}
	}
	// A folder in one item is mounted from the library: removing that item
	// deletes through the mount; removing another does not.
	readMountInfo = table("8:1", "/data/downloads", "22 21 8:1 /data/media/movies/Dune\\040(2021) "+esc(inItem)+" rw - ext4 /dev/sda1 rw")
	if err := CheckRemovalOutsideRoots(cfg, "Dune.2021.1080p", roots); !errors.Is(err, ErrWatchFolderInLibrary) {
		t.Errorf("an item holding a mount of the library: %v, want it refused", err)
	}
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", roots); err != nil {
		t.Errorf("an item beside the one holding the mount: %v", err)
	}
	// Mounts that cannot be read cannot rule it out.
	readMountInfo = func() ([]byte, error) { return nil, fs.ErrPermission }
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", roots); !errors.Is(err, ErrWatchFolderInLibrary) || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("unreadable mounts: %v, want the removal refused as uninspected", err)
	}
}

// A library path that exists but cannot be looked at could lead anywhere,
// into the item too: the removal is refused as uninspected. One that does
// not exist leads nowhere and refuses nothing.
func TestALibraryPathThatCannotBeResolvedBlocksTheRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches every directory")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	item := filepath.Join(watch, "Arrival.2016.1080p")
	locked := filepath.Join(dir, "locked")
	for _, d := range []string{item, locked} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(locked, "movies")
	if err := os.Symlink(item, alias); err != nil {
		t.Fatal(err)
	}
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: watch, WatchFolder: watch, Protocol: domain.ProtocolTorrent}}
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{alias}); !errors.Is(err, ErrWatchFolderInLibrary) {
		t.Fatalf("a library alias into the item: %v, want it refused", err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	err = CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{alias})
	if !errors.Is(err, ErrWatchFolderInLibrary) || !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "could not be inspected") {
		t.Fatalf("the same alias below a folder that cannot be searched: %v, want it refused as uninspected", err)
	}
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{filepath.Join(dir, "gone", "movies")}); err != nil {
		t.Fatalf("a library root that does not exist: %v", err)
	}
}

// One removal looks at each path once, however many catalogued folders
// share it or its parents: a large library does not multiply the lookups
// a queue removal makes while it holds off the poll.
func TestARemovalLooksAtEachPathOnce(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	library := filepath.Join(dir, "library")
	if err := os.MkdirAll(filepath.Join(watch, "Arrival.2016.1080p", "Subs"), 0o755); err != nil {
		t.Fatal(err)
	}
	var roots []string
	for i := range 50 {
		folder := filepath.Join(library, fmt.Sprintf("Movie %d (2016)", i))
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		roots = append(roots, folder, folder, library)
	}
	stats := map[string]int{}
	statPath = func(p string) (os.FileInfo, error) {
		stats[p]++
		return os.Stat(p)
	}
	t.Cleanup(func() { statPath = os.Stat })
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: watch, WatchFolder: watch, Protocol: domain.ProtocolTorrent}}
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", roots); err != nil {
		t.Fatal(err)
	}
	for p, n := range stats {
		if n > 1 {
			t.Errorf("%s looked at %d times in one removal", p, n)
		}
	}
	// A second removal looks again: nothing is kept between decisions.
	clear(stats)
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", roots); err != nil {
		t.Fatal(err)
	}
	if stats[library] != 1 {
		t.Errorf("the second removal looked at the library %d times, want once", stats[library])
	}
}

// mountTable serves mountinfo lines to the guard for one test.
func mountTable(t *testing.T, lines ...string) {
	t.Helper()
	readMountInfo = func() ([]byte, error) { return []byte(strings.Join(lines, "\n") + "\n"), nil }
	t.Cleanup(func() { readMountInfo = systemMountInfo })
}

// blackholeAt makes a watch folder holding the item Arrival under dir.
func blackholeAt(t *testing.T, watch string) domain.DownloadClientConfig {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(watch, "Arrival.2016.1080p"), 0o755); err != nil {
		t.Fatal(err)
	}
	return domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: watch, WatchFolder: watch, Protocol: domain.ProtocolTorrent}}
}

// Linux escapes only ASCII space, tab, newline and backslash in a mount
// point: a no-break space stays in the field, which is still one field.
func TestAMountPointWithANoBreakSpaceIsReadWhole(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "black\u00a0hole")
	library := filepath.Join(dir, "library")
	cfg := blackholeAt(t, watch)
	mountTable(t,
		"1 0 0:30 / / rw - overlay overlay rw",
		"20 1 8:1 /data/media/movies "+library+" rw - ext4 /dev/sda1 rw",
		"21 1 8:1 /data/media/movies/incoming "+watch+" rw - ext4 /dev/sda1 rw")
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{library}); !refusedAsOverlap(err) {
		t.Fatalf("a watch folder mounted from inside the library, its name holding a no-break space: %v, want it refused", err)
	}
}

// A mount over a library folder hides the mounts attached below it: the
// library path is what the mount on top shows, whatever a hidden mount
// deeper on the same path shows.
func TestAMountHiddenByAnOvermountIsNotTheLibrarysOrigin(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	library := filepath.Join(dir, "library")
	root := filepath.Join(library, "archive")
	cfg := blackholeAt(t, watch)
	mountTable(t,
		"1 0 0:30 / / rw - overlay overlay rw",
		"20 1 8:1 /old "+library+" rw - ext4 /dev/sda1 rw",
		"21 20 8:1 /data/media/movies/archive "+root+" rw - ext4 /dev/sda1 rw",
		// Mounted later over the library folder: 21 is hidden below it.
		"22 20 8:2 /data/other "+library+" rw - ext4 /dev/sdb1 rw",
		"23 1 8:2 /data/other/archive/incoming "+watch+" rw - ext4 /dev/sdb1 rw")
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{root}); !refusedAsOverlap(err) {
		t.Fatalf("a watch folder mounted from inside what the library root shows: %v, want it refused", err)
	}
	// A sibling mount deeper than another of the same parent was mounted
	// first, and is hidden by it: so is its origin.
	mountTable(t,
		"1 0 0:30 / / rw - overlay overlay rw",
		"21 1 8:1 /data/media/movies/archive "+root+" rw - ext4 /dev/sda1 rw",
		"22 1 8:2 /data/other "+library+" rw - ext4 /dev/sdb1 rw",
		"23 1 8:2 /data/other/archive/incoming "+watch+" rw - ext4 /dev/sdb1 rw")
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{root}); !refusedAsOverlap(err) {
		t.Fatalf("a library root under a later mount of its parent: %v, want it refused", err)
	}
}

// A library root holds the mounts below it: one of them showing the folder
// a watch folder is mounted from is library, though the root itself shows
// another folder.
func TestAMountBelowALibraryRootIsTheLibrary(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	library := filepath.Join(dir, "library")
	cfg := blackholeAt(t, watch)
	lines := []string{
		"1 0 0:30 / / rw - overlay overlay rw",
		"20 1 8:1 /data/lib " + library + " rw - ext4 /dev/sda1 rw",
		"21 20 8:1 /data/media/archive " + filepath.Join(library, "archive") + " rw - ext4 /dev/sda1 rw",
		"22 1 8:1 /data/media/archive/incoming " + watch + " rw - ext4 /dev/sda1 rw",
	}
	mountTable(t, lines...)
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{library}); !refusedAsOverlap(err) {
		t.Fatalf("a watch folder mounted from what a mount below the library root shows: %v, want it refused", err)
	}
	// Hidden by a later mount over the root, the nested mount is not the
	// library's.
	mountTable(t, append(lines, "23 20 8:3 /fresh "+library+" rw - ext4 /dev/sdc1 rw")...)
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{library}); err != nil {
		t.Fatalf("a mount hidden below the library root: %v", err)
	}
}

// A mount below an item in what an overmount of the watch folder hides is
// not the item's: the item a removal reaches through the mount on top
// holds no mount, and passes. Without the overmount the same mount is in
// the item, which is refused.
func TestAMountHiddenBelowAnItemByAnOvermountIsNotInIt(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	library := filepath.Join(dir, "library")
	cfg := blackholeAt(t, watch)
	lines := []string{
		"1 0 0:30 / / rw - overlay overlay rw",
		"20 1 8:1 /old " + watch + " rw - ext4 /dev/sda1 rw",
		"21 20 8:3 /other " + filepath.Join(watch, "Arrival.2016.1080p", "Subs") + " rw - ext4 /dev/sdc1 rw",
	}
	mountTable(t, lines...)
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{library}); !errors.Is(err, ErrWatchFolderInLibrary) {
		t.Fatalf("an item holding a mount: %v, want it refused", err)
	}
	// Mounted later over the watch folder: 21 is hidden below it.
	mountTable(t, append(lines, "22 20 8:2 /fresh "+watch+" rw - ext4 /dev/sdb1 rw")...)
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{library}); err != nil {
		t.Fatalf("an item whose mount an overmount hides: %v, want it to pass", err)
	}
}

// A mount namespace's root may name itself as its parent, as the kernel
// sets it up: it is still the root every path is reached from.
func TestAMountRootThatIsItsOwnParentIsTheRoot(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	library := filepath.Join(dir, "library")
	cfg := blackholeAt(t, watch)
	mountTable(t,
		"1 1 0:30 / / rw - overlay overlay rw",
		"20 1 8:1 /data/media/movies "+library+" rw - ext4 /dev/sda1 rw",
		"21 1 8:1 /data/media/movies/incoming "+watch+" rw - ext4 /dev/sda1 rw")
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{library}); !refusedAsOverlap(err) {
		t.Fatalf("a watch folder mounted from inside the library, below a self-parented root: %v, want it refused", err)
	}
}

// Mounts that name no root a path is reached from cannot say where the
// watch folder comes from: the removal is refused as uninspected.
func TestMountsWithoutARootBlockTheRemoval(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch")
	cfg := blackholeAt(t, watch)
	mountTable(t,
		"1 2 0:30 / / rw - overlay overlay rw",
		"2 1 8:1 /data "+dir+" rw - ext4 /dev/sda1 rw")
	err = CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{filepath.Join(dir, "library")})
	if !errors.Is(err, ErrWatchFolderInLibrary) || !strings.Contains(err.Error(), "could not be inspected") {
		t.Fatalf("mounts without a root: %v, want the removal refused as uninspected", err)
	}
}

// refusedAsOverlap reports a removal refused because what it deletes
// reaches the library, not one refused because something could not be
// inspected, which wraps the same error.
func refusedAsOverlap(err error) bool {
	var u uninspected
	return errors.Is(err, ErrWatchFolderInLibrary) && !errors.As(err, &u)
}

// An item of a watch folder spelled relative to the working directory is
// compared with the mounts by its absolute path: a safe item is removable,
// and a mount of the library inside it is still found.
func TestAnItemOfARelativeWatchFolderIsCheckedAgainstTheMounts(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	library := filepath.Join(dir, "library")
	inItem := filepath.Join(dir, "watch", "Dune.2021.1080p", "extras")
	for _, d := range []string{filepath.Join(dir, "watch", "Arrival.2016.1080p"), inItem, library} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	t.Cleanup(func() { readMountInfo = systemMountInfo })
	readMountInfo = func() ([]byte, error) {
		return []byte(strings.Join([]string{
			"1 0 0:30 / / rw - overlay overlay rw",
			"20 1 8:1 /data/media/movies " + library + " rw - ext4 /dev/sda1 rw",
			"22 1 8:1 /data/media/movies/Dune " + inItem + " rw - ext4 /dev/sda1 rw",
		}, "\n") + "\n"), nil
	}
	cfg := domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole,
		Settings: domain.BlackholeSettings{Folder: "watch", WatchFolder: "watch", Protocol: domain.ProtocolTorrent}}
	if err := CheckRemovalOutsideRoots(cfg, "Arrival.2016.1080p", []string{library}); err != nil {
		t.Errorf("an item beside the library under a relative watch folder: %v", err)
	}
	if err := CheckRemovalOutsideRoots(cfg, "Dune.2021.1080p", []string{library}); !errors.Is(err, ErrWatchFolderInLibrary) || errors.As(err, new(uninspected)) {
		t.Errorf("an item holding a mount of the library under a relative watch folder: %v, want it refused as an overlap", err)
	}
}
