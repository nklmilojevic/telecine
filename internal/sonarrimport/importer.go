package sonarrimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Run reads Sonarr data from the configured source (backup zip, sonarr.db, or live API)
// and applies it idempotently into the target Telecine store/DB (or simulates when opts.DryRun is true).
func Run(ctx context.Context, opts Options) (*Report, error) {
	opts.Redactor = opts.Redactor.Clone()
	opts.Redactor.AddSecrets(strings.TrimSpace(opts.FromAPIKey))
	// Reject identical source and target DB before opening any writer or running migrations.
	effectiveTargetPath := strings.TrimSpace(opts.TargetDB)
	if opts.TargetStore != nil {
		effectiveTargetPath = opts.TargetStore.Path()
	}
	if err := CheckSourceIsNotTarget(opts.FromDB, effectiveTargetPath); err != nil {
		return nil, redactErr(opts.Redactor, err)
	}

	var snap Snapshot
	var err error
	if opts.Snapshot != nil {
		snap = *opts.Snapshot
	} else if snap, err = readSnapshot(ctx, opts); err != nil {
		return nil, redactErr(opts.Redactor, err)
	}

	st := opts.TargetStore
	if st == nil {
		var cleanup func()
		st, cleanup, err = openTargetStore(ctx, opts)
		if err != nil {
			return nil, redactErr(opts.Redactor, err)
		}
		if cleanup != nil {
			defer cleanup()
		}
		defer func() { _ = st.Close() }()
	}

	rep, err := ApplySnapshot(ctx, st, snap, opts)
	if err != nil {
		return nil, redactErr(opts.Redactor, err)
	}
	return rep, nil
}

// CheckSourceIsNotTarget refuses a source Sonarr DB that is the target
// Telecine DB's file. Either path empty passes.
func CheckSourceIsNotTarget(fromDB, targetDB string) error {
	if strings.TrimSpace(fromDB) == "" || targetDB == "" {
		return nil
	}
	same, err := isSameSQLiteFile(fromDB, targetDB)
	if err != nil {
		return fmt.Errorf("compare source and target DB paths: %w", err)
	}
	if same {
		return errors.New("source Sonarr DB and target Telecine DB refer to the same file")
	}
	return nil
}

func isSameSQLiteFile(a, b string) (bool, error) {
	absA, err := filepath.Abs(a)
	if err != nil {
		return false, err
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return false, err
	}
	fiA, err := os.Stat(absA)
	if err != nil {
		return false, err
	}
	fiB, err := os.Stat(absB)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(fiA, fiB), nil
}

func openTargetStore(ctx context.Context, opts Options) (*store.Store, func(), error) {
	dbPath := strings.TrimSpace(opts.TargetDB)
	if opts.DryRun {
		return openDryRunTargetStore(ctx, dbPath)
	}

	if dbPath == "" {
		return nil, nil, errors.New("TargetDB or TargetStore must be specified")
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open target store %q: %w", dbPath, err)
	}
	return st, nil, nil
}

func openDryRunTargetStore(ctx context.Context, targetDBPath string) (*store.Store, func(), error) {
	tmpDir, err := os.MkdirTemp("", "telecine-sonarr-dryrun-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create dry-run temp dir: %w", err)
	}
	tmpDB := filepath.Join(tmpDir, "telecine-preview.db")

	if targetDBPath != "" {
		_, statErr := os.Stat(targetDBPath)
		switch {
		case statErr == nil:
			if err := sqlitesnap.SnapshotConsistent(ctx, targetDBPath, tmpDB); err != nil {
				_ = os.RemoveAll(tmpDir)
				return nil, nil, fmt.Errorf("snapshot target DB for dry-run: %w", err)
			}
		case errors.Is(statErr, os.ErrNotExist):
			// Target does not exist yet: preview against a fresh empty temp DB without touching targetDBPath.
		default:
			_ = os.RemoveAll(tmpDir)
			return nil, nil, fmt.Errorf("stat target db %q: %w", targetDBPath, statErr)
		}
	}

	st, err := store.Open(ctx, tmpDB)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, nil, fmt.Errorf("open dry-run store: %w", err)
	}
	return st, func() { _ = os.RemoveAll(tmpDir) }, nil
}

func readSnapshot(ctx context.Context, opts Options) (Snapshot, error) {
	sources := 0
	if strings.TrimSpace(opts.BackupZip) != "" {
		sources++
	}
	if strings.TrimSpace(opts.FromDB) != "" {
		sources++
	}
	if strings.TrimSpace(opts.FromURL) != "" {
		sources++
	}
	if sources == 0 {
		return Snapshot{}, errors.New("one of BackupZip, FromDB, or FromURL must be specified")
	}
	if sources > 1 {
		return Snapshot{}, errors.New("only one of BackupZip, FromDB, or FromURL may be specified")
	}

	switch {
	case strings.TrimSpace(opts.BackupZip) != "":
		return ReadBackupZip(ctx, opts.BackupZip, opts.ConfigXML)
	case strings.TrimSpace(opts.FromDB) != "":
		return ReadSQLiteDB(ctx, opts.FromDB, opts.ConfigXML)
	default:
		return readLiveAPI(ctx, opts.FromURL, opts.FromAPIKey, opts.HTTPClient, opts.Redactor)
	}
}

// ApplySnapshot applies an already-extracted Snapshot idempotently to st.
func ApplySnapshot(ctx context.Context, st *store.Store, snap Snapshot, opts Options) (*Report, error) {
	if st == nil {
		return nil, errors.New("store must not be nil")
	}

	var report Report
	if opts.DryRun {
		var err error
		report, err = applyWithQueries(ctx, st.ReadQueries(), snap, opts, true)
		if err != nil {
			return nil, err
		}
		if opts.PreserveAPIKey && strings.TrimSpace(snap.SonarrAPIKey) == "" {
			report.Warnings = append(report.Warnings, "PreserveAPIKey was set, but no Sonarr ApiKey was found in config.xml or live host config")
		}
		return &report, nil
	}

	if err := st.WithTx(ctx, func(q *sqlc.Queries) error {
		var err error
		report, err = applyWithQueries(ctx, q, snap, opts, false)
		return err
	}); err != nil {
		return nil, err
	}

	if opts.PreserveAPIKey {
		if strings.TrimSpace(snap.SonarrAPIKey) == "" {
			report.Warnings = append(report.Warnings, "PreserveAPIKey was set, but no Sonarr ApiKey was found in config.xml or live host config")
		} else {
			if targetCfg := strings.TrimSpace(opts.TargetConfigPath); targetCfg != "" {
				baseCfg := config.Default()
				if strings.TrimSpace(opts.TargetDB) != "" {
					baseCfg.DBPath = strings.TrimSpace(opts.TargetDB)
				}
				if err := config.SaveAPIKey(targetCfg, baseCfg, snap.SonarrAPIKey); err != nil {
					return nil, fmt.Errorf("preserve api key in %q: %w", targetCfg, err)
				}
			}
			report.APIKeyPreserved = true
		}
	}

	return &report, nil
}

type maskedFieldSet map[string]map[string]bool

func buildMaskedFieldSet(items []MaskedCredentialProvider) maskedFieldSet {
	out := make(maskedFieldSet)
	for _, it := range items {
		k := it.Kind + "\x00" + strings.TrimSpace(it.Name)
		fields := out[k]
		if fields == nil {
			fields = make(map[string]bool, len(it.MaskedFields))
			out[k] = fields
		}
		for _, f := range it.MaskedFields {
			fields[strings.ToLower(strings.TrimSpace(f))] = true
		}
	}
	return out
}

func (m maskedFieldSet) isMasked(kind, name, field string) bool {
	fields := m[kind+"\x00"+strings.TrimSpace(name)]
	if fields == nil {
		return false
	}
	return fields[strings.ToLower(strings.TrimSpace(field))]
}

