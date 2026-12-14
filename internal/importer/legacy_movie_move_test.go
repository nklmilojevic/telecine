package importer

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const legacyMoveKey = legacyMovieMovePrefix + "1"

// addMovie catalogues movie 1 at path.
func (e *legacyEnv) addMovie(path string) {
	e.t.Helper()
	qp, err := e.st.WriteQueries().CreateQualityProfile(e.ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", ItemsJson: "[]", LanguageID: int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.WriteQueries().CreateMovie(e.ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: path, RootFolderPath: filepath.Dir(path), QualityProfileID: qp.ID,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *legacyEnv) saveMove(rec legacyMovieMove) {
	e.t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{Key: legacyMoveKey, ValueJson: string(raw)}); err != nil {
		e.t.Fatal(err)
	}
}

// setAside moves the folder at path out of the library. Unlike deleting
// it, this keeps its inode in use, so a folder written at path afterwards
// is a different directory even on filesystems that reuse inode numbers.
func (e *legacyEnv) setAside(path string) {
	e.t.Helper()
	aside, err := os.MkdirTemp(e.dir, "set-aside-")
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(aside, filepath.Base(path))); err != nil {
		e.t.Fatal(err)
	}
}

func (e *legacyEnv) dirID(path string) (uint64, uint64) {
	e.t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		e.t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		e.t.Fatal("no device and inode")
	}
	return uint64(st.Dev), uint64(st.Ino) //nolint:unconvert // Dev/Ino widths differ across darwin and linux
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Fatalf("%s = %q, %v; want %q", path, b, err, want)
	}
}

func TestStartupUndoesAnUncommittedLegacyDirectMove(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest,
		SourceDev: dev, SourceIno: ino, HasSourceIdentity: true, DestDev: dev, DestIno: ino, HasDestIdentity: true})

	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	if exists(t, dest) || !e.keyGone(legacyMoveKey) {
		t.Fatalf("dest left = %v, record gone = %v", exists(t, dest), e.keyGone(legacyMoveKey))
	}
}

func TestStartupRemovesTheStagedSourceOfACommittedLegacyCrossDeviceMove(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	staging := filepath.Join(e.movies, ".telecine-moving-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	e.write("movies/.telecine-moving-1/Arrival.mkv", "video")
	e.write("movies/.telecine-moving-1/extras/trailer.mkv", "trailer")
	e.write("movies/.telecine-moving-1/notes.txt", "staged only")
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/extras/trailer.mkv", "trailer")
	e.write("tv/Arrival (2016)/notes.txt", "changed at the destination")
	e.addMovie(dest)
	rec := legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestPath: dest, HasSourceIdentity: true, HasDestIdentity: true}
	rec.SourceDev, rec.SourceIno = e.dirID(staging)
	rec.DestDev, rec.DestIno = e.dirID(dest)
	e.saveMove(rec)

	r := e.startup("")
	if len(r.Problems) != 3 {
		t.Fatalf("problems = %+v; want the unmatched file and its directory kept, and the movie's folder with them", r.Problems)
	}
	if exists(t, filepath.Join(staging, "Arrival.mkv")) || exists(t, filepath.Join(staging, "extras")) {
		t.Fatal("a staged file whose content is at the destination was kept")
	}
	assertFile(t, filepath.Join(staging, "notes.txt"), "staged only")
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
	if !e.keyGone(legacyMoveKey) {
		t.Fatal("the record was not converted")
	}
}

func TestStartupRestoresTheSourceAndRemovesCopiesOfAnUncommittedLegacyCrossDeviceMove(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	staging := filepath.Join(e.movies, ".telecine-moving-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	destStaging := filepath.Join(e.tv, ".telecine-dest-1")
	e.write("movies/.telecine-moving-1/Arrival.mkv", "video")
	e.write("tv/.telecine-dest-1/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/Arrival.mkv", "someone else's")
	e.addMovie(orig)
	srcDev, srcIno := e.dirID(staging)
	stageDev, stageIno := e.dirID(destStaging)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestStagingPath: destStaging, DestPath: dest,
		SourceDev: srcDev, SourceIno: srcIno, HasSourceIdentity: true, DestStageDev: stageDev, DestStageIno: stageIno, HasDestStageIdentity: true})

	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	if exists(t, staging) || exists(t, destStaging) {
		t.Fatalf("staging left = %v, destination staging left = %v", exists(t, staging), exists(t, destStaging))
	}
	// The destination was never recorded as the move's copy.
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "someone else's")
	if !e.keyGone(legacyMoveKey) {
		t.Fatal("the record was not converted")
	}
}

