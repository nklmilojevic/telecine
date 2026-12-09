package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/prowlarrimport"
)

func runImportProwlarrCmd(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	lookupEnv func(string) (string, bool),
) int {
	opts, err := parseImportAppOptions("import-prowlarr", "prowlarr.db", args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "telecine import-prowlarr: %v\n", err)
		return 2
	}

	report, err := executeImportProwlarr(ctx, opts, lookupEnv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "telecine import-prowlarr: %v\n", err)
		return 1
	}

	if opts.jsonOutput {
		return writeImportJSONReport(stdout, stderr, "import-prowlarr", report)
	}

	_, _ = fmt.Fprint(stdout, prowlarrimport.FormatReportText(*report))
	return 0
}

func executeImportProwlarr(
	ctx context.Context,
	opts importAppOptions,
	lookupEnv func(string) (string, bool),
) (*prowlarrimport.Report, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}

	cfg, telecineCfgPath, err := resolveTelecineImportConfig(telecineImportPathOpts{
		telecineConfigPath: opts.telecineConfigPath,
		dataDir:            opts.dataDir,
		telecineDBPath:     opts.telecineDBPath,
		dryRun:             opts.dryRun,
		dataDirSet:         opts.dataDirSet,
		telecineDBPathSet:  opts.telecineDBPathSet,
	}, lookupEnv)
	if err != nil {
		return nil, err
	}

	fromDB, backupZip := opts.resolveSourcePaths()
	redactor := config.NewRedactor(cfg.Secrets()...)
	if opts.fromAPIKey != "" {
		redactor.AddSecrets(opts.fromAPIKey)
	}

	targetCfg := ""
	if !opts.dryRun {
		targetCfg = telecineCfgPath
	}

	report, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		FromDB:           fromDB,
		BackupZip:        backupZip,
		ConfigXML:        strings.TrimSpace(opts.configXMLPath),
		FromURL:          strings.TrimSpace(opts.fromURL),
		FromAPIKey:       strings.TrimSpace(opts.fromAPIKey),
		TargetDB:         cfg.DBPath,
		TargetConfigPath: targetCfg,
		PreserveAPIKey:   opts.preserveAPIKey,
		DryRun:           opts.dryRun,
		Redactor:         redactor,
	})
	if err != nil {
		return nil, err
	}

	if !opts.dryRun && opts.preserveAPIKey && report.APIKeyPreserved && report.ExtractedAPIKey != "" && telecineCfgPath != "" {
		if err := config.SaveAPIKey(telecineCfgPath, cfg, report.ExtractedAPIKey); err != nil {
			return nil, fmt.Errorf("preserve api key in %q: %w", telecineCfgPath, err)
		}
	}

	return report, nil
}