func applyWithQueries(
	ctx context.Context,
	q *sqlc.Queries,
	snap Snapshot,
	opts Options,
	dryRun bool,
) (Report, error) {
	nowStr := time.Now().UTC().Format(time.RFC3339)

	skippedProviders := slices.Clone(snap.SkippedProviders)
	if skippedProviders == nil {
		skippedProviders = []SkippedProvider{}
	}
	maskedProviders := slices.Clone(snap.MaskedSecretFields)
	if maskedProviders == nil {
		maskedProviders = []MaskedCredentialProvider{}
	}

	report := Report{
		Source:             snap.Source,
		DryRun:             dryRun,
		ExtractedAPIKey:    snap.SonarrAPIKey,
		SkippedProviders:   skippedProviders,
		MaskedSecretFields: maskedProviders,
		Warnings:           slices.Clone(snap.Warnings),
	}

	// 1. RootFolders (media_type = 'series', deduped by cleaned path)
	if err := applyRootFolders(ctx, q, snap.RootFolders, nowStr, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 2. Tags (preserve IDs when empty, match by lowercase label)
	tagIDMap, err := applyTags(ctx, q, snap.Tags, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 3. TV NamingConfig -> setting key "tv_naming"
	if snap.Naming != nil {
		if err := applyTVNamingConfig(ctx, q, *snap.Naming, nowStr, dryRun, &report); err != nil {
			return Report{}, fmt.Errorf("import tv naming config: %w", err)
		}
	}

	// 4. QualityDefinitions (dedup by quality_id)
	if err := applyQualityDefinitions(ctx, q, snap.QualityDefinitions, dryRun); err != nil {
		return Report{}, err
	}

	// 5. CustomFormats (preserve IDs when empty, match by name)
	cfIDMap, cfNameMap, err := applyCustomFormats(ctx, q, snap.CustomFormats, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 6. QualityProfiles (preserve IDs when empty, match by name)
	qpIDMap, fallbackQPID, err := applyQualityProfiles(ctx, q, snap.QualityProfiles, cfIDMap, cfNameMap, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 7. Series Import Exclusions (series_import_exclusions, dedup by tvdb_id)
	if err := applyImportExclusions(ctx, q, snap.ImportExclusions, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 8. Series + Seasons + AltTitles + Tags (preserve IDs when empty, match by tvdb_id)
	seriesIDMap, seriesPathMap, seriesEmpty, err := applySeries(ctx, q, snap.Series, qpIDMap, fallbackQPID, tagIDMap, nowStr, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 9. EpisodeFiles (never touch media files on disk)
	efIDMap, skippedFileIDs, err := applyEpisodeFiles(ctx, q, &snap, seriesIDMap, seriesPathMap, seriesEmpty, opts.SkipMissingFiles, opts.ReviewedMissingFiles, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 10. Episodes (dedup by (series_id, season_number, episode_number), remap episode_file_id)
	episodeIDMap, err := applyEpisodes(ctx, q, snap.Episodes, seriesIDMap, efIDMap, skippedFileIDs, seriesEmpty, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 11. Providers (Indexers, DownloadClients, Notifications)
	maskedSet := buildMaskedFieldSet(snap.MaskedSecretFields)
	if err := applyIndexers(ctx, q, snap.Indexers, tagIDMap, maskedSet, dryRun, &report); err != nil {
		return Report{}, err
	}
	if err := applyDownloadClients(ctx, q, snap.DownloadClients, tagIDMap, maskedSet, dryRun, &report); err != nil {
		return Report{}, err
	}
	if err := applyNotifications(ctx, q, snap.Notifications, tagIDMap, maskedSet, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 12. Series Blocklist (series_blocklist)
	if err := applyBlocklist(ctx, q, snap.Blocklist, seriesIDMap, episodeIDMap, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 13. History (series/episode history via CreateSeriesHistory, never touching movie history)
	if err := applyHistory(ctx, q, snap.History, seriesIDMap, episodeIDMap, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 14. Preserve API key in host setting if row already exists
	if opts.PreserveAPIKey && !dryRun && strings.TrimSpace(snap.SonarrAPIKey) != "" {
		if err := syncHostSettingAPIKey(ctx, q, snap.SonarrAPIKey, nowStr); err != nil {
			return Report{}, err
		}
	}

	return report, nil
}

func applyRootFolders(
	ctx context.Context,
	q *sqlc.Queries,
	folders []domain.RootFolder,
	nowStr string,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListRootFolders(ctx)
	if err != nil {
		return fmt.Errorf("list root folders: %w", err)
	}
	existingByPath := make(map[string]sqlc.RootFolder, len(existingRows))
	for _, r := range existingRows {
		existingByPath[cleanPath(r.Path)] = r
	}

	seen := make(map[string]struct{}, len(folders))
	for _, rf := range folders {
		cp := cleanPath(rf.Path)
		if cp == "" {
			continue
		}
		if _, dup := seen[cp]; dup {
			continue
		}
		seen[cp] = struct{}{}
		report.Counts.RootFolders.Total++

		if _, ok := existingByPath[cp]; ok {
			report.Counts.RootFolders.Unchanged++
			continue
		}
		if !dryRun {
			created, cerr := q.CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
				Path:       cp,
				Accessible: 1,
				MediaType:  string(domain.MediaTypeSeries),
				CreatedAt:  nowStr,
				UpdatedAt:  nowStr,
			})
			if cerr != nil {
				return fmt.Errorf("create root folder %q: %w", cp, cerr)
			}
			existingByPath[cp] = created
		} else {
			existingByPath[cp] = sqlc.RootFolder{Path: cp, MediaType: string(domain.MediaTypeSeries)}
		}
		report.Counts.RootFolders.Created++
	}
	return nil
}

func applyTags(
	ctx context.Context,
	q *sqlc.Queries,
	tags []domain.Tag,
	dryRun bool,
	report *Report,
) (map[int64]int64, error) {
	existingRows, err := q.ListTags(ctx)
	if err != nil {
		return nil, fmt.Errorf("list tags: %w", err)
	}
	tagsEmpty := len(existingRows) == 0
	byLowerLabel := make(map[string]sqlc.Tag, len(existingRows))
	var maxID int64
	for _, r := range existingRows {
		byLowerLabel[strings.ToLower(strings.TrimSpace(r.Label))] = r
		if r.ID > maxID {
			maxID = r.ID
		}
	}

	idMap := make(map[int64]int64, len(tags))
	for _, t := range tags {
		label := strings.TrimSpace(t.Label)
		if label == "" {
			continue
		}
		report.Counts.Tags.Total++
		lower := strings.ToLower(label)
		if ex, ok := byLowerLabel[lower]; ok {
			idMap[t.ID] = ex.ID
			report.Counts.Tags.Unchanged++
			continue
		}

		var assignedID int64
		if dryRun {
			if tagsEmpty && t.ID > 0 {
				assignedID = t.ID
			} else {
				maxID++
				assignedID = maxID
			}
			byLowerLabel[lower] = sqlc.Tag{ID: assignedID, Label: label}
		} else if tagsEmpty && t.ID > 0 {
			created, cerr := q.InsertTagWithID(ctx, sqlc.InsertTagWithIDParams{
				ID:    t.ID,
				Label: label,
			})
			if cerr != nil {
				return nil, fmt.Errorf("insert tag %d (%q): %w", t.ID, label, cerr)
			}
			assignedID = created.ID
			byLowerLabel[lower] = created
		} else {
			created, cerr := q.CreateTag(ctx, label)
			if cerr != nil {
				return nil, fmt.Errorf("create tag %q: %w", label, cerr)
			}
			assignedID = created.ID
			byLowerLabel[lower] = created
		}
		idMap[t.ID] = assignedID
		report.Counts.Tags.Created++
	}
	return idMap, nil
}

func applyTVNamingConfig(
	ctx context.Context,
	q *sqlc.Queries,
	cfg domain.TVNamingConfig,
	nowStr string,
	dryRun bool,
	report *Report,
) error {
	report.Counts.NamingConfig.Total = 1
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	existing, err := q.GetSetting(ctx, "tv_naming")
	if err == nil {
		if strings.TrimSpace(existing.ValueJson) == string(encoded) {
			report.Counts.NamingConfig.Unchanged = 1
			return nil
		}
		if !dryRun {
			if _, uerr := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{
				Key:       "tv_naming",
				ValueJson: string(encoded),
				UpdatedAt: nowStr,
			}); uerr != nil {
				return uerr
			}
		}
		report.Counts.NamingConfig.Updated = 1
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !dryRun {
		if _, uerr := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{
			Key:       "tv_naming",
			ValueJson: string(encoded),
			UpdatedAt: nowStr,
		}); uerr != nil {
			return uerr
		}
	}
	report.Counts.NamingConfig.Created = 1
	return nil
}

func nullFloatPtrEqual(nf sql.NullFloat64, ptr *float64) bool {
	if !nf.Valid && ptr == nil {
		return true
	}
	if nf.Valid != (ptr != nil) {
		return false
	}
	return nf.Float64 == *ptr
}

func toNullFloat64(ptr *float64) sql.NullFloat64 {
	if ptr == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *ptr, Valid: true}
}

func applyQualityDefinitions(
	ctx context.Context,
	q *sqlc.Queries,
	defs []domain.QualityDefinition,
	dryRun bool,
) error {
	if len(defs) == 0 {
		return nil
	}
	existingRows, err := q.ListQualityDefinitions(ctx)
	if err != nil {
		return fmt.Errorf("list quality definitions: %w", err)
	}
	byQualityID := make(map[int64]sqlc.QualityDefinition, len(existingRows))
	for _, r := range existingRows {
		byQualityID[r.QualityID] = r
	}

	for _, d := range defs {
		qID := int64(d.Quality.ID)
		ex, exists := byQualityID[qID]
		if exists &&
			ex.Title == d.Title &&
			ex.GroupName == d.GroupName &&
			ex.Weight == int64(d.Weight) &&
			ex.MinSize == d.MinSize &&
			nullFloatPtrEqual(ex.MaxSize, d.MaxSize) &&
			nullFloatPtrEqual(ex.PreferredSize, d.PreferredSize) {
			continue
		}
		if !dryRun {
			saved, uerr := q.UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
				QualityID:     qID,
				Title:         d.Title,
				GroupName:     d.GroupName,
				Weight:        int64(d.Weight),
				MinSize:       d.MinSize,
				MaxSize:       toNullFloat64(d.MaxSize),
				PreferredSize: toNullFloat64(d.PreferredSize),
			})
			if uerr != nil {
				return fmt.Errorf("upsert quality definition %d: %w", qID, uerr)
			}
			byQualityID[qID] = saved
		}
	}
	return nil
}

func applyCustomFormats(
	ctx context.Context,
	q *sqlc.Queries,
	cfs []domain.CustomFormat,
	dryRun bool,
	report *Report,
) (map[int64]int64, map[int64]string, error) {
	allRows, err := q.ListCustomFormats(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list custom formats: %w", err)
	}
	cfsEmpty := len(allRows) == 0
	existingRows, err := q.ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil {
		return nil, nil, fmt.Errorf("list series custom formats: %w", err)
	}
	byName := make(map[string]sqlc.CustomFormat, len(existingRows))
	nameMap := make(map[int64]string, len(existingRows))
	var maxID int64
	for _, r := range allRows {
		if r.ID > maxID {
			maxID = r.ID
		}
	}
	for _, r := range existingRows {
		byName[r.Name] = r
		nameMap[r.ID] = r.Name
	}

	idMap := make(map[int64]int64, len(cfs))
	for _, cf := range cfs {
		name := strings.TrimSpace(cf.Name)
		if name == "" {
			report.Counts.CustomFormats.Total++
			report.Counts.CustomFormats.Skipped++
			continue
		}
		report.Counts.CustomFormats.Total++
		specs := cf.Specifications
		if specs == nil {
			specs = []domain.CustomFormatSpecification{}
		}
		specsJSON, merr := json.Marshal(specs)
		if merr != nil {
			return nil, nil, fmt.Errorf("marshal custom format %q specs: %w", name, merr)
		}
		inc := boolToInt64(cf.IncludeCustomFormatWhenRenaming)

		if ex, ok := byName[name]; ok {
			idMap[cf.ID] = ex.ID
			nameMap[ex.ID] = ex.Name
			if ex.IncludeCustomFormatWhenRenaming == inc && ex.SpecificationsJson == string(specsJSON) {
				report.Counts.CustomFormats.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateCustomFormat(ctx, sqlc.UpdateCustomFormatParams{
					ID:                              ex.ID,
					Name:                            name,
					IncludeCustomFormatWhenRenaming: inc,
					SpecificationsJson:              string(specsJSON),
				})
				if uerr != nil {
					return nil, nil, fmt.Errorf("update custom format %q: %w", name, uerr)
				}
				byName[name] = upd
			}
			report.Counts.CustomFormats.Updated++
			continue
		}

		var assignedID int64
		if dryRun {
			if cfsEmpty && cf.ID > 0 {
				assignedID = cf.ID
			} else {
				maxID++
				assignedID = maxID
			}
			byName[name] = sqlc.CustomFormat{
				ID:                              assignedID,
				Name:                            name,
				IncludeCustomFormatWhenRenaming: inc,
				SpecificationsJson:              string(specsJSON),
			}
		} else if cfsEmpty && cf.ID > 0 {
			created, cerr := q.InsertCustomFormatWithIDAndMediaType(ctx, sqlc.InsertCustomFormatWithIDAndMediaTypeParams{
				ID:                              cf.ID,
				Name:                            name,
				MediaType:                       string(domain.MediaTypeSeries),
				IncludeCustomFormatWhenRenaming: inc,
				SpecificationsJson:              string(specsJSON),
			})
			if cerr != nil {
				return nil, nil, fmt.Errorf("insert custom format %d (%q): %w", cf.ID, name, cerr)
			}
			assignedID = created.ID
			byName[name] = created
		} else {
			created, cerr := q.CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
				Name:                            name,
				MediaType:                       string(domain.MediaTypeSeries),
				IncludeCustomFormatWhenRenaming: inc,
				SpecificationsJson:              string(specsJSON),
			})
			if cerr != nil {
				return nil, nil, fmt.Errorf("create custom format %q: %w", name, cerr)
			}
			assignedID = created.ID
			byName[name] = created
		}
		idMap[cf.ID] = assignedID
		nameMap[assignedID] = name
		report.Counts.CustomFormats.Created++
	}
	return idMap, nameMap, nil
}

func applyQualityProfiles(
	ctx context.Context,
	q *sqlc.Queries,
	profiles []domain.QualityProfile,
	cfIDMap map[int64]int64,
	cfNameMap map[int64]string,
	dryRun bool,
	report *Report,
) (map[int64]int64, int64, error) {
	allRows, err := q.ListQualityProfiles(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list quality profiles: %w", err)
	}
	qpsEmpty := len(allRows) == 0
	existingRows, err := q.ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil {
		return nil, 0, fmt.Errorf("list series quality profiles: %w", err)
	}
	byName := make(map[string]sqlc.QualityProfile, len(existingRows))
	var maxID, fallbackID int64
	for _, r := range allRows {
		if r.ID > maxID {
			maxID = r.ID
		}
	}
	for _, r := range existingRows {
		byName[r.Name] = r
		if fallbackID == 0 {
			fallbackID = r.ID
		}
	}

	idMap := make(map[int64]int64, len(profiles))
	for _, qp := range profiles {
		name := strings.TrimSpace(qp.Name)
		if name == "" {
			report.Counts.QualityProfiles.Total++
			report.Counts.QualityProfiles.Skipped++
			continue
		}
		report.Counts.QualityProfiles.Total++

		items := qp.Items
		if items == nil {
			items = []domain.QualityProfileItem{}
		}
		itemsJSON, merr := json.Marshal(items)
		if merr != nil {
			return nil, 0, fmt.Errorf("marshal quality profile %q items: %w", name, merr)
		}

		remappedFormats := make([]domain.ProfileFormatItem, 0, len(qp.FormatItems))
		seenCF := make(map[int64]struct{}, len(qp.FormatItems))
		for _, fi := range qp.FormatItems {
			mappedCFID, ok := cfIDMap[fi.FormatID]
			if !ok {
				continue
			}
			if _, dup := seenCF[mappedCFID]; dup {
				continue
			}
			seenCF[mappedCFID] = struct{}{}
			remappedFormats = append(remappedFormats, domain.ProfileFormatItem{
				FormatID:   mappedCFID,
				FormatName: cfNameMap[mappedCFID],
				Score:      fi.Score,
			})
		}
		formatJSON, merr := json.Marshal(remappedFormats)
		if merr != nil {
			return nil, 0, fmt.Errorf("marshal quality profile %q format items: %w", name, merr)
		}

		langID := int64(qp.Language.ID)
		if qp.Language.ID == 0 && qp.Language.Name == "" {
			langID = int64(domain.LanguageOriginal.ID)
		}
		upgAllowed := boolToInt64(qp.UpgradeAllowed)

		if ex, ok := byName[name]; ok {
			idMap[qp.ID] = ex.ID
			if fallbackID == 0 {
				fallbackID = ex.ID
			}
			if ex.UpgradeAllowed == upgAllowed &&
				ex.Cutoff == int64(qp.Cutoff) &&
				ex.ItemsJson == string(itemsJSON) &&
				ex.MinFormatScore == int64(qp.MinFormatScore) &&
				ex.CutoffFormatScore == int64(qp.CutoffFormatScore) &&
				ex.MinUpgradeFormatScore == int64(qp.MinUpgradeFormatScore) &&
				ex.FormatItemsJson == string(formatJSON) &&
				ex.LanguageID == langID {
				report.Counts.QualityProfiles.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateQualityProfile(ctx, sqlc.UpdateQualityProfileParams{
					ID:                    ex.ID,
					Name:                  name,
					UpgradeAllowed:        upgAllowed,
					Cutoff:                int64(qp.Cutoff),
					ItemsJson:             string(itemsJSON),
					MinFormatScore:        int64(qp.MinFormatScore),
					CutoffFormatScore:     int64(qp.CutoffFormatScore),
					MinUpgradeFormatScore: int64(qp.MinUpgradeFormatScore),
					FormatItemsJson:       string(formatJSON),
					LanguageID:            langID,
				})
				if uerr != nil {
					return nil, 0, fmt.Errorf("update quality profile %q: %w", name, uerr)
				}
				byName[name] = upd
			}
			report.Counts.QualityProfiles.Updated++
			continue
		}

		var assignedID int64
		if dryRun {
			if qpsEmpty && qp.ID > 0 {
				assignedID = qp.ID
			} else {
				maxID++
				assignedID = maxID
			}
			byName[name] = sqlc.QualityProfile{ID: assignedID, Name: name}
		} else if qpsEmpty && qp.ID > 0 {
			created, cerr := q.InsertQualityProfileWithIDAndMediaType(ctx, sqlc.InsertQualityProfileWithIDAndMediaTypeParams{
				ID:                    qp.ID,
				Name:                  name,
				MediaType:             string(domain.MediaTypeSeries),
				UpgradeAllowed:        upgAllowed,
				Cutoff:                int64(qp.Cutoff),
				ItemsJson:             string(itemsJSON),
				MinFormatScore:        int64(qp.MinFormatScore),
				CutoffFormatScore:     int64(qp.CutoffFormatScore),
				MinUpgradeFormatScore: int64(qp.MinUpgradeFormatScore),
				FormatItemsJson:       string(formatJSON),
				LanguageID:            langID,
			})
			if cerr != nil {
				return nil, 0, fmt.Errorf("insert quality profile %d (%q): %w", qp.ID, name, cerr)
			}
			assignedID = created.ID
			byName[name] = created
		} else {
			created, cerr := q.CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
				Name:                  name,
				MediaType:             string(domain.MediaTypeSeries),
				UpgradeAllowed:        upgAllowed,
				Cutoff:                int64(qp.Cutoff),
				ItemsJson:             string(itemsJSON),
				MinFormatScore:        int64(qp.MinFormatScore),
				CutoffFormatScore:     int64(qp.CutoffFormatScore),
				MinUpgradeFormatScore: int64(qp.MinUpgradeFormatScore),
				FormatItemsJson:       string(formatJSON),
				LanguageID:            langID,
			})
			if cerr != nil {
				return nil, 0, fmt.Errorf("create quality profile %q: %w", name, cerr)
			}
			assignedID = created.ID
			byName[name] = created
		}
		if fallbackID == 0 {
			fallbackID = assignedID
		}
		idMap[qp.ID] = assignedID
		report.Counts.QualityProfiles.Created++
	}
	return idMap, fallbackID, nil
}

func applyImportExclusions(
	ctx context.Context,
	q *sqlc.Queries,
	exclusions []domain.SeriesImportExclusion,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListSeriesImportExclusions(ctx)
	if err != nil {
		return fmt.Errorf("list series import exclusions: %w", err)
	}
	exEmpty := len(existingRows) == 0
	byTVDB := make(map[int64]sqlc.SeriesImportExclusion, len(existingRows))
	for _, r := range existingRows {
		byTVDB[r.TvdbID] = r
	}

	seen := make(map[int64]struct{}, len(exclusions))
	for _, ex := range exclusions {
		tvdbID := int64(ex.TVDBID)
		if tvdbID <= 0 {
			continue
		}
		if _, dup := seen[tvdbID]; dup {
			continue
		}
		seen[tvdbID] = struct{}{}
		report.Counts.ImportExclusions.Total++

		if row, ok := byTVDB[tvdbID]; ok {
			if row.Title == ex.Title {
				report.Counts.ImportExclusions.Unchanged++
				continue
			}
			if !dryRun {
				if derr := q.DeleteSeriesImportExclusion(ctx, row.ID); derr != nil {
					return fmt.Errorf("delete series import exclusion %d: %w", tvdbID, derr)
				}
				upd, uerr := q.InsertSeriesImportExclusionWithID(ctx, sqlc.InsertSeriesImportExclusionWithIDParams{
					ID:     row.ID,
					TvdbID: tvdbID,
					Title:  ex.Title,
				})
				if uerr != nil {
					return fmt.Errorf("update series import exclusion %d: %w", tvdbID, uerr)
				}
				byTVDB[tvdbID] = upd
			}
			report.Counts.ImportExclusions.Updated++
			continue
		}

		if !dryRun {
			var (
				created sqlc.SeriesImportExclusion
				cerr    error
			)
			if exEmpty && ex.ID > 0 {
				created, cerr = q.InsertSeriesImportExclusionWithID(ctx, sqlc.InsertSeriesImportExclusionWithIDParams{
					ID:     ex.ID,
					TvdbID: tvdbID,
					Title:  ex.Title,
				})
			} else {
				created, cerr = q.CreateSeriesImportExclusion(ctx, sqlc.CreateSeriesImportExclusionParams{
					TvdbID: tvdbID,
					Title:  ex.Title,
				})
			}
			if cerr != nil {
				return fmt.Errorf("create series import exclusion %d: %w", tvdbID, cerr)
			}
			byTVDB[tvdbID] = created
		}
		report.Counts.ImportExclusions.Created++
	}
	return nil
}

func applySeries(
	ctx context.Context,
	q *sqlc.Queries,
	seriesList []domain.Series,
	qpIDMap map[int64]int64,
	fallbackQPID int64,
	tagIDMap map[int64]int64,
	nowStr string,
	dryRun bool,
	report *Report,
) (map[int64]int64, map[int64]string, bool, error) {
	existingRows, err := q.ListSeries(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("list series: %w", err)
	}
	seriesEmpty := len(existingRows) == 0
	byTVDB := make(map[int64]sqlc.Series, len(existingRows))
	var maxID int64
	for _, r := range existingRows {
		byTVDB[r.TvdbID] = r
		if r.ID > maxID {
			maxID = r.ID
		}
	}

	existingTagsRows, err := q.ListAllSeriesTags(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("list all series tags: %w", err)
	}
	existingSeriesTags := make(map[int64][]int64)
	for _, st := range existingTagsRows {
		existingSeriesTags[st.SeriesID] = append(existingSeriesTags[st.SeriesID], st.TagID)
	}

	existingAltRows, err := q.ListAllSeriesAltTitles(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("list all series alt titles: %w", err)
	}
	existingAlts := make(map[int64][]sqlc.SeriesAltTitle)
	for _, at := range existingAltRows {
		existingAlts[at.SeriesID] = append(existingAlts[at.SeriesID], at)
	}

	existingSeasonRows, err := q.ListAllSeasons(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("list all seasons: %w", err)
	}
	existingSeasons := make(map[int64]map[int64]sqlc.Season)
	for _, s := range existingSeasonRows {
		m := existingSeasons[s.SeriesID]
		if m == nil {
			m = make(map[int64]sqlc.Season)
			existingSeasons[s.SeriesID] = m
		}
		m[s.SeasonNumber] = s
	}

	idMap := make(map[int64]int64, len(seriesList))
	pathMap := make(map[int64]string, len(seriesList))
	usedIDs := make(map[int64]struct{}, len(existingRows))
	for _, r := range existingRows {
		usedIDs[r.ID] = struct{}{}
	}

	for _, s := range seriesList {
		report.Counts.Series.Total++
		if s.TVDBID <= 0 {
			report.Counts.Series.Skipped++
			continue
		}

		mappedQPID, ok := qpIDMap[s.QualityProfileID]
		if !ok {
			mappedQPID = fallbackQPID
		}
		if mappedQPID <= 0 {
			report.Counts.Series.Skipped++
			report.Warnings = append(report.Warnings, fmt.Sprintf("series %q (tvdbId=%d): no quality profile available, skipping", s.Title, s.TVDBID))
			continue
		}

		cleanTitle := strings.TrimSpace(s.CleanTitle)
		if cleanTitle == "" {
			cleanTitle = organizer.CleanTitle(s.Title)
		}
		sortTitle := strings.TrimSpace(s.SortTitle)
		if sortTitle == "" {
			sortTitle = strings.ToLower(strings.TrimSpace(s.Title))
		}

		genres := s.Genres
		if genres == nil {
			genres = []string{}
		}
		genresJSON, _ := json.Marshal(genres)
		ratingsJSON, _ := json.Marshal(s.Ratings)
		images := s.Images
		if images == nil {
			images = []domain.Image{}
		}
		imagesJSON, _ := json.Marshal(images)

		origLangID := int64(s.OriginalLanguage.ID)
		if origLangID == 0 && s.OriginalLanguage.Name == "" {
			origLangID = int64(domain.LanguageEnglish.ID)
		}
		status := s.Status
		if !status.Valid() {
			status = domain.SeriesStatusContinuing
		}
		seriesType := s.SeriesType
		if !seriesType.Valid() {
			seriesType = domain.SeriesTypeStandard
		}

		addedAt := nowStr
		if !s.AddedAt.IsZero() {
			addedAt = s.AddedAt.UTC().Format(time.RFC3339)
		}
		firstAired := toNullTimeStr(s.FirstAired)
		lastSync := toNullTimeStr(s.LastInfoSync)
		monitored := boolToInt64(s.Monitored)
		seasonFolder := boolToInt64(s.SeasonFolder)
		useScene := boolToInt64(s.UseSceneNumbering)
		remappedTags := remapTagIDs(s.Tags, tagIDMap)

		var telecineSeriesID int64
		if ex, exists := byTVDB[int64(s.TVDBID)]; exists {
			telecineSeriesID = ex.ID
			idMap[s.ID] = telecineSeriesID
			pathMap[telecineSeriesID] = s.Path

			sameSeries := ex.TmdbID == int64(s.TMDBID) &&
				ex.ImdbID == s.IMDbID &&
				ex.TvmazeID == int64(s.TVMazeID) &&
				ex.Title == s.Title &&
				ex.OriginalTitle == s.OriginalTitle &&
				ex.SortTitle == sortTitle &&
				ex.CleanTitle == cleanTitle &&
				ex.TitleSlug == s.TitleSlug &&
				ex.Year == int64(s.Year) &&
				ex.Overview == s.Overview &&
				ex.Runtime == int64(s.Runtime) &&
				ex.Network == s.Network &&
				ex.AirTime == s.AirTime &&
				ex.Certification == s.Certification &&
				ex.Status == string(status) &&
				ex.SeriesType == string(seriesType) &&
				ex.Monitored == monitored &&
				ex.SeasonFolder == seasonFolder &&
				ex.UseSceneNumbering == useScene &&
				ex.Path == s.Path &&
				ex.RootFolderPath == s.RootFolderPath &&
				ex.QualityProfileID == mappedQPID &&
				ex.OriginalLanguageID == origLangID &&
				ex.GenresJson == string(genresJSON) &&
				ex.RatingsJson == string(ratingsJSON) &&
				ex.ImagesJson == string(imagesJSON) &&
				ex.FirstAired == firstAired &&
				ex.LastInfoSync == lastSync

			tagsChanged := !slices.Equal(existingSeriesTags[telecineSeriesID], remappedTags)

			if sameSeries && !tagsChanged {
				report.Counts.Series.Unchanged++
			} else {
				if !dryRun && !sameSeries {
					if _, uerr := q.UpdateSeries(ctx, sqlc.UpdateSeriesParams{
						ID:                 telecineSeriesID,
						TmdbID:             int64(s.TMDBID),
						ImdbID:             s.IMDbID,
						TvmazeID:           int64(s.TVMazeID),
						Title:              s.Title,
						OriginalTitle:      s.OriginalTitle,
						SortTitle:          sortTitle,
						CleanTitle:         cleanTitle,
						TitleSlug:          s.TitleSlug,
						Year:               int64(s.Year),
						Overview:           s.Overview,
						Runtime:            int64(s.Runtime),
						Network:            s.Network,
						AirTime:            s.AirTime,
						Certification:      s.Certification,
						Status:             string(status),
						SeriesType:         string(seriesType),
						Monitored:          monitored,
						SeasonFolder:       seasonFolder,
						UseSceneNumbering:  useScene,
						Path:               s.Path,
						RootFolderPath:     s.RootFolderPath,
						QualityProfileID:   mappedQPID,
						OriginalLanguageID: origLangID,
						GenresJson:         string(genresJSON),
						RatingsJson:        string(ratingsJSON),
						ImagesJson:         string(imagesJSON),
						FirstAired:         firstAired,
						LastInfoSync:       lastSync,
					}); uerr != nil {
						return nil, nil, seriesEmpty, fmt.Errorf("update series %d (%q): %w", s.TVDBID, s.Title, uerr)
					}
				}
				if !dryRun && tagsChanged {
					if err := q.ClearSeriesTags(ctx, telecineSeriesID); err != nil {
						return nil, nil, seriesEmpty, fmt.Errorf("clear series %d tags: %w", telecineSeriesID, err)
					}
					for _, tid := range remappedTags {
						if err := q.AddSeriesTag(ctx, sqlc.AddSeriesTagParams{SeriesID: telecineSeriesID, TagID: tid}); err != nil {
							return nil, nil, seriesEmpty, fmt.Errorf("add series %d tag %d: %w", telecineSeriesID, tid, err)
						}
					}
				}
				report.Counts.Series.Updated++
			}

			if err := syncSeasons(ctx, q, telecineSeriesID, s.Seasons, existingSeasons[telecineSeriesID], dryRun, report); err != nil {
				return nil, nil, seriesEmpty, err
			}
			if err := syncSeriesAltTitles(ctx, q, telecineSeriesID, s.AlternateTitles, existingAlts[telecineSeriesID], dryRun); err != nil {
				return nil, nil, seriesEmpty, err
			}
			continue
		}

		// Create new series
		_, idAlreadyUsed := usedIDs[s.ID]
		useExplicitID := seriesEmpty && s.ID > 0 && !idAlreadyUsed
		if dryRun {
			if useExplicitID {
				telecineSeriesID = s.ID
			} else {
				maxID++
				telecineSeriesID = maxID
			}
			usedIDs[telecineSeriesID] = struct{}{}
		} else if useExplicitID {
			created, cerr := q.InsertSeriesWithID(ctx, sqlc.InsertSeriesWithIDParams{
				ID:                 s.ID,
				TvdbID:             int64(s.TVDBID),
				TmdbID:             int64(s.TMDBID),
				ImdbID:             s.IMDbID,
				TvmazeID:           int64(s.TVMazeID),
				Title:              s.Title,
				OriginalTitle:      s.OriginalTitle,
				SortTitle:          sortTitle,
				CleanTitle:         cleanTitle,
				TitleSlug:          s.TitleSlug,
				Year:               int64(s.Year),
				Overview:           s.Overview,
				Runtime:            int64(s.Runtime),
				Network:            s.Network,
				AirTime:            s.AirTime,
				Certification:      s.Certification,
				Status:             string(status),
				SeriesType:         string(seriesType),
				Monitored:          monitored,
				SeasonFolder:       seasonFolder,
				UseSceneNumbering:  useScene,
				Path:               s.Path,
				RootFolderPath:     s.RootFolderPath,
				QualityProfileID:   mappedQPID,
				OriginalLanguageID: origLangID,
				GenresJson:         string(genresJSON),
				RatingsJson:        string(ratingsJSON),
				ImagesJson:         string(imagesJSON),
				FirstAired:         firstAired,
				AddedAt:            addedAt,
				LastInfoSync:       lastSync,
			})
			if cerr != nil {
				return nil, nil, seriesEmpty, fmt.Errorf("insert series %d (%q): %w", s.ID, s.Title, cerr)
			}
			telecineSeriesID = created.ID
			byTVDB[int64(s.TVDBID)] = created
			usedIDs[telecineSeriesID] = struct{}{}
		} else {
			created, cerr := q.CreateSeries(ctx, sqlc.CreateSeriesParams{
				TvdbID:             int64(s.TVDBID),
				TmdbID:             int64(s.TMDBID),
				ImdbID:             s.IMDbID,
				TvmazeID:           int64(s.TVMazeID),
				Title:              s.Title,
				OriginalTitle:      s.OriginalTitle,
				SortTitle:          sortTitle,
				CleanTitle:         cleanTitle,
				TitleSlug:          s.TitleSlug,
				Year:               int64(s.Year),
				Overview:           s.Overview,
				Runtime:            int64(s.Runtime),
				Network:            s.Network,
				AirTime:            s.AirTime,
				Certification:      s.Certification,
				Status:             string(status),
				SeriesType:         string(seriesType),
				Monitored:          monitored,
				SeasonFolder:       seasonFolder,
				UseSceneNumbering:  useScene,
				Path:               s.Path,
				RootFolderPath:     s.RootFolderPath,
				QualityProfileID:   mappedQPID,
				OriginalLanguageID: origLangID,
				GenresJson:         string(genresJSON),
				RatingsJson:        string(ratingsJSON),
				ImagesJson:         string(imagesJSON),
				FirstAired:         firstAired,
				AddedAt:            addedAt,
				LastInfoSync:       lastSync,
			})
			if cerr != nil {
				return nil, nil, seriesEmpty, fmt.Errorf("create series tvdbId=%d (%q): %w", s.TVDBID, s.Title, cerr)
			}
			telecineSeriesID = created.ID
			byTVDB[int64(s.TVDBID)] = created
			usedIDs[telecineSeriesID] = struct{}{}
		}

		if !dryRun {
			for _, tid := range remappedTags {
				if err := q.AddSeriesTag(ctx, sqlc.AddSeriesTagParams{SeriesID: telecineSeriesID, TagID: tid}); err != nil {
					return nil, nil, seriesEmpty, fmt.Errorf("add series %d tag %d: %w", telecineSeriesID, tid, err)
				}
			}
		}

		idMap[s.ID] = telecineSeriesID
		pathMap[telecineSeriesID] = s.Path
		report.Counts.Series.Created++

		if err := syncSeasons(ctx, q, telecineSeriesID, s.Seasons, nil, dryRun, report); err != nil {
			return nil, nil, seriesEmpty, err
		}
		if err := syncSeriesAltTitles(ctx, q, telecineSeriesID, s.AlternateTitles, nil, dryRun); err != nil {
			return nil, nil, seriesEmpty, err
		}
	}

	return idMap, pathMap, seriesEmpty, nil
}

func syncSeasons(
	ctx context.Context,
	q *sqlc.Queries,
	seriesID int64,
	incoming []domain.Season,
	existing map[int64]sqlc.Season,
	dryRun bool,
	report *Report,
) error {
	seen := make(map[int]struct{}, len(incoming))
	for _, sn := range incoming {
		if _, dup := seen[sn.SeasonNumber]; dup {
			continue
		}
		seen[sn.SeasonNumber] = struct{}{}
		report.Counts.Seasons.Total++
		mon := boolToInt64(sn.Monitored)

		if existing != nil {
			if ex, ok := existing[int64(sn.SeasonNumber)]; ok {
				if ex.Monitored == mon {
					report.Counts.Seasons.Unchanged++
					continue
				}
				if !dryRun {
					if _, uerr := q.UpsertSeason(ctx, sqlc.UpsertSeasonParams{
						SeriesID:     seriesID,
						SeasonNumber: int64(sn.SeasonNumber),
						Monitored:    mon,
					}); uerr != nil {
						return fmt.Errorf("upsert season %d for series %d: %w", sn.SeasonNumber, seriesID, uerr)
					}
				}
				report.Counts.Seasons.Updated++
				continue
			}
		}

		if !dryRun {
			if _, cerr := q.UpsertSeason(ctx, sqlc.UpsertSeasonParams{
				SeriesID:     seriesID,
				SeasonNumber: int64(sn.SeasonNumber),
				Monitored:    mon,
			}); cerr != nil {
				return fmt.Errorf("create season %d for series %d: %w", sn.SeasonNumber, seriesID, cerr)
			}
		}
		report.Counts.Seasons.Created++
	}
	return nil
}

func syncSeriesAltTitles(
	ctx context.Context,
	q *sqlc.Queries,
	seriesID int64,
	incoming []domain.SeriesAltTitle,
	existing []sqlc.SeriesAltTitle,
	dryRun bool,
) error {
	type altKey struct {
		title      string
		cleanTitle string
		season     sql.NullInt64
		scene      sql.NullInt64
	}
	deduped := make([]altKey, 0, len(incoming))
	seen := make(map[altKey]struct{}, len(incoming))
	for _, at := range incoming {
		trimmed := strings.TrimSpace(at.Title)
		if trimmed == "" {
			continue
		}
		clean := strings.TrimSpace(at.CleanTitle)
		if clean == "" {
			clean = organizer.CleanTitle(trimmed)
		}
		k := altKey{
			title:      trimmed,
			cleanTitle: clean,
			season:     toNullInt64(at.SeasonNumber),
			scene:      toNullInt64(at.SceneSeasonNumber),
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		deduped = append(deduped, k)
	}

	existingKeys := make([]altKey, 0, len(existing))
	for _, ex := range existing {
		existingKeys = append(existingKeys, altKey{
			title:      ex.Title,
			cleanTitle: ex.CleanTitle,
			season:     ex.SeasonNumber,
			scene:      ex.SceneSeasonNumber,
		})
	}
	if len(deduped) == len(existingKeys) && slices.Equal(deduped, existingKeys) {
		return nil
	}
	if !dryRun {
		if len(existing) > 0 {
			if err := q.DeleteSeriesAltTitlesBySeries(ctx, seriesID); err != nil {
				return fmt.Errorf("delete alt titles for series %d: %w", seriesID, err)
			}
		}
		for _, k := range deduped {
			if _, err := q.AddSeriesAltTitle(ctx, sqlc.AddSeriesAltTitleParams{
				SeriesID:          seriesID,
				Title:             k.title,
				CleanTitle:        k.cleanTitle,
				SeasonNumber:      k.season,
				SceneSeasonNumber: k.scene,
			}); err != nil {
				return fmt.Errorf("add alt title for series %d: %w", seriesID, err)
			}
		}
	}
	return nil
}

func applyEpisodeFiles(
	ctx context.Context,
	q *sqlc.Queries,
	snap *Snapshot,
	seriesIDMap map[int64]int64,
	seriesPathMap map[int64]string,
	seriesEmpty bool,
	skipMissing bool,
	reviewed string,
	dryRun bool,
	report *Report,
) (idMap map[int64]int64, skipped map[int64]struct{}, err error) {
	roots := make([]string, 0, len(snap.RootFolders))
	for _, rf := range snap.RootFolders {
		roots = append(roots, rf.Path)
	}
	titles := make(map[int64]string, len(snap.Series))
	for _, se := range snap.Series {
		titles[se.ID] = se.Title
	}
	report.MissingFiles = []migrationfiles.MissingFile{}
	// skipped holds the source IDs of files missing on disk: episodes that
	// reference one keep whatever link telecine already has.
	skipped = make(map[int64]struct{})
	existingRows, err := q.ListEpisodeFiles(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list episode files: %w", err)
	}
	efEmpty := seriesEmpty && len(existingRows) == 0
	bySeries := make(map[int64][]sqlc.EpisodeFile)
	usedIDs := make(map[int64]struct{}, len(existingRows))
	var maxID int64
	for _, r := range existingRows {
		bySeries[r.SeriesID] = append(bySeries[r.SeriesID], r)
		usedIDs[r.ID] = struct{}{}
		if r.ID > maxID {
			maxID = r.ID
		}
	}

	idMap = make(map[int64]int64, len(snap.EpisodeFiles))

	pending := migrationfiles.NewPendingRemovals(q)
	if dryRun {
		pending = migrationfiles.NewPreviewPendingRemovals(q)
	}
	for _, ef := range snap.EpisodeFiles {
		report.Counts.EpisodeFiles.Total++
		telecineSeriesID, ok := seriesIDMap[ef.SeriesID]
		if !ok {
			report.Counts.EpisodeFiles.Skipped++
			report.Warnings = append(report.Warnings, fmt.Sprintf("episode file %q (sonarr seriesId=%d): parent series not found, skipping", ef.RelativePath, ef.SeriesID))
			continue
		}

		fullPath := cleanPath(ef.Path)
		if fullPath == "" && ef.RelativePath != "" && seriesPathMap[telecineSeriesID] != "" {
			fullPath = filepath.Join(seriesPathMap[telecineSeriesID], ef.RelativePath)
		}

		qualJSON, merr := json.Marshal(ef.Quality)
		if merr != nil {
			return nil, nil, fmt.Errorf("marshal episode file quality: %w", merr)
		}
		langs := ef.Languages
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}
		langsJSON, merr := json.Marshal(langs)
		if merr != nil {
			return nil, nil, fmt.Errorf("marshal episode file languages: %w", merr)
		}
		var miNull sql.NullString
		if ef.MediaInfo != nil {
			miBytes, merr := json.Marshal(ef.MediaInfo)
			if merr != nil {
				return nil, nil, fmt.Errorf("marshal episode file mediainfo: %w", merr)
			}
			miNull = sql.NullString{String: string(miBytes), Valid: true}
		}
		addedAt := time.Now().UTC().Format(time.RFC3339)
		if !ef.DateAdded.IsZero() {
			addedAt = ef.DateAdded.UTC().Format(time.RFC3339)
		}

		var matched *sqlc.EpisodeFile
		for i := range bySeries[telecineSeriesID] {
			cand := &bySeries[telecineSeriesID][i]
			if (ef.RelativePath != "" && cand.RelativePath == ef.RelativePath) ||
				(ef.RelativePath == "" && fullPath != "" && cand.Path == fullPath) {
				matched = cand
				break
			}
		}

		if cause := migrationfiles.Cause(fullPath, roots); cause != "" {
			report.Counts.EpisodeFiles.Skipped++
			report.MissingFiles = append(report.MissingFiles, migrationfiles.MissingFile{
				Title: fmt.Sprintf("%s season %d", titles[ef.SeriesID], ef.SeasonNumber), Path: fullPath, Cause: cause,
				SourceParentID: ef.SeriesID, SourceFileID: ef.ID,
			})
			skipped[ef.ID] = struct{}{}
			continue
		}
		// A reused row gains episode links as a new one does, so it is
		// refused alike while a pending op still changes the file.
		if err := pending.Refuse(ctx, fullPath); err != nil {
			return nil, nil, err
		}

		if matched != nil {
			idMap[ef.ID] = matched.ID
			if matched.SeasonNumber == int64(ef.SeasonNumber) &&
				matched.RelativePath == ef.RelativePath &&
				matched.Path == fullPath &&
				matched.Size == ef.Size &&
				matched.OriginalFilePath == ef.OriginalFilePath &&
				matched.SceneName == ef.SceneName &&
				matched.ReleaseGroup == ef.ReleaseGroup &&
				matched.QualityJson == string(qualJSON) &&
				matched.LanguagesJson == string(langsJSON) &&
				matched.IndexerFlags == int64(ef.IndexerFlags) &&
				matched.MediaInfoJson == miNull {
				report.Counts.EpisodeFiles.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateEpisodeFile(ctx, sqlc.UpdateEpisodeFileParams{
					ID:               matched.ID,
					SeasonNumber:     int64(ef.SeasonNumber),
					RelativePath:     ef.RelativePath,
					Path:             fullPath,
					Size:             ef.Size,
					OriginalFilePath: ef.OriginalFilePath,
					SceneName:        ef.SceneName,
					ReleaseGroup:     ef.ReleaseGroup,
					QualityJson:      string(qualJSON),
					LanguagesJson:    string(langsJSON),
					IndexerFlags:     int64(ef.IndexerFlags),
					MediaInfoJson:    miNull,
				})
				if uerr != nil {
					return nil, nil, fmt.Errorf("update episode file %d: %w", matched.ID, uerr)
				}
				*matched = upd
			}
			report.Counts.EpisodeFiles.Updated++
			continue
		}

		var assignedID int64
		_, idUsed := usedIDs[ef.ID]
		useExplicitID := efEmpty && ef.ID > 0 && !idUsed

		if dryRun {
			if useExplicitID {
				assignedID = ef.ID
			} else {
				maxID++
				assignedID = maxID
			}
			usedIDs[assignedID] = struct{}{}
			bySeries[telecineSeriesID] = append(bySeries[telecineSeriesID], sqlc.EpisodeFile{
				ID:               assignedID,
				SeriesID:         telecineSeriesID,
				SeasonNumber:     int64(ef.SeasonNumber),
				RelativePath:     ef.RelativePath,
				Path:             fullPath,
				Size:             ef.Size,
				DateAdded:        addedAt,
				OriginalFilePath: ef.OriginalFilePath,
				SceneName:        ef.SceneName,
				ReleaseGroup:     ef.ReleaseGroup,
				QualityJson:      string(qualJSON),
				LanguagesJson:    string(langsJSON),
				IndexerFlags:     int64(ef.IndexerFlags),
				MediaInfoJson:    miNull,
			})
		} else if useExplicitID {
			created, cerr := q.InsertEpisodeFileWithID(ctx, sqlc.InsertEpisodeFileWithIDParams{
				ID:               ef.ID,
				SeriesID:         telecineSeriesID,
				SeasonNumber:     int64(ef.SeasonNumber),
				RelativePath:     ef.RelativePath,
				Path:             fullPath,
				Size:             ef.Size,
				DateAdded:        addedAt,
				OriginalFilePath: ef.OriginalFilePath,
				SceneName:        ef.SceneName,
				ReleaseGroup:     ef.ReleaseGroup,
				QualityJson:      string(qualJSON),
				LanguagesJson:    string(langsJSON),
				IndexerFlags:     int64(ef.IndexerFlags),
				MediaInfoJson:    miNull,
			})
			if cerr != nil {
				return nil, nil, fmt.Errorf("insert episode file %d (%q): %w", ef.ID, ef.RelativePath, cerr)
			}
			assignedID = created.ID
			usedIDs[assignedID] = struct{}{}
			bySeries[telecineSeriesID] = append(bySeries[telecineSeriesID], created)
		} else {
			created, cerr := q.CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
				SeriesID:         telecineSeriesID,
				SeasonNumber:     int64(ef.SeasonNumber),
				RelativePath:     ef.RelativePath,
				Path:             fullPath,
				Size:             ef.Size,
				DateAdded:        addedAt,
				OriginalFilePath: ef.OriginalFilePath,
				SceneName:        ef.SceneName,
				ReleaseGroup:     ef.ReleaseGroup,
				QualityJson:      string(qualJSON),
				LanguagesJson:    string(langsJSON),
				IndexerFlags:     int64(ef.IndexerFlags),
				MediaInfoJson:    miNull,
			})
			if cerr != nil {
				return nil, nil, fmt.Errorf("create episode file %q: %w", ef.RelativePath, cerr)
			}
			assignedID = created.ID
			usedIDs[assignedID] = struct{}{}
			bySeries[telecineSeriesID] = append(bySeries[telecineSeriesID], created)
		}

		idMap[ef.ID] = assignedID
		report.Counts.EpisodeFiles.Created++
	}
	report.MissingFilesFingerprint = migrationfiles.Fingerprint(report.MissingFiles)
	if !dryRun {
		if err := migrationfiles.Confirmed(report.MissingFiles, skipMissing, reviewed); err != nil {
			return nil, nil, err
		}
	}
	return idMap, skipped, nil
}

