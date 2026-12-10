package sqlitesnap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	liveROVFSName    = "telecine_live_ro"
	liveROGuardParam = "telecine_live_ro_guard"
)

// wrapperFileHeader sits at the start of every wrapped sqlite3_file allocated
// by liveROVFS. Its size is pointer-aligned so the underlying OS sqlite3_file
// begins immediately after it at offset wrapperHeaderSize.
type wrapperFileHeader struct {
	base        sqlite3.Tsqlite3_file
	origMethods uintptr
	fileHandle  uintptr
	pad         uintptr
}

const wrapperHeaderSize = unsafe.Sizeof(wrapperFileHeader{})

// LiveROGuard tracks whether the live-ro VFS blocked a sidecar creation or
// missing-sidecar open attempt for a protected SQLite source database.
type LiveROGuard struct {
	id             int64
	key            string
	sidecarBlocked atomic.Bool
}

func (g *LiveROGuard) markSidecarBlocked() {
	if g != nil {
		g.sidecarBlocked.Store(true)
	}
}

// WasSidecarBlocked reports whether the VFS refused a sidecar create/open
// while this guard was active.
func (g *LiveROGuard) WasSidecarBlocked() bool {
	return g != nil && g.sidecarBlocked.Load()
}

type liveFileState struct {
	shmPath string
	guard   *LiveROGuard
}

var (
	liveROOnce        sync.Once
	liveROInitErr     error
	liveROBaseVFS     uintptr
	liveROMethodsV1   uintptr
	liveROMethodsV2   uintptr
	liveROMethodsV3   uintptr
	liveROGuardParamC uintptr
	protectedMu       sync.Mutex
	protectedSources  = map[string]int{}
	protectedGuards   = map[int64]*LiveROGuard{}
	nextLiveROGuardID int64
	liveFilesMu       sync.Mutex
	liveFiles         = map[uintptr]*liveFileState{}
	nextLiveFileID    uintptr
)

