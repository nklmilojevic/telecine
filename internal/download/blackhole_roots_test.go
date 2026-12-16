package download

import (
	"errors"
	"os"
	"path/filepath"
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
		if err := CheckRemovalOutsideRoots(cfg(w), []string{library}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("watch folder %s: %v, want it refused", name, err)
		}
	}
	if err := CheckRemovalOutsideRoots(cfg(watch), []string{library}); err != nil {
		t.Errorf("a watch folder beside the library: %v", err)
	}
	if err := CheckRemovalOutsideRoots(cfg(filepath.Join(dir, "movies-watch")), []string{library}); err != nil {
		t.Errorf("a watch folder sharing a name prefix: %v", err)
	}
	other := domain.DownloadClientConfig{Kind: domain.DownloadClientKindQBittorrent}
	if err := CheckRemovalOutsideRoots(other, []string{library}); err != nil {
		t.Errorf("a qBittorrent client: %v", err)
	}
}
