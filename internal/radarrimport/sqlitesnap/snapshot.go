package sqlitesnap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	_ "modernc.org/sqlite"

	"github.com/nklmilojevic/telecine/internal/sqliteuri"
)

const copyChunkSize = 64 * 1024

// ErrLiveSHMAppeared indicates that a live WAL -shm sidecar appeared while
// attempting an offline WAL snapshot, signaling callers to use the live read-only path.
var ErrLiveSHMAppeared = errors.New("live WAL -shm sidecar appeared")

// ErrLockContended indicates that acquiring the non-blocking file lock failed
// because another process holds a conflicting lock on the SQLite source file.
var ErrLockContended = errors.New("sqlite source file lock contended")

// Test hooks for deterministic concurrency tests (nil/default in production).
var (
	hooksMu             sync.Mutex
	beforeLiveOpenFn    func(absSrc string)
	beforeLockProbeFn   func(absSrc string)
	beforeStageLockFn   func(absSrc string)
	openAndLockSourceFn = OpenAndLockSource
)

type sqliteErrorCoder interface {
	Code() int
}

// IsSQLiteBusyOrLocked reports whether err represents SQLITE_BUSY or SQLITE_LOCKED.
func IsSQLiteBusyOrLocked(err error) bool {
	if err == nil {
		return false
	}
	var coder sqliteErrorCoder
	if errors.As(err, &coder) {
		primary := coder.Code() & 0xff
		return primary == 5 || primary == 6 // SQLITE_BUSY or SQLITE_LOCKED
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_locked")
}

// IsSQLiteIOErrLock reports whether err represents SQLITE_IOERR_LOCK (extended code 3850).
func IsSQLiteIOErrLock(err error) bool {
	if err == nil {
		return false
	}
	var coder sqliteErrorCoder
	if errors.As(err, &coder) {
		return coder.Code() == 3850 // SQLITE_IOERR_LOCK (SQLITE_IOERR | (15 << 8))
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "disk i/o error (3850)") || strings.Contains(msg, "sqlite_ioerr_lock")
}

func liveROQuery(guard *LiveROGuard) url.Values {
	return url.Values{
		"vfs":            {liveROVFSName},
		"mode":           {"ro"},
		"readonly_shm":   {"1"},
		liveROGuardParam: {strconv.FormatInt(guard.id, 10)},
	}
}

// ProbeNotExclusivelyLocked checks whether absPath is currently held by an
// exclusive SQLite writer (for example PRAGMA locking_mode=EXCLUSIVE without -shm).
// It routes through the live-ro VFS so it never creates -wal/-shm sidecars; on
// read-only files/mounts or when sidecar creation is blocked by the VFS,
// SQLITE_IOERR_LOCK or a blocked sidecar open is treated as unlocked.
func ProbeNotExclusivelyLocked(ctx context.Context, absPath string) error {
	if err := ensureLiveROVFS(); err != nil {
		return fmt.Errorf("probe target DB lock state: %w", err)
	}
	resolvedPath, err := resolveSQLitePath(absPath)
	if err != nil {
		return fmt.Errorf("probe target DB lock state: %w", err)
	}
	guard, unregister := registerProtectedSource(resolvedPath)
	defer unregister()

	q := liveROQuery(guard)
	q.Add("_pragma", "query_only(1)")
	q.Add("_pragma", "locking_mode(EXCLUSIVE)")
	q.Add("_pragma", "busy_timeout(0)")
	db, err := sql.Open("sqlite", sqliteuri.File(resolvedPath, q))
	if err != nil {
		return fmt.Errorf("probe target DB lock state: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	var dummy int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master LIMIT 1`).Scan(&dummy)
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if IsSQLiteBusyOrLocked(err) {
		return fmt.Errorf("target database %q is locked by an active writer: %w", absPath, err)
	}
	if IsSQLiteIOErrLock(err) || guard.WasSidecarBlocked() {
		return nil
	}
	return fmt.Errorf("probe target DB %q: %w", absPath, err)
}

// IsSQLiteWALHeader inspects the 20-byte SQLite database header to determine
// whether the database is configured for WAL mode (format version 2).
func IsSQLiteWALHeader(absPath string) (bool, error) {
	f, err := openSourceFile(absPath, false)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	return readSQLiteWALHeader(f)
}

func readSQLiteWALHeader(f io.ReaderAt) (bool, error) {
	var hdr [20]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, err
	}
	if string(hdr[:16]) != "SQLite format 3\x00" {
		return false, nil
	}
	return hdr[18] == 2 || hdr[19] == 2, nil
}

// CopyReaderToFileContext copies src to a new dstPath in bounded chunks while checking
// ctx between reads so cancellation aborts promptly and releases any held lock.
// Partial output is removed on error; Close errors are preserved on success.
func CopyReaderToFileContext(ctx context.Context, src io.Reader, dstPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}

	cleanupOnErr := func(copyErr error) error {
		_ = dst.Close()
		_ = os.Remove(dstPath)
		return copyErr
	}

	buf := make([]byte, copyChunkSize)
	for {
		if err := ctx.Err(); err != nil {
			return cleanupOnErr(err)
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			if err := ctx.Err(); err != nil {
				return cleanupOnErr(err)
			}
			written := 0
			for written < n {
				w, writeErr := dst.Write(buf[written:n])
				written += w
				if writeErr != nil {
					return cleanupOnErr(writeErr)
				}
				if w == 0 {
					return cleanupOnErr(io.ErrShortWrite)
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return cleanupOnErr(readErr)
		}
	}

	if err := dst.Close(); err != nil {
		_ = os.Remove(dstPath)
		return err
	}
	return nil
}

func requireFreshDestination(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		candidate := path + suffix
		if _, err := os.Lstat(candidate); err == nil {
			return fmt.Errorf("snapshot destination %q: %w", candidate, os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect snapshot destination %q: %w", candidate, err)
		}
	}
	return nil
}

// A zero-length SHM is an uninitialized index. Offline staging verifies it
// stays empty under the same SQLite lock used to copy the database and WAL.
func offlineSHMInfo(path string) (os.FileInfo, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat target DB -shm: %w", err)
	}
	if !fi.Mode().IsRegular() || fi.Size() != 0 {
		return nil, ErrLiveSHMAppeared
	}
	return fi, nil
}

func sameFileSnapshot(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func resolveSQLitePath(srcPath string) (string, error) {
	absSrc, err := filepath.Abs(srcPath)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absSrc); err == nil {
		absSrc = resolved
	}
	return absSrc, nil
}

// StageOfflineWALFiles locks absSrc and copies it (plus any nonempty sibling
// -wal file) directly to dstDBPath (and dstDBPath+"-wal") while validating under
// the lock that no live -shm appeared and neither source file changed.
//
// If lock acquisition hits contention because a live WAL writer opened the DB
// and initialized -shm concurrently, ErrLiveSHMAppeared is returned so callers can
// fall back to the live read-only path. Any partial destination files are
// removed before returning an error.
func StageOfflineWALFiles(ctx context.Context, absSrc, dstDBPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := requireFreshDestination(dstDBPath); err != nil {
		return err
	}

	hooksMu.Lock()
	hook := beforeStageLockFn
	lockFn := openAndLockSourceFn
	hooksMu.Unlock()
	if hook != nil {
		hook(absSrc)
	}

	shmPath := absSrc + "-shm"
	beforeDB, err := os.Stat(absSrc)
	if err != nil {
		return fmt.Errorf("stat target DB: %w", err)
	}
	dbFile, err := lockFn(absSrc)
	if err != nil {
		if errors.Is(err, ErrLockContended) {
			if _, shmErr := offlineSHMInfo(shmPath); errors.Is(shmErr, ErrLiveSHMAppeared) {
				return ErrLiveSHMAppeared
			}
		}
		return fmt.Errorf("lock target DB for offline WAL snapshot: %w", err)
	}
	defer func() { _ = dbFile.Close() }()

	beforeSHM, err := offlineSHMInfo(shmPath)
	if err != nil {
		return err
	}

	isWAL, err := readSQLiteWALHeader(dbFile)
	if err != nil {
		return fmt.Errorf("read locked target DB header: %w", err)
	}
	if !isWAL {
		return errors.New("target DB is no longer in WAL mode; retry the snapshot")
	}

	walPath := absSrc + "-wal"
	var walFile *sourceFile
	beforeWAL, walErr := os.Stat(walPath)
	if walErr == nil {
		walFile, err = openSourceFile(walPath, false)
		if err != nil {
			return fmt.Errorf("open target DB -wal: %w", err)
		}
		defer func() { _ = walFile.Close() }()
	} else if !errors.Is(walErr, os.ErrNotExist) {
		return fmt.Errorf("stat target DB -wal: %w", walErr)
	}

	// Stage directly at dstDBPath (and dstDBPath+"-wal") to avoid duplicating
	// the entire database into a second temporary file via VACUUM INTO.
	if err := CopyReaderToFileContext(ctx, io.NewSectionReader(dbFile, 0, beforeDB.Size()), dstDBPath); err != nil {
		return fmt.Errorf("stage target DB: %w", err)
	}
	stagedOK := false
	defer func() {
		if !stagedOK {
			_ = os.Remove(dstDBPath)
		}
	}()
	if walFile != nil && beforeWAL.Size() > 0 {
		dstWAL := dstDBPath + "-wal"
		if err := CopyReaderToFileContext(ctx, io.NewSectionReader(walFile, 0, beforeWAL.Size()), dstWAL); err != nil {
			return fmt.Errorf("stage target DB -wal: %w", err)
		}
		defer func() {
			if !stagedOK {
				_ = os.Remove(dstWAL)
			}
		}()
	}

	afterSHM, err := offlineSHMInfo(shmPath)
	if err != nil {
		return err
	}
	if (beforeSHM == nil) != (afterSHM == nil) || (beforeSHM != nil && !sameFileSnapshot(beforeSHM, afterSHM)) {
		return ErrLiveSHMAppeared
	}
	afterDB, err := os.Stat(absSrc)
	if err != nil || !sameFileSnapshot(beforeDB, afterDB) || dbFile.moved() {
		return fmt.Errorf("target DB changed during offline snapshot")
	}
	if walFile == nil {
		if _, werr := os.Stat(walPath); !errors.Is(werr, os.ErrNotExist) {
			return fmt.Errorf("target DB -wal appeared during offline snapshot")
		}
	} else {
		afterWAL, werr := os.Stat(walPath)
		if werr != nil || !sameFileSnapshot(beforeWAL, afterWAL) || walFile.moved() {
			return fmt.Errorf("target DB -wal changed during offline snapshot")
		}
	}

	stagedOK = true
	return nil
}

// OpenLiveReadOnly opens absSrc read-only through the no-sidecar-create VFS so
// it can read a live WAL or rollback-journal database without ever creating
// -wal/-shm/-journal files if the last writer closes concurrently.
// Callers must invoke the returned cleanup function after closing the *sql.DB.
func OpenLiveReadOnly(absSrc string) (*sql.DB, *LiveROGuard, func(), error) {
	if err := ensureLiveROVFS(); err != nil {
		return nil, nil, nil, err
	}
	resolvedSrc, err := resolveSQLitePath(absSrc)
	if err != nil {
		return nil, nil, nil, err
	}
	guard, unregister := registerProtectedSource(resolvedSrc)

	q := liveROQuery(guard)
	q.Add("_pragma", "query_only(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	db, err := sql.Open("sqlite", sqliteuri.File(resolvedSrc, q))
	if err != nil {
		unregister()
		return nil, nil, nil, err
	}
	db.SetMaxOpenConns(1)
	return db, guard, unregister, nil
}

func vacuumLiveReadOnlyNoCreate(ctx context.Context, absSrc, dstPath string) (err error, sidecarDisappeared bool) {
	if err := requireFreshDestination(dstPath); err != nil {
		return err, false
	}
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err, false
	}
	defer func() {
		if err != nil {
			_ = os.Remove(dstPath)
		}
	}()
	if err := dst.Close(); err != nil {
		return err, false
	}
	if err := ensureLiveROVFS(); err != nil {
		return err, false
	}

	hooksMu.Lock()
	hook := beforeLiveOpenFn
	hooksMu.Unlock()
	if hook != nil {
		hook(absSrc)
	}

	guard, unregister := registerProtectedSource(absSrc)
	defer unregister()

	q := liveROQuery(guard)
	q.Add("_pragma", "busy_timeout(5000)")
	srcDB, err := sql.Open("sqlite", sqliteuri.File(absSrc, q))
	if err != nil {
		return err, false
	}
	defer func() { _ = srcDB.Close() }()
	srcDB.SetMaxOpenConns(1)

	if _, err := srcDB.ExecContext(ctx, `VACUUM INTO ?`, dstPath); err != nil {
		if guard.WasSidecarBlocked() {
			return err, true
		}
		if _, shmErr := offlineSHMInfo(absSrc + "-shm"); shmErr == nil {
			if isWAL, hdrErr := IsSQLiteWALHeader(absSrc); hdrErr == nil && isWAL {
				return err, true
			}
		}
		return err, false
	}
	return nil, false
}

// HasLiveSHMOrProbe chooses the live read path when an initialized SHM is visible.
// If it appears during a busy probe, a live WAL writer may now be readable.
func HasLiveSHMOrProbe(ctx context.Context, absSrc string) (bool, error) {
	shmPath := absSrc + "-shm"
	if fi, err := offlineSHMInfo(shmPath); err != nil {
		if errors.Is(err, ErrLiveSHMAppeared) {
			return true, nil
		}
		return false, err
	} else if fi != nil {
		return false, nil // The offline path still requires the exclusive SQLite lock.
	}

	hooksMu.Lock()
	hook := beforeLockProbeFn
	hooksMu.Unlock()
	if hook != nil {
		hook(absSrc)
	}
	if err := ProbeNotExclusivelyLocked(ctx, absSrc); err != nil {
		if IsSQLiteBusyOrLocked(err) {
			if _, statErr := offlineSHMInfo(shmPath); errors.Is(statErr, ErrLiveSHMAppeared) {
				return true, nil
			}
		}
		return false, err
	}
	return false, nil
}

// SnapshotConsistent captures a consistent private copy of srcPath at dstPath
// (and dstPath+"-wal" when staging an offline nonempty WAL) without mutating
// srcPath or creating sidecars in its directory.
//
// For offline WAL databases with absent or empty -shm, it acquires a source file lock
// and stages directly to dstPath (letting callers recover any copied WAL when
// opening the private copy). For live WAL databases (with -shm) or rollback-journal
// databases, it runs VACUUM INTO via a read-only VFS that refuses source sidecar
// creation, retrying via locked offline staging if the last writer closed mid-open.
func SnapshotConsistent(ctx context.Context, srcPath, dstPath string) error {
	absSrc, err := resolveSQLitePath(srcPath)
	if err != nil {
		return err
	}

	dstPath, err = filepath.Abs(dstPath)
	if err != nil {
		return err
	}

	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		hasSHM, err := HasLiveSHMOrProbe(ctx, absSrc)
		if err != nil {
			return err
		}
		if !hasSHM {
			isWAL, hdrErr := IsSQLiteWALHeader(absSrc)
			if hdrErr != nil {
				return hdrErr
			}
			if isWAL {
				stageErr := StageOfflineWALFiles(ctx, absSrc, dstPath)
				if stageErr == nil {
					return nil
				}
				if !errors.Is(stageErr, ErrLiveSHMAppeared) {
					return stageErr
				}
				// A live WAL writer created -shm concurrently; fall through to live snapshot.
			}
		}

		liveErr, sidecarDisappeared := vacuumLiveReadOnlyNoCreate(ctx, absSrc, dstPath)
		if liveErr == nil {
			return nil
		}
		lastErr = liveErr
		if sidecarDisappeared && attempt+1 < maxAttempts {
			continue
		}
		return liveErr
	}
	return lastErr
}