func applyEpisodes(
	ctx context.Context,
	q *sqlc.Queries,
	episodes []domain.Episode,
	seriesIDMap map[int64]int64,
	efIDMap map[int64]int64,
	skippedFileIDs map[int64]struct{},
	seriesEmpty bool,
	dryRun bool,
	report *Report,
) (map[int64]int64, error) {
	type epKey struct {
		seriesID int64
		season   int64
		episode  int64
	}
	existingBySeries := make(map[int64]map[epKey]sqlc.Episode)
	loadSeriesEpisodes := func(telecineSeriesID int64) (map[epKey]sqlc.Episode, error) {
		if m, ok := existingBySeries[telecineSeriesID]; ok {
			return m, nil
		}
		rows, err := q.ListEpisodesBySeries(ctx, telecineSeriesID)
		if err != nil {
			return nil, fmt.Errorf("list episodes for series %d: %w", telecineSeriesID, err)
		}
		m := make(map[epKey]sqlc.Episode, len(rows))
		for _, r := range rows {
			m[epKey{seriesID: r.SeriesID, season: r.SeasonNumber, episode: r.EpisodeNumber}] = r
		}
		existingBySeries[telecineSeriesID] = m
		return m, nil
	}

	idMap := make(map[int64]int64, len(episodes))
	usedIDs := make(map[int64]struct{})
	var syntheticID int64

	for _, ep := range episodes {
		report.Counts.Episodes.Total++
		telecineSeriesID, ok := seriesIDMap[ep.SeriesID]
		if !ok {
			report.Counts.Episodes.Skipped++
			continue
		}

		byKey, err := loadSeriesEpisodes(telecineSeriesID)
		if err != nil {
			return nil, err
		}

		var mappedEFID sql.NullInt64
		var fileSkipped bool
		if ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
			if tid, ok := efIDMap[*ep.EpisodeFileID]; ok && tid > 0 {
				mappedEFID = sql.NullInt64{Int64: tid, Valid: true}
			}
			_, fileSkipped = skippedFileIDs[*ep.EpisodeFileID]
		}

		absNum := toNullInt64(ep.AbsoluteEpisodeNumber)
		sceneSeason := toNullInt64(ep.SceneSeasonNumber)
		sceneEp := toNullInt64(ep.SceneEpisodeNumber)
		sceneAbs := toNullInt64(ep.SceneAbsoluteEpisodeNumber)
		airDateUTC := toNullTimeStr(ep.AirDateUTC)
		mon := boolToInt64(ep.Monitored)

		k := epKey{
			seriesID: telecineSeriesID,
			season:   int64(ep.SeasonNumber),
			episode:  int64(ep.EpisodeNumber),
		}

		if ex, exists := byKey[k]; exists {
			idMap[ep.ID] = ex.ID
			if fileSkipped {
				// The source's file is missing on disk: keep telecine's own link.
				mappedEFID = ex.EpisodeFileID
			}
			if ex.TvdbID == int64(ep.TVDBID) &&
				ex.AbsoluteEpisodeNumber == absNum &&
				ex.SceneSeasonNumber == sceneSeason &&
				ex.SceneEpisodeNumber == sceneEp &&
				ex.SceneAbsoluteEpisodeNumber == sceneAbs &&
				ex.Title == ep.Title &&
				ex.Overview == ep.Overview &&
				ex.AirDate == ep.AirDate &&
				ex.AirDateUtc == airDateUTC &&
				ex.Runtime == int64(ep.Runtime) &&
				ex.Monitored == mon &&
				ex.EpisodeFileID == mappedEFID &&
				ex.FinaleType == ep.FinaleType {
				report.Counts.Episodes.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateEpisode(ctx, sqlc.UpdateEpisodeParams{
					ID:                         ex.ID,
					TvdbID:                     int64(ep.TVDBID),
					SeasonNumber:               int64(ep.SeasonNumber),
					EpisodeNumber:              int64(ep.EpisodeNumber),
					AbsoluteEpisodeNumber:      absNum,
					SceneSeasonNumber:          sceneSeason,
					SceneEpisodeNumber:         sceneEp,
					SceneAbsoluteEpisodeNumber: sceneAbs,
					Title:                      ep.Title,
					Overview:                   ep.Overview,
					AirDate:                    ep.AirDate,
					AirDateUtc:                 airDateUTC,
					Runtime:                    int64(ep.Runtime),
					Monitored:                  mon,
					EpisodeFileID:              mappedEFID,
					FinaleType:                 ep.FinaleType,
					Grabbed:                    ex.Grabbed,
				})
				if uerr != nil {
					return nil, fmt.Errorf("update episode s%02de%02d (series=%d): %w", ep.SeasonNumber, ep.EpisodeNumber, telecineSeriesID, uerr)
				}
				byKey[k] = upd
			}
			report.Counts.Episodes.Updated++
			continue
		}

		var assignedID int64
		_, idUsed := usedIDs[ep.ID]
		useExplicitID := seriesEmpty && ep.ID > 0 && !idUsed

		if dryRun {
			if useExplicitID {
				assignedID = ep.ID
			} else {
				syntheticID++
				assignedID = syntheticID
			}
			usedIDs[assignedID] = struct{}{}
			byKey[k] = sqlc.Episode{
				ID:       assignedID,
				SeriesID: telecineSeriesID,
			}
		} else if useExplicitID {
			created, cerr := q.InsertEpisodeWithID(ctx, sqlc.InsertEpisodeWithIDParams{
				ID:                         ep.ID,
				SeriesID:                   telecineSeriesID,
				TvdbID:                     int64(ep.TVDBID),
				SeasonNumber:               int64(ep.SeasonNumber),
				EpisodeNumber:              int64(ep.EpisodeNumber),
				AbsoluteEpisodeNumber:      absNum,
				SceneSeasonNumber:          sceneSeason,
				SceneEpisodeNumber:         sceneEp,
				SceneAbsoluteEpisodeNumber: sceneAbs,
				Title:                      ep.Title,
				Overview:                   ep.Overview,
				AirDate:                    ep.AirDate,
				AirDateUtc:                 airDateUTC,
				Runtime:                    int64(ep.Runtime),
				Monitored:                  mon,
				EpisodeFileID:              mappedEFID,
				FinaleType:                 ep.FinaleType,
				Grabbed:                    boolToInt64(ep.Grabbed),
			})
			if cerr != nil {
				return nil, fmt.Errorf("insert episode %d (series=%d): %w", ep.ID, telecineSeriesID, cerr)
			}
			assignedID = created.ID
			usedIDs[assignedID] = struct{}{}
			byKey[k] = created
		} else {
			created, cerr := q.CreateEpisode(ctx, sqlc.CreateEpisodeParams{
				SeriesID:                   telecineSeriesID,
				TvdbID:                     int64(ep.TVDBID),
				SeasonNumber:               int64(ep.SeasonNumber),
				EpisodeNumber:              int64(ep.EpisodeNumber),
				AbsoluteEpisodeNumber:      absNum,
				SceneSeasonNumber:          sceneSeason,
				SceneEpisodeNumber:         sceneEp,
				SceneAbsoluteEpisodeNumber: sceneAbs,
				Title:                      ep.Title,
				Overview:                   ep.Overview,
				AirDate:                    ep.AirDate,
				AirDateUtc:                 airDateUTC,
				Runtime:                    int64(ep.Runtime),
				Monitored:                  mon,
				EpisodeFileID:              mappedEFID,
				FinaleType:                 ep.FinaleType,
				Grabbed:                    boolToInt64(ep.Grabbed),
			})
			if cerr != nil {
				return nil, fmt.Errorf("create episode s%02de%02d (series=%d): %w", ep.SeasonNumber, ep.EpisodeNumber, telecineSeriesID, cerr)
			}
			assignedID = created.ID
			usedIDs[assignedID] = struct{}{}
			byKey[k] = created
		}

		idMap[ep.ID] = assignedID
		report.Counts.Episodes.Created++
	}
	return idMap, nil
}

