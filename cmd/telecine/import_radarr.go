package main

import (
	"context"
	"encoding/json"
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
	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/store"
)

type importRadarrOptions struct {
	backupPath         string
	dbPath             string
	configFlag         string
	radarrConfigPath   string
	telecineConfigPath string
	url                string
	apiKey             string
	dataDir            string
	telecineDBPath     string
	preserveAPIKey     bool
	includeHistory     bool
	dryRun             bool
	skipMissingFiles   bool
	jsonOutput         bool

	dataDirSet        bool
	telecineDBPathSet bool
}

func runImportRadarrCmd(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	lookupEnv func(string) (string, bool),
) int {
	opts, err := parseImportRadarrOptions(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "telecine import-radarr: %v\n", err)
		return 2
	}

	report, err := executeImportRadarr(ctx, opts, lookupEnv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine import-radarr: %v\n", err)
		return 1
	}

	if opts.jsonOutput {
		return writeImportJSONReport(stdout, stderr, "import-radarr", report)
	}

	_, _ = fmt.Fprint(stdout, radarrimport.FormatReportText(report))
	return 0
}

func writeImportJSONReport(stdout, stderr io.Writer, cmdName string, report any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine %s: encode report: %v\n", cmdName, err)
		return 1
	}
	return 0
}

func parseImportRadarrOptions(args []string, stderr io.Writer) (importRadarrOptions, error) {
	var opts importRadarrOptions
	fs := flag.NewFlagSet("import-radarr", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.backupPath, "backup", "", "Path to Radarr backup zip (radarr_backup_*.zip)")
	fs.StringVar(&opts.dbPath, "db", "", "Path to offline Radarr radarr.db")
	fs.StringVar(&opts.configFlag, "config", "", "Path to Radarr config.xml or telecine config (.yaml/.toml)")
	fs.StringVar(&opts.radarrConfigPath, "radarr-config", "", "Path to Radarr config.xml (overrides --config for XML)")
	fs.StringVar(&opts.telecineConfigPath, "telecine-config", "", "Path to telecine config file (.yaml/.toml)")
	fs.StringVar(&opts.url, "url", "", "Live Radarr base URL (e.g. http://radarr:7878)")
	fs.StringVar(&opts.apiKey, "api-key", "", "Live Radarr API key")
	fs.StringVar(&opts.dataDir, "data-dir", "", "Telecine data directory override")
	fs.StringVar(&opts.telecineDBPath, "db-path", "", "Telecine SQLite database path override")
	fs.BoolVar(&opts.preserveAPIKey, "preserve-api-key", false, "Preserve Radarr ApiKey in telecine configuration")
	fs.BoolVar(&opts.includeHistory, "include-history", false, "Import Radarr history records")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "Preview migration without modifying telecine database or config")
	fs.BoolVar(&opts.skipMissingFiles, "skip-missing-files", false, "Confirm skipping the files a --dry-run lists as missing on disk: their rows are neither added nor updated")
	fs.BoolVar(&opts.jsonOutput, "json", false, "Emit structured JSON report")

	if err := fs.Parse(args); err != nil {
		return importRadarrOptions{}, err
	}
	if fs.NArg() > 0 {
		return importRadarrOptions{}, errors.New("unexpected positional arguments")
	}

	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "data-dir":
			opts.dataDirSet = true
		case "db-path":
			opts.telecineDBPathSet = true
		}
	})

	if trimmed := strings.TrimSpace(opts.configFlag); trimmed != "" {
		ext := strings.ToLower(filepath.Ext(trimmed))
		switch ext {
		case ".xml":
			if opts.radarrConfigPath == "" {
				opts.radarrConfigPath = trimmed
			}
		case ".toml", ".yaml", ".yml":
			if opts.telecineConfigPath == "" {
				opts.telecineConfigPath = trimmed
			}
		default:
			// Treat unknown extension alongside --db as Radarr config.xml if --telecine-config is unset.
			if opts.dbPath != "" && opts.radarrConfigPath == "" {
				opts.radarrConfigPath = trimmed
			} else if opts.telecineConfigPath == "" {
				opts.telecineConfigPath = trimmed
			}
		}
	}

	sources := 0
	if strings.TrimSpace(opts.backupPath) != "" {
		sources++
	}
	if strings.TrimSpace(opts.dbPath) != "" {
		sources++
	}
	if strings.TrimSpace(opts.url) != "" {
		sources++
	}
	if sources == 0 {
		return importRadarrOptions{}, errors.New("one of --backup, --db, or --url is required")
	}
	if sources > 1 {
		return importRadarrOptions{}, errors.New("only one of --backup, --db, or --url may be specified")
	}
	if strings.TrimSpace(opts.url) != "" && strings.TrimSpace(opts.apiKey) == "" {
		return importRadarrOptions{}, errors.New("--api-key is required with --url")
	}

	return opts, nil
}

