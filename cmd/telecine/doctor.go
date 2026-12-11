package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/sqliteuri"
)

// openDoctorSnapshot copies the database consistently into a private
// directory, without creating sidecars beside the source even when the last
// writer has closed it, and opens the copy read-only.
func openDoctorSnapshot(ctx context.Context, dbPath string) (*sql.DB, func(), error) {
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
	cleanup := func() { _ = os.RemoveAll(dir) }
	copyPath := filepath.Join(dir, "telecine.db")
	if err := sqlitesnap.SnapshotConsistent(ctx, abs, copyPath); err != nil {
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
	var jsonOutput bool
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
	db, closeDB, err := openDoctorSnapshot(ctx, cfg.DBPath)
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
	} else {
		for _, v := range violations {
			_, _ = fmt.Fprintln(stdout, v)
		}
		_, _ = fmt.Fprintf(stdout, "%d violation(s) in %s.\n"+
			"Checked: I1 catalog against disk, I2 keepers of pending cleanups only, I4 open operations and leftover files.\n"+
			"Not checked: full I2 keeper coverage, I3, I5 and I6; they need observations only the crash harness makes.\n",
			len(violations), cfg.DBPath)
	}
	if len(violations) > 0 {
		return 1
	}
	return 0
}
