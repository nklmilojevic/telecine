package sqlitesnap

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// sourceFile uses SQLite's own VFS handle and inode lock bookkeeping. No SQL
// runs on this connection, so inspection and staging cannot create sidecars.
type sourceFile struct {
	tls         *libc.TLS
	db          uintptr
	ptr         uintptr
	needsUnlock bool
}

type sourceFileError int32

func (e sourceFileError) Code() int { return int(e) }

func (e sourceFileError) Error() string {
	return fmt.Sprintf("SQLite source file: %s (%d)", libc.GoString(sqlite3.Xsqlite3_errstr(nil, int32(e))), e)
}

func openSourceFile(path string, writable bool) (*sourceFile, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	tls := libc.NewTLS()
	name, err := libc.CString(path)
	if err != nil {
		tls.Close()
		return nil, err
	}
	out := sqlite3.Xsqlite3_malloc64(tls, uint64(unsafe.Sizeof(uintptr(0))))
	if out == 0 {
		libc.Xfree(tls, name)
		tls.Close()
		return nil, sourceFileError(sqlite3.SQLITE_NOMEM)
	}
	*(*uintptr)(cPtr(out)) = 0
	flags := int32(sqlite3.SQLITE_OPEN_READONLY)
	if writable {
		flags = sqlite3.SQLITE_OPEN_READWRITE
	}
	rc := sqlite3.Xsqlite3_open_v2(tls, name, out, flags, 0)
	libc.Xfree(tls, name)
	f := &sourceFile{tls: tls, db: *(*uintptr)(cPtr(out))}
	if rc == sqlite3.SQLITE_OK {
		rc = sqlite3.Xsqlite3_file_control(tls, f.db, 0, sqlite3.SQLITE_FCNTL_FILE_POINTER, out)
		if rc == sqlite3.SQLITE_OK {
			f.ptr = *(*uintptr)(cPtr(out))
		}
	}
	sqlite3.Xsqlite3_free(tls, out)
	if rc != sqlite3.SQLITE_OK {
		_ = f.Close()
		return nil, sourceFileError(rc)
	}
	if f.ptr == 0 || (*sqlite3.Tsqlite3_file)(cPtr(f.ptr)).FpMethods == 0 {
		_ = f.Close()
		return nil, sourceFileError(sqlite3.SQLITE_CANTOPEN)
	}
	return f, nil
}

func (f *sourceFile) methods() *sqlite3.Tsqlite3_io_methods {
	return (*sqlite3.Tsqlite3_io_methods)(cPtr((*sqlite3.Tsqlite3_file)(cPtr(f.ptr)).FpMethods))
}

func (f *sourceFile) Close() error {
	defer f.tls.Close()
	var unlockErr, closeErr error
	if f.needsUnlock {
		methods := f.methods()
		unlock := *(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&methods.FxUnlock))
		if rc := unlock(f.tls, f.ptr, sqlite3.SQLITE_LOCK_NONE); rc != sqlite3.SQLITE_OK {
			unlockErr = sourceFileError(rc)
		}
	}
	if rc := sqlite3.Xsqlite3_close(f.tls, f.db); rc != sqlite3.SQLITE_OK {
		closeErr = sourceFileError(rc)
	}
	return errors.Join(unlockErr, closeErr)
}

func (f *sourceFile) ReadAt(p []byte, offset int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	tmp := f.tls.Alloc(len(p))
	defer f.tls.Free(len(p))
	methods := f.methods()
	read := *(*func(*libc.TLS, uintptr, uintptr, int32, int64) int32)(unsafe.Pointer(&methods.FxRead))
	switch rc := read(f.tls, f.ptr, tmp, int32(len(p)), offset); rc {
	case sqlite3.SQLITE_OK:
		return copy(p, unsafe.Slice((*byte)(cPtr(tmp)), len(p))), nil
	case sqlite3.SQLITE_IOERR_SHORT_READ:
		return 0, io.ErrUnexpectedEOF
	default:
		return 0, sourceFileError(rc)
	}
}

func (f *sourceFile) moved() bool {
	const intSize = 4
	out := f.tls.Alloc(intSize)
	defer f.tls.Free(intSize)
	rc := sqlite3.Xsqlite3_file_control(f.tls, f.db, 0, sqlite3.SQLITE_FCNTL_HAS_MOVED, out)
	return rc != sqlite3.SQLITE_NOTFOUND && (rc != sqlite3.SQLITE_OK || *(*int32)(cPtr(out)) != 0)
}

// ReadSourcePrefix inspects a file through a SQLite-managed handle without
// reading its schema. A short file returns io.ErrUnexpectedEOF.
func ReadSourcePrefix(path string, prefix []byte) error {
	f, err := openSourceFile(path, false)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = f.ReadAt(prefix, 0)
	return err
}

// OpenAndLockSource takes SQLite's exclusive lock without changing the source.
// The caller holds it until Close, including for connections in this process.
func OpenAndLockSource(path string) (*sourceFile, error) {
	const recovery = "copy the DB and any WAL to a private writable directory, or use a proper backup"
	f, err := openSourceFile(path, true)
	if err != nil {
		return nil, fmt.Errorf("open source database for exclusive offline staging: %w; %s", err, recovery)
	}
	if sqlite3.Xsqlite3_db_readonly(f.tls, f.db, 0) != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("source database is read-only and cannot be locked for offline WAL staging; %s", recovery)
	}
	methods := f.methods()
	lock := *(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&methods.FxLock))
	f.needsUnlock = true
	rc := lock(f.tls, f.ptr, sqlite3.SQLITE_LOCK_SHARED)
	if rc == sqlite3.SQLITE_OK {
		rc = lock(f.tls, f.ptr, sqlite3.SQLITE_LOCK_EXCLUSIVE)
	}
	if rc != sqlite3.SQLITE_OK {
		_ = f.Close()
		err := sourceFileError(rc)
		if IsSQLiteBusyOrLocked(err) {
			return nil, fmt.Errorf("source database %q: %w: %w", path, ErrLockContended, err)
		}
		return nil, fmt.Errorf("lock source database %q for offline WAL staging: %w; %s", path, err, recovery)
	}
	return f, nil
}