// cPtr converts a C-heap pointer allocated by SQLite into an unsafe.Pointer.
// Only C-allocated memory addresses (never Go heap pointers) are passed here.
func cPtr(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

func normalizeProtectedKey(path string) string {
	clean := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func registerProtectedSource(absSrc string) (*LiveROGuard, func()) {
	key := normalizeProtectedKey(absSrc)
	protectedMu.Lock()
	nextLiveROGuardID++
	guard := &LiveROGuard{id: nextLiveROGuardID, key: key}
	protectedGuards[guard.id] = guard
	protectedSources[key]++
	protectedMu.Unlock()

	var once sync.Once
	return guard, func() {
		once.Do(func() {
			protectedMu.Lock()
			defer protectedMu.Unlock()
			delete(protectedGuards, guard.id)
			protectedSources[key]--
			if protectedSources[key] == 0 {
				delete(protectedSources, key)
			}
		})
	}
}

func guardForOpen(tls *libc.TLS, zName uintptr, flags int32, key string) *LiveROGuard {
	// SQLite URI parameters are available on pager filenames, including WAL and main journal.
	if flags&(sqlite3.SQLITE_OPEN_MAIN_DB|sqlite3.SQLITE_OPEN_MAIN_JOURNAL|sqlite3.SQLITE_OPEN_WAL) == 0 {
		return nil
	}
	id := sqlite3.Xsqlite3_uri_int64(tls, zName, liveROGuardParamC, 0)
	protectedMu.Lock()
	defer protectedMu.Unlock()
	if guard := protectedGuards[id]; guard != nil && guard.key == key {
		return guard
	}
	return nil
}

type protectedMatchKind int

const (
	protectedNone protectedMatchKind = iota
	protectedMainDB
	protectedSidecar
)

func lookupProtectedSource(name string) (key string, kind protectedMatchKind) {
	if name == "" {
		return "", protectedNone
	}
	norm := normalizeProtectedKey(name)

	protectedMu.Lock()
	defer protectedMu.Unlock()

	if protectedSources[norm] > 0 {
		return norm, protectedMainDB
	}
	for _, suffix := range []string{"-wal", "-journal", "-shm"} {
		if base, ok := strings.CutSuffix(norm, suffix); ok && protectedSources[base] > 0 {
			return base, protectedSidecar
		}
	}
	return "", protectedNone
}

func addLiveFile(st *liveFileState) uintptr {
	liveFilesMu.Lock()
	defer liveFilesMu.Unlock()
	nextLiveFileID++
	id := nextLiveFileID
	liveFiles[id] = st
	return id
}

func getLiveFile(id uintptr) *liveFileState {
	liveFilesMu.Lock()
	defer liveFilesMu.Unlock()
	return liveFiles[id]
}

func removeLiveFile(id uintptr) {
	liveFilesMu.Lock()
	defer liveFilesMu.Unlock()
	delete(liveFiles, id)
}

func ensureLiveROVFS() error {
	liveROOnce.Do(func() {
		tls := libc.NewTLS()
		defer tls.Close()

		if rc := sqlite3.Xsqlite3_initialize(tls); rc != sqlite3.SQLITE_OK {
			liveROInitErr = fmt.Errorf("initialize sqlite for live-ro VFS: code %d", rc)
			return
		}
		basePtr := sqlite3.Xsqlite3_vfs_find(tls, 0)
		if basePtr == 0 {
			liveROInitErr = fmt.Errorf("locate default sqlite VFS: not found")
			return
		}
		liveROBaseVFS = basePtr
		base := (*sqlite3.Tsqlite3_vfs)(cPtr(basePtr))

		liveROMethodsV1 = allocWrapperIOMethods(tls, 1)
		liveROMethodsV2 = allocWrapperIOMethods(tls, 2)
		liveROMethodsV3 = allocWrapperIOMethods(tls, 3)
		if liveROMethodsV1 == 0 || liveROMethodsV2 == 0 || liveROMethodsV3 == 0 {
			liveROInitErr = fmt.Errorf("allocate live-ro VFS io_methods: out of memory")
			return
		}

		cName, err := libc.CString(liveROVFSName)
		if err != nil {
			liveROInitErr = fmt.Errorf("allocate live-ro VFS name: %w", err)
			return
		}

		liveROGuardParamC, err = libc.CString(liveROGuardParam)
		if err != nil {
			libc.Xfree(tls, cName)
			liveROInitErr = fmt.Errorf("allocate live-ro VFS guard parameter name: %w", err)
			return
		}
		vfsPtr := sqlite3.Xsqlite3_malloc64(tls, uint64(unsafe.Sizeof(sqlite3.Tsqlite3_vfs{})))
		if vfsPtr == 0 {
			libc.Xfree(tls, liveROGuardParamC)
			libc.Xfree(tls, cName)
			liveROInitErr = fmt.Errorf("allocate live-ro VFS struct: out of memory")
			return
		}

		wrapped := (*sqlite3.Tsqlite3_vfs)(cPtr(vfsPtr))
		*wrapped = *base
		wrapped.FszOsFile = base.FszOsFile + int32(wrapperHeaderSize)
		wrapped.FpNext = 0
		wrapped.FzName = cName
		wrapped.FpAppData = 0
		*(*func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32)(unsafe.Pointer(&wrapped.FxOpen)) = liveROOpen
		*(*func(*libc.TLS, uintptr, uintptr, int32) int32)(unsafe.Pointer(&wrapped.FxDelete)) = liveRODelete
		*(*func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32)(unsafe.Pointer(&wrapped.FxAccess)) = liveROAccess
		*(*func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32)(unsafe.Pointer(&wrapped.FxFullPathname)) = liveROFullPathname

		if rc := sqlite3.Xsqlite3_vfs_register(tls, vfsPtr, 0); rc != sqlite3.SQLITE_OK {
			libc.Xfree(tls, liveROGuardParamC)
			liveROInitErr = fmt.Errorf("register live-ro VFS: code %d", rc)
			return
		}
	})
	return liveROInitErr
}

func allocWrapperIOMethods(tls *libc.TLS, version int32) uintptr {
	ptr := sqlite3.Xsqlite3_malloc64(tls, uint64(unsafe.Sizeof(sqlite3.Tsqlite3_io_methods{})))
	if ptr == 0 {
		return 0
	}
	m := (*sqlite3.Tsqlite3_io_methods)(cPtr(ptr))
	*m = sqlite3.Tsqlite3_io_methods{FiVersion: version}
	*(*func(*libc.TLS, uintptr) int32)(unsafe.Pointer(&m.FxClose)) = liveROClose
	*(*func(*libc.TLS, uintptr, uintptr, int32, int64) int32)(unsafe.Pointer(&m.FxRead)) = liveRORead
	*(*func(*libc.TLS, uintptr, uintptr, int32, int64) int32)(unsafe.Pointer(&m.FxWrite)) = liveROWrite
	*(*func(*libc.TLS, uintptr, int64) int32)(unsafe.Pointer(&m.FxTruncate)) = liveROTruncate
	*(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&m.FxSync)) = liveROSync
	*(*func(*libc.TLS, uintptr, uintptr) int32)(unsafe.Pointer(&m.FxFileSize)) = liveROFileSize
	*(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&m.FxLock)) = liveROLock
	*(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&m.FxUnlock)) = liveROUnlock
	*(*func(*libc.TLS, uintptr, uintptr) int32)(unsafe.Pointer(&m.FxCheckReservedLock)) = liveROCheckReservedLock
	*(*func(*libc.TLS, uintptr, int32, uintptr) int32)(unsafe.Pointer(&m.FxFileControl)) = liveROFileControl
	*(*func(*libc.TLS, uintptr) int32)(unsafe.Pointer(&m.FxSectorSize)) = liveROSectorSize
	*(*func(*libc.TLS, uintptr) int32)(unsafe.Pointer(&m.FxDeviceCharacteristics)) = liveRODeviceCharacteristics
	if version >= 2 {
		*(*func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32)(unsafe.Pointer(&m.FxShmMap)) = liveROShmMap
		*(*func(*libc.TLS, uintptr, int32, int32, int32) int32)(unsafe.Pointer(&m.FxShmLock)) = liveROShmLock
		*(*func(*libc.TLS, uintptr))(unsafe.Pointer(&m.FxShmBarrier)) = liveROShmBarrier
		*(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&m.FxShmUnmap)) = liveROShmUnmap
	}
	if version >= 3 {
		*(*func(*libc.TLS, uintptr, int64, int32, uintptr) int32)(unsafe.Pointer(&m.FxFetch)) = liveROFetch
		*(*func(*libc.TLS, uintptr, int64, uintptr) int32)(unsafe.Pointer(&m.FxUnfetch)) = liveROUnfetch
	}
	return ptr
}

