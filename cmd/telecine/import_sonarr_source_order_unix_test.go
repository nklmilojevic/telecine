//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Preserving the API key into a destination a serving instance holds
// refuses before the source is opened at all, even to tell a backup ZIP
// from a database: a source that blocks when opened does not hold up the
// refusal.
func TestCLIImportSonarrRefusesAServingDestinationBeforeOpeningTheSource(t *testing.T) {
	dataDir := t.TempDir()
	lock, err := lockServingDatabase(filepath.Join(dataDir, "telecine.db"))
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("platform does not support the database serving lock")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	source := filepath.Join(t.TempDir(), "sonarr.db")
	if err := syscall.Mkfifo(source, 0o600); err != nil {
		t.Skipf("cannot create a FIFO: %v", err)
	}
	// Unblocks an open of the FIFO the import should not make, so a
	// failing test ends.
	t.Cleanup(func() {
		if f, err := os.OpenFile(source, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})

	type result struct {
		code   int
		stderr string
	}
	done := make(chan result, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"import-sonarr", "--from-db", source, "--data-dir", dataDir, "--preserve-api-key"}, &stdout, &stderr, func(string) (string, bool) { return "", false })
		done <- result{code, stderr.String()}
	}()
	select {
	case r := <-done:
		if r.code == 0 || !strings.Contains(r.stderr, "serving lock") {
			t.Fatalf("import into a served destination: exit %d, stderr=%s; want the serving lock refusal", r.code, r.stderr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the import opened the source before refusing the served destination")
	}
}
