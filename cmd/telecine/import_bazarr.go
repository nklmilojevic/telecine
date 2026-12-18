package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nklmilojevic/telecine/internal/bazarrimport"
	"github.com/nklmilojevic/telecine/internal/config"
)

type importBazarrOptions struct {
	backupZip          string
	fromDB             string
	configYAML         string
	fromURL            string
	fromAPIKey         string
	apiKeyStdin        bool
	telecineConfigPath string
	dataDir            string
	telecineDBPath     string
	dataDirSet         bool
	telecineDBPathSet  bool
	includeHistory     bool
	dryRun             bool
	jsonOutput         bool
	sourceTimezone     string
}

func runImportBazarrCmd(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	lookupEnv func(string) (string, bool),
) int {
	opts, err := parseImportBazarrOptionsWithInput(args, os.Stdin, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "telecine import-bazarr: %v\n", err)
		return 2
	}

	report, err := executeImportBazarr(ctx, opts, lookupEnv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine import-bazarr: %v\n", err)
		return 1
	}

	if opts.jsonOutput {
		return writeImportJSONReport(stdout, stderr, "import-bazarr", report)
	}

	_, _ = fmt.Fprint(stdout, bazarrimport.FormatReportText(*report))
	return 0
}

func parseImportBazarrOptions(args []string, stderr io.Writer) (importBazarrOptions, error) {
	return parseImportBazarrOptionsWithInput(args, nil, stderr)
}

func parseImportBazarrOptionsWithInput(args []string, stdin io.Reader, stderr io.Writer) (importBazarrOptions, error) {
	var opts importBazarrOptions
	fs := flag.NewFlagSet("import-bazarr", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.backupZip, "backup", "", "Path to Bazarr backup .zip file")
	fs.StringVar(&opts.backupZip, "backup-zip", "", "Path to Bazarr backup .zip file")
	fs.StringVar(&opts.fromDB, "from-db", "", "Path to Bazarr bazarr.db SQLite file")
	fs.StringVar(&opts.configYAML, "config-yaml", "", "Path to Bazarr config.yaml file")
	fs.StringVar(&opts.fromURL, "url", "", "Live Bazarr base URL (e.g. http://bazarr:6767)")
	fs.StringVar(&opts.fromURL, "from-url", "", "Live Bazarr base URL")
	fs.StringVar(&opts.fromAPIKey, "api-key", "", "Live Bazarr API key")
	fs.StringVar(&opts.fromAPIKey, "from-api-key", "", "Live Bazarr API key")
	fs.BoolVar(&opts.apiKeyStdin, "api-key-stdin", false, "Read live Bazarr API key from stdin")
	fs.StringVar(&opts.telecineConfigPath, "config", "", "Path to Telecine config file")
	fs.StringVar(&opts.dataDir, "data-dir", "", "Telecine data directory override")
	fs.StringVar(&opts.telecineDBPath, "db-path", "", "Telecine SQLite DB path override")
	fs.BoolVar(&opts.includeHistory, "include-history", true, "Import Bazarr subtitle history")
	fs.StringVar(&opts.sourceTimezone, "source-timezone", "", "IANA timezone for naive Bazarr history/blocklist timestamps (defaults to UTC)")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "Preview migration without writing changes")
	fs.BoolVar(&opts.jsonOutput, "json", false, "Emit JSON report")

	if err := fs.Parse(args); err != nil {
		return importBazarrOptions{}, err
	}
	if fs.NArg() > 0 {
		return importBazarrOptions{}, errors.New("unexpected positional arguments")
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "data-dir":
			opts.dataDirSet = true
		case "db-path":
			opts.telecineDBPathSet = true
		}
	})

	hasBackup := strings.TrimSpace(opts.backupZip) != ""
	hasLocalFiles := strings.TrimSpace(opts.fromDB) != "" || strings.TrimSpace(opts.configYAML) != ""
	hasLiveURL := strings.TrimSpace(opts.fromURL) != ""
	sourceGroups := 0
	if hasBackup {
		sourceGroups++
	}
	if hasLocalFiles {
		sourceGroups++
	}
	if hasLiveURL {
		sourceGroups++
	}
	if sourceGroups == 0 {
		return importBazarrOptions{}, errors.New("must specify one source: --backup, --from-db/--config-yaml, or --url")
	}
	if sourceGroups > 1 {
		return importBazarrOptions{}, errors.New("specify only one source: --backup, --from-db/--config-yaml, or --url")
	}
	hasFlagKey := strings.TrimSpace(opts.fromAPIKey) != ""
	if hasFlagKey && opts.apiKeyStdin {
		return importBazarrOptions{}, errors.New("cannot specify both --api-key and --api-key-stdin")
	}
	if !hasLiveURL && (hasFlagKey || opts.apiKeyStdin) {
		return importBazarrOptions{}, errors.New("--api-key / --api-key-stdin can only be used with --url")
	}
	if hasLiveURL && !hasFlagKey && !opts.apiKeyStdin {
		return importBazarrOptions{}, errors.New("--api-key or --api-key-stdin is required when using --url")
	}
	if opts.apiKeyStdin {
		if stdin == nil {
			return importBazarrOptions{}, errors.New("--api-key-stdin requires readable stdin")
		}
		raw, rerr := io.ReadAll(io.LimitReader(stdin, 8192))
		if rerr != nil {
			return importBazarrOptions{}, fmt.Errorf("read API key from stdin: %w", rerr)
		}
		key := strings.TrimSpace(string(raw))
		if key == "" {
			return importBazarrOptions{}, errors.New("API key read from stdin is empty")
		}
		opts.fromAPIKey = key
	}

	return opts, nil
}

func executeImportBazarr(
	ctx context.Context,
	opts importBazarrOptions,
	lookupEnv func(string) (string, bool),
) (*bazarrimport.Report, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}

	cfg, _, _, err := resolveTelecineImportConfig(telecineImportPathOpts{
		telecineConfigPath: opts.telecineConfigPath,
		dataDir:            opts.dataDir,
		telecineDBPath:     opts.telecineDBPath,
		dryRun:             opts.dryRun,
		dataDirSet:         opts.dataDirSet,
		telecineDBPathSet:  opts.telecineDBPathSet,
	}, lookupEnv, false, nil)
	if err != nil {
		return nil, err
	}

	redactor := config.NewRedactor(cfg.Secrets()...)
	if opts.fromAPIKey != "" {
		redactor.AddSecrets(opts.fromAPIKey)
	}

	report, err := bazarrimport.Import(ctx, bazarrimport.Options{
		BackupZip:      strings.TrimSpace(opts.backupZip),
		FromDB:         strings.TrimSpace(opts.fromDB),
		ConfigYAML:     strings.TrimSpace(opts.configYAML),
		FromURL:        strings.TrimSpace(opts.fromURL),
		FromAPIKey:     strings.TrimSpace(opts.fromAPIKey),
		TargetDB:       cfg.DBPath,
		IncludeHistory: opts.includeHistory,
		DryRun:         opts.dryRun,
		SourceTimezone: opts.sourceTimezone,
		Redactor:       redactor,
	})
	if err != nil {
		return nil, err
	}
	return &report, nil
}
