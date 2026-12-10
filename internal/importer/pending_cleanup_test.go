package importer

import (
	"context"
	"os"
	"path/filepath"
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
