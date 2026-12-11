package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/store"
)

type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// runDoctorCmd checks the lifecycle invariants against the configured database
// and roots. It only reads: the database is opened read-only and never migrated.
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
	db, err := store.OpenReadOnly(ctx, cfg.DBPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine doctor: %v\n", err)
		return 1
	}
	defer func() { _ = db.Close() }()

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
		_, _ = fmt.Fprintf(stdout, "%d violation(s). Checked I1, I2 and I4 against %s; I3 and I5 need the crash harness.\n", len(violations), cfg.DBPath)
	}
	if len(violations) > 0 {
		return 1
	}
	return 0
}
