package importer_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A literal backslash is part of a name on Linux and macOS, not a separator,
// so a bin named with backslashes around two dots is no parent step.
func TestMkdirAllSyncedAcceptsBackslashesInANativeName(t *testing.T) {
	base := t.TempDir()
	bin := filepath.Join(base, `archive\..\recycled`)
	if err := importer.MkdirAllSynced(fsjournal.OS{}, bin); err != nil {
		t.Fatalf("MkdirAllSynced(%q): %v", bin, err)
	}
	if info, err := os.Stat(bin); err != nil || !info.IsDir() {
		t.Fatalf("bin = %v, %v", info, err)
	}
	if err := importer.MkdirAllSynced(fsjournal.OS{}, base+"/a/../b"); err == nil {
		t.Fatal("a real parent step was accepted")
	}
}

// An existing bin below a parent the service may search but not list is
// still usable.
func TestMkdirAllSyncedAcceptsAnExistingBinBelowASearchOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	parent := filepath.Join(t.TempDir(), "private")
	bin := filepath.Join(parent, "recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o750) })
	if err := importer.MkdirAllSynced(fsjournal.OS{}, bin); err != nil {
		t.Fatalf("MkdirAllSynced below a search-only parent: %v", err)
	}
	// A bin that must still be created there is not.
	if err := importer.MkdirAllSynced(fsjournal.OS{}, filepath.Join(parent, "new")); err == nil {
		t.Fatal("created an entry in a parent it cannot read")
	}
	if _, err := os.Lstat(filepath.Join(parent, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused bin left an entry it could not make durable: %v", err)
	}
}

// The exception for a parent the service may only search is for a bin
// that is a directory: a file named as the bin there is refused.
func TestMkdirAllSyncedRefusesAFileNamedAsTheBinBelowASearchOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	parent := filepath.Join(t.TempDir(), "private")
	bin := filepath.Join(parent, "recycle")
	if err := os.MkdirAll(parent, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o750) })
	if err := importer.MkdirAllSynced(fsjournal.OS{}, bin); err == nil {
		t.Fatal("accepted a regular file as the recycle bin")
	}
}

// A relative recycle bin keeps working: an upgrade recycles into it,
// resolved against the working directory.
func TestARelativeRecycleBinStillTakesReplacedFiles(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	t.Chdir(filepath.Dir(env.recycleDir))
	imp := newTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = filepath.Base(env.recycleDir) })
	for i, name := range []string{"Arrival.2016.720p.WEB-DL.x264-OLD", "Arrival.2016.1080p.BluRay.x264-NEW"} {
		src := filepath.Join(env.downloadDir, name+".mkv")
		generateTestVideo(t, src, 2+i, env.now.Add(-time.Minute))
		res, err := imp.ImportDownload(ctx, importer.ImportRequest{DownloadID: name, Title: name, SourcePath: src, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent})
		if err != nil {
			t.Fatalf("import %s: %v", name, err)
		}
		if i == 1 && (len(res.RecycledFiles) != 1 || !filepath.IsAbs(res.RecycledFiles[0])) {
			t.Fatalf("recycled = %v; want the replaced file in the bin", res.RecycledFiles)
		}
		if i == 1 {
			if rel, err := filepath.Rel(mustEvalPath(t, env.recycleDir), mustEvalPath(t, res.RecycledFiles[0])); err != nil || filepath.IsAbs(rel) || rel[:2] == ".." {
				t.Fatalf("recycled to %q, outside %q", res.RecycledFiles[0], env.recycleDir)
			}
		}
	}
}

// A relative bin with a parent step after a symlink names a directory that
// cleaning the step away would not: an upgrade refuses it rather than
// recycle into the working directory's folder of that name.
func TestARelativeRecycleBinWithAParentStepIsRefused(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTestEnv(t)
	base := mustEvalPath(t, t.TempDir())
	elsewhere := filepath.Join(base, "elsewhere", "inner")
	if err := os.MkdirAll(elsewhere, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	imp := newTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = "link/../recycle" })
	var first *importer.ImportResult
	for i, name := range []string{"Arrival.2016.720p.WEB-DL.x264-OLD", "Arrival.2016.1080p.BluRay.x264-NEW"} {
		src := filepath.Join(env.downloadDir, name+".mkv")
		generateTestVideo(t, src, 2+i, env.now.Add(-time.Minute))
		res, err := imp.ImportDownload(ctx, importer.ImportRequest{DownloadID: name, Title: name, SourcePath: src, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent})
		if i == 0 {
			if err != nil {
				t.Fatalf("first import: %v", err)
			}
			first = res
			continue
		}
		if err == nil {
			t.Fatalf("upgrade recycled %v replaced %v; want the bin with a parent step refused", res.RecycledFiles, res.ReplacedFiles)
		}
		if !strings.Contains(err.Error(), "parent step") {
			t.Fatalf("upgrade error = %v; want the bin refused for its parent step", err)
		}
	}
	if _, err := os.Lstat(filepath.Join(base, "recycle")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the working directory's recycle folder = %v; want none made", err)
	}
	if _, err := os.Stat(first.DestinationPath); err != nil {
		t.Fatalf("the library file the refused upgrade would replace: %v", err)
	}
}
