package library_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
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
	if err := e.svc.DeleteMovieFile(e.ctx, e.fileID); err == nil {
		t.Fatal("DeleteMovieFile succeeded although the catalog refused to forget the file")
	}
	if b, err := os.ReadFile(video); err != nil || string(b) != "video" {
		t.Fatalf("video = %q, %v; want it kept while catalogued", b, err)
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
	go func() {
		_, err := e.move(dest)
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
	for _, done := range []chan error{moved, deleted} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	e.assertForgotten()
	for _, p := range []string{filepath.Join(dest, "Arrival (2016).mkv"), e.src} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s after deleting the moved file: %v", p, err)
		}
	}
}