func preserveExistingDownloadClientMovieCategory(dc *domain.DownloadClientConfig, prev domain.DownloadClientSettings) {
	switch s := dc.Settings.(type) {
	case domain.QBittorrentSettings:
		if p, ok := prev.(domain.QBittorrentSettings); ok {
			if s.TVCategory == "" {
				s.TVCategory = s.Category
			}
			if p.Category != "" && p.Category != p.TVCategory {
				s.Category = p.Category
			}
			dc.Settings = s
		}
	case domain.TransmissionSettings:
		if p, ok := prev.(domain.TransmissionSettings); ok {
			if s.TVCategory == "" {
				s.TVCategory = s.Category
			}
			if p.Category != "" && p.Category != p.TVCategory {
				s.Category = p.Category
			}
			dc.Settings = s
		}
	case domain.SABnzbdSettings:
		if p, ok := prev.(domain.SABnzbdSettings); ok {
			if s.TVCategory == "" {
				s.TVCategory = s.Category
			}
			if p.Category != "" && p.Category != p.TVCategory {
				s.Category = p.Category
			}
			dc.Settings = s
		}
	case domain.NZBGetSettings:
		if p, ok := prev.(domain.NZBGetSettings); ok {
			if s.TVCategory == "" {
				s.TVCategory = s.Category
			}
			if p.Category != "" && p.Category != p.TVCategory {
				s.Category = p.Category
			}
			dc.Settings = s
		}
	}
}

