package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
	"github.com/nklmilojevic/telecine/internal/store"
)

type importAppOptions struct {
	fromDB             string
	backupPath         string
	configXMLPath      string
	fromURL            string
	fromAPIKey         string
	dataDir            string
	telecineConfigPath string
	telecineDBPath     string
	dryRun             bool
	skipMissingFiles   bool
	preserveAPIKey     bool
	jsonOutput         bool

	dataDirSet        bool
	telecineDBPathSet bool
}

func parseImportAppOptions(cmdName, dbLabel string, args []string, stderr io.Writer) (importAppOptions, error) {
	var opts importAppOptions
	fs := flag.NewFlagSet(cmdName, flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.fromDB, "from-db", "", fmt.Sprintf("Path to offline %s or backup zip", dbLabel))
	fs.StringVar(&opts.fromDB, "db", "", fmt.Sprintf("Alias for --from-db (%s)", dbLabel))
	fs.StringVar(&opts.backupPath, "backup", "", "Path to backup zip")
	fs.StringVar(&opts.configXMLPath, "config-xml", "", "Path to source config.xml")
	fs.StringVar(&opts.fromURL, "from-url", "", "Live source base URL")
	fs.StringVar(&opts.fromURL, "url", "", "Alias for --from-url")
	fs.StringVar(&opts.fromAPIKey, "from-api-key", "", "Live source API key")
	fs.StringVar(&opts.fromAPIKey, "api-key", "", "Alias for --from-api-key")
	fs.StringVar(&opts.dataDir, "data-dir", "", "Telecine data directory override")
	fs.StringVar(&opts.telecineConfigPath, "config", "", "Path to telecine config file (.yaml/.toml) or source config.xml")
	fs.StringVar(&opts.telecineConfigPath, "telecine-config", "", "Path to telecine config file (.yaml/.toml)")
	fs.StringVar(&opts.telecineDBPath, "db-path", "", "Telecine SQLite database path override")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "Preview migration without modifying telecine database or config")
	if cmdName == "import-sonarr" {
		fs.BoolVar(&opts.skipMissingFiles, "skip-missing-files", false, "Confirm skipping the files a --dry-run lists as missing on disk: their rows are neither added nor updated")
	}
	fs.BoolVar(&opts.preserveAPIKey, "preserve-api-key", false, "Preserve source ApiKey in telecine configuration")
	fs.BoolVar(&opts.jsonOutput, "json", false, "Emit structured JSON report")

	if err := fs.Parse(args); err != nil {
		return importAppOptions{}, err
	}
	if fs.NArg() > 0 {
		return importAppOptions{}, errors.New("unexpected positional arguments")
	}

	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "data-dir":
			opts.dataDirSet = true
		case "db-path":
			opts.telecineDBPathSet = true
		}
	})

	if trimmed := strings.TrimSpace(opts.telecineConfigPath); trimmed != "" {
		if strings.EqualFold(filepath.Ext(trimmed), ".xml") && strings.TrimSpace(opts.configXMLPath) == "" {
			opts.configXMLPath = trimmed
			opts.telecineConfigPath = ""
		}
	}

	sources := 0
	if strings.TrimSpace(opts.fromDB) != "" {
		sources++
	}
	if strings.TrimSpace(opts.backupPath) != "" {
		sources++
	}
	if strings.TrimSpace(opts.fromURL) != "" {
		sources++
	}
	if sources == 0 {
		return importAppOptions{}, errors.New("one of --from-db, --backup, or --from-url is required")
	}
	if sources > 1 {
		return importAppOptions{}, errors.New("only one of --from-db, --backup, or --from-url may be specified")
	}
	if strings.TrimSpace(opts.fromURL) != "" && strings.TrimSpace(opts.fromAPIKey) == "" {
		return importAppOptions{}, errors.New("--from-api-key is required with --from-url")
	}

	return opts, nil
}

func (o importAppOptions) resolveSourcePaths() (fromDB, backupZip string) {
	if b := strings.TrimSpace(o.backupPath); b != "" {
		return "", b
	}
	d := strings.TrimSpace(o.fromDB)
	if d != "" && isZipFilePath(d) {
		return "", d
	}
	return d, ""
}

