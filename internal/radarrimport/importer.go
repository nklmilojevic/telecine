package radarrimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Import reads Radarr data from the configured source (backup zip, radarr.db, or live API)
// and applies it idempotently into st (or simulates the migration when opts.DryRun is true).
func Import(ctx context.Context, st *store.Store, opts Options) (Report, error) {
	if st == nil {
		return Report{}, errors.New("store must not be nil")
	}

	snap, err := readSnapshot(ctx, opts)
	if err != nil {
		return Report{}, err
	}
	return ApplySnapshot(ctx, st, snap, opts)
}

func readSnapshot(ctx context.Context, opts Options) (Snapshot, error) {
	sources := 0
	if strings.TrimSpace(opts.BackupZipPath) != "" {
		sources++
	}
	if strings.TrimSpace(opts.DBPath) != "" {
		sources++
	}
	if strings.TrimSpace(opts.URL) != "" {
		sources++
	}
	if sources == 0 {
		return Snapshot{}, errors.New("one of --backup, --db, or --url must be specified")
	}
	if sources > 1 {
		return Snapshot{}, errors.New("only one of --backup, --db, or --url may be specified")
	}

	switch {
	case strings.TrimSpace(opts.BackupZipPath) != "":
		return ReadBackupZip(ctx, opts.BackupZipPath, opts.ConfigXMLPath, opts.IncludeHistory)
	case strings.TrimSpace(opts.DBPath) != "":
		return ReadSQLiteDB(ctx, opts.DBPath, opts.ConfigXMLPath, opts.IncludeHistory)
	default:
		return ReadLiveAPI(ctx, opts.URL, opts.APIKey, opts.IncludeHistory)
	}
}