func preserveMaskedNotificationSecrets(n *domain.NotificationConfig, existingSettingsJSON string, masked maskedFieldSet) string {
	settings, conflict := migrationcred.MergeNotificationSecrets(n.Settings, &existingSettingsJSON, func(field string) bool {
		return masked.isMasked("notification", n.Name, field)
	}, false)
	n.Settings = settings
	return conflict
}

func applyIndexers(
	ctx context.Context,
	q *sqlc.Queries,
	indexers []domain.IndexerConfig,
	tagIDMap map[int64]int64,
	masked maskedFieldSet,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListIndexers(ctx)
	if err != nil {
		return fmt.Errorf("list indexers: %w", err)
	}
	loadProxyRoutes := migrationcred.StoredIndexerProxyRoutes(ctx, q)
	byName := make(map[string]sqlc.Indexer, len(existingRows))
	for _, r := range existingRows {
		byName[r.Name] = r
	}

	for _, idx := range indexers {
		report.Counts.Indexers.Total++
		tags := remapTagIDs(idx.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)

		if ex, ok := byName[idx.Name]; ok {
			if ex.Kind != string(idx.Kind) {
				report.Counts.Indexers.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("indexer %q: existing kind %q differs from incoming %q, skipping", idx.Name, ex.Kind, idx.Kind))
				continue
			}
			mask := migrationcred.MaskedFields{APIKey: masked.isMasked("indexer", idx.Name, "apiKey")}
			settings, conflict, err := migrationcred.MergeIndexerAPIKey(idx.Settings, &ex.SettingsJson, mask, ex.TagsJson, tags, loadProxyRoutes)
			if err != nil {
				return err
			}
			if conflict != "" {
				report.Counts.Indexers.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("indexer %q: skipped update because masked credentials cannot be bound to the stored endpoint and proxy", idx.Name))
				continue
			}
			idx.Settings = settings
			settingsJSON, merr := json.Marshal(idx.Settings)
			if merr != nil {
				return fmt.Errorf("marshal indexer %q settings: %w", idx.Name, merr)
			}
			if ex.Enabled == boolToInt64(idx.Enabled) &&
				ex.EnableRss == boolToInt64(idx.EnableRSS) &&
				ex.EnableAutomaticSearch == boolToInt64(idx.EnableAutomaticSearch) &&
				ex.EnableInteractiveSearch == boolToInt64(idx.EnableInteractiveSearch) &&
				ex.Priority == int64(idx.Priority) &&
				ex.SettingsJson == string(settingsJSON) &&
				ex.TagsJson == string(tagsJSON) {
				report.Counts.Indexers.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateIndexer(ctx, sqlc.UpdateIndexerParams{
					ID:                      ex.ID,
					Kind:                    string(idx.Kind),
					Name:                    idx.Name,
					Enabled:                 boolToInt64(idx.Enabled),
					EnableRss:               boolToInt64(idx.EnableRSS),
					EnableAutomaticSearch:   boolToInt64(idx.EnableAutomaticSearch),
					EnableInteractiveSearch: boolToInt64(idx.EnableInteractiveSearch),
					Priority:                int64(idx.Priority),
					SettingsJson:            string(settingsJSON),
					TagsJson:                string(tagsJSON),
				})
				if uerr != nil {
					return fmt.Errorf("update indexer %q: %w", idx.Name, uerr)
				}
				byName[idx.Name] = upd
			}
			report.Counts.Indexers.Updated++
			continue
		}

		settingsJSON, merr := json.Marshal(idx.Settings)
		if merr != nil {
			return fmt.Errorf("marshal indexer %q settings: %w", idx.Name, merr)
		}
		if !dryRun {
			created, cerr := q.CreateIndexer(ctx, sqlc.CreateIndexerParams{
				Kind:                    string(idx.Kind),
				Name:                    idx.Name,
				Enabled:                 boolToInt64(idx.Enabled),
				EnableRss:               boolToInt64(idx.EnableRSS),
				EnableAutomaticSearch:   boolToInt64(idx.EnableAutomaticSearch),
				EnableInteractiveSearch: boolToInt64(idx.EnableInteractiveSearch),
				Priority:                int64(idx.Priority),
				SettingsJson:            string(settingsJSON),
				TagsJson:                string(tagsJSON),
			})
			if cerr != nil {
				return fmt.Errorf("create indexer %q: %w", idx.Name, cerr)
			}
			byName[idx.Name] = created
		}
		report.Counts.Indexers.Created++
	}
	return nil
}

