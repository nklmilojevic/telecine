package library_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func (e *moveEnv) assertForgotten() {
	e.t.Helper()
	if _, err := e.st.ReadQueries().GetMovieFile(e.ctx, e.fileID); !errors.Is(err, sql.ErrNoRows) {
		e.t.Fatalf("movie file row after delete: %v", err)
	}
}

func (e *moveEnv) storeRecycleBin(bin string) {
	e.t.Helper()
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{
		Key: "mediamanagement", ValueJson: fmt.Sprintf(`{"recycleBinPath":%q}`, bin), UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		e.t.Fatal(err)
	}
}

func TestDeleteMovieFileForgetsAndDeletesTheFile(t *testing.T) {
	e := newMoveEnv(t, nil)
	video := e.cataloguedFile()
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	if _, err := os.Lstat(video); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("video after delete: %v", err)
	}
}

func TestDeleteMovieFileMovesTheFileIntoARecycleBinItCreates(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	video := e.cataloguedFile()
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	if _, err := os.Lstat(video); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("video after delete: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv")); err != nil || string(b) != "video" {
		t.Fatalf("recycled video = %q, %v", b, err)
	}
}

func TestDeleteMovieFileForgetsAFileAlreadyGone(t *testing.T) {
	e := newMoveEnv(t, nil)
	if err := os.Remove(e.cataloguedFile()); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
}

func TestDeleteMovieFileKeepsTheFileWhenTheCatalogCannotForgetIt(t *testing.T) {
	e := newMoveEnv(t, nil)
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `CREATE TRIGGER refuse_delete BEFORE DELETE ON movie_files
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	video := e.cataloguedFile()
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("DeleteMovieFile = %v; want the catalog trigger's refusal", err)
	}
	if b, err := os.ReadFile(video); err != nil || string(b) != "video" {
		t.Fatalf("video = %q, %v; want it kept while catalogued", b, err)
	}
	if e.cataloguedFile() != video {
		t.Fatal("the refused delete changed the catalogued path")
	}
}

func TestDeleteMovieFileRefusesAFileOutsideTheRootFolders(t *testing.T) {
	e := newMoveEnv(t, nil)
	outside := filepath.Join(filepath.Dir(e.rootA), "elsewhere.mkv")
	if err := os.WriteFile(outside, []byte("other"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movie_files SET path = ? WHERE id = ?`, outside, e.fileID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err == nil {
		t.Fatal("DeleteMovieFile deleted a file outside every root folder")
	}
	if e.cataloguedFile() != outside {
		t.Fatal("the refused file was forgotten")
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "other" {
		t.Fatalf("outside file = %q, %v", b, err)
	}
}

func TestDeleteMovieFileReportsAnUnknownFile(t *testing.T) {
	e := newMoveEnv(t, nil)
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID+1); !errors.Is(err, library.ErrMovieFileNotFound) {
		t.Fatalf("DeleteMovieFile(unknown) = %v, want ErrMovieFileNotFound", err)
	}
}

func TestDeleteMovieFileWaitingOnAMoveDeletesTheMovedFile(t *testing.T) {
	var gate renameGate
	e := newMoveEnv(t, func(string) fsjournal.FS { return gate.fs() })
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	entered, release := gate.arm()
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	t.Cleanup(open)
	moved := make(chan error, 1)
	cur, err := e.svc.GetMovie(ctx, e.movieID)
	if err != nil {
		t.Fatal(err)
	}
	old, next := cur.Path, *cur
	next.RootFolderPath, next.Path = filepath.Dir(dest), dest
	go func() {
		_, err := e.svc.UpdateMovieWithMove(ctx, next, library.MovieUpdateOptions{ExpectedOldPath: &old, MoveFiles: true})
		moved <- err
	}()
	select {
	case <-entered:
	case err := <-moved:
		t.Fatalf("the move finished without renaming the folder: %v", err)
	case <-ctx.Done():
		t.Fatal("the move never renamed the folder")
	}
	deleted := make(chan error, 1)
	go func() { deleted <- e.svc.DeleteMovieFile(ctx, e.fileID) }()
	if err := fsjournal.WaitForContention(ctx, e.st, fsjournal.Movie(e.movieID)); err != nil {
		t.Fatalf("the delete did not wait for the move: %v", err)
	}
	open()
	for _, op := range []struct {
		name string
		done chan error
	}{{"move", moved}, {"delete", deleted}} {
		select {
		case err := <-op.done:
			if err != nil {
				t.Fatalf("%s: %v", op.name, err)
			}
		case <-ctx.Done():
			t.Fatalf("the %s did not finish once the gate opened", op.name)
		}
	}
	e.assertForgotten()
	for _, p := range []string{filepath.Join(dest, "Arrival (2016).mkv"), e.src} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s after deleting the moved file: %v", p, err)
		}
	}
}

