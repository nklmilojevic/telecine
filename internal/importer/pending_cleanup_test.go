package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestFileIdentityNonUnixContentHashRejectsEqualSizeEqualMtimeReplacement(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "downloads")
	libDir := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(libDir, "Arrival (2016)")
	for _, d := range []string{srcDir, movieDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srcPath := filepath.Join(srcDir, "movie.mkv")
	destPath := filepath.Join(movieDir, "Arrival (2016).mkv")
	fixedTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

	if err := os.WriteFile(srcPath, []byte("original-payload-1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destPath, []byte("original-payload-1234"), 0o644); err != nil {
		t.Fatal(err)
	}

	id, err := captureFileIdentity(t.Context(), srcPath)
	if err != nil {
		t.Fatalf("captureFileIdentity: %v", err)
	}
	if id.ContentHash == "" {
		t.Fatalf("expected non-empty ContentHash in captured fileIdentity")
	}

	// Simulate a non-Unix/unsupported-SysID platform where SysID is empty and
	// only ContentHash + Size + ModTimeUnixNano are present.
	nonUnixID := id
	nonUnixID.SysID = ""

	info, err := os.Lstat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := nonUnixID.matchesFile(t.Context(), srcPath, info)
	if err != nil || !ok {
		t.Fatalf("expected original file to match non-Unix ContentHash identity, got ok=%v err=%v", ok, err)
	}

	// Replace with a different file of identical size and identical mtime.
	if err := os.WriteFile(srcPath, []byte("REPLACED-payload-9999"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	infoReplaced, err := os.Lstat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if infoReplaced.Size() != info.Size() || infoReplaced.ModTime().UnixNano() != info.ModTime().UnixNano() {
		t.Fatalf("test fixture must have identical size and mtime")
	}

	ok, err = nonUnixID.matchesFile(t.Context(), srcPath, infoReplaced)
	if err != nil {
		t.Fatalf("unexpected error checking replaced file: %v", err)
	}
	if ok {
		t.Fatalf("expected equal-size, equal-mtime replacement with different content to be rejected")
	}

	// Fail closed when neither SysID nor ContentHash is available (size+mtime alone must never authorize deletion).
	weakID := fileIdentity{
		Size:        infoReplaced.Size(),
		ModTimeUnix: infoReplaced.ModTime().UnixNano(),
	}
	ok, err = weakID.matchesFile(t.Context(), srcPath, infoReplaced)
	if err == nil || ok {
		t.Fatalf("expected fail-closed error for size+mtime-only identity, got ok=%v err=%v", ok, err)
	}

	destID, err := captureFileIdentity(t.Context(), destPath)
	if err != nil {
		t.Fatalf("captureFileIdentity(destPath): %v", err)
	}
	imp := &Importer{}
	act := newPendingCleanupAction(pendingCleanupKindSource, "dl-weak", 0, nil, srcPath, destPath, weakID)
	act.KeepIdentity = &destID
	committed := map[string]struct{}{filepath.Clean(destPath): {}}

	retire, _, _, execErr := imp.executePendingCleanupAction(context.Background(), act, movieDir, libDir, []string{srcDir}, committed)
	if execErr == nil || retire {
		t.Fatalf("expected weak-identity pending source deletion to fail closed (retire=false, err!=nil), got retire=%v err=%v", retire, execErr)
	}
	if _, statErr := os.Lstat(srcPath); statErr != nil {
		t.Fatalf("expected source file to survive fail-closed identity check: %v", statErr)
	}
}

func TestMoveFileToRecycleBinVerifiesCrossDeviceCopy(t *testing.T) {
	for _, corruptCopy := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt copy=%t", corruptCopy), func(t *testing.T) {
			tmp := t.TempDir()
			root := filepath.Join(tmp, "library")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			root, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(root, "video.mkv")
			payload := []byte("complete video")
			if err := os.WriteFile(src, payload, 0o644); err != nil {
				t.Fatal(err)
			}
			hooks := TransferHooks{Rename: func(from, to string) error {
				if from == src {
					return syscall.EXDEV
				}
				if corruptCopy {
					if err := os.WriteFile(from, []byte("damaged video!"), 0o644); err != nil {
						return err
					}
				}
				return os.Rename(from, to)
			}}
			recycled, err := moveFileToRecycleBin(context.Background(), src, src, root, filepath.Join(tmp, "recycle"), hooks)
			if corruptCopy {
				if err == nil {
					t.Fatal("recycle accepted a corrupt copy")
				}
				if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("source not preserved: %q, %v", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(recycled); err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("recycle copy = %q, %v", got, err)
			}
			if _, err := os.Lstat(src); !os.IsNotExist(err) {
				t.Fatalf("source still exists after verified recycle copy: %v", err)
			}
		})
	}
}

func TestMoveFileToRecycleBinPreservesCopyOnSourceIdentityMismatch(t *testing.T) {
	rawTmp := t.TempDir()
	tmp, err := filepath.EvalSymlinks(rawTmp)
	if err != nil {
		t.Fatal(err)
	}
	rootDir := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(rootDir, "Arrival (2016)")
	recycleDir := filepath.Join(tmp, "recycle")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srcPath := filepath.Join(movieDir, "Arrival (2016) 720p.mkv")
	origBytes := []byte("original-precious-video-content-v1")
	replacedBytes := []byte("brand-new-replacement-video-content-v2")
	if err := os.WriteFile(srcPath, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	replaced := false
	var copiedDest string
	hooks := TransferHooks{
		Rename: func(oldpath, newpath string) error {
			if filepath.Clean(oldpath) == filepath.Clean(srcPath) {
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
			}
			if strings.HasSuffix(oldpath, TempFileSuffix) && !replaced {
				replaced = true
				if err := os.Rename(oldpath, newpath); err != nil {
					return err
				}
				copiedDest = newpath
				// Simulate concurrent replacement of srcPath right after copy finished.
				if err := os.Remove(srcPath); err != nil {
					return err
				}
				return os.WriteFile(srcPath, replacedBytes, 0o644)
			}
			return os.Rename(oldpath, newpath)
		},
	}

	_, err = moveFileToRecycleBin(context.Background(), srcPath, srcPath, rootDir, recycleDir, hooks)
	if err == nil {
		t.Fatalf("expected error when source identity changed before recycle source removal")
	}
	if !strings.Contains(err.Error(), "source identity changed") {
		t.Fatalf("expected source identity changed error, got: %v", err)
	}

	// The new replacement at srcPath must NOT have been removed.
	gotSrc, rerr := os.ReadFile(srcPath)
	if rerr != nil {
		t.Fatalf("expected replaced srcPath to survive: %v", rerr)
	}
	if !bytes.Equal(gotSrc, replacedBytes) {
		t.Fatalf("srcPath bytes = %q, want %q", gotSrc, replacedBytes)
	}

	// Crucially, the recycle copy MUST be preserved on disk as the only surviving copy of origBytes.
	if copiedDest == "" {
		t.Fatalf("expected recycle copy destination to have been written")
	}
	gotRecycle, cerr := os.ReadFile(copiedDest)
	if cerr != nil {
		t.Fatalf("expected recycle copy %q to be preserved (not deleted): %v", copiedDest, cerr)
	}
	if !bytes.Equal(gotRecycle, origBytes) {
		t.Fatalf("recycle copy bytes = %q, want original %q", gotRecycle, origBytes)
	}
}

func TestFileIdentityCapturesEntireLargeFileAndRejectsLegacySampledJournal(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "downloads")
	libDir := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(libDir, "Arrival (2016)")
	for _, d := range []string{srcDir, movieDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	payload := bytes.Repeat([]byte("ABCD"), 50*1024)
	srcPath := filepath.Join(srcDir, "large.mkv")
	destPath := filepath.Join(movieDir, "Arrival (2016).mkv")
	fixedTime := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)

	if err := os.WriteFile(srcPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destPath, []byte("dest-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	id, err := captureFileIdentity(t.Context(), srcPath)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("full:%x", sha256.Sum256(append(fmt.Appendf(nil, "size:%d\x00", len(payload)), payload...)))
	if id.ContentHash != want {
		t.Fatalf("captured digest %q, want full-file digest %q", id.ContentHash, want)
	}
	legacy := id
	legacy.ContentHash = "sample:" + strings.Repeat("0", 64)

	info, err := os.Lstat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := id.matchesFile(t.Context(), srcPath, info); err != nil || !ok {
		t.Fatalf("expected full identity to verify: matched=%v err=%v", ok, err)
	}
	if ok, err := legacy.matchesFile(t.Context(), srcPath, info); err == nil || ok {
		t.Fatalf("expected legacy sampled identity to fail closed: matched=%v err=%v", ok, err)
	}

	destID, err := captureFileIdentity(t.Context(), destPath)
	if err != nil {
		t.Fatal(err)
	}
	imp := &Importer{}
	act := newPendingCleanupAction(pendingCleanupKindSource, "dl-sampled", 0, nil, srcPath, destPath, legacy)
	act.KeepIdentity = &destID
	committed := map[string]struct{}{filepath.Clean(destPath): {}}
	retire, _, _, execErr := imp.executePendingCleanupAction(context.Background(), act, movieDir, libDir, []string{srcDir}, committed)
	if execErr == nil || retire {
		t.Fatalf("expected sampled-only pending cleanup to fail closed (retire=false, err!=nil), got retire=%v err=%v", retire, execErr)
	}
	if _, serr := os.Lstat(srcPath); serr != nil {
		t.Fatalf("expected srcPath to survive sampled-only rejection: %v", serr)
	}

	if pending, err := isPendingDisposalForPath(t.Context(), []pendingCleanupAction{
		newPendingCleanupAction(pendingCleanupKindReplaced, "dl-sampled", 0, nil, srcPath, destPath, legacy),
	}, srcPath); err == nil || pending {
		t.Fatalf("rescan should report unverifiable pending disposal, got pending=%v err=%v", pending, err)
	}
}

func TestPendingSourceCleanupRequiresMatchingCopyContents(t *testing.T) {
	ctx := t.Context()
	downloads := t.TempDir()
	media, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src, dst := filepath.Join(downloads, "video.mkv"), filepath.Join(media, "video.mkv")
	capture := func(path, contents string) fileIdentity {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
		id, err := captureFileIdentity(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	srcID, dstID := capture(src, "original video"), capture(dst, "wrongful video")
	action := newPendingCleanupAction(pendingCleanupKindSource, "download", 1, nil, src, dst, srcID)
	action.KeepIdentity = &dstID
	imp := &Importer{}
	retired, _, _, err := imp.executePendingCleanupAction(ctx, action, media, media, []string{downloads}, map[string]struct{}{dst: {}})
	if retired || err == nil || !strings.Contains(err.Error(), "differs from the move source") {
		t.Fatalf("expected mismatched copy to keep source cleanup pending, retired=%t, err=%v", retired, err)
	}
	if got, err := os.ReadFile(src); err != nil || string(got) != "original video" {
		t.Fatalf("source was not preserved: %q, %v", got, err)
	}
}

func TestCancellableHashReaderStopsBetweenReads(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := cancellableHashReader{ctx: ctx, r: strings.NewReader("input")}
	var buf [1]byte
	if n, err := reader.Read(buf[:]); err != nil || n != 1 {
		t.Fatalf("initial hash read: n=%d, err=%v", n, err)
	}
	cancel()
	if n, err := reader.Read(buf[:]); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("hash read after cancellation: n=%d, err=%v", n, err)
	}
}

func TestPendingReplacedCleanupRefusesDisposalWhenRetainedCopyMissingOrModified(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(libDir, "Arrival (2016)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}

	oldPath := filepath.Join(movieDir, "Arrival (2016) 720p.mkv")
	keepPath := filepath.Join(movieDir, "Arrival (2016) 1080p.mkv")
	if err := os.WriteFile(oldPath, []byte("old-720p-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepPath, []byte("new-1080p-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldID, err := captureFileIdentity(t.Context(), oldPath)
	if err != nil {
		t.Fatal(err)
	}
	keepID, err := captureFileIdentity(t.Context(), keepPath)
	if err != nil {
		t.Fatal(err)
	}

	imp := &Importer{}
	act := newPendingCleanupAction(pendingCleanupKindReplaced, "dl-rep", 0, nil, oldPath, keepPath, oldID)
	act.KeepIdentity = &keepID
	committed := map[string]struct{}{filepath.Clean(keepPath): {}}

	// Case 1: Retained copy modified after commit -> must refuse to dispose oldPath.
	if err := os.WriteFile(keepPath, []byte("corrupted-replacement"), 0o644); err != nil {
		t.Fatal(err)
	}
	retire, _, _, err := imp.executePendingCleanupAction(context.Background(), act, movieDir, libDir, nil, committed)
	if err == nil || retire {
		t.Fatalf("expected replaced cleanup refused when retained copy modified (retire=false, err!=nil), got retire=%v err=%v", retire, err)
	}
	if _, serr := os.Lstat(oldPath); serr != nil {
		t.Fatalf("expected oldPath preserved when retained copy modified: %v", serr)
	}

	// Case 2: Retained copy missing -> must refuse to dispose oldPath.
	if err := os.Remove(keepPath); err != nil {
		t.Fatal(err)
	}
	retire, _, _, err = imp.executePendingCleanupAction(context.Background(), act, movieDir, libDir, nil, committed)
	if err == nil || retire {
		t.Fatalf("expected replaced cleanup refused when retained copy missing (retire=false, err!=nil), got retire=%v err=%v", retire, err)
	}
	if _, serr := os.Lstat(oldPath); serr != nil {
		t.Fatalf("expected oldPath preserved when retained copy missing: %v", serr)
	}
}

func TestPendingCleanupRetriesOnlyRunForOriginatingClient(t *testing.T) {
	for _, tv := range []bool{false, true} {
		name := "movie"
		if tv {
			name = "episode"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			mediaDir := filepath.Join(tmp, "library", "show")
			downloadDir := filepath.Join(tmp, "downloads")
			for _, dir := range []string{mediaDir, downloadDir} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			root := filepath.Dir(mediaDir)
			imp := New(st, nil, nil, Config{RootFolders: []string{root}, AllowedDownloadDirs: []string{downloadDir}})
			src, dst := filepath.Join(downloadDir, "video.mkv"), filepath.Join(mediaDir, "video.mkv")
			for _, path := range []string{src, dst} {
				if err := os.WriteFile(path, []byte("transferred video"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			srcID, err := captureFileIdentity(t.Context(), src)
			if err != nil {
				t.Fatal(err)
			}
			destID, err := captureFileIdentity(t.Context(), dst)
			if err != nil {
				t.Fatal(err)
			}
			const downloadID = "shared-download-id"
			const owner = 10
			action := newPendingCleanupAction(pendingCleanupKindSource, downloadID, owner, []int64{1}, src, dst, srcID)
			action.KeepIdentity = &destID
			key := moviePendingCleanupKey(1)
			if tv {
				key = seriesPendingCleanupKey(1)
			}
			if err := imp.updatePendingCleanup(ctx, key, nil, []pendingCleanupAction{action}, time.Now()); err != nil {
				t.Fatal(err)
			}
			retry := func(clientID int64) error {
				if tv {
					_, err := imp.reconcilePendingEpisodeCleanup(ctx, 1, downloadID, clientID, []domain.Episode{{ID: 1}}, "", mediaDir, root, []string{downloadDir}, map[int64]sqlc.EpisodeFile{1: {Path: dst}})
					return err
				}
				_, _, err := imp.reconcilePostCommitCleanupOnRetry(ctx, ImportRequest{DownloadID: downloadID, DownloadClientID: clientID}, domain.Movie{ID: 1, Path: mediaDir}, []sqlc.MovieFile{{Path: dst}})
				return err
			}
			if err := retry(owner + 1); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(src); err != nil {
				t.Fatalf("non-owning retry affected source: %v", err)
			}
			if tv {
				// Resume a move interrupted after it set the source aside for unlinking.
				held := action.sourceHoldPath(src)
				if err := os.Mkdir(filepath.Dir(held), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(src, held); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(src, []byte("new download"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := retry(owner); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(held); !os.IsNotExist(err) {
					t.Fatalf("confirmed held source still exists after retry: %v", err)
				}
				if contents, err := os.ReadFile(src); err != nil || string(contents) != "new download" {
					t.Fatalf("owning retry changed the new download: %q, %v", contents, err)
				}
			} else {
				if err := retry(owner); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(src); !os.IsNotExist(err) {
					t.Fatalf("owning retry did not remove source: %v", err)
				}
			}
			if actions, err := imp.loadPendingCleanup(ctx, key); err != nil || len(actions) != 0 {
				t.Fatalf("owning retry did not retire cleanup: %+v, %v", actions, err)
			}
		})
	}
}

func TestPendingSourceCleanupFinishesInterruptedRestoration(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src, dst := filepath.Join(dir, "source.mkv"), filepath.Join(dir, "retained.mkv")
	for _, path := range []string{src, dst} {
		if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srcID, err := captureFileIdentity(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	keepID, err := captureFileIdentity(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	action := newPendingCleanupAction(pendingCleanupKindSource, "download", 1, nil, src, dst, srcID)
	action.KeepIdentity = &keepID
	held := action.sourceHoldPath(src)
	if err := os.Mkdir(filepath.Dir(held), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, held); err != nil {
		t.Fatal(err)
	}
	imp := &Importer{}
	retired, _, _, err := imp.executePendingCleanupAction(ctx, action, dir, dir, []string{dir}, map[string]struct{}{dst: {}})
	if err != nil || !retired {
		t.Fatalf("resumed cleanup retired=%t, err=%v", retired, err)
	}
	for _, path := range []string{held, src} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("interrupted source entry %q still present: %v", path, err)
		}
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "video" {
		t.Fatalf("retained copy = %q, %v", got, err)
	}
}

func TestPendingReplacedCleanupRemovesDistinctHardLink(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prior, keep := filepath.Join(dir, "prior.mkv"), filepath.Join(dir, "retained.mkv")
	if err := os.WriteFile(keep, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(keep, prior); err != nil {
		t.Fatal(err)
	}
	id, err := captureFileIdentity(ctx, keep)
	if err != nil {
		t.Fatal(err)
	}
	action := newPendingCleanupAction(pendingCleanupKindReplaced, "download", 1, nil, prior, keep, id)
	action.KeepIdentity = &id
	imp := &Importer{}
	retired, _, _, err := imp.executePendingCleanupAction(ctx, action, dir, dir, nil, map[string]struct{}{keep: {}})
	if err != nil || !retired {
		t.Fatalf("cleanup retired=%t, err=%v", retired, err)
	}
	if _, err := os.Lstat(prior); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("obsolete hard link still present: %v", err)
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "video" {
		t.Fatalf("retained copy = %q, %v", got, err)
	}
}

func TestPendingCleanupKeepsUnknownJournalAction(t *testing.T) {
	var existing []pendingCleanupAction
	const future = `{"id":"unsent","kind":"future","path":"preserve","metadata":{"needed":true}}`
	if err := json.Unmarshal([]byte(`[{"id":"done","kind":"source"},`+future+`]`), &existing); err != nil {
		t.Fatal(err)
	}
	imp := &Importer{}
	retire, _, _, err := imp.executePendingCleanupAction(context.Background(), existing[1], "", "", nil, nil)
	if err == nil || retire {
		t.Fatalf("unknown cleanup action should remain pending: retire=%v err=%v", retire, err)
	}
	remaining, err := json.Marshal(mergePendingCleanupActions(existing, map[string]struct{}{"done": {}}, nil))
	if err != nil || string(remaining) != "["+future+"]" {
		t.Fatalf("unexpected rewritten journal: %s, %v", remaining, err)
	}
}

func TestEpisodeRecoveryLeavesUnjournaledReplaceBakFilesAlone(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dest := filepath.Join(dir, "Show.S01E01.en.srt")
	backup := dest + ".replace.bak"
	if err := os.WriteFile(backup, []byte("user's backup"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("current subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	imp := &Importer{}
	rows := []sqlc.EpisodeFile{{Path: filepath.Join(dir, "Show.S01E01.mkv"), ID: 1}}
	for _, recoverBackup := range []func() error{
		func() error { return imp.reconcileSeriesRecoveryBackups(ctx, rows, dir, dir, nil) },
		func() error { return imp.reconcileInterruptedSidecarBackup(ctx, dest, dir, nil) },
	} {
		if err := recoverBackup(); err != nil {
			t.Fatal(err)
		}
		if contents, err := os.ReadFile(backup); err != nil || string(contents) != "user's backup" {
			t.Fatalf("recovery changed the user's backup: %q, %v", contents, err)
		}
	}
}

func TestScanDownloadCandidatesSkipsOnlyGeneratedSourceHoldDirectories(t *testing.T) {
	dir := t.TempDir()
	public := filepath.Join(dir, sourceHoldDirPrefix+"download", "episode.mkv")
	action := pendingCleanupAction{ID: "pending episode move"}
	for _, path := range []string{public, action.sourceHoldPath(filepath.Join(dir, "held.mkv"))} {
		if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	videos, err := ScanDownloadCandidates(t.Context(), nil, dir, dir, 0, 0, 0, time.Now())
	if err != nil || len(videos) != 1 || filepath.Base(videos[0].Path) != filepath.Base(public) {
		t.Fatalf("scan should include only the ordinary download: videos=%+v, err=%v", videos, err)
	}
}

func TestRescanRestoresLongSidecarBackupWithOriginalName(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dest := filepath.Join(dir, "Show.S01E01."+strings.Repeat("language-tag-", 18)+".srt")
	backup := sidecarBackupPath(dest)
	if backup == dest+BackupFileSuffix {
		t.Fatal("expected long-name backup")
	}
	if err := os.WriteFile(dest, []byte("original subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	identity, err := captureFileIdentity(t.Context(), dest)
	if err != nil {
		t.Fatal(err)
	}
	if err := stageSidecarBackup(t.Context(), dest, backup, identity, TransferHooks{}); err != nil {
		t.Fatal(err)
	}
	imp := &Importer{}
	rows := []sqlc.EpisodeFile{{Path: filepath.Join(dir, "Show.S01E01.mkv"), ID: 1}}
	if err := imp.reconcileSeriesRecoveryBackups(ctx, rows, dir, dir, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "original subtitle" {
		t.Fatalf("subtitle not recovered at exact original name: %q, %v", got, err)
	}
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Fatalf("backup path still exists after restoring: %v", err)
	}
}

func TestTrimCaseFoldStemPrefixUnicodeKelvin(t *testing.T) {
	tests := []struct {
		name        string
		sidecarStem string
		srcStem     string
		wantSuffix  string
		wantOK      bool
	}{
		{
			name:        "kelvin in sidecar vs ascii k in src",
			sidecarStem: "Show.S01E01.\u212A.en",
			srcStem:     "Show.S01E01.k",
			wantSuffix:  ".en",
			wantOK:      true,
		},
		{
			name:        "ascii k in sidecar vs kelvin in src",
			sidecarStem: "Show.S01E01.k.en",
			srcStem:     "Show.S01E01.\u212A",
			wantSuffix:  ".en",
			wantOK:      true,
		},
		{
			name:        "exact single kelvin vs k",
			sidecarStem: "\u212A",
			srcStem:     "k",
			wantSuffix:  "",
			wantOK:      true,
		},
		{
			name:        "case-insensitive ascii with suffix",
			sidecarStem: "Severance.S01E01.1080p.en.forced",
			srcStem:     "severance.s01e01.1080P",
			wantSuffix:  ".en.forced",
			wantOK:      true,
		},
		{
			name:        "mismatched prefix",
			sidecarStem: "Show.S01E02.en",
			srcStem:     "Show.S01E01",
			wantSuffix:  "",
			wantOK:      false,
		},
		{
			name:        "shorter sidecar than src",
			sidecarStem: "Show",
			srcStem:     "Show.S01E01",
			wantSuffix:  "",
			wantOK:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotSuffix, gotOK := TrimCaseFoldStemPrefix(tc.sidecarStem, tc.srcStem)
			if gotOK != tc.wantOK || gotSuffix != tc.wantSuffix {
				t.Fatalf("TrimCaseFoldStemPrefix(%q, %q) = (%q, %v), want (%q, %v)",
					tc.sidecarStem, tc.srcStem, gotSuffix, gotOK, tc.wantSuffix, tc.wantOK)
			}
		})
	}
}

func TestPendingSourceCleanupReclaimsOnlyEmptyHold(t *testing.T) {
	for _, empty := range []bool{true, false} {
		t.Run(fmt.Sprintf("empty=%t", empty), func(t *testing.T) {
			ctx := context.Background()
			downloadDir := t.TempDir()
			mediaDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			src, dst := filepath.Join(downloadDir, "video.mkv"), filepath.Join(mediaDir, "video.mkv")
			var ids []fileIdentity
			for _, name := range []string{src, dst} {
				if err := os.WriteFile(name, []byte("imported video"), 0o644); err != nil {
					t.Fatal(err)
				}
				id, err := captureFileIdentity(t.Context(), name)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			action := newPendingCleanupAction(pendingCleanupKindSource, "download", 1, nil, src, dst, ids[0])
			action.KeepIdentity = &ids[1]
			hold := filepath.Dir(action.sourceHoldPath(src))
			if err := os.Mkdir(hold, 0o700); err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(hold, "existing.txt")
			if !empty {
				if err := os.WriteFile(other, []byte("preserve"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			imp := &Importer{}
			retired, _, _, err := imp.executePendingCleanupAction(ctx, action, mediaDir, mediaDir, []string{downloadDir}, map[string]struct{}{dst: {}})
			if empty {
				if err != nil || !retired {
					t.Fatalf("empty hold did not allow cleanup: retired=%t, err=%v", retired, err)
				}
				for _, path := range []string{src, hold} {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Fatalf("%q should be gone after cleanup: %v", path, err)
					}
				}
			} else {
				if err == nil || retired {
					t.Fatalf("nonempty hold should stop cleanup: retired=%t, err=%v", retired, err)
				}
				for _, path := range []string{src, other} {
					if _, err := os.Lstat(path); err != nil {
						t.Fatalf("%q must be preserved: %v", path, err)
					}
				}
			}
		})
	}
}