func applyDownloadClients(
	ctx context.Context,
	q *sqlc.Queries,
	clients []domain.DownloadClientConfig,
	tagIDMap map[int64]int64,
	masked maskedFieldSet,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListDownloadClients(ctx)
	if err != nil {
		return fmt.Errorf("list download clients: %w", err)
	}
	byName := make(map[string]sqlc.DownloadClient, len(existingRows))
	for _, r := range existingRows {
		byName[r.Name] = r
	}

	for _, dc := range clients {
		report.Counts.DownloadClients.Total++
		tags := remapTagIDs(dc.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)

		if ex, ok := byName[dc.Name]; ok {
			if ex.Kind != string(dc.Kind) {
				report.Counts.DownloadClients.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("download client %q: existing kind %q differs from incoming %q, skipping", dc.Name, ex.Kind, dc.Kind))
				continue
			}
			prev, _ := domain.UnmarshalDownloadClientSettings(dc.Kind, []byte(ex.SettingsJson))
			mask := migrationcred.MaskedFields{APIKey: masked.isMasked("download_client", dc.Name, "apiKey"), Password: masked.isMasked("download_client", dc.Name, "password")}
			settings, allowed := migrationcred.MergeDownloadClientSecrets(dc.Settings, prev, true, mask)
			if !allowed {
				report.Counts.DownloadClients.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("download client %q: skipped update because masked credentials cannot be bound to the stored endpoint and account", dc.Name))
				continue
			}
			dc.Settings = settings
			preserveExistingDownloadClientMovieCategory(&dc, prev)
			settingsJSON, merr := json.Marshal(dc.Settings)
			if merr != nil {
				return fmt.Errorf("marshal download client %q settings: %w", dc.Name, merr)
			}
			if ex.Enabled == boolToInt64(dc.Enabled) &&
				ex.Priority == int64(dc.Priority) &&
				ex.RemoveCompletedDownloads == boolToInt64(dc.RemoveCompletedDownloads) &&
				ex.RemoveFailedDownloads == boolToInt64(dc.RemoveFailedDownloads) &&
				ex.SettingsJson == string(settingsJSON) &&
				ex.TagsJson == string(tagsJSON) {
				report.Counts.DownloadClients.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateDownloadClient(ctx, sqlc.UpdateDownloadClientParams{
					ID:                       ex.ID,
					Kind:                     string(dc.Kind),
					Name:                     dc.Name,
					Enabled:                  boolToInt64(dc.Enabled),
					Priority:                 int64(dc.Priority),
					RemoveCompletedDownloads: boolToInt64(dc.RemoveCompletedDownloads),
					RemoveFailedDownloads:    boolToInt64(dc.RemoveFailedDownloads),
					SettingsJson:             string(settingsJSON),
					TagsJson:                 string(tagsJSON),
				})
				if uerr != nil {
					return fmt.Errorf("update download client %q: %w", dc.Name, uerr)
				}
				byName[dc.Name] = upd
			}
			report.Counts.DownloadClients.Updated++
			continue
		}

		settingsJSON, merr := json.Marshal(dc.Settings)
		if merr != nil {
			return fmt.Errorf("marshal download client %q settings: %w", dc.Name, merr)
		}
		if !dryRun {
			created, cerr := q.CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
				Kind:                     string(dc.Kind),
				Name:                     dc.Name,
				Enabled:                  boolToInt64(dc.Enabled),
				Priority:                 int64(dc.Priority),
				RemoveCompletedDownloads: boolToInt64(dc.RemoveCompletedDownloads),
				RemoveFailedDownloads:    boolToInt64(dc.RemoveFailedDownloads),
				SettingsJson:             string(settingsJSON),
				TagsJson:                 string(tagsJSON),
			})
			if cerr != nil {
				return fmt.Errorf("create download client %q: %w", dc.Name, cerr)
			}
			byName[dc.Name] = created
		}
		report.Counts.DownloadClients.Created++
	}
	return nil
}