func TestDeleteMovieFileKeepsTheRowOfAFileItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from any directory")
	}
	e := newMoveEnv(t, nil)
	video := e.cataloguedFile()
	if err := os.Chmod(e.src, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.src, 0o750) })

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err == nil {
		t.Fatal("DeleteMovieFile reported a file it cannot remove as deleted")
	}
	if e.cataloguedFile() != video {
		t.Fatal("the file the service cannot remove was forgotten")
	}
	assertContent(t, video, "video")

	if err := os.Chmod(e.src, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	assertGone(t, video)
}

func TestDeleteMovieFileDeletesAFileUnderTheMoviesRootFolderOnceItIsUnregistered(t *testing.T) {
	e := newMoveEnv(t, nil)
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `DELETE FROM root_folders WHERE path = ?`, e.rootA); err != nil {
		t.Fatal(err)
	}
	video := e.cataloguedFile()

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	assertGone(t, video)
}

func TestDeleteMovieFileRecyclesUnderAFreshNameWhenAnotherFileTakesItsTarget(t *testing.T) {
	var taken string
	e := newMoveEnv(t, func(rootB string) fsjournal.FS {
		return hookfs.CrossDevice(rootB, func(_, _, to string) error {
			if to == taken {
				// Another file takes the recycle name once the delete is committed.
				_ = os.WriteFile(taken, []byte("other"), 0o640)
			}
			return nil
		})
	})
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	taken = filepath.Join(bin, "Arrival (2016)", "Arrival (2016).mkv")
	video := e.cataloguedFile()

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatalf("DeleteMovieFile with a taken recycle name: %v", err)
	}
	e.assertForgotten()
	assertGone(t, video)
	assertContent(t, taken, "other")
	stamped, err := filepath.Glob(filepath.Join(bin, "Arrival (2016)", "Arrival (2016).*.mkv"))
	if err != nil || len(stamped) != 1 {
		t.Fatalf("recycled copies under a fresh name = %v, %v; want one", stamped, err)
	}
	assertContent(t, stamped[0], "video")
}