func TestStartupKeepsALegacyMoveRecordItCannotRead(t *testing.T) {
	e := newLegacyEnv(t)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: filepath.Join(e.movies, "A"), StagingPath: "/elsewhere/.telecine-moving-1", DestPath: filepath.Join(e.tv, "A")})

	if r := e.startup(""); len(r.Problems) != 1 || r.Problems[0].Path != legacyMoveKey {
		t.Fatalf("problems = %+v", r.Problems)
	}
	if e.keyGone(legacyMoveKey) {
		t.Fatal("an unreadable record was dropped")
	}
}

// crossDeviceMove records an uncommitted cross-device move of Arrival from
// movies to tv, staged beside both folders, with every identity recorded.
func (e *legacyEnv) crossDeviceMove(committed bool) (orig, staging, destStaging, dest string) {
	e.t.Helper()
	orig = filepath.Join(e.movies, "Arrival (2016)")
	staging = filepath.Join(e.movies, ".telecine-moving-1")
	dest = filepath.Join(e.tv, "Arrival (2016)")
	destStaging = filepath.Join(e.tv, ".telecine-dest-1")
	e.write("movies/.telecine-moving-1/Arrival.mkv", "video")
	rec := legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestStagingPath: destStaging, DestPath: dest}
	rec.SourceDev, rec.SourceIno = e.dirID(staging)
	rec.HasSourceIdentity = true
	if committed {
		e.write("tv/Arrival (2016)/Arrival.mkv", "video")
		rec.DestDev, rec.DestIno = e.dirID(dest)
		rec.DestStageDev, rec.DestStageIno = rec.DestDev, rec.DestIno
		rec.HasDestIdentity, rec.HasDestStageIdentity = true, true
		e.addMovie(dest)
	} else {
		e.write("tv/.telecine-dest-1/Arrival.mkv", "video")
		rec.DestStageDev, rec.DestStageIno = e.dirID(destStaging)
		rec.HasDestStageIdentity = true
		e.addMovie(orig)
	}
	e.saveMove(rec)
	return orig, staging, destStaging, dest
}

func TestStartupReplaysAnInterruptedRestoreBeforeReadingItsLegacyMove(t *testing.T) {
	e := newLegacyEnv(t)
	orig, staging, destStaging, _ := e.crossDeviceMove(false)
	// An earlier startup renamed the staged folder back and stopped before
	// its group committed.
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.movies, e.tv)).Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.MoveDir(staging, orig)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()

	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	if exists(t, staging) || exists(t, destStaging) || !e.keyGone(legacyMoveKey) {
		t.Fatalf("staging left = %v, destination staging left = %v, record gone = %v", exists(t, staging), exists(t, destStaging), e.keyGone(legacyMoveKey))
	}
}

func TestStartupUndoesALegacyDirectMoveUnderASymlinkedRoot(t *testing.T) {
	e := newLegacyEnv(t)
	real := filepath.Join(e.dir, "movies-real")
	if err := os.Rename(e.movies, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, e.movies); err != nil {
		t.Fatal(err)
	}
	orig, dest := filepath.Join(real, "Arrival (2016)"), filepath.Join(real, "Arrival")
	e.write("movies-real/Arrival/Arrival.mkv", "video")
	e.addMovie(filepath.Join(e.movies, "Arrival (2016)"))
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino, HasDestIdentity: true})

	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	if exists(t, dest) || !e.keyGone(legacyMoveKey) {
		t.Fatalf("dest left = %v, record gone = %v", exists(t, dest), e.keyGone(legacyMoveKey))
	}
}