func applyNotifications(
	ctx context.Context,
	q *sqlc.Queries,
	notifications []domain.NotificationConfig,
	tagIDMap map[int64]int64,
	masked maskedFieldSet,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListNotifications(ctx)
	if err != nil {
		return fmt.Errorf("list notifications: %w", err)
	}
	byName := make(map[string]sqlc.Notification, len(existingRows))
	for _, r := range existingRows {
		byName[r.Name] = r
	}

	for _, n := range notifications {
		report.Counts.Notifications.Total++
		origName := n.Name
		triggersJSON, merr := json.Marshal(n.Triggers)
		if merr != nil {
			return fmt.Errorf("marshal notification %q triggers: %w", origName, merr)
		}
		tags := remapTagIDs(n.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)

		targetName := origName
		var matchedExisting *sqlc.Notification
		if ex, ok := byName[origName]; ok {
			if ex.Kind != string(n.Kind) {
				report.Counts.Notifications.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("notification %q: existing kind %q differs from incoming %q, skipping", origName, ex.Kind, n.Kind))
				continue
			}
			cand := n
			conflict := preserveMaskedNotificationSecrets(&cand, ex.SettingsJson, masked)
			candSettingsJSON, cerr := json.Marshal(cand.Settings)
			if cerr != nil {
				return fmt.Errorf("marshal notification %q settings: %w", origName, cerr)
			}
			scopeConflict := ex.MediaScope != "" && n.MediaScope != "" && ex.MediaScope != string(n.MediaScope)
			if conflict == "" && ex.SettingsJson == string(candSettingsJSON) && !scopeConflict {
				n = cand
				exCopy := ex
				matchedExisting = &exCopy
			} else {
				// Collision with an existing notification that has different settings (e.g., Radarr webhook)
				// or conflicting media scope; disambiguate under "<Name> (Sonarr)" scoped to series.
				targetName = origName + " (Sonarr)"
				n.MediaScope = domain.MediaTypeSeries
				if altEx, altOk := byName[targetName]; altOk {
					if altEx.Kind != string(n.Kind) {
						report.Counts.Notifications.Skipped++
						report.Warnings = append(report.Warnings, fmt.Sprintf("notification %q: existing kind %q differs from incoming %q, skipping", targetName, altEx.Kind, n.Kind))
						continue
					}
					altCand := n
					altCand.Name = origName
					if conflict := preserveMaskedNotificationSecrets(&altCand, altEx.SettingsJson, masked); conflict != "" {
						report.Counts.Notifications.Skipped++
						report.Warnings = append(report.Warnings, fmt.Sprintf("notification %q: skipped because masked credentials cannot be reused: %s", targetName, conflict))
						continue
					}
					n.Settings = altCand.Settings
					altCopy := altEx
					matchedExisting = &altCopy
				} else if conflict != "" {
					report.Counts.Notifications.Skipped++
					report.Warnings = append(report.Warnings, fmt.Sprintf("notification %q: skipped because masked credentials cannot be reused: %s", origName, conflict))
					continue
				}
			}
		}

		settingsJSON, merr := json.Marshal(n.Settings)
		if merr != nil {
			return fmt.Errorf("marshal notification %q settings: %w", targetName, merr)
		}

		if matchedExisting != nil {
			ex := *matchedExisting
			if ex.Enabled == boolToInt64(n.Enabled) &&
				ex.MediaScope == string(n.MediaScope) &&
				ex.TriggersJson == string(triggersJSON) &&
				ex.SettingsJson == string(settingsJSON) &&
				ex.TagsJson == string(tagsJSON) {
				report.Counts.Notifications.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateNotification(ctx, sqlc.UpdateNotificationParams{
					ID:           ex.ID,
					Kind:         string(n.Kind),
					Name:         targetName,
					Enabled:      boolToInt64(n.Enabled),
					MediaScope:   string(n.MediaScope),
					TriggersJson: string(triggersJSON),
					SettingsJson: string(settingsJSON),
					TagsJson:     string(tagsJSON),
				})
				if uerr != nil {
					return fmt.Errorf("update notification %q: %w", targetName, uerr)
				}
				byName[targetName] = upd
			} else {
				ex.Enabled = boolToInt64(n.Enabled)
				ex.MediaScope = string(n.MediaScope)
				ex.TriggersJson = string(triggersJSON)
				ex.SettingsJson = string(settingsJSON)
				ex.TagsJson = string(tagsJSON)
				byName[targetName] = ex
			}
			report.Counts.Notifications.Updated++
			continue
		}

		if !dryRun {
			created, cerr := q.CreateNotification(ctx, sqlc.CreateNotificationParams{
				Kind:         string(n.Kind),
				Name:         targetName,
				Enabled:      boolToInt64(n.Enabled),
				MediaScope:   string(n.MediaScope),
				TriggersJson: string(triggersJSON),
				SettingsJson: string(settingsJSON),
				TagsJson:     string(tagsJSON),
			})
			if cerr != nil {
				return fmt.Errorf("create notification %q: %w", targetName, cerr)
			}
			byName[targetName] = created
		} else {
			byName[targetName] = sqlc.Notification{
				Kind:         string(n.Kind),
				Name:         targetName,
				Enabled:      boolToInt64(n.Enabled),
				MediaScope:   string(n.MediaScope),
				TriggersJson: string(triggersJSON),
				SettingsJson: string(settingsJSON),
				TagsJson:     string(tagsJSON),
			}
		}
		report.Counts.Notifications.Created++
	}
	return nil
}