type telecineImportPathOpts struct {
	telecineConfigPath string
	dataDir            string
	telecineDBPath     string
	dryRun             bool
	preserveAPIKey     bool
	dataDirSet         bool
	telecineDBPathSet  bool
	// beforeWrite, when set, runs before the destination's config is
	// written or its database or lock file created, with the destination's
	// config read without writing it; an error stops the import there.
	// With --preserve-api-key on a destination that has a lock file, it
	// runs after the serving lock and rotation checks; otherwise before
	// them. A dry run does not call it.
	beforeWrite func(readOnly config.Config) error
}

func prepareTelecineImportConfig(ctx context.Context, opts telecineImportPathOpts, lookupEnv func(string) (string, bool)) (config.Config, config.Config, string, func(), error) {
	beforeWrite := func(resolved config.Config) error {
		if opts.beforeWrite == nil {
			return nil
		}
		return opts.beforeWrite(resolved)
	}
	if opts.dryRun || !opts.preserveAPIKey {
		preflighted := !opts.dryRun && opts.beforeWrite != nil
		var resolved config.Config
		if preflighted {
			var err error
			resolved, _, _, err = resolveTelecineImportConfig(opts, lookupEnv, true, nil)
			if err != nil {
				return config.Config{}, config.Config{}, "", nil, err
			}
			if err := beforeWrite(resolved); err != nil {
				return config.Config{}, config.Config{}, "", nil, err
			}
		}
		var check func(config.Config) error
		if preflighted {
			check = sameDatabaseAs(resolved)
		}
		cfg, base, path, err := resolveTelecineImportConfig(opts, lookupEnv, opts.dryRun, check)
		if err != nil {
			return config.Config{}, config.Config{}, "", nil, err
		}
		return cfg, base, path, func() {}, nil
	}
	resolved, _, _, err := resolveTelecineImportConfig(opts, lookupEnv, true, nil)
	if err != nil {
		return config.Config{}, config.Config{}, "", nil, err
	}
	// Taking the serving lock of a fresh destination creates its folder
	// and lock file, which stay; so a destination without a lock file is
	// checked first. Any other is locked first, so a serving instance or a
	// pending key rotation refuses before the source is read.
	fresh := true
	if lockPath, err := servingLockPath(resolved.DBPath); err == nil {
		_, statErr := os.Lstat(lockPath)
		fresh = errors.Is(statErr, os.ErrNotExist)
	}
	if fresh {
		if err := beforeWrite(resolved); err != nil {
			return config.Config{}, config.Config{}, "", nil, err
		}
	}
	lock, err := lockServingDatabase(resolved.DBPath)
	if err != nil {
		return config.Config{}, config.Config{}, "", nil, fmt.Errorf("acquire serving lock before preserving API key: %w", err)
	}
	unlock := func() { _ = lock.Close() }
	if err := store.CheckNoPendingAPIKeyRotationInFile(ctx, resolved.DBPath); err != nil {
		unlock()
		return config.Config{}, config.Config{}, "", nil, fmt.Errorf("check target API key rotation: %w", err)
	}
	if !fresh {
		if err := beforeWrite(resolved); err != nil {
			unlock()
			return config.Config{}, config.Config{}, "", nil, err
		}
	}
	cfg, base, path, err := resolveTelecineImportConfig(opts, lookupEnv, false, sameDatabaseAs(resolved))
	if err != nil {
		unlock()
		return config.Config{}, config.Config{}, "", nil, err
	}
	return cfg, base, path, unlock, nil
}

// sameDatabaseAs refuses a destination config whose database is not the
// one checked before it is written.
func sameDatabaseAs(checked config.Config) func(config.Config) error {
	return func(cfg config.Config) error {
		if cfg.DBPath != checked.DBPath {
			return errors.New("database path changed during import setup; retry the import")
		}
		return nil
	}
}

func explicitImportInitConfig(opts telecineImportPathOpts) (config.InitOverrides, config.Config) {
	var init config.InitOverrides
	base := config.Default()
	if opts.dataDirSet {
		if d := strings.TrimSpace(opts.dataDir); d != "" {
			init.DataDir = d
			base.DataDir = d
		}
	}
	if opts.telecineDBPathSet {
		if db := strings.TrimSpace(opts.telecineDBPath); db != "" {
			init.DBPath = db
			base.DBPath = db
		}
	}
	return init, base
}

// resolveTelecineImportConfig resolves the destination's config. Unless
// readOnly, it initializes the config file, calling check, when set, with
// the effective config before the file is written.
func resolveTelecineImportConfig(opts telecineImportPathOpts, lookupEnv func(string) (string, bool), readOnly bool, check func(config.Config) error) (config.Config, config.Config, string, error) {
	serveOpts := serveOptions{
		configPath: opts.telecineConfigPath,
		configSet:  strings.TrimSpace(opts.telecineConfigPath) != "",
		dataDir:    opts.dataDir,
		dataDirSet: opts.dataDirSet,
	}
	initOverrides, initBase := explicitImportInitConfig(opts)

	// A dry run reads the config, env overrides included, and never
	// creates or changes its file.
	readOnly = readOnly || opts.dryRun
	withDBPath := func(cfg config.Config) config.Config {
		if opts.telecineDBPathSet && strings.TrimSpace(opts.telecineDBPath) != "" {
			cfg.DBPath = strings.TrimSpace(opts.telecineDBPath)
		}
		return cfg
	}
	var checkEffective func(config.Config) error
	if check != nil {
		checkEffective = func(cfg config.Config) error { return check(withDBPath(cfg)) }
	}
	cfg, resolvedPath, err := loadAndOverrideConfigChecked(serveOpts, lookupEnv, initOverrides, readOnly, checkEffective)
	if err != nil {
		return config.Config{}, config.Config{}, "", err
	}
	return withDBPath(cfg), initBase, resolvedPath, nil
}

