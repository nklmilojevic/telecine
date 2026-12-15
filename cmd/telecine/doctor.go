package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/sqliteuri"
)

func writeDoctorReport(w io.Writer, violations []invariants.Violation, dbPath string) error {
	for _, v := range violations {
		if _, err := fmt.Fprintln(w, v); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "%d violation(s) in %s.\n"+
		"Checked: I1 catalog against disk, I2 keepers of pending cleanups only, I4 open operations and leftover files.\n"+
		"Not checked: full I2 keeper coverage, I3, I5 and I6; they need observations only the crash harness makes.\n",
		len(violations), dbPath)
	return err
}

// openDoctorSnapshot copies the database into a private directory and opens
// the copy read-only. By default the copy is made consistently by sqlitesnap,
// which never creates sidecars beside the source but needs a writable source
// for an offline WAL database. With stopped, the caller guarantees nothing
// writes the database, so its file and any WAL are copied as they are; that
// works on a read-only mount.
func openDoctorSnapshot(ctx context.Context, dbPath string, stopped bool) (*sql.DB, func(), error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, nil, fmt.Errorf("open database: %w", err)
	}
	dir, err := os.MkdirTemp("", "telecine-doctor-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) } //nolint:forbidigo // the snapshot's own temp dir
	copyPath := filepath.Join(dir, "telecine.db")
	snapshot := sqlitesnap.SnapshotConsistent
	if stopped {
		snapshot = copyStoppedDatabase
	}
	if err := snapshot(ctx, abs, copyPath); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("snapshot database: %w", err)
	}
	q := url.Values{}
	q.Add("_pragma", "query_only(ON)")
	db, err := sql.Open("sqlite", sqliteuri.File(copyPath, q))
	if err == nil {
		err = db.PingContext(ctx)
	}
	if err != nil {
		if db != nil {
			_ = db.Close()
		}
		cleanup()
		return nil, nil, fmt.Errorf("open database snapshot: %w", err)
	}
	return db, func() { _ = db.Close(); cleanup() }, nil
}

type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

const doctorUsage = `Usage: telecine doctor [--config FILE] [--data-dir DIR] [--root DIR]... [--json]

Checks the library catalog, pending file operations and leftover transient
files against the lifecycle invariants. It only reads: it inspects a private
copy of the database and never writes next to it.

Run it after startup recovery with library writes paused (server stopped or
idle); an import or move in progress shows as violations. Pass each download
directory with --root; root folders and recycle bins come from the database.

With the server stopped, --stopped copies the database as it is instead of
locking it, so a read-only mount can be inspected too.

Exit status: 0 no violations, 1 violations or an error, 2 usage error.

`

// runDoctorCmd checks the lifecycle invariants against the configured database
// and roots without writing to either.
func runDoctorCmd(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	lookupEnv func(string) (string, bool),
) int {
	var opts serveOptions
	var roots stringList
	var jsonOutput, stopped bool
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, doctorUsage)
		fs.PrintDefaults()
	}
	fs.StringVar(&opts.configPath, "config", "", "Path to YAML or TOML config file")
	fs.StringVar(&opts.dataDir, "data-dir", "", "Data directory override")
	fs.Var(&roots, "root", "Extra directory to scan for leftover files, such as a download directory (repeatable)")
	fs.BoolVar(&jsonOutput, "json", false, "Print violations as JSON")
	fs.BoolVar(&stopped, "stopped", false, "The server is stopped and the database will not change: copy it as is, which also works on a read-only mount")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "telecine doctor: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config":
			opts.configSet = true
		case "data-dir":
			opts.dataDirSet = true
		}
	})

	if opts.configSet {
		explicit := strings.TrimSpace(opts.configPath)
		if explicit == "" {
			_, _ = fmt.Fprintln(stderr, "telecine doctor: --config must name a file")
			return 2
		}
		if _, err := os.Stat(explicit); err != nil {
			_, _ = fmt.Fprintf(stderr, "telecine doctor: config %q: %v\n", explicit, err)
			return 1
		}
	}
	cfg, _, err := loadAndOverrideConfigWithInit(opts, lookupEnv, config.InitOverrides{}, true)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine doctor: %v\n", err)
		return 1
	}
	for _, r := range roots {
		if info, err := os.Stat(r); err != nil || !info.IsDir() {
			_, _ = fmt.Fprintf(stderr, "telecine doctor: --root %q is not a directory\n", r)
			return 1
		}
	}
	db, closeDB, err := openDoctorSnapshot(ctx, cfg.DBPath, stopped)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine doctor: %v\n", err)
		return 1
	}
	defer closeDB()

	violations, err := invariants.Check(ctx, db, invariants.Input{Roots: roots})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine doctor: %v\n", err)
		return 1
	}

	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if violations == nil {
			violations = []invariants.Violation{}
		}
		if err := enc.Encode(violations); err != nil {
			_, _ = fmt.Fprintf(stderr, "telecine doctor: %v\n", err)
			return 1
		}
	} else if err := writeDoctorReport(stdout, violations, cfg.DBPath); err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine doctor: write report: %v\n", err)
		return 1
	}
	if len(violations) > 0 {
		return 1
	}
	return 0
}

// copyStoppedDatabase copies a database that nothing writes, with its WAL if
// one is left, without opening the source for writing or locking it. A
// symlinked database is resolved first: its WAL lives beside the real file.
func copyStoppedDatabase(ctx context.Context, src, dst string) error {
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal"} {
		in, err := os.Open(src + suffix)
		if suffix != "" && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = sqlitesnap.CopyReaderToFileContext(ctx, in, dst+suffix)
		_ = in.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
