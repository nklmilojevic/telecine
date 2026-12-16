package main

import (
	"bytes"
	"testing"
)

// --skip-missing-files belongs to the Radarr and Sonarr imports; the
// Prowlarr import has no files to skip and rejects the flag.
func TestOnlyFileImportsAcceptSkipMissingFiles(t *testing.T) {
	args := []string{"--backup", "fixture.zip", "--skip-missing-files"}
	var stderr bytes.Buffer
	if opts, err := parseImportAppOptions("import-sonarr", "sonarr.db", args, &stderr); err != nil || !opts.skipMissingFiles {
		t.Fatalf("import-sonarr --skip-missing-files: opts=%+v err=%v", opts, err)
	}
	if opts, err := parseImportRadarrOptions(args, &stderr); err != nil || !opts.skipMissingFiles {
		t.Fatalf("import-radarr --skip-missing-files: opts=%+v err=%v", opts, err)
	}
	stderr.Reset()
	if _, err := parseImportAppOptions("import-prowlarr", "prowlarr.db", args, &stderr); err == nil {
		t.Fatalf("import-prowlarr accepted --skip-missing-files; stderr=%s", stderr.String())
	}
}
