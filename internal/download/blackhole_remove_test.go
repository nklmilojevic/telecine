package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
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