func TestStartupReportsACommittedLegacyDirectMoveWhoseFolderIsNotTheRecordedOne(t *testing.T) {
	e := newLegacyEnv(t)
	orig, dest := filepath.Join(e.movies, "Arrival (2016)"), filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.addMovie(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: 1, DestIno: 1, HasDestIdentity: true})

	if r := e.startup(""); len(r.Problems) != 1 {
		t.Fatalf("problems = %+v; want the unverified folder reported", r.Problems)
	}
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
}

func TestStartupRestoresTheSpellingOfACaseOnlyLegacyDirectMove(t *testing.T) {
	e := newLegacyEnv(t)
	orig, dest := filepath.Join(e.movies, "Arrival (2016)"), filepath.Join(e.movies, "ARRIVAL (2016)")
	e.write("movies/ARRIVAL (2016)/Arrival.mkv", "video")
	if !exists(t, orig) {
		t.Skip("needs a case-insensitive filesystem")
	}
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino, HasDestIdentity: true})

	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	entries, err := os.ReadDir(e.movies)
	if err != nil || len(entries) != 1 || entries[0].Name() != "Arrival (2016)" || !e.keyGone(legacyMoveKey) {
		t.Fatalf("movies = %v, %v; record gone = %v", entries, err, e.keyGone(legacyMoveKey))
	}
}

func TestStartupPointsTheMovieAtItsMovedFolderWhenAnOccupiedOriginalBlocksALegacyDirectUndo(t *testing.T) {
	e := newLegacyEnv(t)
	orig, dest := filepath.Join(e.movies, "Arrival (2016)"), filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.write("movies/Arrival (2016)/other.mkv", "other")
	e.catalog(filepath.Join(orig, "Arrival.mkv"))
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino, HasDestIdentity: true})

	if r := e.startup(""); len(r.Problems) != 1 {
		t.Fatalf("problems = %+v; want the occupied original reported", r.Problems)
	}
	movie, err := e.st.ReadQueries().GetMovie(e.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	files, err := e.st.ReadQueries().ListMovieFilesByMovie(e.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if movie.Path != dest || movie.RootFolderPath != e.movies || len(files) != 1 || files[0].Path != filepath.Join(dest, "Arrival.mkv") {
		t.Fatalf("movie at %q in %q, files = %+v; want the movie and its file in %q", movie.Path, movie.RootFolderPath, files, dest)
	}
	assertFile(t, files[0].Path, "video")
	assertFile(t, filepath.Join(orig, "other.mkv"), "other")
}

func TestStartupKeepsTheStagedSourceWhenACommittedDestinationIsNotTheRecordedOne(t *testing.T) {
	e := newLegacyEnv(t)
	_, staging, _, dest := e.crossDeviceMove(true)
	e.setAside(dest)
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")

	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("a replaced destination was trusted without a problem")
	}
	assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
}

func TestStartupKeepsAStagedFolderThatIsNotTheRecordedOne(t *testing.T) {
	e := newLegacyEnv(t)
	_, staging, _, _ := e.crossDeviceMove(true)
	e.setAside(staging)
	e.write("movies/.telecine-moving-1/Arrival.mkv", "video")

	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("a reused staging name was cleaned up without a problem")
	}
	assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
}

func TestStartupKeepsCopiesWhenTheRestoredFolderIsNotTheRecordedOne(t *testing.T) {
	e := newLegacyEnv(t)
	orig, staging, destStaging, _ := e.crossDeviceMove(false)
	e.setAside(staging)
	e.write("movies/Arrival (2016)/Arrival.mkv", "video")

	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("copies were removed in favour of an unrecorded folder without a problem")
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	assertFile(t, filepath.Join(destStaging, "Arrival.mkv"), "video")
}

func TestStartupReportsARestoredFolderThatIsNotTheRecordedOneWhenNoCopiesRemain(t *testing.T) {
	e := newLegacyEnv(t)
	orig, staging, destStaging, _ := e.crossDeviceMove(false)
	e.setAside(staging)
	e.setAside(destStaging)
	e.write("movies/Arrival (2016)/other.mkv", "other")

	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("an unrecorded folder at the original path was accepted without a problem")
	}
	assertFile(t, filepath.Join(orig, "other.mkv"), "other")
}

