package importer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// startupWith runs serving's startup recovery with cfg.
func (e *legacyEnv) startupWith(cfg Config) (StartupRecovery, error) {
	e.t.Helper()
	return RecoverAtStartup(e.ctx, New(e.st, nil, nil, cfg), e.dataDir)
}

// committedCrossDeviceMove records a cross-device move of movie 1 whose
// catalog row already names its destination, with the staged source left.
func (e *legacyEnv) committedCrossDeviceMove() (staging, dest string) {
	e.t.Helper()
	orig := filepath.Join(e.movies, "Arrival (2016)")
	staging = filepath.Join(e.movies, ".telecine-moving-1")
	dest = filepath.Join(e.tv, "Arrival (2016)")
	e.write("movies/.telecine-moving-1/Arrival.mkv", "video")
	e.write("movies/.telecine-moving-1/extras/trailer.mkv", "trailer")
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/extras/trailer.mkv", "trailer")
	e.addMovie(dest)
	rec := legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestPath: dest, HasSourceIdentity: true, HasDestIdentity: true}
	rec.SourceDev, rec.SourceIno = e.dirID(staging)
	rec.DestDev, rec.DestIno = e.dirID(dest)
	e.saveMove(rec)
	return staging, dest
}

// occupiedDirectMove records an uncommitted direct move of movie 1 whose
// folder is at dest while something else took orig.
func (e *legacyEnv) occupiedDirectMove(orig, dest string) {
	e.t.Helper()
	if err := os.MkdirAll(orig, 0o750); err != nil {
		e.t.Fatal(err)
	}
	e.write(strings.TrimPrefix(filepath.Join(orig, "other.mkv"), e.dir+"/"), "someone else's")
	e.write(strings.TrimPrefix(filepath.Join(dest, "Arrival.mkv"), e.dir+"/"), "video")
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest,
		DestDev: dev, DestIno: ino, HasDestIdentity: true})
}

func (e *legacyEnv) retained(r StartupRecovery) {
	e.t.Helper()
	if e.keyGone(legacyMoveKey) {
		e.t.Fatal("startup forgot a move it could not resolve")
	}
	if len(r.Problems) == 0 {
		e.t.Fatal("startup did not report the move it kept")
	}
}