// ApplySnapshot applies an already-extracted Snapshot idempotently to st.
func ApplySnapshot(ctx context.Context, st *store.Store, snap Snapshot, opts Options) (Report, error) {
	if st == nil {
		return Report{}, errors.New("store must not be nil")
	}

	var report Report
	if opts.DryRun {
		var err error
		report, err = applyWithQueries(ctx, st.ReadQueries(), snap, opts, true)
		if err != nil {
			return Report{}, err
		}
		return report, nil
	}

	if err := st.WithTx(ctx, func(q *sqlc.Queries) error {
		var err error
		report, err = applyWithQueries(ctx, q, snap, opts, false)
		return err
	}); err != nil {
		return Report{}, err
	}
	return report, nil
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
	maskedProviders := slices.Clone(snap.MaskedSecretProviders)
	if maskedProviders == nil {
		maskedProviders = []MaskedCredentialProvider{}
	}

	report := Report{
		Source:                snap.Source,
		DryRun:                dryRun,
		IncludeHistory:        opts.IncludeHistory,
		ExtractedAPIKey:       snap.RadarrAPIKey,
		PreservedAPIKey:       opts.PreserveAPIKey && snap.RadarrAPIKey != "",
		SkippedProviders:      skippedProviders,
		MaskedSecretProviders: maskedProviders,
		Warnings:              slices.Clone(snap.Warnings),

		UnresolvedSecretProviders: []MaskedCredentialProvider{},
	}

	// 1. RootFolders
	if err := applyRootFolders(ctx, q, snap.RootFolders, nowStr, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 2. Tags (preserve IDs when empty, match by lowercase label)
	tagIDMap, err := applyTags(ctx, q, snap.Tags, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 3. NamingConfig & MediaManagement settings
	if snap.Naming != nil {
		updated, err := applyJSONSetting(ctx, q, "naming", *snap.Naming, nowStr, dryRun)
		if err != nil {
			return Report{}, fmt.Errorf("import naming config: %w", err)
		}
		report.NamingUpdated = updated
	}
	if snap.MediaManagement != nil {
		updated, err := applyJSONSetting(ctx, q, "mediamanagement", *snap.MediaManagement, nowStr, dryRun)
		if err != nil {
			return Report{}, fmt.Errorf("import media management config: %w", err)
		}
		report.MediaManagementUpdated = updated
	}

	// 4. RemotePathMappings
	if err := applyRemotePathMappings(ctx, q, snap.RemotePathMappings, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 5. QualityDefinitions
	if err := applyQualityDefinitions(ctx, q, snap.QualityDefinitions, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 6. CustomFormats (preserve IDs when empty, match by name)
	cfIDMap, cfNameMap, err := applyCustomFormats(ctx, q, snap.CustomFormats, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 7. QualityProfiles (preserve IDs when empty, match by name)
	qpIDMap, fallbackQPID, err := applyQualityProfiles(ctx, q, snap.QualityProfiles, cfIDMap, cfNameMap, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 8. ImportExclusions
	if err := applyImportExclusions(ctx, q, snap.ImportExclusions, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 9. Movies + AltTitles + Tags (preserve IDs when empty, match by tmdb_id)
	movieIDMap, moviePathMap, err := applyMovies(ctx, q, snap.Movies, qpIDMap, fallbackQPID, tagIDMap, nowStr, dryRun, &report)
	if err != nil {
		return Report{}, err
	}

	// 10. MovieFiles (never touch media files on disk)
	if err := applyMovieFiles(ctx, q, snap, movieIDMap, moviePathMap, opts.SkipMissingFiles, opts.ReviewedMissingFiles, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 11. Providers (Indexers, DownloadClients, Notifications)
	var maskedSet maskedFieldSet
	if snap.Source != "sqlite_db" && snap.Source != "backup_zip" {
		maskedSet = buildMaskedFieldSet(snap.MaskedSecretProviders)
	}
	if err := applyIndexers(ctx, q, snap.Indexers, tagIDMap, maskedSet, dryRun, &report); err != nil {
		return Report{}, err
	}
	if err := applyDownloadClients(ctx, q, snap.DownloadClients, tagIDMap, maskedSet, dryRun, &report); err != nil {
		return Report{}, err
	}
	if err := applyNotifications(ctx, q, snap.Notifications, tagIDMap, maskedSet, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 12. Blocklist
	if err := applyBlocklist(ctx, q, snap.Blocklist, movieIDMap, dryRun, &report); err != nil {
		return Report{}, err
	}

	// 13. History (optional via --include-history)
	if opts.IncludeHistory {
		if err := applyHistory(ctx, q, snap.History, movieIDMap, dryRun, &report); err != nil {
			return Report{}, err
		}
	}

	// 14. Preserve API key in host setting if row already exists
	if report.PreservedAPIKey && !dryRun {
		if err := syncHostSettingAPIKey(ctx, q, snap.RadarrAPIKey, nowStr); err != nil {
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
		report.RootFolders.Total++

		if _, ok := existingByPath[cp]; ok {
			report.RootFolders.Unchanged++
			continue
		}
		if !dryRun {
			created, cerr := q.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
				Path:       cp,
				Accessible: 1,
				CreatedAt:  nowStr,
				UpdatedAt:  nowStr,
			})
			if cerr != nil {
				return fmt.Errorf("create root folder %q: %w", cp, cerr)
			}
			existingByPath[cp] = created
		}
		report.RootFolders.Created++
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
		report.Tags.Total++
		lower := strings.ToLower(label)
		if ex, ok := byLowerLabel[lower]; ok {
			idMap[t.ID] = ex.ID
			report.Tags.Unchanged++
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
		if dryRun {
			byLowerLabel[lower] = sqlc.Tag{ID: assignedID, Label: label}
		}
		idMap[t.ID] = assignedID
		report.Tags.Created++
	}
	return idMap, nil
}

func applyJSONSetting[T any](
	ctx context.Context,
	q *sqlc.Queries,
	key string,
	val T,
	nowStr string,
	dryRun bool,
) (bool, error) {
	encoded, err := json.Marshal(val)
	if err != nil {
		return false, err
	}
	existing, err := q.GetSetting(ctx, key)
	if err == nil && strings.TrimSpace(existing.ValueJson) == string(encoded) {
		return false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if !dryRun {
		if _, uerr := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{
			Key:       key,
			ValueJson: string(encoded),
			UpdatedAt: nowStr,
		}); uerr != nil {
			return false, uerr
		}
	}
	return true, nil
}

func applyRemotePathMappings(
	ctx context.Context,
	q *sqlc.Queries,
	mappings []domain.RemotePathMapping,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListRemotePathMappings(ctx)
	if err != nil {
		return fmt.Errorf("list remote path mappings: %w", err)
	}
	keyFor := func(host, remotePath, localPath string) string {
		return strings.TrimSpace(host) + "\x00" + strings.TrimSpace(remotePath) + "\x00" + strings.TrimSpace(localPath)
	}
	existing := make(map[string]struct{}, len(existingRows))
	for _, r := range existingRows {
		existing[keyFor(r.Host, r.RemotePath, r.LocalPath)] = struct{}{}
	}

	for _, m := range mappings {
		k := keyFor(m.Host, m.RemotePath, m.LocalPath)
		report.RemotePathMappings.Total++
		if _, ok := existing[k]; ok {
			report.RemotePathMappings.Unchanged++
			continue
		}
		existing[k] = struct{}{}
		if !dryRun {
			if _, cerr := q.CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
				Host:       m.Host,
				RemotePath: m.RemotePath,
				LocalPath:  m.LocalPath,
			}); cerr != nil {
				return fmt.Errorf("create remote path mapping: %w", cerr)
			}
		}
		report.RemotePathMappings.Created++
	}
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
	report *Report,
) error {
	existingRows, err := q.ListQualityDefinitions(ctx)
	if err != nil {
		return fmt.Errorf("list quality definitions: %w", err)
	}
	byQualityID := make(map[int64]sqlc.QualityDefinition, len(existingRows))
	for _, r := range existingRows {
		byQualityID[r.QualityID] = r
	}

	for _, d := range defs {
		report.QualityDefinitions.Total++
		qID := int64(d.Quality.ID)
		ex, exists := byQualityID[qID]
		if exists &&
			ex.Title == d.Title &&
			ex.GroupName == d.GroupName &&
			ex.Weight == int64(d.Weight) &&
			ex.MinSize == d.MinSize &&
			nullFloatPtrEqual(ex.MaxSize, d.MaxSize) &&
			nullFloatPtrEqual(ex.PreferredSize, d.PreferredSize) {
			report.QualityDefinitions.Unchanged++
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
		if exists {
			report.QualityDefinitions.Updated++
		} else {
			report.QualityDefinitions.Created++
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
	existingRows, err := q.ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeMovie))
	if err != nil {
		return nil, nil, fmt.Errorf("list movie custom formats: %w", err)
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
			report.CustomFormats.Total++
			report.CustomFormats.Skipped++
			continue
		}
		report.CustomFormats.Total++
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
				report.CustomFormats.Unchanged++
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
			report.CustomFormats.Updated++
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
				MediaType:                       string(domain.MediaTypeMovie),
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
				MediaType:                       string(domain.MediaTypeMovie),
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
		report.CustomFormats.Created++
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
	existingRows, err := q.ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeMovie))
	if err != nil {
		return nil, 0, fmt.Errorf("list movie quality profiles: %w", err)
	}
	byName := make(map[string]sqlc.QualityProfile, len(existingRows))
	var maxID int64
	var fallbackID int64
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
			report.QualityProfiles.Total++
			report.QualityProfiles.Skipped++
			continue
		}
		report.QualityProfiles.Total++

		items := qp.Items
		if items == nil {
			items = []domain.QualityProfileItem{}
		}
		itemsJSON, merr := json.Marshal(items)
		if merr != nil {
			return nil, 0, fmt.Errorf("marshal quality profile %q items: %w", name, merr)
		}

		// Remap format items using cfIDMap; skip orphaned CF references.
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
				report.QualityProfiles.Unchanged++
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
			report.QualityProfiles.Updated++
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
				MediaType:             string(domain.MediaTypeMovie),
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
				MediaType:             string(domain.MediaTypeMovie),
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
		report.QualityProfiles.Created++
	}
	return idMap, fallbackID, nil
}

func applyImportExclusions(
	ctx context.Context,
	q *sqlc.Queries,
	exclusions []domain.ImportExclusion,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListImportExclusions(ctx)
	if err != nil {
		return fmt.Errorf("list import exclusions: %w", err)
	}
	byTMDB := make(map[int64]sqlc.ImportExclusion, len(existingRows))
	for _, r := range existingRows {
		byTMDB[r.TmdbID] = r
	}

	seen := make(map[int64]struct{}, len(exclusions))
	for _, ex := range exclusions {
		tmdbID := int64(ex.TMDBID)
		if tmdbID <= 0 {
			continue
		}
		if _, dup := seen[tmdbID]; dup {
			continue
		}
		seen[tmdbID] = struct{}{}
		report.ImportExclusions.Total++

		if row, ok := byTMDB[tmdbID]; ok {
			if row.MovieTitle == ex.MovieTitle && row.MovieYear == int64(ex.MovieYear) {
				report.ImportExclusions.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateImportExclusion(ctx, sqlc.UpdateImportExclusionParams{
					ID:         row.ID,
					TmdbID:     tmdbID,
					MovieTitle: ex.MovieTitle,
					MovieYear:  int64(ex.MovieYear),
				})
				if uerr != nil {
					return fmt.Errorf("update import exclusion %d: %w", tmdbID, uerr)
				}
				byTMDB[tmdbID] = upd
			}
			report.ImportExclusions.Updated++
			continue
		}
		if !dryRun {
			created, cerr := q.CreateImportExclusion(ctx, sqlc.CreateImportExclusionParams{
				TmdbID:     tmdbID,
				MovieTitle: ex.MovieTitle,
				MovieYear:  int64(ex.MovieYear),
			})
			if cerr != nil {
				return fmt.Errorf("create import exclusion %d: %w", tmdbID, cerr)
			}
			byTMDB[tmdbID] = created
		}
		report.ImportExclusions.Created++
	}
	return nil
}

func applyMovies(
	ctx context.Context,
	q *sqlc.Queries,
	movies []domain.Movie,
	qpIDMap map[int64]int64,
	fallbackQPID int64,
	tagIDMap map[int64]int64,
	nowStr string,
	dryRun bool,
	report *Report,
) (map[int64]int64, map[int64]string, error) {
	existingRows, err := q.ListMovies(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list movies: %w", err)
	}
	moviesEmpty := len(existingRows) == 0
	byTMDB := make(map[int64]sqlc.Movie, len(existingRows))
	var maxID int64
	for _, r := range existingRows {
		byTMDB[r.TmdbID] = r
		if r.ID > maxID {
			maxID = r.ID
		}
	}

	existingTagsRows, err := q.ListAllMovieTags(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list all movie tags: %w", err)
	}
	existingMovieTags := make(map[int64][]int64)
	for _, mt := range existingTagsRows {
		existingMovieTags[mt.MovieID] = append(existingMovieTags[mt.MovieID], mt.TagID)
	}

	existingAltRows, err := q.ListAllMovieAltTitles(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list all movie alt titles: %w", err)
	}
	existingAlts := make(map[int64][]sqlc.MovieAltTitle)
	for _, at := range existingAltRows {
		existingAlts[at.MovieID] = append(existingAlts[at.MovieID], at)
	}

	idMap := make(map[int64]int64, len(movies))
	pathMap := make(map[int64]string, len(movies))

	for _, m := range movies {
		report.Movies.Total++
		if m.TMDBID <= 0 {
			report.Movies.Skipped++
			continue
		}

		mappedQPID, ok := qpIDMap[m.QualityProfileID]
		if !ok {
			mappedQPID = fallbackQPID
		}
		if mappedQPID <= 0 {
			report.Movies.Skipped++
			report.Warnings = append(report.Warnings, fmt.Sprintf("movie %q (tmdbId=%d): no quality profile available, skipping", m.Title, m.TMDBID))
			continue
		}

		cleanTitle := strings.TrimSpace(m.CleanTitle)
		if cleanTitle == "" {
			cleanTitle = organizer.CleanTitle(m.Title)
		}
		sortTitle := strings.TrimSpace(m.SortTitle)
		if sortTitle == "" {
			sortTitle = strings.ToLower(strings.TrimSpace(m.Title))
		}

		genres := m.Genres
		if genres == nil {
			genres = []string{}
		}
		genresJSON, _ := json.Marshal(genres)
		ratingsJSON, _ := json.Marshal(m.Ratings)
		images := m.Images
		if images == nil {
			images = []domain.Image{}
		}
		imagesJSON, _ := json.Marshal(images)

		var secYear sql.NullInt64
		if m.SecondaryYear != nil && *m.SecondaryYear > 0 {
			secYear = sql.NullInt64{Int64: int64(*m.SecondaryYear), Valid: true}
		}
		var colID sql.NullInt64
		var colTitle string
		if m.Collection != nil && m.Collection.TMDBID > 0 {
			colID = sql.NullInt64{Int64: int64(m.Collection.TMDBID), Valid: true}
			colTitle = m.Collection.Title
		}
		origLangID := int64(m.OriginalLanguage.ID)
		if origLangID == 0 && m.OriginalLanguage.Name == "" {
			origLangID = int64(domain.LanguageEnglish.ID)
		}
		status := m.Status
		if !status.Valid() {
			status = domain.MovieStatusReleased
		}
		minAvail := m.MinimumAvailability
		if !minAvail.Valid() {
			minAvail = domain.MovieStatusAnnounced
		}

		addedAt := nowStr
		if !m.AddedAt.IsZero() {
			addedAt = m.AddedAt.UTC().Format(time.RFC3339)
		}
		inCinemas := toNullTimeStr(m.InCinemas)
		physRel := toNullTimeStr(m.PhysicalRelease)
		digRel := toNullTimeStr(m.DigitalRelease)
		lastSync := toNullTimeStr(m.LastInfoSync)
		lastSearch := toNullTimeStr(m.LastSearchTime)
		monitored := boolToInt64(m.Monitored)

		remappedTags := remapTagIDs(m.Tags, tagIDMap)

		var telecineMovieID int64
		if ex, exists := byTMDB[int64(m.TMDBID)]; exists {
			telecineMovieID = ex.ID
			idMap[m.ID] = telecineMovieID
			pathMap[telecineMovieID] = m.Path

			sameMovie := ex.ImdbID == m.IMDbID &&
				ex.Title == m.Title &&
				ex.OriginalTitle == m.OriginalTitle &&
				ex.SortTitle == sortTitle &&
				ex.CleanTitle == cleanTitle &&
				ex.Year == int64(m.Year) &&
				ex.SecondaryYear == secYear &&
				ex.Overview == m.Overview &&
				ex.Runtime == int64(m.Runtime) &&
				ex.Status == string(status) &&
				ex.MinimumAvailability == string(minAvail) &&
				ex.Monitored == monitored &&
				ex.Path == m.Path &&
				ex.RootFolderPath == m.RootFolderPath &&
				ex.QualityProfileID == mappedQPID &&
				ex.CollectionTmdbID == colID &&
				ex.CollectionTitle == colTitle &&
				ex.OriginalLanguageID == origLangID &&
				ex.GenresJson == string(genresJSON) &&
				ex.Certification == m.Certification &&
				ex.Studio == m.Studio &&
				ex.Website == m.Website &&
				ex.YoutubeTrailerID == m.YouTubeTrailerID &&
				ex.Popularity == m.Popularity &&
				ex.RatingsJson == string(ratingsJSON) &&
				ex.ImagesJson == string(imagesJSON) &&
				ex.InCinemas == inCinemas &&
				ex.PhysicalRelease == physRel &&
				ex.DigitalRelease == digRel &&
				ex.LastInfoSync == lastSync &&
				ex.LastSearchTime == lastSearch

			tagsChanged := !slices.Equal(existingMovieTags[telecineMovieID], remappedTags)

			if sameMovie && !tagsChanged {
				report.Movies.Unchanged++
			} else {
				if !dryRun && !sameMovie {
					if _, uerr := q.UpdateMovie(ctx, sqlc.UpdateMovieParams{
						ID:                  telecineMovieID,
						ImdbID:              m.IMDbID,
						Title:               m.Title,
						OriginalTitle:       m.OriginalTitle,
						SortTitle:           sortTitle,
						CleanTitle:          cleanTitle,
						Year:                int64(m.Year),
						SecondaryYear:       secYear,
						Overview:            m.Overview,
						Runtime:             int64(m.Runtime),
						Status:              string(status),
						MinimumAvailability: string(minAvail),
						Monitored:           monitored,
						Path:                m.Path,
						RootFolderPath:      m.RootFolderPath,
						QualityProfileID:    mappedQPID,
						CollectionTmdbID:    colID,
						CollectionTitle:     colTitle,
						OriginalLanguageID:  origLangID,
						GenresJson:          string(genresJSON),
						Certification:       m.Certification,
						Studio:              m.Studio,
						Website:             m.Website,
						YoutubeTrailerID:    m.YouTubeTrailerID,
						Popularity:          m.Popularity,
						RatingsJson:         string(ratingsJSON),
						ImagesJson:          string(imagesJSON),
						InCinemas:           inCinemas,
						PhysicalRelease:     physRel,
						DigitalRelease:      digRel,
						LastInfoSync:        lastSync,
						LastSearchTime:      lastSearch,
					}); uerr != nil {
						return nil, nil, fmt.Errorf("update movie %d (%q): %w", m.TMDBID, m.Title, uerr)
					}
				}
				if !dryRun && tagsChanged {
					if err := q.ClearMovieTags(ctx, telecineMovieID); err != nil {
						return nil, nil, fmt.Errorf("clear movie %d tags: %w", telecineMovieID, err)
					}
					for _, tid := range remappedTags {
						if err := q.AddMovieTag(ctx, sqlc.AddMovieTagParams{MovieID: telecineMovieID, TagID: tid}); err != nil {
							return nil, nil, fmt.Errorf("add movie %d tag %d: %w", telecineMovieID, tid, err)
						}
					}
				}
				report.Movies.Updated++
			}

			if err := syncMovieAltTitles(ctx, q, telecineMovieID, m.AlternateTitles, existingAlts[telecineMovieID], dryRun, report); err != nil {
				return nil, nil, err
			}
			continue
		}

		// Create new movie
		if dryRun {
			if moviesEmpty && m.ID > 0 {
				telecineMovieID = m.ID
			} else {
				maxID++
				telecineMovieID = maxID
			}
		} else if moviesEmpty && m.ID > 0 {
			created, cerr := q.InsertMovieWithID(ctx, sqlc.InsertMovieWithIDParams{
				ID:                  m.ID,
				TmdbID:              int64(m.TMDBID),
				ImdbID:              m.IMDbID,
				Title:               m.Title,
				OriginalTitle:       m.OriginalTitle,
				SortTitle:           sortTitle,
				CleanTitle:          cleanTitle,
				Year:                int64(m.Year),
				SecondaryYear:       secYear,
				Overview:            m.Overview,
				Runtime:             int64(m.Runtime),
				Status:              string(status),
				MinimumAvailability: string(minAvail),
				Monitored:           monitored,
				Path:                m.Path,
				RootFolderPath:      m.RootFolderPath,
				QualityProfileID:    mappedQPID,
				CollectionTmdbID:    colID,
				CollectionTitle:     colTitle,
				OriginalLanguageID:  origLangID,
				GenresJson:          string(genresJSON),
				Certification:       m.Certification,
				Studio:              m.Studio,
				Website:             m.Website,
				YoutubeTrailerID:    m.YouTubeTrailerID,
				Popularity:          m.Popularity,
				RatingsJson:         string(ratingsJSON),
				ImagesJson:          string(imagesJSON),
				InCinemas:           inCinemas,
				PhysicalRelease:     physRel,
				DigitalRelease:      digRel,
				AddedAt:             addedAt,
				LastInfoSync:        lastSync,
				LastSearchTime:      lastSearch,
			})
			if cerr != nil {
				return nil, nil, fmt.Errorf("insert movie %d (%q): %w", m.ID, m.Title, cerr)
			}
			telecineMovieID = created.ID
			byTMDB[int64(m.TMDBID)] = created
		} else {
			created, cerr := q.CreateMovie(ctx, sqlc.CreateMovieParams{
				TmdbID:              int64(m.TMDBID),
				ImdbID:              m.IMDbID,
				Title:               m.Title,
				OriginalTitle:       m.OriginalTitle,
				SortTitle:           sortTitle,
				CleanTitle:          cleanTitle,
				Year:                int64(m.Year),
				SecondaryYear:       secYear,
				Overview:            m.Overview,
				Runtime:             int64(m.Runtime),
				Status:              string(status),
				MinimumAvailability: string(minAvail),
				Monitored:           monitored,
				Path:                m.Path,
				RootFolderPath:      m.RootFolderPath,
				QualityProfileID:    mappedQPID,
				CollectionTmdbID:    colID,
				CollectionTitle:     colTitle,
				OriginalLanguageID:  origLangID,
				GenresJson:          string(genresJSON),
				Certification:       m.Certification,
				Studio:              m.Studio,
				Website:             m.Website,
				YoutubeTrailerID:    m.YouTubeTrailerID,
				Popularity:          m.Popularity,
				RatingsJson:         string(ratingsJSON),
				ImagesJson:          string(imagesJSON),
				InCinemas:           inCinemas,
				PhysicalRelease:     physRel,
				DigitalRelease:      digRel,
				AddedAt:             addedAt,
				LastInfoSync:        lastSync,
				LastSearchTime:      lastSearch,
			})
			if cerr != nil {
				return nil, nil, fmt.Errorf("create movie tmdbId=%d (%q): %w", m.TMDBID, m.Title, cerr)
			}
			telecineMovieID = created.ID
			byTMDB[int64(m.TMDBID)] = created
		}

		if !dryRun {
			for _, tid := range remappedTags {
				if err := q.AddMovieTag(ctx, sqlc.AddMovieTagParams{MovieID: telecineMovieID, TagID: tid}); err != nil {
					return nil, nil, fmt.Errorf("add movie %d tag %d: %w", telecineMovieID, tid, err)
				}
			}
		}

		idMap[m.ID] = telecineMovieID
		pathMap[telecineMovieID] = m.Path
		report.Movies.Created++

		if err := syncMovieAltTitles(ctx, q, telecineMovieID, m.AlternateTitles, nil, dryRun, report); err != nil {
			return nil, nil, err
		}
	}

	return idMap, pathMap, nil
}

func syncMovieAltTitles(
	ctx context.Context,
	q *sqlc.Queries,
	movieID int64,
	incoming []domain.MovieAltTitle,
	existing []sqlc.MovieAltTitle,
	dryRun bool,
	report *Report,
) error {
	type altKey struct {
		sourceType string
		title      string
		cleanTitle string
	}
	deduped := make([]altKey, 0, len(incoming))
	seen := make(map[altKey]struct{}, len(incoming))
	for _, at := range incoming {
		if strings.TrimSpace(at.Title) == "" {
			continue
		}
		clean := at.CleanTitle
		if clean == "" {
			clean = organizer.CleanTitle(at.Title)
		}
		k := altKey{
			sourceType: string(at.SourceType),
			title:      at.Title,
			cleanTitle: clean,
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		deduped = append(deduped, k)
	}
	report.MovieAltTitles.Total += len(deduped)

	existingKeys := make([]altKey, 0, len(existing))
	for _, ex := range existing {
		existingKeys = append(existingKeys, altKey{
			sourceType: ex.SourceType,
			title:      ex.Title,
			cleanTitle: ex.CleanTitle,
		})
	}
	if len(deduped) == len(existingKeys) && slices.Equal(deduped, existingKeys) {
		report.MovieAltTitles.Unchanged += len(deduped)
		return nil
	}

	if !dryRun {
		if len(existing) > 0 {
			if err := q.DeleteMovieAltTitlesByMovie(ctx, movieID); err != nil {
				return fmt.Errorf("delete alt titles for movie %d: %w", movieID, err)
			}
		}
		for _, k := range deduped {
			if _, err := q.AddMovieAltTitle(ctx, sqlc.AddMovieAltTitleParams{
				MovieID:    movieID,
				SourceType: k.sourceType,
				Title:      k.title,
				CleanTitle: k.cleanTitle,
			}); err != nil {
				return fmt.Errorf("add alt title for movie %d: %w", movieID, err)
			}
		}
	}
	if len(existing) > 0 {
		report.MovieAltTitles.Updated += len(deduped)
	} else {
		report.MovieAltTitles.Created += len(deduped)
	}
	return nil
}

func applyMovieFiles(
	ctx context.Context,
	q *sqlc.Queries,
	snap Snapshot,
	movieIDMap map[int64]int64,
	moviePathMap map[int64]string,
	skipMissing bool,
	reviewed string,
	dryRun bool,
	report *Report,
) error {
	roots := make([]string, 0, len(snap.RootFolders))
	for _, rf := range snap.RootFolders {
		roots = append(roots, rf.Path)
	}
	titles := make(map[int64]string, len(snap.Movies))
	for _, m := range snap.Movies {
		titles[m.ID] = m.Title
	}
	report.MissingFiles = []migrationfiles.MissingFile{}

	existingRows, err := q.ListMovieFiles(ctx)
	if err != nil {
		return fmt.Errorf("list movie files: %w", err)
	}
	byMovie := make(map[int64][]sqlc.MovieFile)
	for _, r := range existingRows {
		byMovie[r.MovieID] = append(byMovie[r.MovieID], r)
	}

	for _, mf := range snap.MovieFiles {
		report.MovieFiles.Total++
		telecineMovieID, ok := movieIDMap[mf.MovieID]
		if !ok {
			report.MovieFiles.Skipped++
			report.Warnings = append(report.Warnings, fmt.Sprintf("movie file %q (radarr movieId=%d): parent movie not found, skipping", mf.RelativePath, mf.MovieID))
			continue
		}

		fullPath := cleanPath(mf.Path)
		if fullPath == "" && mf.RelativePath != "" && moviePathMap[telecineMovieID] != "" {
			fullPath = filepath.Join(moviePathMap[telecineMovieID], mf.RelativePath)
		}
		if cause := migrationfiles.Cause(fullPath, roots); cause != "" {
			report.MovieFiles.Skipped++
			report.MissingFiles = append(report.MissingFiles, migrationfiles.MissingFile{
				Title: titles[mf.MovieID], Path: fullPath, Cause: cause, SourceParentID: mf.MovieID, SourceFileID: mf.ID,
			})
			continue
		}

		qualJSON, merr := json.Marshal(mf.Quality)
		if merr != nil {
			return fmt.Errorf("marshal movie file quality: %w", merr)
		}
		langs := mf.Languages
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}
		langsJSON, merr := json.Marshal(langs)
		if merr != nil {
			return fmt.Errorf("marshal movie file languages: %w", merr)
		}
		var miNull sql.NullString
		if mf.MediaInfo != nil {
			miBytes, merr := json.Marshal(mf.MediaInfo)
			if merr != nil {
				return fmt.Errorf("marshal movie file mediainfo: %w", merr)
			}
			miNull = sql.NullString{String: string(miBytes), Valid: true}
		}
		addedAt := time.Now().UTC().Format(time.RFC3339)
		if !mf.DateAdded.IsZero() {
			addedAt = mf.DateAdded.UTC().Format(time.RFC3339)
		}

		var matched *sqlc.MovieFile
		for i := range byMovie[telecineMovieID] {
			cand := &byMovie[telecineMovieID][i]
			if (mf.RelativePath != "" && cand.RelativePath == mf.RelativePath) ||
				(mf.RelativePath == "" && fullPath != "" && cand.Path == fullPath) {
				matched = cand
				break
			}
		}

		if matched != nil {
			if matched.RelativePath == mf.RelativePath &&
				matched.Path == fullPath &&
				matched.Size == mf.Size &&
				matched.OriginalFilePath == mf.OriginalFilePath &&
				matched.SceneName == mf.SceneName &&
				matched.ReleaseGroup == mf.ReleaseGroup &&
				matched.Edition == mf.Edition &&
				matched.QualityJson == string(qualJSON) &&
				matched.LanguagesJson == string(langsJSON) &&
				matched.IndexerFlags == int64(mf.IndexerFlags) &&
				matched.MediaInfoJson == miNull {
				report.MovieFiles.Unchanged++
				continue
			}
			if !dryRun {
				if err := refusePendingRemoval(ctx, q, fullPath); err != nil {
					return err
				}
				upd, uerr := q.UpdateMovieFile(ctx, sqlc.UpdateMovieFileParams{
					ID:               matched.ID,
					RelativePath:     mf.RelativePath,
					Path:             fullPath,
					Size:             mf.Size,
					OriginalFilePath: mf.OriginalFilePath,
					SceneName:        mf.SceneName,
					ReleaseGroup:     mf.ReleaseGroup,
					Edition:          mf.Edition,
					QualityJson:      string(qualJSON),
					LanguagesJson:    string(langsJSON),
					IndexerFlags:     int64(mf.IndexerFlags),
					MediaInfoJson:    miNull,
				})
				if uerr != nil {
					return fmt.Errorf("update movie file %d: %w", matched.ID, uerr)
				}
				*matched = upd
			}
			report.MovieFiles.Updated++
			continue
		}

		if !dryRun {
			if err := refusePendingRemoval(ctx, q, fullPath); err != nil {
				return err
			}
			created, cerr := q.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
				MovieID:          telecineMovieID,
				RelativePath:     mf.RelativePath,
				Path:             fullPath,
				Size:             mf.Size,
				DateAdded:        addedAt,
				OriginalFilePath: mf.OriginalFilePath,
				SceneName:        mf.SceneName,
				ReleaseGroup:     mf.ReleaseGroup,
				Edition:          mf.Edition,
				QualityJson:      string(qualJSON),
				LanguagesJson:    string(langsJSON),
				IndexerFlags:     int64(mf.IndexerFlags),
				MediaInfoJson:    miNull,
			})
			if cerr != nil {
				return fmt.Errorf("create movie file %q: %w", mf.RelativePath, cerr)
			}
			byMovie[telecineMovieID] = append(byMovie[telecineMovieID], created)
		}
		report.MovieFiles.Created++
	}
	report.MissingFilesFingerprint = migrationfiles.Fingerprint(report.MissingFiles)
	if !dryRun {
		if err := migrationfiles.Confirmed(report.MissingFiles, skipMissing, reviewed); err != nil {
			return err
		}
	}
	return nil
}

type maskedFieldSet map[string]MaskedCredentialProvider

func maskedProviderKey(kind, name string) string {
	return kind + "\x00" + strings.TrimSpace(name)
}

func buildMaskedFieldSet(items []MaskedCredentialProvider) maskedFieldSet {
	out := make(maskedFieldSet, len(items))
	for _, item := range items {
		key := maskedProviderKey(item.Kind, item.Name)
		if prev, exists := out[key]; exists {
			item.MaskedFields = append(slices.Clone(prev.MaskedFields), item.MaskedFields...)
		}
		out[key] = item
	}
	return out
}

func (m maskedFieldSet) isMasked(kind, name, field string) bool {
	return slices.ContainsFunc(m[maskedProviderKey(kind, name)].MaskedFields, func(f string) bool {
		return strings.EqualFold(strings.TrimSpace(f), field)
	})
}

func (m maskedFieldSet) recordUnresolved(report *Report, kind, sourceName, targetName string, settingsJSON []byte) {
	provider, ok := m[maskedProviderKey(kind, sourceName)]
	if !ok {
		return
	}
	var settings map[string]json.RawMessage
	_ = json.Unmarshal(settingsJSON, &settings)
	fields := make([]string, 0, len(provider.MaskedFields))
	for _, field := range provider.MaskedFields {
		var value string
		for key, raw := range settings {
			if strings.EqualFold(key, field) {
				_ = json.Unmarshal(raw, &value)
				break
			}
		}
		if value == "" || strings.TrimSpace(value) == maskedSecret {
			fields = append(fields, field)
		}
	}
	if len(fields) != 0 {
		provider.Name, provider.MaskedFields = targetName, fields
		report.UnresolvedSecretProviders = append(report.UnresolvedSecretProviders, provider)
	}
}

func preserveMaskedNotificationSecrets(n *domain.NotificationConfig, existingSettingsJSON string, masked maskedFieldSet) string {
	if masked == nil {
		return ""
	}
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
		report.Indexers.Total++
		tags := remapTagIDs(idx.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)

		if ex, ok := byName[idx.Name]; ok {
			if ex.Kind == string(idx.Kind) && masked != nil {
				mask := migrationcred.MaskedFields{APIKey: masked.isMasked("indexer", idx.Name, "apiKey")}
				settings, conflict, err := migrationcred.MergeIndexerAPIKey(idx.Settings, &ex.SettingsJson, mask, ex.TagsJson, tags, loadProxyRoutes)
				if err != nil {
					return err
				}
				if conflict != "" {
					report.Indexers.Skipped++
					report.Warnings = append(report.Warnings, fmt.Sprintf("indexer %q: skipped update because masked credentials cannot be reused across changed %s", idx.Name, conflict))
					continue
				}
				idx.Settings = settings
			}
			settingsJSON, merr := json.Marshal(idx.Settings)
			if merr != nil {
				return fmt.Errorf("marshal indexer %q settings: %w", idx.Name, merr)
			}
			masked.recordUnresolved(report, "indexer", idx.Name, idx.Name, settingsJSON)
			if ex.Kind == string(idx.Kind) &&
				ex.Enabled == boolToInt64(idx.Enabled) &&
				ex.EnableRss == boolToInt64(idx.EnableRSS) &&
				ex.EnableAutomaticSearch == boolToInt64(idx.EnableAutomaticSearch) &&
				ex.EnableInteractiveSearch == boolToInt64(idx.EnableInteractiveSearch) &&
				ex.Priority == int64(idx.Priority) &&
				ex.SettingsJson == string(settingsJSON) &&
				ex.TagsJson == string(tagsJSON) {
				report.Indexers.Unchanged++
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
			report.Indexers.Updated++
			continue
		}

		settingsJSON, merr := json.Marshal(idx.Settings)
		if merr != nil {
			return fmt.Errorf("marshal indexer %q settings: %w", idx.Name, merr)
		}
		masked.recordUnresolved(report, "indexer", idx.Name, idx.Name, settingsJSON)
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
		report.Indexers.Created++
	}
	return nil
}

func preserveExistingDownloadClientTVCategory(dc *domain.DownloadClientConfig, prev domain.DownloadClientSettings) {
	switch s := dc.Settings.(type) {
	case domain.QBittorrentSettings:
		if p, ok := prev.(domain.QBittorrentSettings); ok && s.TVCategory == "" && p.TVCategory != "" {
			s.TVCategory = p.TVCategory
			dc.Settings = s
		}
	case domain.TransmissionSettings:
		if p, ok := prev.(domain.TransmissionSettings); ok && s.TVCategory == "" && p.TVCategory != "" {
			s.TVCategory = p.TVCategory
			dc.Settings = s
		}
	case domain.SABnzbdSettings:
		if p, ok := prev.(domain.SABnzbdSettings); ok && s.TVCategory == "" && p.TVCategory != "" {
			s.TVCategory = p.TVCategory
			dc.Settings = s
		}
	case domain.NZBGetSettings:
		if p, ok := prev.(domain.NZBGetSettings); ok && s.TVCategory == "" && p.TVCategory != "" {
			s.TVCategory = p.TVCategory
			dc.Settings = s
		}
	}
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
		report.DownloadClients.Total++
		tags := remapTagIDs(dc.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)

		if ex, ok := byName[dc.Name]; ok {
			if ex.Kind == string(dc.Kind) {
				prev, _ := domain.UnmarshalDownloadClientSettings(dc.Kind, []byte(ex.SettingsJson))
				if masked != nil {
					mask := migrationcred.MaskedFields{APIKey: masked.isMasked("download_client", dc.Name, "apiKey"), Password: masked.isMasked("download_client", dc.Name, "password")}
					settings, allowed := migrationcred.MergeDownloadClientSecrets(dc.Settings, prev, true, mask)
					if !allowed {
						report.DownloadClients.Skipped++
						report.Warnings = append(report.Warnings, fmt.Sprintf("download client %q: masked credentials cannot be bound to the stored endpoint and account", dc.Name))
						continue
					}
					dc.Settings = settings
				}
				preserveExistingDownloadClientTVCategory(&dc, prev)
			}
			settingsJSON, merr := json.Marshal(dc.Settings)
			if merr != nil {
				return fmt.Errorf("marshal download client %q settings: %w", dc.Name, merr)
			}
			masked.recordUnresolved(report, "download_client", dc.Name, dc.Name, settingsJSON)
			if ex.Kind == string(dc.Kind) &&
				ex.Enabled == boolToInt64(dc.Enabled) &&
				ex.Priority == int64(dc.Priority) &&
				ex.RemoveCompletedDownloads == boolToInt64(dc.RemoveCompletedDownloads) &&
				ex.RemoveFailedDownloads == boolToInt64(dc.RemoveFailedDownloads) &&
				ex.SettingsJson == string(settingsJSON) &&
				ex.TagsJson == string(tagsJSON) {
				report.DownloadClients.Unchanged++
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
			report.DownloadClients.Updated++
			continue
		}

		settingsJSON, merr := json.Marshal(dc.Settings)
		if merr != nil {
			return fmt.Errorf("marshal download client %q settings: %w", dc.Name, merr)
		}
		masked.recordUnresolved(report, "download_client", dc.Name, dc.Name, settingsJSON)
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
		report.DownloadClients.Created++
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
		report.Notifications.Total++
		origName := n.Name
		triggersJSON, merr := json.Marshal(n.Triggers)
		if merr != nil {
			return fmt.Errorf("marshal notification %q triggers: %w", origName, merr)
		}
		tags := remapTagIDs(n.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)

		targetName := origName
		if ex, ok := byName[targetName]; ok {
			incomingScope := n.MediaScope
			if incomingScope == "" {
				incomingScope = domain.MediaTypeMovie
			}
			scopeConflict := ex.MediaScope != "" && ex.MediaScope != string(incomingScope)
			if ex.Kind == string(n.Kind) && !scopeConflict {
				cand := n
				if preserveMaskedNotificationSecrets(&cand, ex.SettingsJson, masked) == "" {
					candSettingsJSON, cerr := json.Marshal(cand.Settings)
					if cerr != nil {
						return fmt.Errorf("marshal notification %q settings: %w", origName, cerr)
					}
					if ex.SettingsJson == string(candSettingsJSON) {
						masked.recordUnresolved(report, "notification", origName, targetName, candSettingsJSON)
						if ex.Enabled == boolToInt64(cand.Enabled) &&
							ex.MediaScope == string(cand.MediaScope) &&
							ex.TriggersJson == string(triggersJSON) &&
							ex.TagsJson == string(tagsJSON) {
							report.Notifications.Unchanged++
							continue
						}
						if !dryRun {
							upd, uerr := q.UpdateNotification(ctx, sqlc.UpdateNotificationParams{
								ID:           ex.ID,
								Kind:         string(cand.Kind),
								Name:         targetName,
								Enabled:      boolToInt64(cand.Enabled),
								MediaScope:   string(cand.MediaScope),
								TriggersJson: string(triggersJSON),
								SettingsJson: string(candSettingsJSON),
								TagsJson:     string(tagsJSON),
							})
							if uerr != nil {
								return fmt.Errorf("update notification %q: %w", targetName, uerr)
							}
							byName[targetName] = upd
						}
						report.Notifications.Updated++
						continue
					}
				}
			}

			// Collision with an existing notification that has different settings, kind, or media scope.
			// Do not overwrite the existing entry; disambiguate under "<Name> (Radarr)" scoped to movies.
			targetName = origName + " (Radarr)"
			n.MediaScope = domain.MediaTypeMovie
			if altEx, altOk := byName[targetName]; altOk {
				if altEx.Kind == string(n.Kind) {
					altCand := n
					altCand.Name = origName
					if conflict := preserveMaskedNotificationSecrets(&altCand, altEx.SettingsJson, masked); conflict != "" {
						report.Notifications.Skipped++
						report.Warnings = append(report.Warnings, fmt.Sprintf("notification %q: skipped because masked credentials cannot be reused: %s", targetName, conflict))
						continue
					}
					n.Settings = altCand.Settings
				}
				settingsJSON, merr := json.Marshal(n.Settings)
				if merr != nil {
					return fmt.Errorf("marshal notification %q settings: %w", targetName, merr)
				}
				masked.recordUnresolved(report, "notification", origName, targetName, settingsJSON)
				if altEx.Kind == string(n.Kind) &&
					altEx.Enabled == boolToInt64(n.Enabled) &&
					altEx.MediaScope == string(n.MediaScope) &&
					altEx.TriggersJson == string(triggersJSON) &&
					altEx.SettingsJson == string(settingsJSON) &&
					altEx.TagsJson == string(tagsJSON) {
					report.Notifications.Unchanged++
					continue
				}
				if !dryRun {
					upd, uerr := q.UpdateNotification(ctx, sqlc.UpdateNotificationParams{
						ID:           altEx.ID,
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
				}
				report.Notifications.Updated++
				continue
			}
		}

		settingsJSON, merr := json.Marshal(n.Settings)
		if merr != nil {
			return fmt.Errorf("marshal notification %q settings: %w", targetName, merr)
		}
		masked.recordUnresolved(report, "notification", origName, targetName, settingsJSON)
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
		report.Notifications.Created++
	}
	return nil
}

func applyBlocklist(
	ctx context.Context,
	q *sqlc.Queries,
	items []domain.BlocklistItem,
	movieIDMap map[int64]int64,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListAllBlocklist(ctx)
	if err != nil {
		return fmt.Errorf("list blocklist: %w", err)
	}
	type blKey struct {
		movieID  int64
		source   string
		date     string
		protocol string
		infohash string
	}
	existing := make(map[blKey]struct{}, len(existingRows))
	for _, r := range existingRows {
		existing[blKey{
			movieID:  r.MovieID,
			source:   r.SourceTitle,
			date:     r.Date,
			protocol: r.Protocol,
			infohash: r.TorrentInfohash,
		}] = struct{}{}
	}

	for _, b := range items {
		report.Blocklist.Total++
		telecineMovieID, ok := movieIDMap[b.MovieID]
		if !ok {
			report.Blocklist.Skipped++
			continue
		}
		dateStr := b.Date.UTC().Format(time.RFC3339)
		proto := string(b.Protocol)
		if !b.Protocol.Valid() {
			proto = string(domain.ProtocolUnknown)
		}
		k := blKey{
			movieID:  telecineMovieID,
			source:   b.SourceTitle,
			date:     dateStr,
			protocol: proto,
			infohash: b.TorrentInfoHash,
		}
		if _, dup := existing[k]; dup {
			report.Blocklist.Unchanged++
			continue
		}
		existing[k] = struct{}{}

		qualJSON, _ := json.Marshal(b.Quality)
		langs := b.Languages
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}
		langsJSON, _ := json.Marshal(langs)

		if !dryRun {
			if _, cerr := q.CreateBlocklistItem(ctx, sqlc.CreateBlocklistItemParams{
				MovieID:         telecineMovieID,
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
				return fmt.Errorf("create blocklist item %q: %w", b.SourceTitle, cerr)
			}
		}
		report.Blocklist.Created++
	}
	return nil
}

func applyHistory(
	ctx context.Context,
	q *sqlc.Queries,
	events []domain.HistoryEvent,
	movieIDMap map[int64]int64,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListAllHistory(ctx)
	if err != nil {
		return fmt.Errorf("list history: %w", err)
	}
	type histKey struct {
		movieID    int64
		eventType  string
		source     string
		date       string
		downloadID string
	}
	existing := make(map[histKey]struct{}, len(existingRows))
	for _, r := range existingRows {
		existing[histKey{
			movieID:    r.MovieID.Int64,
			eventType:  r.EventType,
			source:     r.SourceTitle,
			date:       r.Date,
			downloadID: r.DownloadID,
		}] = struct{}{}
	}

	for _, h := range events {
		report.History.Total++
		var movieIDNull sql.NullInt64
		if h.MovieID != nil && *h.MovieID > 0 {
			mapped, ok := movieIDMap[*h.MovieID]
			if !ok {
				report.History.Skipped++
				continue
			}
			movieIDNull = sql.NullInt64{Int64: mapped, Valid: true}
		}
		dateStr := h.Date.UTC().Format(time.RFC3339)
		k := histKey{
			movieID:    movieIDNull.Int64,
			eventType:  string(h.EventType),
			source:     h.SourceTitle,
			date:       dateStr,
			downloadID: h.DownloadID,
		}
		if _, dup := existing[k]; dup {
			report.History.Unchanged++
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
			if _, cerr := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
				MovieID:       movieIDNull,
				SourceTitle:   h.SourceTitle,
				QualityJson:   string(qualJSON),
				LanguagesJson: string(langsJSON),
				EventType:     string(h.EventType),
				DownloadID:    h.DownloadID,
				DataJson:      string(dataJSON),
				Date:          dateStr,
			}); cerr != nil {
				return fmt.Errorf("create history event %q: %w", h.SourceTitle, cerr)
			}
		}
		report.History.Created++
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

// ErrRemovalPending means a migrated movie file is one a committed delete
// or replacement has not finished removing, or one an uncommitted group
// published and can still undo: cataloguing it would leave a row the
// journal then takes the file from under.
var ErrRemovalPending = errors.New("a committed removal of the file has not finished")

// refusePendingRemoval fails, in the migration's write transaction, for a
// file a committed delete still removes. The journal records the file with
// its parent folders resolved, so the path is checked as the backup names
// it and with its parent's symlinks resolved; distinct hard links stay
// distinct entries.
func refusePendingRemoval(ctx context.Context, q *sqlc.Queries, path string) error {
	paths := []string{path}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		if resolved := filepath.Join(dir, filepath.Base(path)); resolved != path {
			paths = append(paths, resolved)
		}
	}
	for _, p := range paths {
		n, err := q.CountCommittedRemovalsOfPath(ctx, p)
		if err != nil {
			return fmt.Errorf("check pending removals of %q: %w", p, err)
		}
		if n > 0 {
			return fmt.Errorf("%w: %q; migrate again once Telecine has finished it", ErrRemovalPending, path)
		}
		n, err = q.CountUndoableOpsCoveringPath(ctx, p)
		if err != nil {
			return fmt.Errorf("check unfinished file operations at %q: %w", p, err)
		}
		if n > 0 {
			return fmt.Errorf("%w: %q is the destination of an unfinished file operation; migrate again once Telecine has finished it", ErrRemovalPending, path)
		}
	}
	return nil
}
