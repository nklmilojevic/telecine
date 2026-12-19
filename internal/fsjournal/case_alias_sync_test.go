package fsjournal_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// syncRecorder is the real filesystem, recording which files are flushed.
type syncRecorder struct {
	fsjournal.OS
	mu     sync.Mutex
	synced []string
}

func (r *syncRecorder) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := r.OS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return recordingDir{Dir: d, r: r}, nil
}

func (r *syncRecorder) flushed() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.synced...)
}

type recordingDir struct {
	fsjournal.Dir
	r *syncRecorder
}

func (d recordingDir) OpenDir(name string) (fsjournal.Dir, error) {
	sub, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return recordingDir{Dir: sub, r: d.r}, nil
}

func (d recordingDir) Open(name string) (fsjournal.File, error) {
	f, err := d.Dir.Open(name)
	if err != nil {
		return nil, err
	}
	return recordingFile{File: f, path: filepath.Join(d.Name(), name), r: d.r}, nil
}

func bareRecordingDir(d fsjournal.Dir) fsjournal.Dir {
	if r, ok := d.(recordingDir); ok {
		return r.Dir
	}
	return d
}

func (d recordingDir) Link(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Link(oldName, bareRecordingDir(newDir), newName)
}

func (d recordingDir) RenameNoReplace(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.RenameNoReplace(oldName, bareRecordingDir(newDir), newName)
}

func (d recordingDir) Rename(oldName string, newDir fsjournal.Dir, newName string) error {
	return d.Dir.Rename(oldName, bareRecordingDir(newDir), newName)
}

type recordingFile struct {
	fsjournal.File
	path string
	r    *syncRecorder
}

func (f recordingFile) Sync() error {
	f.r.mu.Lock()
	f.r.synced = append(f.r.synced, f.path)
	f.r.mu.Unlock()
	return f.File.Sync()
}

// A case-only rename on a case-insensitive filesystem flushes the file's
// data, as any other rename does, before the group may commit.
func TestACaseOnlyRenameFlushesTheFile(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old, next := filepath.Join(root, "arrival.mkv"), filepath.Join(root, "Arrival.mkv")
	if err := os.WriteFile(old, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(next); err != nil {
		t.Skip("needs a case-insensitive filesystem")
	}
	rec := &syncRecorder{}
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(movieID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	g, err := fsjournal.New(st, rec, fsjournal.WithRoots(root)).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Rename(old, next)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	flushed := false
	for _, p := range rec.flushed() {
		if filepath.Base(p) == "Arrival.mkv" || filepath.Base(p) == "arrival.mkv" {
			flushed = true
		}
	}
	if !flushed {
		t.Fatalf("flushed %v; want the renamed file flushed before commit", rec.flushed())
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
}