func liveROOpen(tls *libc.TLS, _ uintptr, zName uintptr, pFile uintptr, flags int32, pOutFlags uintptr) int32 {
	base := (*sqlite3.Tsqlite3_vfs)(cPtr(liveROBaseVFS))
	openFn := *(*func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32)(unsafe.Pointer(&base.FxOpen))

	var name string
	if zName != 0 {
		name = libc.GoString(zName)
	}
	key, kind := lookupProtectedSource(name)

	switch kind {
	case protectedNone:
		// Unprotected file (e.g. VACUUM INTO destination or temp file): pass through directly.
		return openFn(tls, liveROBaseVFS, zName, pFile, flags, pOutFlags)

	case protectedSidecar:
		// Never create or open source sidecars (-wal/-journal/-shm) for writing.
		roFlags := (flags &^ (sqlite3.SQLITE_OPEN_CREATE |
			sqlite3.SQLITE_OPEN_READWRITE |
			sqlite3.SQLITE_OPEN_EXCLUSIVE |
			sqlite3.SQLITE_OPEN_DELETEONCLOSE)) | sqlite3.SQLITE_OPEN_READONLY
		rc := openFn(tls, liveROBaseVFS, zName, pFile, roFlags, pOutFlags)
		if rc != sqlite3.SQLITE_OK {
			(*sqlite3.Tsqlite3_file)(cPtr(pFile)).FpMethods = 0
			if _, err := os.Stat(name); errors.Is(err, os.ErrNotExist) {
				guardForOpen(tls, zName, flags, key).markSidecarBlocked()
			}
		}
		return rc

	case protectedMainDB:
		roFlags := (flags &^ (sqlite3.SQLITE_OPEN_CREATE |
			sqlite3.SQLITE_OPEN_READWRITE |
			sqlite3.SQLITE_OPEN_EXCLUSIVE |
			sqlite3.SQLITE_OPEN_DELETEONCLOSE)) | sqlite3.SQLITE_OPEN_READONLY
		hdr := (*wrapperFileHeader)(cPtr(pFile))
		*hdr = wrapperFileHeader{}

		innerFile := pFile + wrapperHeaderSize
		rc := openFn(tls, liveROBaseVFS, zName, innerFile, roFlags, pOutFlags)
		if rc != sqlite3.SQLITE_OK {
			hdr.base.FpMethods = 0
			return rc
		}
		origMethods := (*sqlite3.Tsqlite3_file)(cPtr(innerFile)).FpMethods
		if origMethods == 0 {
			hdr.base.FpMethods = 0
			return sqlite3.SQLITE_CANTOPEN
		}
		origVer := (*sqlite3.Tsqlite3_io_methods)(cPtr(origMethods)).FiVersion
		methodsPtr := liveROMethodsV1
		switch {
		case origVer >= 3:
			methodsPtr = liveROMethodsV3
		case origVer == 2:
			methodsPtr = liveROMethodsV2
		}

		hdr.origMethods = origMethods
		hdr.fileHandle = addLiveFile(&liveFileState{
			shmPath: name + "-shm",
			guard:   guardForOpen(tls, zName, flags, key),
		})
		hdr.base.FpMethods = methodsPtr
		return sqlite3.SQLITE_OK
	}

	return openFn(tls, liveROBaseVFS, zName, pFile, flags, pOutFlags)
}

