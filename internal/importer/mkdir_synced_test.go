package importer_test

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// syncRecorder records the directories synced through it.
type syncRecorder struct {
	fsjournal.FS
	mu     sync.Mutex
	synced []string
}

func (r *syncRecorder) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := r.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return recordingDir{Dir: d, r: r}, nil
}

type recordingDir struct {
	fsjournal.Dir
	r *syncRecorder
}

func (d recordingDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return recordingDir{Dir: next, r: d.r}, nil
}

// inner is the directory d wraps, for calls that take a second one.
func inner(d fsjournal.Dir) fsjournal.Dir {
	if r, ok := d.(recordingDir); ok {
		return r.Dir
	}
	return d
}

func (d recordingDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Link(oldName, inner(newDir), newName)
}

func (d recordingDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, inner(newDir), newName)
}

func (d recordingDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.RenameNoReplace(oldName, inner(newDir), newName)
}

func (d recordingDir) Sync() error {
	d.r.mu.Lock()
	d.r.synced = append(d.r.synced, d.Name())
	d.r.mu.Unlock()
	return d.Dir.Sync()
}

// An ancestor an earlier attempt created but failed to sync in its parent
// is synced by the next attempt.
func TestMkdirAllSyncedSyncsTheParentOfAnExistingAncestor(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "recycle"), 0o750); err != nil {
		t.Fatal(err)
	}
	rec := &syncRecorder{FS: fsjournal.OS{}}
	if err := importer.MkdirAllSynced(rec, filepath.Join(base, "recycle", "movies")); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rec.synced, base) {
		t.Fatalf("synced %q; want %q, which names the existing recycle folder", rec.synced, base)
	}
}

func TestMkdirAllSyncedAcceptsAnExistingDirUnderASearchOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(base, "srv")
	bin := filepath.Join(parent, "recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o750) })
	if err := importer.MkdirAllSynced(fsjournal.OS{}, bin); err != nil {
		t.Fatalf("existing bin under a search-only parent: %v", err)
	}
}

// An ancestor above the bin's parent that the service may search but not
// read is passed when the new directory's ancestors are flushed.
func TestMkdirAllSyncedPassesASearchOnlyAncestorAboveTheParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(base, "srv")
	bin := filepath.Join(parent, "readable", "recycle")
	if err := os.MkdirAll(filepath.Dir(bin), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o750) })
	if err := importer.MkdirAllSynced(fsjournal.OS{}, bin); err != nil {
		t.Fatalf("bin below a readable folder under a search-only ancestor: %v", err)
	}
	if info, err := os.Stat(bin); err != nil || !info.IsDir() {
		t.Fatalf("bin = %v, %v", info, err)
	}
}
