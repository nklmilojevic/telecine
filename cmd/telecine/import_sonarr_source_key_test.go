package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// The early check that the Sonarr source is not the destination reports
// the source path when it cannot read it. A path that holds the source's
// API key does not print the key.
func TestCLIImportSonarrRedactsTheSourceKeyFromItsEarlyPathCheck(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("d7", 16)
	source := filepath.Join(dir, key, "sonarr.db")
	target := filepath.Join(dir, "telecine.db")

	for _, extra := range [][]string{nil, {"--dry-run"}} {
		args := append([]string{"import-sonarr", "--from-db", source, "--from-api-key", key, "--data-dir", dir, "--db-path", target}, extra...)
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if code == 0 {
			t.Fatalf("%v: import from a missing source succeeded; stdout=%s", extra, stdout.String())
		}
		if strings.Contains(stderr.String(), key) || strings.Contains(stdout.String(), key) {
			t.Fatalf("%v: output shows the source API key:\nstdout=%s\nstderr=%s", extra, stdout.String(), stderr.String())
		}
	}
}