func TestStartupReportsLegacyCopiesItCannotVerify(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	staging := filepath.Join(e.movies, ".telecine-moving-1")
	destStaging := filepath.Join(e.tv, ".telecine-dest-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	e.write("movies/.telecine-moving-1/Arrival.mkv", "video")
	e.write("tv/.telecine-dest-1/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")
	e.addMovie(orig)
	rec := legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestStagingPath: destStaging, DestPath: dest,
		DestDev: 1, DestIno: 1, HasDestIdentity: true}
	rec.SourceDev, rec.SourceIno = e.dirID(staging)
	rec.HasSourceIdentity = true
	e.saveMove(rec)

	if r := e.startup(""); len(r.Problems) != 2 {
		t.Fatalf("problems = %+v; want the unrecorded staging copy and the mismatched destination reported", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	assertFile(t, filepath.Join(destStaging, "Arrival.mkv"), "video")
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
}

func TestStartupKeepsAStagedTreeItCannotRemoveFrom(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newLegacyEnv(t)
	_, staging, _, _ := e.crossDeviceMove(true)
	e.write("movies/.telecine-moving-1/extras/trailer.mkv", "trailer")
	e.write("tv/Arrival (2016)/extras/trailer.mkv", "trailer")
	extras := filepath.Join(staging, "extras")
	if err := os.Chmod(extras, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(extras, 0o755) })

	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("cleanup of a read-only tree was adopted without a problem")
	}
	e.startup("")
	assertFile(t, filepath.Join(extras, "trailer.mkv"), "trailer")
}

func TestStartupKeepsAStagedTreeWhoseMountsItCannotVerify(t *testing.T) {
	for name, check := range map[string]func(string, fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error){
		"checker": func(string, fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error) {
			return nil, errors.New("no mount identity on this kernel")
		},
		"entry": func(string, fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error) {
			return func(string, fs.FileInfo) (bool, error) { return false, errors.New("no mount identity on this kernel") }, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			saved := sameMountAs
			sameMountAs = check
			t.Cleanup(func() { sameMountAs = saved })
			e := newLegacyEnv(t)
			_, staging, _, _ := e.crossDeviceMove(true)

			if r := e.startup(""); len(r.Problems) == 0 {
				t.Fatal("cleanup of a tree with unverified mounts was adopted without a problem")
			}
			assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
		})
	}
}

func TestARemovalFromAStickyDirectoryNeedsTheDirectoryOrTheEntry(t *testing.T) {
	const service, other = 1000, 2000
	owned := func(mode fs.FileMode, uid uint32) fs.FileInfo {
		return fakeInfo{mode: mode, st: &syscall.Stat_t{Uid: uid}}
	}
	for _, c := range []struct {
		name      string
		dir, file fs.FileInfo
		caller    stickyCaller
		want      bool
	}{
		{"a shared sticky directory and another account's file", owned(fs.ModeDir|fs.ModeSticky|0o777, other), owned(0o644, other), stickyCaller{euid: service}, false},
		{"the service's own file", owned(fs.ModeDir|fs.ModeSticky|0o777, other), owned(0o644, service), stickyCaller{euid: service}, true},
		{"the service's own sticky directory", owned(fs.ModeDir|fs.ModeSticky|0o777, service), owned(0o644, other), stickyCaller{euid: service}, true},
		{"a directory without the sticky bit", owned(fs.ModeDir|0o777, other), owned(0o644, other), stickyCaller{euid: service}, true},
		{"a process allowed to override the sticky bit", owned(fs.ModeDir|fs.ModeSticky|0o777, other), owned(0o644, other), stickyCaller{euid: service, overrides: true}, true},
		{"root without leave to override the sticky bit", owned(fs.ModeDir|fs.ModeSticky|0o777, other), owned(0o644, other), stickyCaller{euid: 0}, false},
	} {
		if got := c.caller.mayRemove(c.dir, c.file); got != c.want {
			t.Errorf("%s: removal allowed = %v, want %v", c.name, got, c.want)
		}
	}
}

type fakeInfo struct {
	mode fs.FileMode
	st   *syscall.Stat_t
}

func (i fakeInfo) Name() string       { return "entry" }
func (i fakeInfo) Size() int64        { return 0 }
func (i fakeInfo) Mode() fs.FileMode  { return i.mode }
func (i fakeInfo) ModTime() time.Time { return time.Time{} }
func (i fakeInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fakeInfo) Sys() any           { return i.st }

