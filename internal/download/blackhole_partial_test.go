package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// An item that holds a partial file again by the time it is removed is
// being downloaded: a listing would not show it, and its removal deletes
// nothing and says the item is not ready, not that it is gone.
func TestRemovingABlackholeItemThatIsPartialAgainKeepsIt(t *testing.T) {
	watch := t.TempDir()
	client, err := NewClient(domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole, Name: "bh",
		Settings: domain.BlackholeSettings{Protocol: domain.ProtocolTorrent, Folder: t.TempDir(), WatchFolder: watch}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	item := filepath.Join(watch, "Arrival.2016.1080p")
	if err := os.MkdirAll(filepath.Join(item, "Subs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item, "movie.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	items, err := client.GetItems(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("listing = %v, %v; want the ready item", items, err)
	}
	// The downloader starts writing into the item again.
	if err := os.WriteFile(filepath.Join(item, "Subs", "en.srt.part"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveItem(ctx, items[0].DownloadID, true); !errors.Is(err, ErrItemNotReady) || errors.Is(err, ErrNotFound) {
		t.Fatalf("remove = %v, want it refused as not ready, not reported gone", err)
	}
	if b, err := os.ReadFile(filepath.Join(item, "movie.mkv")); err != nil || string(b) != "video" {
		t.Fatalf("the item's file = %q, %v; want it kept", b, err)
	}
}

// An item whose tree cannot be walked, as a delete that failed part-way on
// an unreadable folder leaves it, is still listed: an item missing from
// the listing is one that is gone. It lists as not ready to move.
func TestABlackholeItemThatCannotBeWalkedIsStillListed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	watch := t.TempDir()
	client, err := NewClient(domain.DownloadClientConfig{Kind: domain.DownloadClientKindBlackhole, Name: "bh",
		Settings: domain.BlackholeSettings{Protocol: domain.ProtocolTorrent, Folder: t.TempDir(), WatchFolder: watch}})
	if err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(watch, "Arrival.2016.1080p", "Subs")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "en.srt"), []byte("sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	items, err := client.GetItems(context.Background())
	if err != nil || len(items) != 1 {
		t.Fatalf("listing = %+v, %v; want the item still on disk", items, err)
	}
	if items[0].Status != ItemStatusDownloading || items[0].CanMoveFiles {
		t.Fatalf("item %+v, want it listed as not ready", items[0])
	}
}