func liveRODelete(tls *libc.TLS, _ uintptr, zName uintptr, syncDir int32) int32 {
	if zName != 0 {
		if _, kind := lookupProtectedSource(libc.GoString(zName)); kind != protectedNone {
			return sqlite3.SQLITE_READONLY
		}
	}
	base := (*sqlite3.Tsqlite3_vfs)(cPtr(liveROBaseVFS))
	fn := *(*func(*libc.TLS, uintptr, uintptr, int32) int32)(unsafe.Pointer(&base.FxDelete))
	return fn(tls, liveROBaseVFS, zName, syncDir)
}

func liveROAccess(tls *libc.TLS, _ uintptr, zName uintptr, flags int32, pResOut uintptr) int32 {
	base := (*sqlite3.Tsqlite3_vfs)(cPtr(liveROBaseVFS))
	fn := *(*func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32)(unsafe.Pointer(&base.FxAccess))
	return fn(tls, liveROBaseVFS, zName, flags, pResOut)
}

func liveROFullPathname(tls *libc.TLS, _ uintptr, zName uintptr, nOut int32, zOut uintptr) int32 {
	base := (*sqlite3.Tsqlite3_vfs)(cPtr(liveROBaseVFS))
	fn := *(*func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32)(unsafe.Pointer(&base.FxFullPathname))
	return fn(tls, liveROBaseVFS, zName, nOut, zOut)
}

func liveROClose(tls *libc.TLS, pFile uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr) int32)(unsafe.Pointer(&orig.FxClose))
	rc := fn(tls, pFile+wrapperHeaderSize)
	removeLiveFile(hdr.fileHandle)
	hdr.fileHandle = 0
	hdr.origMethods = 0
	return rc
}

func liveRORead(tls *libc.TLS, pFile uintptr, zBuf uintptr, iAmt int32, iOfst int64) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr, uintptr, int32, int64) int32)(unsafe.Pointer(&orig.FxRead))
	return fn(tls, pFile+wrapperHeaderSize, zBuf, iAmt, iOfst)
}

func liveROWrite(_ *libc.TLS, _ uintptr, _ uintptr, _ int32, _ int64) int32 {
	return sqlite3.SQLITE_READONLY
}

func liveROTruncate(_ *libc.TLS, _ uintptr, _ int64) int32 {
	return sqlite3.SQLITE_READONLY
}

func liveROSync(_ *libc.TLS, _ uintptr, _ int32) int32 {
	return sqlite3.SQLITE_OK
}

func liveROFileSize(tls *libc.TLS, pFile uintptr, pSize uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr, uintptr) int32)(unsafe.Pointer(&orig.FxFileSize))
	return fn(tls, pFile+wrapperHeaderSize, pSize)
}

func liveROLock(tls *libc.TLS, pFile uintptr, eLock int32) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&orig.FxLock))
	return fn(tls, pFile+wrapperHeaderSize, eLock)
}

func liveROUnlock(tls *libc.TLS, pFile uintptr, eLock int32) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&orig.FxUnlock))
	return fn(tls, pFile+wrapperHeaderSize, eLock)
}

func liveROCheckReservedLock(tls *libc.TLS, pFile uintptr, pResOut uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr, uintptr) int32)(unsafe.Pointer(&orig.FxCheckReservedLock))
	return fn(tls, pFile+wrapperHeaderSize, pResOut)
}

