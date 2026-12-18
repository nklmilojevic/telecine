package library_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// legacyMoveLibrary is a library with two root folders, movies and other,
// and movie 1 cataloged at a path the test chooses.
type legacyMoveLibrary struct {
	t                  *testing.T
	ctx                context.Context
	st                 *store.Store
	svc                *library.Service
	dir, movies, other string
}

func newLegacyMoveLibrary(t *testing.T) *legacyMoveLibrary {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &legacyMoveLibrary{t: t, ctx: context.Background(), dir: dir,
		movies: filepath.Join(dir, "movies"), other: filepath.Join(dir, "other")}
	for _, d := range []string{l.movies, l.other, filepath.Join(dir, "data")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	l.st, err = store.Open(l.ctx, filepath.Join(dir, "data", "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.st.Close() })
	now := time.Now().UTC().Format(time.RFC3339)
	for _, root := range []string{l.movies, l.other} {
		if _, err := l.st.WriteQueries().CreateRootFolder(l.ctx, sqlc.CreateRootFolderParams{Path: root, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	l.svc, err = library.NewService(library.ServiceConfig{Store: l.st, Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig())})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *legacyMoveLibrary) addMovie(path string) {
	l.t.Helper()
	qp, err := l.st.WriteQueries().CreateQualityProfile(l.ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", LanguageID: 1})
	if err != nil {
		l.t.Fatal(err)
	}
	if _, err := l.st.WriteQueries().CreateMovie(l.ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: path, RootFolderPath: filepath.Dir(path), QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		l.t.Fatal(err)
	}
}

func (l *legacyMoveLibrary) write(path, content string) {
	l.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		l.t.Fatal(err)
	}
}

// dirID returns the device and inode of the folder at path.
func (l *legacyMoveLibrary) dirID(path string) (uint64, uint64) {
	l.t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		l.t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		l.t.Fatal("no device and inode")
	}
	return uint64(st.Dev), uint64(st.Ino) //nolint:unconvert // Dev/Ino widths differ across darwin and linux
}

// dirIDThenSetAside returns the device and inode of the folder at path, then
// sets the folder aside, keeping its inode in use, so a folder written at
// path afterwards is a different one.
func (l *legacyMoveLibrary) dirIDThenSetAside(path string) (uint64, uint64) {
	l.t.Helper()
	dev, ino := l.dirID(path)
	aside, err := os.MkdirTemp(l.dir, "set-aside-")
	if err != nil {
		l.t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(aside, filepath.Base(path))); err != nil {
		l.t.Fatal(err)
	}
	return dev, ino
}

// saveMove records rec as the move the API left pending for movie 1.
func (l *legacyMoveLibrary) saveMove(rec map[string]any) {
	l.t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		l.t.Fatal(err)
	}
	if _, err := l.st.WriteQueries().UpsertSetting(l.ctx, sqlc.UpsertSettingParams{Key: "pending_movie_move:1", ValueJson: string(raw)}); err != nil {
		l.t.Fatal(err)
	}
}

func (l *legacyMoveLibrary) startup() importer.StartupRecovery {
	l.t.Helper()
	imp := importer.New(l.st, nil, nil, importer.Config{RootFolders: []string{l.movies, l.other}})
	r, err := importer.RecoverAtStartup(l.ctx, imp, filepath.Join(l.dir, "data"))
	if err != nil {
		l.t.Fatalf("startup: %v", err)
	}
	return r
}

// refusesToDelete checks that deleting movie 1 with its files fails and
// leaves the file at survivor as it was.
func (l *legacyMoveLibrary) refusesToDelete(survivor, content string) {
	l.t.Helper()
	if err := l.svc.DeleteMovie(l.ctx, 1, library.DeleteOptions{DeleteFiles: true}); err == nil {
		l.t.Fatal("deleted a movie whose folder no recovery verified")
	} else if !errors.Is(err, library.ErrInvalidRootFolder) {
		l.t.Fatalf("delete: %v; want it refused as an invalid movie path", err)
	}
	if b, err := os.ReadFile(survivor); err != nil || string(b) != content {
		l.t.Fatalf("%s = %q, %v; want %q", survivor, b, err, content)
	}
	if _, err := l.svc.GetMovie(l.ctx, 1); err != nil {
		l.t.Fatalf("the refused delete still removed the movie: %v", err)
	}
}

// A committed direct move whose destination has since been replaced with an
// unrelated folder: the catalog names that folder, so deleting the movie
// with its files must not take it.
func TestDeletingAMovieRefusesTheReplacedFolderALegacyDirectMoveCommittedTo(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	orig, dest := filepath.Join(l.movies, "Arrival (2016)"), filepath.Join(l.movies, "Arrival")
	l.write(filepath.Join(dest, "Arrival.mkv"), "video")
	dev, ino := l.dirIDThenSetAside(dest)
	unrelated := filepath.Join(dest, "someone-else.txt")
	l.write(unrelated, "someone else's")
	l.addMovie(dest)
	l.saveMove(map[string]any{"movieId": 1, "mode": "direct_rename", "originalPath": orig, "destPath": dest,
		"destDev": dev, "destIno": ino, "hasDestIdentity": true})

	if r := l.startup(); len(r.Problems) == 0 {
		t.Fatal("startup trusted a replaced destination without a problem")
	}
	l.refusesToDelete(unrelated, "someone else's")
}

// An uncommitted cross-device move whose staged source is lost, with an
// unrelated folder now at the original path the catalog names.
func TestDeletingAMovieRefusesTheUnrelatedFolderAtALostLegacyMovesOriginal(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	orig := filepath.Join(l.movies, "Arrival (2016)")
	staging := filepath.Join(l.movies, ".telecine-moving-1")
	dest := filepath.Join(l.other, "Arrival (2016)")
	l.write(filepath.Join(staging, "Arrival.mkv"), "video")
	dev, ino := l.dirIDThenSetAside(staging)
	unrelated := filepath.Join(orig, "someone-else.txt")
	l.write(unrelated, "someone else's")
	l.addMovie(orig)
	l.saveMove(map[string]any{"movieId": 1, "mode": "cross_device", "originalPath": orig, "stagingPath": staging, "destPath": dest,
		"sourceDev": dev, "sourceIno": ino, "hasSourceIdentity": true})

	if r := l.startup(); len(r.Problems) == 0 {
		t.Fatal("startup trusted an unrelated folder at the original without a problem")
	}
	l.refusesToDelete(unrelated, "someone else's")
}

// A move the API left pending, which startup has not settled, keeps the
// movie's folder from being deleted.
func TestDeletingAMovieRefusesWhileALegacyMoveIsPending(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	orig, dest := filepath.Join(l.movies, "Arrival (2016)"), filepath.Join(l.movies, "Arrival")
	video := filepath.Join(orig, "Arrival.mkv")
	l.write(video, "video")
	l.addMovie(orig)
	l.saveMove(map[string]any{"movieId": 1, "mode": "direct_rename", "originalPath": orig, "destPath": dest})

	l.refusesToDelete(video, "video")
}

// A delete of the movie's folder the journal rolled back kept that folder
// because the delete never happened, not because it could not verify it: a
// later delete still runs.
func TestDeletingAMovieRunsAfterAnEarlierDeleteRolledBack(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	folder := filepath.Join(l.movies, "Arrival (2016)")
	video := filepath.Join(folder, "Arrival.mkv")
	l.write(video, "video")
	l.addMovie(folder)
	lock, err := fsjournal.LockMedia(l.ctx, l.st, fsjournal.Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(l.st, fsjournal.OS{}, fsjournal.WithRoots(l.movies))
	g, err := j.Begin(l.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Remove(video)
	g.RemoveDir(folder)
	if err := g.Intend(l.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(l.ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()

	if err := l.svc.DeleteMovie(l.ctx, 1, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("delete after a rolled-back delete: %v", err)
	}
	if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the movie's folder is still there: %v", err)
	}
}

// An uncommitted cross-device move where neither the original nor the
// staged folder is the recorded one: the catalog still names the original,
// so deleting the movie with its files must not take the folder there.
func TestDeletingAMovieRefusesTheOriginalWhenALegacyMoveVerifiesNeitherFolder(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	orig := filepath.Join(l.movies, "Arrival (2016)")
	staging := filepath.Join(l.movies, ".telecine-moving-1")
	dest := filepath.Join(l.other, "Arrival (2016)")
	l.write(filepath.Join(staging, "Arrival.mkv"), "video")
	dev, ino := l.dirIDThenSetAside(staging)
	l.write(filepath.Join(staging, "someone-else.mkv"), "someone else's staged")
	unrelated := filepath.Join(orig, "someone-else.txt")
	l.write(unrelated, "someone else's")
	l.addMovie(orig)
	l.saveMove(map[string]any{"movieId": 1, "mode": "cross_device", "originalPath": orig, "stagingPath": staging, "destPath": dest,
		"sourceDev": dev, "sourceIno": ino, "hasSourceIdentity": true})

	if r := l.startup(); len(r.Problems) == 0 {
		t.Fatal("startup trusted two unverified folders without a problem")
	}
	l.refusesToDelete(unrelated, "someone else's")
}

// The refusal follows the folder the catalog named when recovery kept it:
// once the movie's path changes, deleting it with its files runs again.
func TestDeletingAMovieRunsOnceItsPathMovesOffAFolderRecoveryKept(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	orig, dest := filepath.Join(l.movies, "Arrival (2016)"), filepath.Join(l.movies, "Arrival")
	l.write(filepath.Join(dest, "Arrival.mkv"), "video")
	dev, ino := l.dirIDThenSetAside(dest)
	unrelated := filepath.Join(dest, "someone-else.txt")
	l.write(unrelated, "someone else's")
	l.addMovie(dest)
	l.saveMove(map[string]any{"movieId": 1, "mode": "direct_rename", "originalPath": orig, "destPath": dest,
		"destDev": dev, "destIno": ino, "hasDestIdentity": true})
	l.startup()
	l.refusesToDelete(unrelated, "someone else's")

	moved := filepath.Join(l.other, "Arrival (2016)")
	l.write(filepath.Join(moved, "Arrival.mkv"), "video")
	m, err := l.svc.GetMovie(l.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	m.Path, m.RootFolderPath = moved, l.other
	if _, err := l.svc.UpdateMovie(l.ctx, *m); err != nil {
		t.Fatalf("change the movie's path: %v", err)
	}
	if err := l.svc.DeleteMovie(l.ctx, 1, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("delete after the path changed: %v", err)
	}
	if _, err := os.Lstat(moved); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the movie's new folder is still there: %v", err)
	}
	if b, err := os.ReadFile(unrelated); err != nil || string(b) != "someone else's" {
		t.Fatalf("%s = %q, %v; want it left as it was", unrelated, b, err)
	}
}

// A committed cross-device move whose destination verifies, while its
// staging name holds an unrelated folder: recovery keeps that folder, and
// pointing the movie at it by a path edit does not let a delete take it.
func TestDeletingAMovieRefusesAFolderRecoveryKeptAfterAPathEditPointsAtIt(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	orig := filepath.Join(l.movies, "Arrival (2016)")
	staging := filepath.Join(l.movies, ".telecine-moving-1")
	dest := filepath.Join(l.other, "Arrival (2016)")
	l.write(filepath.Join(dest, "Arrival.mkv"), "video")
	destDev, destIno := l.dirID(dest)
	l.write(filepath.Join(staging, "Arrival.mkv"), "video")
	dev, ino := l.dirIDThenSetAside(staging)
	unrelated := filepath.Join(staging, "someone-else.txt")
	l.write(unrelated, "someone else's")
	l.addMovie(dest)
	l.saveMove(map[string]any{"movieId": 1, "mode": "cross_device", "originalPath": orig, "stagingPath": staging, "destPath": dest,
		"sourceDev": dev, "sourceIno": ino, "hasSourceIdentity": true, "destDev": destDev, "destIno": destIno, "hasDestIdentity": true})
	if r := l.startup(); len(r.Problems) == 0 {
		t.Fatal("startup trusted an unrelated staged folder without a problem")
	}

	m, err := l.svc.GetMovie(l.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	m.Path, m.RootFolderPath = staging, l.movies
	if _, err := l.svc.UpdateMovie(l.ctx, *m); err != nil {
		t.Fatalf("point the movie at the kept folder: %v", err)
	}
	l.refusesToDelete(unrelated, "someone else's")
}

// On a case-insensitive filesystem a path edited to another casing of a
// folder recovery kept names that same folder, so deleting the movie with
// its files must still refuse it.
func TestDeletingAMovieRefusesAFolderRecoveryKeptUnderAnotherCasing(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	probe := filepath.Join(l.dir, "case-probe")
	l.write(probe, "")
	if _, err := os.Stat(filepath.Join(l.dir, "CASE-PROBE")); err != nil {
		t.Skip("the temporary directory is case-sensitive")
	}
	orig := filepath.Join(l.movies, "Arrival (2016)")
	staging := filepath.Join(l.movies, ".telecine-moving-1")
	dest := filepath.Join(l.other, "Arrival (2016)")
	l.write(filepath.Join(dest, "Arrival.mkv"), "video")
	destDev, destIno := l.dirID(dest)
	l.write(filepath.Join(staging, "Arrival.mkv"), "video")
	dev, ino := l.dirIDThenSetAside(staging)
	unrelated := filepath.Join(staging, "someone-else.txt")
	l.write(unrelated, "someone else's")
	l.addMovie(dest)
	l.saveMove(map[string]any{"movieId": 1, "mode": "cross_device", "originalPath": orig, "stagingPath": staging, "destPath": dest,
		"sourceDev": dev, "sourceIno": ino, "hasSourceIdentity": true, "destDev": destDev, "destIno": destIno, "hasDestIdentity": true})
	if r := l.startup(); len(r.Problems) == 0 {
		t.Fatal("startup trusted an unrelated staged folder without a problem")
	}

	m, err := l.svc.GetMovie(l.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	m.Path, m.RootFolderPath = filepath.Join(l.movies, ".TELECINE-MOVING-1"), l.movies
	if _, err := l.svc.UpdateMovie(l.ctx, *m); err != nil {
		t.Fatalf("point the movie at the kept folder under another casing: %v", err)
	}
	l.refusesToDelete(unrelated, "someone else's")
}

// A folder recovery kept for one movie stays kept when another movie's
// catalog row names it too: deleting that movie with its files refuses it.
func TestDeletingAnotherMovieAtAFolderRecoveryKeptRefusesIt(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	orig, dest := filepath.Join(l.movies, "Arrival (2016)"), filepath.Join(l.movies, "Arrival")
	l.write(filepath.Join(dest, "Arrival.mkv"), "video")
	dev, ino := l.dirIDThenSetAside(dest)
	unrelated := filepath.Join(dest, "someone-else.txt")
	l.write(unrelated, "someone else's")
	l.addMovie(dest)
	l.saveMove(map[string]any{"movieId": 1, "mode": "direct_rename", "originalPath": orig, "destPath": dest,
		"destDev": dev, "destIno": ino, "hasDestIdentity": true})
	if r := l.startup(); len(r.Problems) == 0 {
		t.Fatal("startup trusted a replaced destination without a problem")
	}
	first, err := l.svc.GetMovie(l.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := l.st.WriteQueries().CreateMovie(l.ctx, sqlc.CreateMovieParams{
		TmdbID: 1, Title: "Another", Year: 2020,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: dest, RootFolderPath: l.movies, QualityProfileID: first.QualityProfileID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = l.svc.DeleteMovie(l.ctx, second.ID, library.DeleteOptions{DeleteFiles: true})
	if !errors.Is(err, library.ErrInvalidRootFolder) {
		t.Fatalf("delete of the other movie: %v; want it refused", err)
	}
	// The message names the folder, the movie whose recovery kept it, and
	// the refused movie as the one whose path must change.
	for _, want := range []string{
		fmt.Sprintf("movie %d's folder %q", second.ID, dest),
		fmt.Sprintf("interrupted move of movie %d kept", first.ID),
		fmt.Sprintf("change movie %d's path", second.ID),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q, want it to say %s", err, want)
		}
	}
	if b, err := os.ReadFile(unrelated); err != nil || string(b) != "someone else's" {
		t.Fatalf("%s = %q, %v; want it left as it was", unrelated, b, err)
	}
}

// A committed cross-device move whose destination verified, while its
// staging name held an unrelated folder: recovery kept only that staging
// folder. Once the movie moves elsewhere, another movie at the verified
// destination is deleted with its files; the kept folder stays.
func TestDeletingAnotherMovieAtAVerifiedDestinationRuns(t *testing.T) {
	l := newLegacyMoveLibrary(t)
	orig := filepath.Join(l.movies, "Arrival (2016)")
	staging := filepath.Join(l.movies, ".telecine-moving-1")
	dest := filepath.Join(l.other, "Arrival (2016)")
	l.write(filepath.Join(dest, "Arrival.mkv"), "video")
	destDev, destIno := l.dirID(dest)
	l.write(filepath.Join(staging, "Arrival.mkv"), "video")
	dev, ino := l.dirIDThenSetAside(staging)
	unrelated := filepath.Join(staging, "someone-else.txt")
	l.write(unrelated, "someone else's")
	l.addMovie(dest)
	l.saveMove(map[string]any{"movieId": 1, "mode": "cross_device", "originalPath": orig, "stagingPath": staging, "destPath": dest,
		"sourceDev": dev, "sourceIno": ino, "hasSourceIdentity": true, "destDev": destDev, "destIno": destIno, "hasDestIdentity": true})
	if r := l.startup(); len(r.Problems) == 0 {
		t.Fatal("startup trusted an unrelated staged folder without a problem")
	}
	// While the movie still points at its destination, its delete is
	// refused, naming the staging folder recovery kept, not the verified
	// destination, as the one to look at.
	l.refusesToDelete(filepath.Join(dest, "Arrival.mkv"), "video")
	err := l.svc.DeleteMovie(l.ctx, 1, library.DeleteOptions{DeleteFiles: true})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("kept %q", staging)) || strings.Contains(err.Error(), fmt.Sprintf("kept %q", dest)) {
		t.Fatalf("delete refused with %v, want it to name %q as the folder recovery kept", err, staging)
	}
	first, err := l.svc.GetMovie(l.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(l.movies, "Arrival")
	l.write(filepath.Join(moved, "Arrival.mkv"), "video")
	first.Path, first.RootFolderPath = moved, l.movies
	if _, err := l.svc.UpdateMovie(l.ctx, *first); err != nil {
		t.Fatalf("move the movie off its destination: %v", err)
	}
	second, err := l.st.WriteQueries().CreateMovie(l.ctx, sqlc.CreateMovieParams{
		TmdbID: 1, Title: "Another", Year: 2020,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: dest, RootFolderPath: l.other, QualityProfileID: first.QualityProfileID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.svc.DeleteMovie(l.ctx, second.ID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatalf("delete of another movie at the verified destination: %v", err)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the other movie's folder is still there: %v", err)
	}
	if b, err := os.ReadFile(unrelated); err != nil || string(b) != "someone else's" {
		t.Fatalf("%s = %q, %v; want the kept folder left as it was", unrelated, b, err)
	}
	// The kept folder itself still refuses any movie pointed at it.
	third, err := l.st.WriteQueries().CreateMovie(l.ctx, sqlc.CreateMovieParams{
		TmdbID: 2, Title: "Third", Year: 2021,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: staging, RootFolderPath: l.movies, QualityProfileID: first.QualityProfileID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.svc.DeleteMovie(l.ctx, third.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, library.ErrInvalidRootFolder) {
		t.Fatalf("delete of a movie at the kept staging folder: %v; want it refused", err)
	}
}