func applyBlocklist(
	ctx context.Context,
	q *sqlc.Queries,
	items []SeriesBlocklistItem,
	seriesIDMap map[int64]int64,
	episodeIDMap map[int64]int64,
	dryRun bool,
	report *Report,
) error {
	type blKey struct {
		seriesID int64
		source   string
		date     string
		protocol string
		infohash string
	}
	existingBySeries := make(map[int64]map[blKey]struct{})
	loadSeriesBlocklist := func(telecineSeriesID int64) (map[blKey]struct{}, error) {
		if m, ok := existingBySeries[telecineSeriesID]; ok {
			return m, nil
		}
		rows, err := q.ListBlocklistBySeries(ctx, telecineSeriesID)
		if err != nil {
			return nil, fmt.Errorf("list series blocklist for series %d: %w", telecineSeriesID, err)
		}
		m := make(map[blKey]struct{}, len(rows))
		for _, r := range rows {
			m[blKey{
				seriesID: r.SeriesID,
				source:   r.SourceTitle,
				date:     r.Date,
				protocol: r.Protocol,
				infohash: r.TorrentInfohash,
			}] = struct{}{}
		}
		existingBySeries[telecineSeriesID] = m
		return m, nil
	}

	for _, b := range items {
		report.Counts.Blocklist.Total++
		telecineSeriesID, ok := seriesIDMap[b.SeriesID]
		if !ok {
			report.Counts.Blocklist.Skipped++
			continue
		}
		existing, err := loadSeriesBlocklist(telecineSeriesID)
		if err != nil {
			return err
		}

		dateStr := b.Date.UTC().Format(time.RFC3339)
		proto := string(b.Protocol)
		if !b.Protocol.Valid() {
			proto = string(domain.ProtocolUnknown)
		}
		k := blKey{
			seriesID: telecineSeriesID,
			source:   b.SourceTitle,
			date:     dateStr,
			protocol: proto,
			infohash: b.TorrentInfoHash,
		}
		if _, dup := existing[k]; dup {
			report.Counts.Blocklist.Unchanged++
			continue
		}
		existing[k] = struct{}{}

		remappedEpIDs := make([]int64, 0, len(b.EpisodeIDs))
		for _, eid := range b.EpisodeIDs {
			if mapped, ok := episodeIDMap[eid]; ok && mapped > 0 {
				remappedEpIDs = append(remappedEpIDs, mapped)
			}
		}
		epIDsJSON, _ := json.Marshal(remappedEpIDs)
		qualJSON, _ := json.Marshal(b.Quality)
		langs := b.Languages
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}
		langsJSON, _ := json.Marshal(langs)

		if !dryRun {
			if _, cerr := q.CreateSeriesBlocklist(ctx, sqlc.CreateSeriesBlocklistParams{
				SeriesID:        telecineSeriesID,
				EpisodeIdsJson:  string(epIDsJSON),
				SourceTitle:     b.SourceTitle,
				QualityJson:     string(qualJSON),
				LanguagesJson:   string(langsJSON),
				Protocol:        proto,
				Indexer:         b.Indexer,
				IndexerFlags:    int64(b.IndexerFlags),
				TorrentInfohash: b.TorrentInfoHash,
				Message:         b.Message,
				PublishedDate:   toNullTimeStr(b.PublishedDate),
				Date:            dateStr,
			}); cerr != nil {
				return fmt.Errorf("create series blocklist item %q: %w", b.SourceTitle, cerr)
			}
		}
		report.Counts.Blocklist.Created++
	}
	return nil
}

func applyHistory(
	ctx context.Context,
	q *sqlc.Queries,
	events []SeriesHistoryEvent,
	seriesIDMap map[int64]int64,
	episodeIDMap map[int64]int64,
	dryRun bool,
	report *Report,
) error {
	type histKey struct {
		seriesID   int64
		episodeID  int64
		eventType  string
		source     string
		date       string
		downloadID string
	}
	existingBySeries := make(map[int64]map[histKey]struct{})
	loadSeriesHistory := func(telecineSeriesID int64) (map[histKey]struct{}, error) {
		if m, ok := existingBySeries[telecineSeriesID]; ok {
			return m, nil
		}
		rows, err := q.ListHistoryBySeries(ctx, sql.NullInt64{Int64: telecineSeriesID, Valid: true})
		if err != nil {
			return nil, fmt.Errorf("list series history for series %d: %w", telecineSeriesID, err)
		}
		m := make(map[histKey]struct{}, len(rows))
		for _, r := range rows {
			m[histKey{
				seriesID:   r.SeriesID.Int64,
				episodeID:  r.EpisodeID.Int64,
				eventType:  r.EventType,
				source:     r.SourceTitle,
				date:       r.Date,
				downloadID: r.DownloadID,
			}] = struct{}{}
		}
		existingBySeries[telecineSeriesID] = m
		return m, nil
	}

	for _, h := range events {
		report.Counts.History.Total++
		telecineSeriesID, ok := seriesIDMap[h.SeriesID]
		if !ok {
			report.Counts.History.Skipped++
			continue
		}
		existing, err := loadSeriesHistory(telecineSeriesID)
		if err != nil {
			return err
		}

		var epIDNull sql.NullInt64
		if h.EpisodeID != nil && *h.EpisodeID > 0 {
			if mappedEp, ok := episodeIDMap[*h.EpisodeID]; ok && mappedEp > 0 {
				epIDNull = sql.NullInt64{Int64: mappedEp, Valid: true}
			}
		}

		dateStr := h.Date.UTC().Format(time.RFC3339)
		k := histKey{
			seriesID:   telecineSeriesID,
			episodeID:  epIDNull.Int64,
			eventType:  string(h.EventType),
			source:     h.SourceTitle,
			date:       dateStr,
			downloadID: h.DownloadID,
		}
		if _, dup := existing[k]; dup {
			report.Counts.History.Unchanged++
			continue
		}
		existing[k] = struct{}{}

		qualJSON, _ := json.Marshal(h.Quality)
		langs := h.Languages
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}
		langsJSON, _ := json.Marshal(langs)
		data := h.Data
		if data == nil {
			data = map[string]string{}
		}
		dataJSON, _ := json.Marshal(data)

		if !dryRun {
			if _, cerr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
				SeriesID:      sql.NullInt64{Int64: telecineSeriesID, Valid: true},
				EpisodeID:     epIDNull,
				SourceTitle:   h.SourceTitle,
				QualityJson:   string(qualJSON),
				LanguagesJson: string(langsJSON),
				EventType:     string(h.EventType),
				DownloadID:    h.DownloadID,
				DataJson:      string(dataJSON),
				Date:          dateStr,
			}); cerr != nil {
				return fmt.Errorf("create series history event %q: %w", h.SourceTitle, cerr)
			}
		}
		report.Counts.History.Created++
	}
	return nil
}

func syncHostSettingAPIKey(ctx context.Context, q *sqlc.Queries, apiKey, nowStr string) error {
	row, err := q.GetSetting(ctx, "host")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("get host setting: %w", err)
	}
	var m map[string]any
	if strings.TrimSpace(row.ValueJson) == "" {
		m = make(map[string]any)
	} else if uerr := json.Unmarshal([]byte(row.ValueJson), &m); uerr != nil {
		return fmt.Errorf("unmarshal host setting: %w", uerr)
	}
	if cur, _ := m["apiKey"].(string); cur == apiKey {
		return nil
	}
	m["apiKey"] = apiKey
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("marshal host setting: %w", err)
	}
	if _, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "host",
		ValueJson: string(raw),
		UpdatedAt: nowStr,
	}); err != nil {
		return fmt.Errorf("upsert host setting apiKey: %w", err)
	}
	return nil
}

func remapTagIDs(orig []int64, tagIDMap map[int64]int64) []int64 {
	if len(orig) == 0 {
		return []int64{}
	}
	out := make([]int64, 0, len(orig))
	seen := make(map[int64]struct{}, len(orig))
	for _, tid := range orig {
		mapped, ok := tagIDMap[tid]
		if !ok {
			continue
		}
		if _, dup := seen[mapped]; dup {
			continue
		}
		seen[mapped] = struct{}{}
		out = append(out, mapped)
	}
	slices.Sort(out)
	return out
}

func toNullInt64(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func toNullTimeStr(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format(time.RFC3339), Valid: true}
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// ErrRemovalPending is migrationfiles.ErrRemovalPending: a migrated episode
// file a pending journal op still removes or can undo.
var ErrRemovalPending = migrationfiles.ErrRemovalPending
