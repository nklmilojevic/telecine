package library_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// moveEnv is a library with two movie root folders and the movie Arrival
// (2016) in the first, at src.
type moveEnv struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	svc     *library.Service
	rootA   string
	rootB   string
	src     string
	movieID int64
	fileID  int64
}

// newMoveEnv builds the library on fsys, given the second root folder; nil
// is the operating system's filesystem.
func newMoveEnv(t *testing.T, fsys func(rootB string) fsjournal.FS) *moveEnv {
	t.Helper()
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &moveEnv{t: t, ctx: ctx, rootA: filepath.Join(dir, "movies-a"), rootB: filepath.Join(dir, "movies-b")}
	e.src = filepath.Join(e.rootA, "Arrival (2016)")
	for _, d := range []string{e.rootA, e.rootB, e.src} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	e.st, err = store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.st.Close() })
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	for _, root := range []string{e.rootA, e.rootB} {
		if _, err := e.st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
			Path: root, Accessible: 1, MediaType: string(domain.MediaTypeMovie), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	qp, err := e.st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := e.st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: e.src, RootFolderPath: e.rootA, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.movieID = movie.ID
	video := e.write("Arrival (2016).mkv", "video", 0o640)
	file, err := e.st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: "Arrival (2016).mkv", Path: video, Size: 5, DateAdded: now,
		QualityJson: `{"quality":{"id":3,"name":"WEBDL-1080p"}}`, LanguagesJson: `[]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.fileID = file.ID
	cfg := library.ServiceConfig{Store: e.st}
	if fsys != nil {
		cfg.FS = fsys(e.rootB)
	}
	if e.svc, err = library.NewService(cfg); err != nil {
		t.Fatal(err)
	}
	return e
}

// renameGate blocks the first journal rename after arm until release is
// closed, so a test can act while a move holds the movie's lock.
type renameGate struct {
	mu               sync.Mutex
	entered, release chan struct{}
}

func (g *renameGate) arm() (entered, release chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.entered, g.release = make(chan struct{}), make(chan struct{})
	return g.entered, g.release
}

func (g *renameGate) fs() fsjournal.FS {
	return hookfs.New(func(op, _, _ string) error {
		if op != "rename" {
			return nil
		}
		g.mu.Lock()
		entered, release := g.entered, g.release
		g.entered, g.release = nil, nil
		g.mu.Unlock()
		if entered != nil {
			close(entered)
			<-release
		}
		return nil
	})
}

// crossDevice puts the second root folder on another filesystem.
func crossDevice(rootB string) fsjournal.FS { return hookfs.CrossDevice(rootB, nil) }

// write creates rel below the movie's folder with content and mode.
func (e *moveEnv) write(rel, content string, mode os.FileMode) string {
	e.t.Helper()
	p := filepath.Join(e.src, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// move moves the movie to dest, below dest's parent as its root folder.
func (e *moveEnv) move(dest string) (*domain.Movie, error) {
	e.t.Helper()
	cur, err := e.svc.GetMovie(e.ctx, e.movieID)
	if err != nil {
		e.t.Fatal(err)
	}
	old := cur.Path
	next := *cur
	next.RootFolderPath = filepath.Dir(dest)
	next.Path = dest
	return e.svc.UpdateMovieWithMove(e.ctx, next, library.MovieUpdateOptions{ExpectedOldPath: &old, MoveFiles: true})
}

func (e *moveEnv) cataloguedFile() string {
	e.t.Helper()
	row, err := e.st.ReadQueries().GetMovieFile(e.ctx, e.fileID)
	if err != nil {
		e.t.Fatal(err)
	}
	return row.Path
}

// assertUnmoved checks the movie, its file row and its folder are as they
// were before a refused move, and that nothing was written at dest.
func (e *moveEnv) assertUnmoved(dest string) {
	e.t.Helper()
	m, err := e.svc.GetMovie(e.ctx, e.movieID)
	if err != nil {
		e.t.Fatal(err)
	}
	if m.Path != e.src || e.cataloguedFile() != filepath.Join(e.src, "Arrival (2016).mkv") {
		e.t.Fatalf("movie path = %q, file = %q; want both unchanged", m.Path, e.cataloguedFile())
	}
	if b, err := os.ReadFile(filepath.Join(e.src, "Arrival (2016).mkv")); err != nil || string(b) != "video" {
		e.t.Fatalf("source video = %q, %v", b, err)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		e.t.Fatalf("destination %q exists after a refused move: %v", dest, err)
	}
}

func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode() & (os.ModePerm | os.ModeSetgid | os.ModeSticky)
}

func TestUpdateMovieWithMoveRenamesTheFolderWithinAFilesystem(t *testing.T) {
	e := newMoveEnv(t, nil)
	dest := filepath.Join(e.rootB, "Arrival")
	m, err := e.move(dest)
	if err != nil {
		t.Fatal(err)
	}
	if m.Path != dest || e.cataloguedFile() != filepath.Join(dest, "Arrival (2016).mkv") {
		t.Fatalf("movie path = %q, file = %q", m.Path, e.cataloguedFile())
	}
	if _, err := os.Lstat(e.src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source folder left behind: %v", err)
	}
}

func TestUpdateMovieWithMoveChangesOnlyTheCaseOfAFolder(t *testing.T) {
	e := newMoveEnv(t, nil)
	dest := filepath.Join(e.rootA, "ARRIVAL (2016)")
	if _, err := e.move(dest); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(e.rootA)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "ARRIVAL (2016)" {
		t.Fatalf("root folder holds %v, want only the renamed folder", entries)
	}
	if e.cataloguedFile() != filepath.Join(dest, "Arrival (2016).mkv") {
		t.Fatalf("file = %q", e.cataloguedFile())
	}
}

func TestUpdateMovieWithMoveKeepsAFolderAlreadyAtTheDestination(t *testing.T) {
	e := newMoveEnv(t, nil)
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	if err := os.Mkdir(dest, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := e.move(dest); !errors.Is(err, library.ErrMovieMoveFailed) {
		t.Fatalf("move = %v, want ErrMovieMoveFailed", err)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatalf("the destination folder was changed: %v", err)
	}
	e.assertUnmoved(dest)
}

func TestUpdateMovieWithMoveCopiesAcrossFilesystemsKeepingModesAndTimes(t *testing.T) {
	e := newMoveEnv(t, crossDevice)
	extra := e.write("extras/trailer.mkv", "trailer", 0o600)
	mtime := time.Date(2019, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(extra, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(e.src, "extras"), 0o775|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	if _, err := e.move(dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(e.src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source folder left behind: %v", err)
	}
	if e.cataloguedFile() != filepath.Join(dest, "Arrival (2016).mkv") {
		t.Fatalf("file = %q", e.cataloguedFile())
	}
	if got := modeOf(t, filepath.Join(dest, "Arrival (2016).mkv")); got != 0o640 {
		t.Fatalf("video mode = %s, want 0640", got)
	}
	if got := modeOf(t, filepath.Join(dest, "extras")); got != 0o775|os.ModeSetgid {
		t.Fatalf("extras mode = %s, want setgid 0775", got)
	}
	info, err := os.Lstat(filepath.Join(dest, "extras", "trailer.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || !info.ModTime().Equal(mtime) {
		t.Fatalf("trailer mode = %s, mtime = %s; want 0600 and %s", info.Mode().Perm(), info.ModTime(), mtime)
	}
}

func TestUpdateMovieWithMoveRefusesTreesACopyCannotReproduce(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, e *moveEnv){
		"symlink": func(t *testing.T, e *moveEnv) {
			if err := os.Symlink("Arrival (2016).mkv", filepath.Join(e.src, "link.mkv")); err != nil {
				t.Fatal(err)
			}
		},
		"read-only directory": func(t *testing.T, e *moveEnv) {
			e.write("extras/trailer.mkv", "trailer", 0o640)
			if err := os.Chmod(filepath.Join(e.src, "extras"), 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(e.src, "extras"), 0o750) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMoveEnv(t, crossDevice)
			setup(t, e)
			dest := filepath.Join(e.rootB, "Arrival (2016)")
			if _, err := e.move(dest); !errors.Is(err, library.ErrMovieMoveFailed) || !strings.Contains(err.Error(), "refusing to copy") {
				t.Fatalf("move = %v, want a refused copy", err)
			}
			e.assertUnmoved(dest)
		})
	}
}

func TestUpdateMovieWithMoveHoldsTheMovieLockAcrossTheMove(t *testing.T) {
	var gate renameGate
	e := newMoveEnv(t, func(string) fsjournal.FS { return gate.fs() })
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()
	entered, release := gate.arm()
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	t.Cleanup(open)
	done := make(chan error, 1)
	go func() {
		_, err := e.move(filepath.Join(e.rootB, "Arrival (2016)"))
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("the move finished without renaming the folder: %v", err)
	case <-ctx.Done():
		t.Fatal("the move never renamed the folder")
	}
	// The next lock holder must see the move committed, not the renamed
	// folder with the old catalog.
	seen := make(chan string, 1)
	go func() {
		lock, err := e.svc.LockMovie(ctx, e.movieID)
		if err != nil {
			seen <- err.Error()
			return
		}
		defer lock.Unlock()
		row, err := e.st.ReadQueries().GetMovieFile(ctx, e.fileID)
		if err != nil {
			seen <- err.Error()
			return
		}
		seen <- row.Path
	}()
	if err := fsjournal.WaitForContention(ctx, e.st, fsjournal.Movie(e.movieID)); err != nil {
		t.Fatalf("no one waited for the movie lock during the move: %v", err)
	}
	open()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-seen:
		if want := filepath.Join(e.rootB, "Arrival (2016)", "Arrival (2016).mkv"); got != want {
			t.Fatalf("the next lock holder saw the file at %q, want %q", got, want)
		}
	case <-ctx.Done():
		t.Fatal("the lock was never handed on")
	}
}

func TestUpdateMovieWithMoveRefusesACopyItCouldNotRemoveFromTheSourceParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newMoveEnv(t, crossDevice)
	if err := os.Chmod(e.rootA, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.rootA, 0o750) })
	dest := filepath.Join(e.rootB, "Arrival (2016)")

	if _, err := e.move(dest); err == nil {
		t.Fatal("copied a movie folder whose parent forbids removing it")
	}
	e.assertUnmoved(dest)
}

func TestUpdateMovieWithMoveRenamesAFolderHoldingAFileTheServiceCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	e := newMoveEnv(t, nil)
	e.write("notes.txt", "private", 0o000)
	dest := filepath.Join(e.rootB, "Arrival (2016)")

	if _, err := e.move(dest); err != nil {
		t.Fatal(err)
	}
	if e.cataloguedFile() != filepath.Join(dest, "Arrival (2016).mkv") {
		t.Fatalf("catalogued file = %q", e.cataloguedFile())
	}
	if info, err := os.Lstat(filepath.Join(dest, "notes.txt")); err != nil || info.Mode().Perm() != 0 {
		t.Fatalf("unreadable file after move: %v, %v", info, err)
	}
}

// failingFS fails the operations fail selects with errBlocked while it is
// armed, after the cross-device rule for the second root folder.
type failingFS struct {
	armed atomic.Bool
	fail  func(op, from, to string) bool
}

var errBlocked = errors.New("blocked by the test")

func (f *failingFS) fs(rootB string) fsjournal.FS {
	return hookfs.CrossDevice(rootB, func(op, from, to string) error {
		if f.armed.Load() && f.fail(op, from, to) {
			return errBlocked
		}
		return nil
	})
}

func (e *moveEnv) refuseCatalogWrites(table string) {
	e.t.Helper()
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `CREATE TRIGGER refuse_`+table+` BEFORE UPDATE ON `+table+`
		BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`); err != nil {
		e.t.Fatal(err)
	}
}

func TestUpdateMovieWithMoveReturnsAnUnknownQualityProfileAsACatalogError(t *testing.T) {
	e := newMoveEnv(t, nil)
	cur, err := e.svc.GetMovie(e.ctx, e.movieID)
	if err != nil {
		t.Fatal(err)
	}
	old, next := cur.Path, *cur
	next.RootFolderPath, next.Path, next.QualityProfileID = e.rootB, filepath.Join(e.rootB, "Arrival (2016)"), 9999
	_, err = e.svc.UpdateMovieWithMove(e.ctx, next, library.MovieUpdateOptions{ExpectedOldPath: &old, MoveFiles: true})
	if err == nil || errors.Is(err, library.ErrMovieMoveFailed) {
		t.Fatalf("UpdateMovieWithMove = %v; want the catalog's error, not a failed move", err)
	}
	e.assertUnmoved(next.Path)
}

func TestUpdateMovieWithMoveUndoesACrossDeviceCopyWhoseCatalogWriteFails(t *testing.T) {
	e := newMoveEnv(t, crossDevice)
	e.refuseCatalogWrites("movie_files")
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	if _, err := e.move(dest); err == nil || !strings.Contains(err.Error(), "refused by the test") || errors.Is(err, library.ErrMovieMoveFailed) {
		t.Fatalf("move = %v; want the catalog's error", err)
	}
	e.assertUnmoved(dest)
}

func TestUpdateMovieWithMoveReportsARollbackItCouldNotFinish(t *testing.T) {
	f := &failingFS{}
	e := newMoveEnv(t, f.fs)
	dest := filepath.Join(e.rootA, "Arrival")
	f.fail = func(op, from, _ string) bool { return op == "rename" && from == dest }
	e.refuseCatalogWrites("movie_files")
	f.armed.Store(true)
	cur, err := e.svc.GetMovie(e.ctx, e.movieID)
	if err != nil {
		t.Fatal(err)
	}
	old, next := cur.Path, *cur
	next.Path = dest
	_, err = e.svc.UpdateMovieWithMove(e.ctx, next, library.MovieUpdateOptions{ExpectedOldPath: &old, MoveFiles: true})
	if !errors.Is(err, errBlocked) || !strings.Contains(err.Error(), "refused by the test") {
		t.Fatalf("UpdateMovieWithMove = %v; want both the catalog error and the failed rollback", err)
	}
}

func TestDeleteMovieStopsWhenAnEarlierMovesRollbackIsRefused(t *testing.T) {
	f := &failingFS{}
	e := newMoveEnv(t, f.fs)
	dest := filepath.Join(e.rootA, "Arrival")
	f.fail = func(op, from, _ string) bool { return op == "rename" && from == dest }
	e.refuseCatalogWrites("movie_files")
	f.armed.Store(true)
	if _, err := e.move(dest); !errors.Is(err, errBlocked) {
		t.Fatalf("move = %v; want its rollback left unfinished", err)
	}
	f.armed.Store(false)
	other := e.write("other.txt", "someone else's", 0o640)

	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err == nil {
		t.Fatal("DeleteMovie went ahead although the earlier move's folder could not be put back")
	}
	assertContent(t, other, "someone else's")
	assertContent(t, filepath.Join(dest, "Arrival (2016).mkv"), "video")
}

// committedMoveWithoutCleanup moves the movie across filesystems while
// removing its source fails, and returns the destination.
func committedMoveWithoutCleanup(t *testing.T) (*moveEnv, string) {
	t.Helper()
	f := &failingFS{}
	e := newMoveEnv(t, f.fs)
	f.fail = func(op, from, _ string) bool {
		return op == "remove" && strings.HasPrefix(from, e.src+string(filepath.Separator))
	}
	f.armed.Store(true)
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	m, err := e.move(dest)
	if err != nil {
		t.Fatalf("move = %v; want the committed move reported as done", err)
	}
	if m.Path != dest || e.cataloguedFile() != filepath.Join(dest, "Arrival (2016).mkv") {
		t.Fatalf("movie = %q, file = %q", m.Path, e.cataloguedFile())
	}
	if _, err := os.Lstat(e.src); err != nil {
		t.Fatalf("source after a failed cleanup: %v", err)
	}
	f.armed.Store(false)
	return e, dest
}

func TestUpdateMovieWithMoveReportsACommittedMoveWhoseCleanupFailedAsDone(t *testing.T) {
	committedMoveWithoutCleanup(t)
}

func TestUpdateMovieWithMoveFinishesAnEarlierMovesCleanupFirst(t *testing.T) {
	e, dest := committedMoveWithoutCleanup(t)
	again := filepath.Join(e.rootB, "Arrival")
	cur, err := e.svc.GetMovie(e.ctx, e.movieID)
	if err != nil {
		t.Fatal(err)
	}
	next := *cur
	next.Path = again
	if _, err := e.svc.UpdateMovieWithMove(e.ctx, next, library.MovieUpdateOptions{ExpectedOldPath: &dest, MoveFiles: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(e.src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the earlier move's source survived: %v", err)
	}
	assertContent(t, filepath.Join(again, "Arrival (2016).mkv"), "video")
}

func TestDeleteMovieFinishesAnEarlierMovesCleanupFirst(t *testing.T) {
	e, dest := committedMoveWithoutCleanup(t)
	if err := e.svc.DeleteMovie(e.ctx, e.movieID, library.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{e.src, dest} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived deleting the movie with its files: %v", p, err)
		}
	}
}

func TestUpdateMovieWithMoveRefusesAStaleEditThatMovesNothing(t *testing.T) {
	e := newMoveEnv(t, nil)
	cur, err := e.svc.GetMovie(e.ctx, e.movieID)
	if err != nil {
		t.Fatal(err)
	}
	stale, next := filepath.Join(e.rootB, "Arrival (2016)"), *cur
	next.Title = "Arrival (Edited)"
	if _, err := e.svc.UpdateMovieWithMove(e.ctx, next, library.MovieUpdateOptions{ExpectedOldPath: &stale}); !errors.Is(err, library.ErrMoviePathConflict) {
		t.Fatalf("UpdateMovieWithMove = %v, want ErrMoviePathConflict", err)
	}
	if m, err := e.svc.GetMovie(e.ctx, e.movieID); err != nil || m.Title != "Arrival" || m.Path != e.src {
		t.Fatalf("movie after a refused stale edit = %+v, %v", m, err)
	}
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	if b, err := os.ReadFile(path); err != nil || string(b) != want {
		t.Fatalf("%s = %q, %v; want %q", path, b, err, want)
	}
}
