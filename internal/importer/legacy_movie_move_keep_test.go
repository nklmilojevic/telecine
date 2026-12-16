package importer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// directMove records an uncommitted direct move of Arrival's folder that
// left the folder at its destination.
func (e *legacyEnv) directMove() (orig, dest string) {
	e.t.Helper()
	orig = filepath.Join(e.movies, "Arrival (2016)")
	dest = filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest,
		SourceDev: dev, SourceIno: ino, HasSourceIdentity: true, DestDev: dev, DestIno: ino, HasDestIdentity: true})
	return orig, dest
}

func TestStartupUndoesALegacyDirectMoveWhoseFolderHoldsAnUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	e := newLegacyEnv(t)
	orig, dest := e.directMove()
	if err := os.WriteFile(filepath.Join(dest, "secret.txt"), []byte("secret"), 0o200); err != nil {
		t.Fatal(err)
	}
	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	if !e.keyGone(legacyMoveKey) {
		t.Fatal("the record stayed after the restore")
	}
}

// noReplaceUnsupported is the real filesystem without a no-replace rename.
type noReplaceUnsupported struct{ fsjournal.FS }

func (f noReplaceUnsupported) OpenDir(root, rel string) (fsjournal.Dir, error) {
	d, err := f.FS.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	return noReplaceUnsupportedDir{d}, nil
}

type noReplaceUnsupportedDir struct{ fsjournal.Dir }

func (d noReplaceUnsupportedDir) OpenDir(name string) (fsjournal.Dir, error) {
	next, err := d.Dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return noReplaceUnsupportedDir{next}, nil
}

func (d noReplaceUnsupportedDir) RenameNoReplace(string, fsjournal.Dir, string) error {
	return errors.ErrUnsupported
}

func TestStartupKeepsALegacyDirectMoveItCannotRestoreWithoutANoReplaceRename(t *testing.T) {
	e := newLegacyEnv(t)
	orig, dest := e.directMove()
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}, FS: noReplaceUnsupported{fsjournal.OS{}}})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup stopped: %v", err)
	}
	if len(r.Problems) != 1 || !r.Problems[0].Retry || e.keyGone(legacyMoveKey) {
		t.Fatalf("problems = %+v, record gone = %v; want it kept for a retry", r.Problems, e.keyGone(legacyMoveKey))
	}
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
	if exists(t, orig) {
		t.Fatalf("%s exists after a refused restore", orig)
	}
}

func TestStartupKeepsALegacyDirectMoveWhileBothFoldersAreMissing(t *testing.T) {
	e := newLegacyEnv(t)
	orig, dest := e.directMove()
	// The volume holding the folder is not mounted.
	aside := filepath.Join(e.dir, "unmounted")
	if err := os.Rename(dest, aside); err != nil {
		t.Fatal(err)
	}

	r := e.startup("")
	if len(r.Problems) != 1 || !r.Problems[0].Retry {
		t.Fatalf("problems = %+v; want the move reported for a retry", r.Problems)
	}
	if e.keyGone(legacyMoveKey) {
		t.Fatal("the move record was dropped while its folders were missing")
	}

	// The volume is back.
	if err := os.Rename(aside, dest); err != nil {
		t.Fatal(err)
	}
	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems once the folder is back = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
}

func TestStartupKeepsAnUncommittedLegacyCrossDeviceMoveWhileItsFoldersAreMissing(t *testing.T) {
	e := newLegacyEnv(t)
	orig, staging, _, _ := e.crossDeviceMove(false)
	aside := filepath.Join(e.dir, "unmounted")
	if err := os.Rename(staging, aside); err != nil {
		t.Fatal(err)
	}

	r := e.startup("")
	if len(r.Problems) != 1 || !r.Problems[0].Retry || e.keyGone(legacyMoveKey) {
		t.Fatalf("problems = %+v, record gone = %v; want it kept for a retry", r.Problems, e.keyGone(legacyMoveKey))
	}
	if err := os.Rename(aside, staging); err != nil {
		t.Fatal(err)
	}
	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems once the folder is back = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
}

// A committed cross-device move published its destination; another folder
// has since taken the destination's vacated staging name. Recovery removes
// the verified staged source and leaves that folder alone.
func TestStartupLeavesAFolderThatReusedACommittedMovesDestinationStagingName(t *testing.T) {
	e := newLegacyEnv(t)
	_, staging, destStaging, dest := e.crossDeviceMove(true)
	if err := os.Rename(destStaging, filepath.Join(e.dir, "vacated")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	e.write("tv/.telecine-dest-1/sentinel.txt", "someone else's")

	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	if exists(t, staging) {
		t.Fatal("the verified staged source was kept")
	}
	assertFile(t, filepath.Join(destStaging, "sentinel.txt"), "someone else's")
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
}
