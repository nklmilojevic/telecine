package importer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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

	id, err := captureFileIdentity(srcPath)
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
	ok, err := nonUnixID.matchesFile(srcPath, info)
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

	ok, err = nonUnixID.matchesFile(srcPath, infoReplaced)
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
	ok, err = weakID.matchesFile(srcPath, infoReplaced)
	if err == nil || ok {
		t.Fatalf("expected fail-closed error for size+mtime-only identity, got ok=%v err=%v", ok, err)
	}

	destID, err := captureFileIdentity(destPath)
	if err != nil {
		t.Fatalf("captureFileIdentity(destPath): %v", err)
	}
	imp := &Importer{}
	act := newPendingCleanupAction(pendingCleanupKindSource, "dl-weak", nil, srcPath, destPath, weakID)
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

func TestFileIdentityLargeFileRejectsSampledOnlyAndDetectsMiddleMutation(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "downloads")
	libDir := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(libDir, "Arrival (2016)")
	for _, d := range []string{srcDir, movieDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// > 2 * fileIdentitySampleBytes (128 KiB) so sampled hashing skips the middle.
	const payloadSize = 200 * 1024
	payload := bytes.Repeat([]byte("A"), payloadSize)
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

	// 1. Sampled-only identity (SysID == "", ContentHash prefixed with "sample:") MUST fail closed.
	id, err := captureFileIdentity(srcPath)
	if err != nil {
		t.Fatalf("captureFileIdentity: %v", err)
	}
	if id.SysID != "" && !strings.HasPrefix(id.ContentHash, fileIdentitySampleHashPrefix) {
		t.Fatalf("expected Unix large-file identity to use sampled hash prefix, got %q", id.ContentHash)
	}
	sampledOnly := id
	sampledOnly.SysID = ""
	if !strings.HasPrefix(sampledOnly.ContentHash, fileIdentitySampleHashPrefix) {
		// Force a sampled digest explicitly in case running on a platform without SysID.
		linfo, lerr := os.Lstat(srcPath)
		if lerr != nil {
			t.Fatal(lerr)
		}
		h, herr := computeFileContentHash(srcPath, linfo, false)
		if herr != nil {
			t.Fatal(herr)
		}
		sampledOnly.ContentHash = h
	}

	info, err := os.Lstat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if ok, merr := sampledOnly.matchesFile(srcPath, info); merr == nil || ok {
		t.Fatalf("expected sampled-only identity without SysID to fail closed, got ok=%v err=%v", ok, merr)
	}

	destID, err := captureFileIdentity(destPath)
	if err != nil {
		t.Fatal(err)
	}
	imp := &Importer{}
	act := newPendingCleanupAction(pendingCleanupKindSource, "dl-sampled", nil, srcPath, destPath, sampledOnly)
	act.KeepIdentity = &destID
	committed := map[string]struct{}{filepath.Clean(destPath): {}}
	retire, _, _, execErr := imp.executePendingCleanupAction(context.Background(), act, movieDir, libDir, []string{srcDir}, committed)
	if execErr == nil || retire {
		t.Fatalf("expected sampled-only pending cleanup to fail closed (retire=false, err!=nil), got retire=%v err=%v", retire, execErr)
	}
	if _, serr := os.Lstat(srcPath); serr != nil {
		t.Fatalf("expected srcPath to survive sampled-only rejection: %v", serr)
	}

	// 2. Full-file digest (SysID == "", "full:...") matches original and detects a 1-byte mutation
	// in the unsampled middle region even with identical size, mtime, head, and tail.
	fullHash, err := computeFileContentHash(srcPath, info, true)
	if err != nil {
		t.Fatalf("computeFileContentHash(full=true): %v", err)
	}
	if !strings.HasPrefix(fullHash, fileIdentityFullHashPrefix) {
		t.Fatalf("expected full digest prefix %q, got %q", fileIdentityFullHashPrefix, fullHash)
	}
	fullOnly := fileIdentity{
		Size:        info.Size(),
		ModTimeUnix: info.ModTime().UnixNano(),
		ContentHash: fullHash,
	}
	if ok, merr := fullOnly.matchesFile(srcPath, info); merr != nil || !ok {
		t.Fatalf("expected full-file identity to match original large file, got ok=%v err=%v", ok, merr)
	}

	mutated := append([]byte(nil), payload...)
	mutated[100*1024] = 'B' // middle byte outside first/last 64 KiB
	if err := os.WriteFile(srcPath, mutated, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	mutInfo, err := os.Lstat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if ok, merr := fullOnly.matchesFile(srcPath, mutInfo); merr != nil || ok {
		t.Fatalf("expected full-file identity to reject middle-byte mutation (ok=false, err=nil), got ok=%v err=%v", ok, merr)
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
	oldID, err := captureFileIdentity(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	keepID, err := captureFileIdentity(keepPath)
	if err != nil {
		t.Fatal(err)
	}

	imp := &Importer{}
	act := newPendingCleanupAction(pendingCleanupKindReplaced, "dl-rep", nil, oldPath, keepPath, oldID)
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