func runImportSonarrCmd(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	lookupEnv func(string) (string, bool),
) int {
	opts, err := parseImportAppOptions("import-sonarr", "sonarr.db", args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "telecine import-sonarr: %v\n", err)
		return 2
	}

	report, err := executeImportSonarr(ctx, opts, lookupEnv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine import-sonarr: %v\n", err)
		return 1
	}

	if opts.jsonOutput {
		return writeImportJSONReport(stdout, stderr, "import-sonarr", report)
	}

	_, _ = fmt.Fprint(stdout, sonarrimport.FormatReportText(*report))
	return 0
}

func executeImportSonarr(
	ctx context.Context,
	opts importAppOptions,
	lookupEnv func(string) (string, bool),
) (*sonarrimport.Report, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	srcOpts := sonarrimport.Options{
		ConfigXML:  strings.TrimSpace(opts.configXMLPath),
		FromURL:    strings.TrimSpace(opts.fromURL),
		FromAPIKey: strings.TrimSpace(opts.fromAPIKey),
	}
	// The source is read once, before anything at the destination is
	// written: its missing files are checked from it, and the same
	// snapshot is applied.
	// Its errors are redacted of the destination's secrets too.
	var snap sonarrimport.Snapshot
	var readErr error
	var readOnce sync.Once
	read := func(dest config.Config) error {
		readOnce.Do(func() {
			// Telling a backup ZIP from a database opens the source, so it
			// waits for the destination's guards too.
			srcOpts.FromDB, srcOpts.BackupZip = opts.resolveSourcePaths()
			srcOpts.Redactor = config.NewRedactor(append(dest.Secrets(), srcOpts.FromAPIKey)...)
			if readErr = sonarrimport.CheckSourceIsNotTarget(srcOpts.FromDB, strings.TrimSpace(dest.DBPath)); readErr != nil {
				readErr = srcOpts.Redactor.RedactError(readErr)
				return
			}
			snap, readErr = sonarrimport.ReadSnapshot(ctx, srcOpts)
		})
		return readErr
	}
	// An import the missing files would refuse must not first write the
	// destination's config or create its database: it checks them first.
	var preview func(config.Config) error
	if !opts.dryRun && !opts.skipMissingFiles {
		preview = func(dest config.Config) error {
			if err := read(dest); err != nil {
				return err
			}
			missing, err := sonarrimport.MissingFiles(snap, func() (bool, error) {
				ok, err := store.HasQualityProfileInFile(ctx, strings.TrimSpace(dest.DBPath), domain.MediaTypeSeries)
				// The destination's path may hold its secrets.
				return ok, config.NewRedactor(append(dest.Secrets(), srcOpts.FromAPIKey)...).RedactError(err)
			})
			if err != nil {
				return err
			}
			return migrationfiles.Confirmed(missing, false, "")
		}
	}

	cfg, initBase, telecineCfgPath, unlock, err := prepareTelecineImportConfig(ctx, telecineImportPathOpts{
		beforeWrite:        preview,
		telecineConfigPath: opts.telecineConfigPath,
		dataDir:            opts.dataDir,
		telecineDBPath:     opts.telecineDBPath,
		dryRun:             opts.dryRun,
		preserveAPIKey:     opts.preserveAPIKey,
		dataDirSet:         opts.dataDirSet,
		telecineDBPathSet:  opts.telecineDBPathSet,
	}, lookupEnv)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := read(cfg); err != nil {
		return nil, err
	}
	redactor := config.NewRedactor(cfg.Secrets()...)
	if opts.fromAPIKey != "" {
		redactor.AddSecrets(opts.fromAPIKey)
	}

	report, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:         srcOpts.FromDB,
		BackupZip:      srcOpts.BackupZip,
		ConfigXML:      strings.TrimSpace(opts.configXMLPath),
		FromURL:        strings.TrimSpace(opts.fromURL),
		FromAPIKey:     strings.TrimSpace(opts.fromAPIKey),
		TargetDB:       cfg.DBPath,
		PreserveAPIKey: opts.preserveAPIKey,
		DryRun:         opts.dryRun,
		Redactor:       redactor,

		SkipMissingFiles: opts.skipMissingFiles,
		Snapshot:         &snap,
	})
	if err != nil {
		return nil, err
	}

	if !opts.dryRun && opts.preserveAPIKey && report.APIKeyPreserved && report.ExtractedAPIKey != "" && telecineCfgPath != "" {
		if err := config.SaveAPIKey(telecineCfgPath, initBase, report.ExtractedAPIKey); err != nil {
			return nil, fmt.Errorf("preserve api key in %q: %w", telecineCfgPath, err)
		}
	}

	return report, nil
}