func liveROFileControl(tls *libc.TLS, pFile uintptr, op int32, pArg uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr, int32, uintptr) int32)(unsafe.Pointer(&orig.FxFileControl))
	return fn(tls, pFile+wrapperHeaderSize, op, pArg)
}

func liveROSectorSize(tls *libc.TLS, pFile uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	if orig.FxSectorSize == 0 {
		return 4096
	}
	fn := *(*func(*libc.TLS, uintptr) int32)(unsafe.Pointer(&orig.FxSectorSize))
	return fn(tls, pFile+wrapperHeaderSize)
}

func liveRODeviceCharacteristics(tls *libc.TLS, pFile uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	if orig.FxDeviceCharacteristics == 0 {
		return 0
	}
	fn := *(*func(*libc.TLS, uintptr) int32)(unsafe.Pointer(&orig.FxDeviceCharacteristics))
	return fn(tls, pFile+wrapperHeaderSize)
}

func liveROShmMap(tls *libc.TLS, pFile uintptr, iRegion int32, szRegion int32, isWrite int32, pp uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	st := getLiveFile(hdr.fileHandle)
	if isWrite != 0 {
		if st != nil {
			st.guard.markSidecarBlocked()
		}
		return sqlite3.SQLITE_READONLY
	}
	if st == nil {
		return sqlite3.SQLITE_CANTOPEN
	}

	var err error
	if runtime.GOOS == "windows" {
		// Keep the existing sidecar open against deletion while SQLite maps it.
		var shmFile *os.File
		shmFile, err = os.Open(st.shmPath)
		if err == nil {
			defer func() { _ = shmFile.Close() }()
		}
	} else {
		// Closing a second descriptor would drop SQLite's process-scoped POSIX
		// locks on this inode. SQLite opens it without O_CREAT via readonly_shm=1.
		_, err = os.Stat(st.shmPath)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			st.guard.markSidecarBlocked()
		}
		return sqlite3.SQLITE_CANTOPEN
	}

	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	if orig.FxShmMap == 0 {
		return sqlite3.SQLITE_CANTOPEN
	}
	fn := *(*func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32)(unsafe.Pointer(&orig.FxShmMap))
	rc := fn(tls, pFile+wrapperHeaderSize, iRegion, szRegion, 0, pp)
	if rc == sqlite3.SQLITE_OK {
		// SQLite may reuse a same-process writer's writable mapping.
		return sqlite3.SQLITE_READONLY
	}
	return rc
}

func liveROShmLock(tls *libc.TLS, pFile uintptr, ofst int32, n int32, flags int32) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr, int32, int32, int32) int32)(unsafe.Pointer(&orig.FxShmLock))
	return fn(tls, pFile+wrapperHeaderSize, ofst, n, flags)
}

func liveROShmBarrier(tls *libc.TLS, pFile uintptr) {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr))(unsafe.Pointer(&orig.FxShmBarrier))
	fn(tls, pFile+wrapperHeaderSize)
}

func liveROShmUnmap(tls *libc.TLS, pFile uintptr, _ int32) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	fn := *(*func(*libc.TLS, uintptr, int32) int32)(unsafe.Pointer(&orig.FxShmUnmap))
	// Always pass deleteFlag=0 so a read-only preview never unlinks the source's -shm.
	return fn(tls, pFile+wrapperHeaderSize, 0)
}

func liveROFetch(tls *libc.TLS, pFile uintptr, iOff int64, nAmt int32, pp uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	if orig.FxFetch == 0 {
		*(*uintptr)(cPtr(pp)) = 0
		return sqlite3.SQLITE_OK
	}
	fn := *(*func(*libc.TLS, uintptr, int64, int32, uintptr) int32)(unsafe.Pointer(&orig.FxFetch))
	return fn(tls, pFile+wrapperHeaderSize, iOff, nAmt, pp)
}

func liveROUnfetch(tls *libc.TLS, pFile uintptr, iOff int64, p uintptr) int32 {
	hdr := (*wrapperFileHeader)(cPtr(pFile))
	orig := (*sqlite3.Tsqlite3_io_methods)(cPtr(hdr.origMethods))
	if orig.FxUnfetch == 0 {
		return sqlite3.SQLITE_OK
	}
	fn := *(*func(*libc.TLS, uintptr, int64, uintptr) int32)(unsafe.Pointer(&orig.FxUnfetch))
	return fn(tls, pFile+wrapperHeaderSize, iOff, p)
}