func TestStartupPointsTheMovieAtItsStagedFolderWhenAnOccupiedOriginalBlocksALegacyCrossDeviceUndo(t *testing.T) {
	e := newLegacyEnv(t)
	orig, staging, destStaging, _ := e.crossDeviceMove(false)
	e.write("movies/Arrival (2016)/someone-else.txt", "someone else's")

	if r := e.startup(""); len(r.Problems) != 2 {
		t.Fatalf("problems = %+v; want the occupied original and the kept copy reported", r.Problems)
	}
	movie, err := e.st.ReadQueries().GetMovie(e.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if movie.Path != staging || movie.RootFolderPath != e.movies {
		t.Fatalf("movie at %q in %q; want it at its staged folder %q", movie.Path, movie.RootFolderPath, staging)
	}
	assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
	assertFile(t, filepath.Join(destStaging, "Arrival.mkv"), "video")
	assertFile(t, filepath.Join(orig, "someone-else.txt"), "someone else's")
	if !e.keyGone(legacyMoveKey) {
		t.Fatal("the record was not converted")
	}
}

func TestStartupKeepsAStagedFolderHoldingAnotherMountOffTheMovieWhenItsOriginalIsTaken(t *testing.T) {
	e := newLegacyEnv(t)
	orig, staging, _, _ := e.crossDeviceMove(false)
	e.write("movies/Arrival (2016)/someone-else.txt", "someone else's")
	e.write("movies/.telecine-moving-1/volume/inner.txt", "on another mount")
	volume := filepath.Join(staging, "volume")
	saved := sameMountAs
	sameMountAs = func(string, fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error) {
		return func(path string, _ fs.FileInfo) (bool, error) {
			return path != volume && !strings.HasPrefix(path, volume+string(filepath.Separator)), nil
		}, nil
	}
	t.Cleanup(func() { sameMountAs = saved })

	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("a staged folder holding another mount was adopted without a problem")
	}
	movie, err := e.st.ReadQueries().GetMovie(e.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if movie.Path != orig {
		t.Fatalf("movie at %q; want it left at %q while its staged folder holds another mount", movie.Path, orig)
	}
	if e.keyGone(legacyMoveKey) {
		t.Fatal("the record was dropped, so nothing keeps refusing deletes of the movie")
	}
	assertFile(t, filepath.Join(volume, "inner.txt"), "on another mount")
	assertFile(t, filepath.Join(staging, "Arrival.mkv"), "video")
	assertFile(t, filepath.Join(orig, "someone-else.txt"), "someone else's")
}

func TestStartupKeepsAMovedFolderHoldingAnotherMountOffTheMovieWhenItsOriginalIsTaken(t *testing.T) {
	e := newLegacyEnv(t)
	orig, dest := filepath.Join(e.movies, "Arrival (2016)"), filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.write("movies/Arrival/volume/inner.txt", "on another mount")
	e.write("movies/Arrival (2016)/someone-else.txt", "someone else's")
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest, DestDev: dev, DestIno: ino, HasDestIdentity: true})
	volume := filepath.Join(dest, "volume")
	saved := sameMountAs
	sameMountAs = func(string, fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error) {
		return func(path string, _ fs.FileInfo) (bool, error) {
			return path != volume && !strings.HasPrefix(path, volume+string(filepath.Separator)), nil
		}, nil
	}
	t.Cleanup(func() { sameMountAs = saved })

	if r := e.startup(""); len(r.Problems) == 0 {
		t.Fatal("a moved folder holding another mount was adopted without a problem")
	}
	movie, err := e.st.ReadQueries().GetMovie(e.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if movie.Path != orig {
		t.Fatalf("movie at %q; want it left at %q while its moved folder holds another mount", movie.Path, orig)
	}
	if e.keyGone(legacyMoveKey) {
		t.Fatal("the record was dropped, so nothing keeps refusing deletes of the movie")
	}
	assertFile(t, filepath.Join(volume, "inner.txt"), "on another mount")
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
	assertFile(t, filepath.Join(orig, "someone-else.txt"), "someone else's")
}
