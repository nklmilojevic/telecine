package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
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

func TestScanDownloadCandidatesSkipsOnlyGeneratedSourceHoldDirectories(t *testing.T) {
	dir := t.TempDir()
	public := filepath.Join(dir, fsjournal.HoldDirPrefix+"download", "episode.mkv")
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
