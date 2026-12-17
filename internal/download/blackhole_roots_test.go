package download

import (
	"errors"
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