func TestDeleteMovieFileRefusesAFileInTheRecycleBinOutsideTheMovieRoots(t *testing.T) {
	e := newMoveEnv(t, nil)
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	recycled := filepath.Join(bin, "Arrival (2016).mkv")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recycled, []byte("recycled"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movie_files SET path = ? WHERE id = ?`, recycled, e.fileID); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err == nil {
		t.Fatal("DeleteMovieFile deleted a file only the recycle bin holds")
	}
	if e.cataloguedFile() != recycled {
		t.Fatal("the refused file was forgotten")
	}
	assertContent(t, recycled, "recycled")
}

func TestDeleteMovieFileMovesTheFileIntoARecycleBinRelativeToTheWorkingDirectory(t *testing.T) {
	e := newMoveEnv(t, nil)
	t.Chdir(filepath.Dir(e.rootA))
	e.storeRecycleBin("recycle")
	video := e.cataloguedFile()

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatal(err)
	}
	e.assertForgotten()
	assertGone(t, video)
	assertContent(t, filepath.Join(filepath.Dir(e.rootA), "recycle", "Arrival (2016)", "Arrival (2016).mkv"), "video")
}

func TestDeleteMovieFileRefusesARecycleBinWithAParentStepBeforeCreatingIt(t *testing.T) {
	e := newMoveEnv(t, nil)
	base := filepath.Dir(e.rootA)
	elsewhere := filepath.Join(base, "elsewhere", "deep")
	if err := os.MkdirAll(elsewhere, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	e.storeRecycleBin(filepath.Join(base, "link") + "/../recycle")
	video := e.cataloguedFile()

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err == nil {
		t.Fatal("DeleteMovieFile accepted a recycle bin with a parent step")
	}
	assertContent(t, video, "video")
	if e.cataloguedFile() != video {
		t.Fatal("the refused delete changed the catalogued path")
	}
	for _, p := range []string{filepath.Join(base, "recycle"), filepath.Join(base, "elsewhere", "recycle")} {
		assertGone(t, p)
	}
}

func TestDeleteMovieWithAnUnreadableRecycleBinSettingStillDeletesTheMovie(t *testing.T) {
	e := newMoveEnv(t, nil)
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{
		Key: "mediamanagement", ValueJson: "{not json", UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetMovie(e.ctx, e.movieID); !errors.Is(err, library.ErrMovieNotFound) {
		t.Fatalf("movie after delete: %v", err)
	}
}

func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s: %v; want it gone", path, err)
	}
}

// A recycle whose fresh name is taken too moves on to another fresh name
// with one timestamp, not one stamped on top of the taken name's.
func TestDeleteMovieFileRecyclesUnderOneTimestampWhenFreshNamesAreTakenToo(t *testing.T) {
	var dir string
	var took []string
	e := newMoveEnv(t, func(rootB string) fsjournal.FS {
		return hookfs.CrossDevice(rootB, func(_, _, to string) error {
			if dir != "" && filepath.Dir(to) == dir && filepath.Ext(to) == ".mkv" && len(took) < 3 {
				// Another file takes each recycle name the delete tries.
				_ = os.WriteFile(to, []byte("other"), 0o640)
				took = append(took, to)
			}
			return nil
		})
	})
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	dir = filepath.Join(bin, "Arrival (2016)")
	video := e.cataloguedFile()

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatalf("DeleteMovieFile with taken recycle names: %v", err)
	}
	assertGone(t, video)
	if len(took) != 3 {
		t.Fatalf("names taken = %q; want three", took)
	}
	once := regexp.MustCompile(`^Arrival \(2016\)\.[0-9]+\.mkv$`)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var recycled []string
	for _, entry := range entries {
		if b, err := os.ReadFile(filepath.Join(dir, entry.Name())); err == nil && string(b) == "video" {
			recycled = append(recycled, entry.Name())
		}
	}
	if len(recycled) != 1 || !once.MatchString(recycled[0]) {
		t.Fatalf("recycled as %q; want one name with a single timestamp", recycled)
	}
}

// The files that took each recycle name the delete tried survive its
// retries.
func TestDeleteMovieFileKeepsTheFilesThatTookItsRecycleNames(t *testing.T) {
	var dir string
	var took []string
	e := newMoveEnv(t, func(rootB string) fsjournal.FS {
		return hookfs.CrossDevice(rootB, func(_, _, to string) error {
			if dir != "" && filepath.Dir(to) == dir && filepath.Ext(to) == ".mkv" && len(took) < 3 {
				if err := os.WriteFile(to, []byte("other"), 0o640); err != nil {
					return err
				}
				took = append(took, to)
			}
			return nil
		})
	})
	bin := filepath.Join(filepath.Dir(e.rootA), "recycle")
	e.storeRecycleBin(bin)
	dir = filepath.Join(bin, "Arrival (2016)")
	video := e.cataloguedFile()

	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err != nil {
		t.Fatalf("DeleteMovieFile with taken recycle names: %v", err)
	}
	assertGone(t, video)
	if len(took) != 3 {
		t.Fatalf("names taken = %q; want three", took)
	}
	for _, p := range took {
		assertContent(t, p, "other")
	}
}