func isZipFilePath(path string) bool {
	trimmed := strings.TrimSpace(path)
	if strings.EqualFold(filepath.Ext(trimmed), ".zip") {
		return true
	}
	f, err := os.Open(trimmed)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var sig [4]byte
	n, err := io.ReadFull(f, sig[:])
	return err == nil && n == 4 && sig[0] == 'P' && sig[1] == 'K' && sig[2] == 3 && sig[3] == 4
}

func executeImportRadarr(
	ctx context.Context,
	opts importRadarrOptions,
	lookupEnv func(string) (string, bool),
) (radarrimport.Report, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	impOpts := radarrimport.Options{
		BackupZipPath:  strings.TrimSpace(opts.backupPath),
		DBPath:         strings.TrimSpace(opts.dbPath),
		ConfigXMLPath:  strings.TrimSpace(opts.radarrConfigPath),
		URL:            strings.TrimSpace(opts.url),
		APIKey:         strings.TrimSpace(opts.apiKey),
		IncludeHistory: opts.includeHistory,
		PreserveAPIKey: opts.preserveAPIKey,
		DryRun:         opts.dryRun,

		SkipMissingFiles: opts.skipMissingFiles,
	}
	// The source is read once, before anything at the destination is
	// written: its missing files are checked from it, and the same
	// snapshot is applied.
	// Its errors are redacted of the destination's secrets too.
	var snap radarrimport.Snapshot
	readOnce := sync.OnceValue(func() (err error) {
		snap, err = radarrimport.ReadSnapshot(ctx, impOpts)
		return err
	})
	read := func(dest config.Config) error {
		return config.NewRedactor(append(dest.Secrets(), impOpts.APIKey)...).RedactError(readOnce())
	}
	// An import the missing files would refuse must not first write the
	// destination's config or create its database: it checks them first.
	var preview func(config.Config) error
	if !opts.dryRun && !opts.skipMissingFiles {
		preview = func(dest config.Config) error {
			if err := read(dest); err != nil {
				return err
			}
			missing, err := radarrimport.MissingFiles(snap, func() (bool, error) {
				ok, err := store.HasQualityProfileInFile(ctx, dest.DBPath, domain.MediaTypeMovie)
				// The destination's path may hold its secrets.
				return ok, config.NewRedactor(append(dest.Secrets(), impOpts.APIKey)...).RedactError(err)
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
		return radarrimport.Report{}, err
	}
	defer unlock()

	dbPath := cfg.DBPath
	if opts.dryRun {
		tmpDir, mkErr := os.MkdirTemp("", "telecine-dryrun-*")
		if mkErr != nil {
			return radarrimport.Report{}, fmt.Errorf("create temp dry-run dir: %w", mkErr)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }() //nolint:forbidigo // the dry run's own temp dir
		tmpDB := filepath.Join(tmpDir, "telecine.db")

		if strings.TrimSpace(dbPath) != "" {
			_, statErr := os.Stat(dbPath)
			switch {
			case statErr == nil:
				if snapErr := sqlitesnap.SnapshotConsistent(ctx, dbPath, tmpDB); snapErr != nil {
					return radarrimport.Report{}, fmt.Errorf("snapshot target DB for dry-run: %w", snapErr)
				}
			case errors.Is(statErr, os.ErrNotExist):
				// Target does not exist yet: preview against a fresh empty temp DB without touching cfg.DBPath.
			default:
				return radarrimport.Report{}, fmt.Errorf("inspect target DB %q: %w", dbPath, statErr)
			}
		}
		dbPath = tmpDB
	}

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return radarrimport.Report{}, fmt.Errorf("open telecine store: %w", err)
	}
	defer func() { _ = st.Close() }()

	if err := read(cfg); err != nil {
		return radarrimport.Report{}, err
	}
	report, err := radarrimport.ApplySnapshot(ctx, st, snap, impOpts)
	if err != nil {
		return radarrimport.Report{}, err
	}

	if opts.preserveAPIKey {
		if report.ExtractedAPIKey == "" {
			report.Warnings = append(report.Warnings, "--preserve-api-key was set, but no Radarr ApiKey was found in config.xml or live host config")
		} else if !opts.dryRun {
			if err := config.SaveAPIKey(telecineCfgPath, initBase, report.ExtractedAPIKey); err != nil {
				return radarrimport.Report{}, fmt.Errorf("preserve api key in %q: %w", telecineCfgPath, err)
			}
			report.PreservedAPIKey = true
		}
	}

	return report, nil
}
