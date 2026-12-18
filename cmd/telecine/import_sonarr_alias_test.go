package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A --from-db naming the destination's own database is refused as such
// before the source is read, so a read error never masks the refusal.
func TestCLIImportSonarrRefusesASourceThatIsTheDestinationBeforeReadingIt(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "telecine.db")
	if err := os.WriteFile(target, []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, extra := range [][]string{nil, {"--dry-run"}} {
		args := append([]string{"import-sonarr", "--from-db", target, "--data-dir", dir, "--db-path", " " + target + " "}, extra...)
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, &stdout, &stderr, func(string) (string, bool) { return "", false })
		if code == 0 {
			t.Fatalf("%v: import from the destination's own database succeeded; stdout=%s", extra, stdout.String())
		}
		if !strings.Contains(stderr.String(), "refer to the same file") {
			t.Fatalf("%v: stderr does not refuse the aliased source:\n%s", extra, stderr.String())
		}
	}
}
