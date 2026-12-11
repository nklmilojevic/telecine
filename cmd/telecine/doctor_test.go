package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	movieDir := filepath.Join(t.TempDir(), "Arrival")
	missing := filepath.Join(movieDir, "Arrival.mkv")
	if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO movies (tmdb_id, title, quality_profile_id, added_at, path) VALUES (1, 'Arrival', (SELECT MIN(id) FROM quality_profiles), '', ?)`, movieDir); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO movie_files (movie_id, relative_path, path, size, date_added, quality_json) VALUES (1, 'Arrival.mkv', ?, 5, '', '{}')`, missing); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	downloads, err = filepath.EvalSymlinks(downloads)
	if err != nil {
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
	for _, want := range []string{"I1 movie_files/1 " + missing + ": file does not exist", "I4 " + leftover, "2 violation(s)"} {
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

func TestDoctorRejectsAMissingRoot(t *testing.T) {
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
	missing := filepath.Join(dataDir, "no-such-downloads")
	if code := run(ctx, []string{"doctor", "--data-dir", dataDir, "--root", missing}, &stdout, &stderr, noEnv); code != 1 || !strings.Contains(stderr.String(), missing) {
		t.Fatalf("exit code = %d, stderr = %q; want an error naming the missing root", code, stderr.String())
	}
}

func TestDoctorCreatesNoFilesBesideAnOfflineDatabase(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	list := func() []string {
		entries, err := os.ReadDir(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	before := list()
	var stdout, stderr bytes.Buffer
	if code := run(ctx, []string{"doctor", "--data-dir", dataDir}, &stdout, &stderr, noEnv); code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
	}
	if after := list(); !slices.Equal(before, after) {
		t.Fatalf("doctor changed the data directory: %v -> %v", before, after)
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

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func closedDatabase(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dataDir
}

func TestDoctorFailsWhenItCannotWriteItsReport(t *testing.T) {
	dataDir := closedDatabase(t)
	var stderr bytes.Buffer
	if code := run(context.Background(), []string{"doctor", "--data-dir", dataDir}, failingWriter{}, &stderr, noEnv); code != 1 || !strings.Contains(stderr.String(), "disk full") {
		t.Fatalf("exit code = %d, stderr = %q; want 1 and the write error", code, stderr.String())
	}
}

func TestDoctorRejectsAnExplicitConfigThatDoesNotExist(t *testing.T) {
	dataDir := closedDatabase(t)
	var stdout, stderr bytes.Buffer
	missing := filepath.Join(dataDir, "nope.yaml")
	if code := run(context.Background(), []string{"doctor", "--data-dir", dataDir, "--config", missing}, &stdout, &stderr, noEnv); code != 1 || !strings.Contains(stderr.String(), missing) {
		t.Fatalf("exit code = %d, stderr = %q; want an error naming the missing config", code, stderr.String())
	}
	stderr.Reset()
	if code := run(context.Background(), []string{"doctor", "--data-dir", dataDir, "--config", " "}, &stdout, &stderr, noEnv); code != 2 {
		t.Fatalf("blank --config exit code = %d, want 2 (stderr %q)", code, stderr.String())
	}
}

// A stopped server's database on a read-only mount can still be inspected
// with --stopped, which copies the files instead of locking the source.
func TestDoctorInspectsAStoppedDatabaseOnAReadOnlyMount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dataDir := closedDatabase(t)
	db := filepath.Join(dataDir, "telecine.db")
	if err := os.Chmod(db, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700); _ = os.Chmod(db, 0o600) })
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"doctor", "--data-dir", dataDir, "--stopped"}, &stdout, &stderr, noEnv); code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
	}
}

// With --stopped and the database reached through a symlink, the WAL beside
// the real file is read: a catalog change only in that WAL is reported.
func TestDoctorStoppedReadsTheWALBesideASymlinkedDatabase(t *testing.T) {
	ctx := context.Background()
	live := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(live, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := seedDefaults(ctx, st); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "Arrival", "Arrival.mkv")
	for _, q := range []string{
		`INSERT INTO movies (tmdb_id, title, quality_profile_id, added_at, path) VALUES (1, 'Arrival', (SELECT MIN(id) FROM quality_profiles), '', ?)`,
		`INSERT INTO movie_files (movie_id, relative_path, path, size, date_added, quality_json) VALUES (1, 'Arrival.mkv', ?, 5, '', '{}')`,
	} {
		arg := filepath.Dir(missing)
		if strings.Contains(q, "movie_files") {
			arg = missing
		}
		if _, err := st.WriterDB().ExecContext(ctx, q, arg); err != nil {
			t.Fatal(err)
		}
	}
	// Freeze the files as an unclean shutdown leaves them: committed frames
	// in the WAL, not yet in the main file.
	stationary := t.TempDir()
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(filepath.Join(live, "telecine.db") + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stationary, "telecine.db")+suffix, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dataDir := t.TempDir()
	if err := os.Symlink(filepath.Join(stationary, "telecine.db"), filepath.Join(dataDir, "telecine.db")); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"doctor", "--data-dir", dataDir, "--stopped"}, &stdout, &stderr, noEnv)
	if code != 1 || !strings.Contains(stdout.String(), "I1 movie_files/1 "+missing) {
		t.Fatalf("exit code = %d, stdout = %s, stderr = %s; want the movie file committed only in the WAL", code, stdout.String(), stderr.String())
	}
}

// An explicit --root is scanned exactly as given, even when its name ends in
// whitespace; only paths read from the database are trimmed.
func TestDoctorScansTheExactRootItWasGiven(t *testing.T) {
	dataDir := closedDatabase(t)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "downloads ")
	leftover := filepath.Join(root, "Arrival.mkv.telecine.tmp")
	if err := os.Mkdir(root, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leftover, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"doctor", "--data-dir", dataDir, "--root", root}, &stdout, &stderr, noEnv)
	if code != 1 || !strings.Contains(stdout.String(), "I4 "+leftover+":") {
		t.Fatalf("exit code = %d, stdout = %q; want the leftover in the exact root reported", code, stdout.String())
	}
}
