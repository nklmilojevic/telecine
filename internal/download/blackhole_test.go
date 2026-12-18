package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestBlackholeTestAddScanAndRemove(t *testing.T) {
	dropDir := t.TempDir()
	watchDir := t.TempDir()

	client, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindBlackhole,
		Name: "TorrentBlackhole",
		Settings: domain.BlackholeSettings{
			Protocol:            domain.ProtocolTorrent,
			Folder:              dropDir,
			WatchFolder:         watchDir,
			SaveMagnetFiles:     true,
			MagnetFileExtension: ".magnet",
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()

	// Test validates directories
	info, err := client.Test(ctx)
	if err != nil {
		t.Fatalf("Test() error = %v", err)
	}
	if len(info.OutputRoots) != 1 || info.OutputRoots[0] != watchDir {
		t.Fatalf("OutputRoots = %v, want [%s]", info.OutputRoots, watchDir)
	}

	// Add atomic .torrent write
	id, err := client.Add(ctx, AddRequest{
		Filename: "Movie.2024.torrent",
		Data:     []byte("torrent-content"),
	})
	if err != nil {
		t.Fatalf("Add(torrent) error = %v", err)
	}
	if id == "" {
		t.Fatal("expected non-empty downloadID")
	}

	written, err := os.ReadFile(filepath.Join(dropDir, "Movie.2024.torrent"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(written) != "torrent-content" {
		t.Fatalf("written = %q, want torrent-content", string(written))
	}
	if _, err := os.Stat(filepath.Join(dropDir, "Movie.2024.torrent"+blackholeTempSuffix)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file still exists: %v", err)
	}

	// Add magnet file
	magnetID, err := client.Add(ctx, AddRequest{
		Title:       "Magnet.Movie.2024",
		DownloadURL: "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01",
	})
	if err != nil || magnetID == "" {
		t.Fatalf("Add(magnet) = %q, %v", magnetID, err)
	}
	magnetBytes, err := os.ReadFile(filepath.Join(dropDir, "Magnet.Movie.2024.magnet"))
	if err != nil {
		t.Fatalf("read magnet file: %v", err)
	}
	if !strings.HasPrefix(string(magnetBytes), "magnet:?") {
		t.Fatalf("magnet content = %q", string(magnetBytes))
	}

	// Path traversal rejection
	traversalNames := []string{
		"../escape.torrent",
		"..\\escape.torrent",
		"sub/escape.torrent",
		"/abs/escape.torrent",
		"..",
	}
	for _, badName := range traversalNames {
		if _, err := client.Add(ctx, AddRequest{Filename: badName, Data: []byte("x")}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("Add(%q) err = %v, want ErrInvalidConfig", badName, err)
		}
	}

	// Populate WatchFolder with completed dir, completed file, ignored dotfile, and partial dir
	completedDir := filepath.Join(watchDir, "Completed.Movie.2024")
	if err := os.MkdirAll(completedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(completedDir, "movie.mkv"), make([]byte, 1234), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(watchDir, "Single.File.mkv"), make([]byte, 567), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(watchDir, ".DS_Store"), []byte("ignore"), 0o644); err != nil {
		t.Fatal(err)
	}
	partialDir := filepath.Join(watchDir, "Partial.Movie")
	if err := os.MkdirAll(partialDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partialDir, "movie.mkv.!qB"), []byte("downloading"), 0o644); err != nil {
		t.Fatal(err)
	}

	items1, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems() error = %v", err)
	}
	// The partial folder is listed as downloading, not left out.
	if len(items1) != 3 {
		t.Fatalf("len(items) = %d, want 3: %+v", len(items1), items1)
	}

	// Deterministic IDs across repeated GetItems calls
	items2, err := client.GetItems(ctx)
	if err != nil {
		t.Fatalf("second GetItems() error = %v", err)
	}
	if len(items2) != len(items1) || items1[0].DownloadID != items2[0].DownloadID || items1[1].DownloadID != items2[1].DownloadID || items1[2].DownloadID != items2[2].DownloadID {
		t.Fatalf("non-deterministic IDs: %+v vs %+v", items1, items2)
	}

	byTitle := make(map[string]DownloadItem, len(items1))
	for _, it := range items1 {
		byTitle[it.Title] = it
		if it.Title == "Partial.Movie" {
			if it.Status != ItemStatusDownloading || it.CanMoveFiles || !it.CanBeRemoved {
				t.Fatalf("partial item state: %+v, want downloading and not movable", it)
			}
			// Its progress is unknown: none of its bytes count as done.
			if it.TotalSize == 0 || it.RemainingSize != it.TotalSize {
				t.Fatalf("partial item sizes: %+v, want all of a nonempty size remaining", it)
			}
			continue
		}
		if it.Status != ItemStatusCompleted || !it.CanMoveFiles || !it.CanBeRemoved {
			t.Fatalf("unexpected item state: %+v", it)
		}
	}
	if _, ok := byTitle["Partial.Movie"]; !ok {
		t.Fatalf("items %+v, want the partial folder listed", items1)
	}
	if byTitle["Completed.Movie.2024"].TotalSize != 1234 || byTitle["Completed.Movie.2024"].OutputPath != completedDir {
		t.Fatalf("dir item = %+v", byTitle["Completed.Movie.2024"])
	}
	if byTitle["Single.File"].TotalSize != 567 {
		t.Fatalf("file item = %+v", byTitle["Single.File"])
	}

	// RemoveItem with deleteData=false is no-op
	if err := client.RemoveItem(ctx, byTitle["Completed.Movie.2024"].DownloadID, false); err != nil {
		t.Fatalf("RemoveItem(deleteData=false) error = %v", err)
	}
	if _, err := os.Stat(completedDir); err != nil {
		t.Fatalf("expected completedDir to remain when deleteData=false: %v", err)
	}

	// RemoveItem with deleteData=true removes target inside watchDir
	if err := client.RemoveItem(ctx, byTitle["Completed.Movie.2024"].DownloadID, true); err != nil {
		t.Fatalf("RemoveItem(deleteData=true) error = %v", err)
	}
	if _, err := os.Stat(completedDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected completedDir to be deleted, stat err = %v", err)
	}

	// Path traversal or unknown ID rejected
	if err := client.RemoveItem(ctx, "../outside", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoveItem(traversal) err = %v, want ErrNotFound", err)
	}
}

func TestBlackholeReadOnlyAndMissingFolder(t *testing.T) {
	dropDir := t.TempDir()
	watchDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(watchDir, "Keep.Me.mkv"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	roClient, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindBlackhole,
		Name: "ReadOnlyBlackhole",
		Settings: domain.BlackholeSettings{
			Protocol:    domain.ProtocolUsenet,
			Folder:      dropDir,
			WatchFolder: watchDir,
			ReadOnly:    true,
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	items, err := roClient.GetItems(ctx)
	if err != nil {
		t.Fatalf("GetItems() error = %v", err)
	}
	if len(items) != 1 || items[0].CanMoveFiles || items[0].CanBeRemoved {
		t.Fatalf("expected read-only item flags false: %+v", items)
	}

	if err := roClient.RemoveItem(ctx, items[0].DownloadID, true); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("RemoveItem(readOnly) err = %v, want ErrReadOnly", err)
	}
	if _, err := os.Stat(filepath.Join(watchDir, "Keep.Me.mkv")); err != nil {
		t.Fatalf("expected file to remain on read-only client: %v", err)
	}

	// Missing directory fails Test
	missingClient, err := NewClient(domain.DownloadClientConfig{
		Kind: domain.DownloadClientKindBlackhole,
		Name: "Missing",
		Settings: domain.BlackholeSettings{
			Protocol: domain.ProtocolTorrent,
			Folder:   filepath.Join(dropDir, "does-not-exist"),
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := missingClient.Test(ctx); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Test(missing dir) err = %v, want ErrInvalidConfig", err)
	}
}
