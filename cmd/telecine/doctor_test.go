package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/store"
)

func noEnv(string) (string, bool) { return "", false }

func TestDoctorReportsViolationsAndExitsNonZero(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	downloads := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := seedDefaults(ctx, st); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO movies (tmdb_id, title, quality_profile_id, added_at, path) VALUES (1, 'Arrival', (SELECT MIN(id) FROM quality_profiles), '', '/library/Arrival')`,
		`INSERT INTO movie_files (movie_id, relative_path, path, size, date_added, quality_json) VALUES (1, 'Arrival.mkv', '/library/Arrival/Arrival.mkv', 5, '', '{}')`,
	} {
		if _, err := st.WriterDB().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(downloads, "Arrival.mkv.telecine.tmp")
	if err := os.WriteFile(leftover, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"doctor", "--data-dir", dataDir, "--root", downloads}, &stdout, &stderr, noEnv)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"I1 movie_files/1 /library/Arrival/Arrival.mkv: file does not exist", "I4 " + leftover, "2 violation(s)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output missing %q:\n%s", want, out)
		}
	}

	stdout.Reset()
	if code := run(ctx, []string{"doctor", "--data-dir", dataDir, "--json"}, &stdout, &stderr, noEnv); code != 1 {
		t.Fatalf("json exit code = %d, want 1 (stderr: %s)", code, stderr.String())
	}
	var vs []invariants.Violation
	if err := json.Unmarshal(stdout.Bytes(), &vs); err != nil || len(vs) != 1 || vs[0].Invariant != invariants.I1CatalogMatchesDisk {
		t.Fatalf("json violations = %v, %v; want the missing movie file only", vs, err)
	}
}

func TestDoctorOnACleanDatabaseExitsZero(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(ctx, []string{"doctor", "--data-dir", dataDir}, &stdout, &stderr, noEnv); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stdout: %s, stderr: %s)", code, stdout.String(), stderr.String())
	}
}

func TestDoctorNeverCreatesADatabase(t *testing.T) {
	dataDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"doctor", "--data-dir", dataDir}, &stdout, &stderr, noEnv); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "telecine.db")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("doctor created a database: %v", err)
	}
}