func TestStartupDoesNotRemoveARootFolderInsideAStagedTree(t *testing.T) {
	e := newLegacyEnv(t)
	staging, _ := e.committedCrossDeviceMove()
	nested := filepath.Join(staging, "extras")
	r, err := e.startupWith(Config{RootFolders: []string{e.movies, e.tv, nested}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Problems) == 0 {
		t.Fatal("startup did not report the staged tree it kept")
	}
	assertFile(t, filepath.Join(nested, "trailer.mkv"), "trailer")
	// The whole staged tree stays, not only the root inside it.
	assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
}

// A root reached through a symlink hop inside a staged tree depends on
// that tree, though neither its configured path nor its target is in it.
func TestStartupDoesNotRemoveAStagedTreeARootResolvesThrough(t *testing.T) {
	e := newLegacyEnv(t)
	staging, _ := e.committedCrossDeviceMove()
	library := filepath.Join(e.dir, "other", "library")
	if err := os.MkdirAll(library, 0o750); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(staging, "extras", "hop")
	if err := os.Symlink(library, hop); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(e.dir, "root-link")
	if err := os.Symlink(hop, rootLink); err != nil {
		t.Fatal(err)
	}
	r, err := e.startupWith(Config{RootFolders: []string{e.movies, e.tv, rootLink}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Problems) == 0 {
		t.Fatal("startup did not report the staged tree it kept")
	}
	if resolved, err := filepath.EvalSymlinks(rootLink); err != nil || resolved != library {
		t.Fatalf("root %q resolves to %q, %v; want %q still", rootLink, resolved, err, library)
	}
	assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
}

// A root whose symlink target steps out of a hop with ".." depends on the
// hop: the hop resolves before the ".." applies, though the target, read
// lexically, never names it and the root resolves outside the staged tree.
func TestStartupDoesNotRemoveAStagedTreeARootStepsOutOfThroughDotDot(t *testing.T) {
	e := newLegacyEnv(t)
	staging, _ := e.committedCrossDeviceMove()
	deep := filepath.Join(e.dir, "other", "deep")
	library := filepath.Join(e.dir, "other", "library")
	for _, d := range []string{deep, library} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	hop := filepath.Join(staging, "extras", "hop")
	if err := os.Symlink(deep, hop); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join(e.dir, "via")
	if err := os.Symlink(hop, via); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(e.dir, "root-link")
	if err := os.Symlink(via+string(filepath.Separator)+".."+string(filepath.Separator)+"library", rootLink); err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(rootLink); err != nil || resolved != library {
		t.Fatalf("root %q resolves to %q, %v; want %q", rootLink, resolved, err, library)
	}
	r, err := e.startupWith(Config{RootFolders: []string{e.movies, e.tv, rootLink}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Problems) == 0 {
		t.Fatal("startup did not report the staged tree it kept")
	}
	if _, err := os.Lstat(hop); err != nil {
		t.Fatalf("the hop the root resolves through: %v", err)
	}
	assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
}

func TestStartupLeavesAMoveWhoseCatalogNamesAThirdPath(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.occupiedDirectMove(orig, dest)
	third := filepath.Join(e.movies, "Arrival Third")
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movies SET path = ? WHERE id = 1`, third); err != nil {
		t.Fatal(err)
	}
	e.retained(e.startup(""))
	if p, _, err := (&Importer{store: e.st}).moviePath(e.ctx, 1); err != nil || p != third {
		t.Fatalf("movie path = %q, %v; want %q left", p, err, third)
	}
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
}

// A direct move the old code had already renamed back is forgotten only once
// the entries naming the restored folder are durable.
func TestStartupKeepsARolledBackDirectMoveItCannotMakeDurable(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival (2016)/Arrival.mkv", "video")
	e.addMovie(orig)
	dev, ino := e.dirID(orig)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino, HasDestIdentity: true})

	saved := syncDir
	t.Cleanup(func() { syncDir = saved })
	syncDir = func(string) error { return errors.New("sync failed") }
	e.retained(e.startup(""))
	syncDir = saved
	if r := e.startup(""); len(r.Problems) != 0 || !e.keyGone(legacyMoveKey) {
		t.Fatalf("problems = %+v, record gone = %v", r.Problems, e.keyGone(legacyMoveKey))
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
}

// A move whose folders are not there, as before a volume is mounted, keeps
// its record, and is recovered once they are.
func TestStartupKeepsAMoveWhoseFoldersAreNotThereYet(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino, HasDestIdentity: true})
	aside := filepath.Join(e.dir, "unmounted")
	if err := os.Rename(dest, aside); err != nil {
		t.Fatal(err)
	}
	e.retained(e.startup(""))

	if err := os.Rename(aside, dest); err != nil {
		t.Fatal(err)
	}
	if r := e.startup(""); len(r.Problems) != 0 || !e.keyGone(legacyMoveKey) {
		t.Fatalf("problems = %+v, record gone = %v", r.Problems, e.keyGone(legacyMoveKey))
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
}

func TestStartupKeepsACommittedMoveWhoseStagedSourceRemovalItCannotMakeDurable(t *testing.T) {
	e := newLegacyEnv(t)
	staging, _ := e.committedCrossDeviceMove()
	if err := os.RemoveAll(staging); err != nil {
		t.Fatal(err)
	}
	saved := syncDir
	t.Cleanup(func() { syncDir = saved })
	syncDir = func(string) error { return errors.New("sync failed") }
	e.retained(e.startup(""))
}

// The staged library files a committed move keeps are not download cleanup:
// they do not hold the movie's downloads.
func TestAKeptStagedLibraryFileIsNotPendingDownloadCleanup(t *testing.T) {
	e := newLegacyEnv(t)
	staging, _ := e.committedCrossDeviceMove()
	e.write("movies/.telecine-moving-1/notes.txt", "staged only")
	e.write("tv/Arrival (2016)/notes.txt", "changed at the destination")
	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("the unmatched staged file was not reported")
	}
	assertFile(t, filepath.Join(staging, "notes.txt"), "staged only")
	if pending, err := MovieCleanupPending(e.ctx, e.st, 1); err != nil || pending {
		t.Fatalf("download cleanup pending = %v, %v; want the staged library file not to hold downloads", pending, err)
	}
}

func TestStartupReportsARestoreThroughASymlinkedParent(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Collection", "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	if err := os.MkdirAll(filepath.Join(e.movies, "elsewhere"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.movies, "elsewhere"), filepath.Join(e.movies, "Collection")); err != nil {
		t.Fatal(err)
	}
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino, HasDestIdentity: true})
	e.retained(e.startup(""))
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
}

func TestARepointedMovieFolderIsNotMarkedUnverified(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.occupiedDirectMove(orig, dest)
	if r := e.startup(""); !e.keyGone(legacyMoveKey) {
		t.Fatalf("the move was not resolved: %+v", r.Problems)
	}
	kept, err := e.st.ReadQueries().ListKeptByLegacyRecovery(e.ctx, string(fsjournal.MediaMovie))
	if err != nil {
		t.Fatal(err)
	}
	keptOrig := false
	for _, k := range kept {
		if k.MediaID != 1 {
			continue
		}
		if k.Kind == string(fsjournal.KindRemoveDir) && k.Dst == dest {
			t.Fatalf("the verified folder %q the movie now names is marked unverified: %+v", dest, kept)
		}
		keptOrig = keptOrig || k.Src == orig
	}
	if !keptOrig {
		t.Fatalf("kept = %+v; want the occupied %q still guarded", kept, orig)
	}
	assertFile(t, filepath.Join(orig, "other.mkv"), "someone else's")
}

func TestARepointedMovieKeepsItsConfiguredRoot(t *testing.T) {
	e := newLegacyEnv(t)
	link := filepath.Join(e.dir, "movies-link")
	if err := os.Symlink(e.movies, link); err != nil {
		t.Fatal(err)
	}
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Collection", "Arrival")
	e.occupiedDirectMove(orig, dest)
	if _, err := e.startupWith(Config{RootFolders: []string{link, e.tv}}); err != nil {
		t.Fatal(err)
	}
	m, err := e.st.ReadQueries().GetMovie(e.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m.Path != dest || m.RootFolderPath != link {
		t.Fatalf("movie path %q in root %q; want %q in the configured %q", m.Path, m.RootFolderPath, dest, link)
	}
}

func TestStartupKeepsACommittedMoveWhosePathsItCannotInspect(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches any directory")
	}
	e := newLegacyEnv(t)
	parent := filepath.Join(e.movies, "sub")
	orig := filepath.Join(parent, "Arrival (2016)")
	staging := filepath.Join(parent, ".telecine-moving-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	e.write("movies/sub/.telecine-moving-1/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")
	e.addMovie(dest)
	rec := legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestPath: dest, HasSourceIdentity: true, HasDestIdentity: true}
	rec.SourceDev, rec.SourceIno = e.dirID(staging)
	rec.DestDev, rec.DestIno = e.dirID(dest)
	e.saveMove(rec)
	if err := os.Chmod(parent, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o750) })
	r, err := e.startupWith(Config{RootFolders: []string{e.movies, e.tv}})
	if err != nil {
		t.Fatal(err)
	}
	e.retained(r)
	if err := os.Chmod(parent, 0o750); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
}

func TestStartupReportsAMovieFileItCannotRebase(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		resolves   bool
	}{
		{name: "path below the old folder", path: "Arrival (2016)/Arrival.mkv", resolves: true},
		{name: "no path at all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLegacyEnv(t)
			orig := filepath.Join(e.movies, "Arrival (2016)")
			dest := filepath.Join(e.movies, "Arrival")
			e.occupiedDirectMove(orig, dest)
			stored := ""
			if tc.path != "" {
				stored = filepath.Join(e.movies, tc.path)
			}
			if _, err := e.st.WriteQueries().CreateMovieFile(e.ctx, sqlc.CreateMovieFileParams{
				MovieID: 1, RelativePath: "", Path: stored, DateAdded: "2026-01-01T00:00:00Z", QualityJson: "{}", LanguagesJson: "[]",
			}); err != nil {
				t.Fatal(err)
			}
			r, err := e.startupWith(Config{RootFolders: []string{e.movies, e.tv}})
			if err != nil {
				t.Fatalf("startup stopped on an unrepairable row: %v", err)
			}
			if !tc.resolves {
				e.retained(r)
				return
			}
			rows, err := e.st.ReadQueries().ListMovieFilesByMovie(e.ctx, 1)
			if err != nil || len(rows) != 1 || rows[0].Path != filepath.Join(dest, "Arrival.mkv") || rows[0].RelativePath != "Arrival.mkv" {
				t.Fatalf("rows = %+v, %v; want the file rebased below %q", rows, err, dest)
			}
		})
	}
}

func TestStartupReportsARestoreTheFilesystemCannotRenameExclusively(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino, HasDestIdentity: true})
	fsys := hookfs.New(func(op, from, _ string) error {
		if op == "rename" && filepath.Base(from) == "Arrival" {
			return &os.LinkError{Op: op, Old: from, Err: errors.ErrUnsupported}
		}
		return nil
	})
	r, err := e.startupWith(Config{RootFolders: []string{e.movies, e.tv}, FS: fsys})
	if err != nil {
		t.Fatalf("startup stopped on an unsupported rename: %v", err)
	}
	e.retained(r)
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
}

func TestStartupKeepsAStagedFileWhoseKeeperFolderItCannotOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newLegacyEnv(t)
	staging, dest := e.committedCrossDeviceMove()
	extras := filepath.Join(dest, "extras")
	if err := os.Chmod(extras, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(extras, 0o750) })
	r, err := e.startupWith(Config{RootFolders: []string{e.movies, e.tv}})
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	if len(r.Problems) == 0 {
		t.Fatal("the refused removal was not reported")
	}
	assertFile(t, filepath.Join(staging, "extras", "trailer.mkv"), "trailer")
}

// A keeper that is the staged file itself, under another name, is no copy:
// the staged file is not removed.
func TestStartupKeepsAStagedFileWhoseKeeperIsTheSameFile(t *testing.T) {
	e := newLegacyEnv(t)
	staging, dest := e.committedCrossDeviceMove()
	keeper := filepath.Join(dest, "extras", "trailer.mkv")
	if err := os.Remove(keeper); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(staging, "extras", "trailer.mkv"), keeper); err != nil {
		t.Fatal(err)
	}
	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("the aliased keeper was not reported")
	}
	assertFile(t, filepath.Join(staging, "extras", "trailer.mkv"), "trailer")
	assertFile(t, keeper, "trailer")
}

func TestStartupKeepsAStagedTreeItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newLegacyEnv(t)
	staging, _ := e.committedCrossDeviceMove()
	extras := filepath.Join(staging, "extras")
	if err := os.Chmod(extras, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(extras, 0o750) })
	r, err := e.startupWith(Config{RootFolders: []string{e.movies, e.tv}})
	if err != nil {
		t.Fatalf("startup stopped on an unreadable staged tree: %v", err)
	}
	if len(r.Problems) == 0 {
		t.Fatal("the unreadable staged tree was not reported")
	}
	if err := os.Chmod(extras, 0o750); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(extras, "trailer.mkv"), "trailer")
}

func TestStartupKeepsAMalformedMoveRecord(t *testing.T) {
	e := newLegacyEnv(t)
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{Key: legacyMoveKey, ValueJson: "{not json"}); err != nil {
		t.Fatal(err)
	}
	r := e.startup("")
	if len(r.Problems) != 1 || r.Problems[0].Path != legacyMoveKey || !strings.Contains(r.Problems[0].Reason, "unreadable") {
		t.Fatalf("problems = %+v; want the malformed record reported", r.Problems)
	}
	if e.keyGone(legacyMoveKey) {
		t.Fatal("startup dropped the malformed record")
	}
}

// A direct move the old code had already renamed back, whose destination
// parents it created, is forgotten only once every entry it created there
// is durable, up to the ancestor it recorded.
func TestStartupKeepsARolledBackDirectMoveUntilItsNewParentsAreDurable(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	created := filepath.Join(e.movies, "new")
	dest := filepath.Join(created, "a", "b", "Arrival")
	e.write("movies/Arrival (2016)/Arrival.mkv", "video")
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		t.Fatal(err)
	}
	e.addMovie(orig)
	dev, ino := e.dirID(orig)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino,
		HasDestIdentity: true, DestExistingAncestor: e.movies})

	saved := syncDir
	t.Cleanup(func() { syncDir = saved })
	syncDir = func(dir string) error {
		if dir == created {
			return errors.New("sync failed")
		}
		return saved(dir)
	}
	e.retained(e.startup(""))
	syncDir = saved
	if r := e.startup(""); len(r.Problems) != 0 || !e.keyGone(legacyMoveKey) {
		t.Fatalf("problems = %+v, record gone = %v", r.Problems, e.keyGone(legacyMoveKey))
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
}

// A committed cross-device move whose staging parent is not there, as on a
// volume not mounted yet, keeps its record, and retires the staged source
// once the volume is back.
func TestStartupKeepsACommittedMoveWhoseStagingParentIsNotThere(t *testing.T) {
	e := newLegacyEnv(t)
	vol := filepath.Join(e.movies, "vol")
	orig := filepath.Join(vol, "Arrival (2016)")
	staging := filepath.Join(vol, ".telecine-moving-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	e.write("movies/vol/.telecine-moving-1/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")
	e.addMovie(dest)
	rec := legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestPath: dest, HasSourceIdentity: true, HasDestIdentity: true}
	rec.SourceDev, rec.SourceIno = e.dirID(staging)
	rec.DestDev, rec.DestIno = e.dirID(dest)
	e.saveMove(rec)
	aside := filepath.Join(e.dir, "unmounted")
	if err := os.Rename(vol, aside); err != nil {
		t.Fatal(err)
	}
	e.retained(e.startup(""))

	if err := os.Rename(aside, vol); err != nil {
		t.Fatal(err)
	}
	if r := e.startup(""); len(r.Problems) != 0 || !e.keyGone(legacyMoveKey) {
		t.Fatalf("problems = %+v, record gone = %v", r.Problems, e.keyGone(legacyMoveKey))
	}
	if present(filepath.Join(staging, "Arrival.mkv")) {
		t.Fatal("the staged source was not retired once its volume was back")
	}
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
}

// A staging parent that is there but on another file system than the one
// the move staged the source on, as a mountpoint whose volume is not
// mounted yet, does not show the staged source gone.
func TestStartupKeepsACommittedMoveWhoseStagingParentIsOnAnotherFileSystem(t *testing.T) {
	e := newLegacyEnv(t)
	vol := filepath.Join(e.movies, "vol")
	orig := filepath.Join(vol, "Arrival (2016)")
	staging := filepath.Join(vol, ".telecine-moving-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	e.write("movies/vol/.telecine-moving-1/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")
	e.addMovie(dest)
	rec := legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestPath: dest, HasSourceIdentity: true, HasDestIdentity: true}
	rec.SourceDev, rec.SourceIno = e.dirID(staging)
	rec.DestDev, rec.DestIno = e.dirID(dest)
	// The volume the source was staged on is not the one mounted here.
	rec.SourceDev++
	e.saveMove(rec)
	if err := os.RemoveAll(staging); err != nil {
		t.Fatal(err)
	}
	e.retained(e.startup(""))
	if e.keyGone(legacyMoveKey) {
		t.Fatal("startup forgot a move whose staged source may be on a volume not mounted")
	}
}

// A staged source gone from a staging parent on the file system the move
// staged it on is gone: the record is forgotten.
func TestStartupForgetsACommittedMoveWhoseStagedSourceIsGoneFromItsFileSystem(t *testing.T) {
	e := newLegacyEnv(t)
	vol := filepath.Join(e.movies, "vol")
	orig := filepath.Join(vol, "Arrival (2016)")
	staging := filepath.Join(vol, ".telecine-moving-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	e.write("movies/vol/.telecine-moving-1/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")
	e.addMovie(dest)
	rec := legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestPath: dest, HasSourceIdentity: true, HasDestIdentity: true}
	rec.SourceDev, rec.SourceIno = e.dirID(staging)
	rec.DestDev, rec.DestIno = e.dirID(dest)
	e.saveMove(rec)
	if err := os.RemoveAll(staging); err != nil {
		t.Fatal(err)
	}
	if r := e.startup(""); len(r.Problems) != 0 || !e.keyGone(legacyMoveKey) {
		t.Fatalf("problems = %+v, record gone = %v; want the record forgotten", r.Problems, e.keyGone(legacyMoveKey))
	}
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
}
