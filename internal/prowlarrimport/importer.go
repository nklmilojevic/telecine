package prowlarrimport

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
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Run reads Prowlarr data from the configured source (SQLite DB, backup zip, or live /api/v1)
// and applies it idempotently into the target Telecine store (or simulates the migration on DryRun).
func Run(ctx context.Context, opts Options) (*Report, error) {
	snap, err := readSnapshot(ctx, opts)
	if err != nil {
		return nil, redactErrorWithOpts(opts, err)
	}

	st := opts.TargetStore
	var cleanup func()
	if st == nil {
		opened, cleanFn, err := openTargetStore(ctx, opts)
		if err != nil {
			return nil, redactErrorWithOpts(opts, err)
		}
		st = opened
		cleanup = cleanFn
	}
	if cleanup != nil {
		defer cleanup()
	}

	return ApplySnapshot(ctx, st, snap, opts)
}

func openTargetStore(ctx context.Context, opts Options) (*store.Store, func(), error) {
	targetDB := strings.TrimSpace(opts.TargetDB)
	useTemp := false
	if opts.DryRun {
		if targetDB == "" {
			useTemp = true
		} else if _, err := os.Stat(targetDB); errors.Is(err, os.ErrNotExist) {
			useTemp = true
		}
	}

	if useTemp {
		tmpDir, err := os.MkdirTemp("", "telecine-prowlarr-dryrun-*")
		if err != nil {
			return nil, nil, fmt.Errorf("create dry-run temp dir: %w", err)
		}
		st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
		if err != nil {
			_ = os.RemoveAll(tmpDir)
			return nil, nil, fmt.Errorf("open dry-run temp store: %w", err)
		}
		return st, func() {
			_ = st.Close()
			_ = os.RemoveAll(tmpDir)
		}, nil
	}

	if targetDB == "" {
		return nil, nil, errors.New("target database path must not be empty")
	}
	st, err := store.Open(ctx, targetDB)
	if err != nil {
		return nil, nil, fmt.Errorf("open target store %q: %w", targetDB, err)
	}
	return st, func() {
		_ = st.Close()
	}, nil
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
		return ReadLiveAPI(ctx, opts.FromURL, opts.FromAPIKey, opts.HTTPClient, opts.Redactor)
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
			return nil, redactErrorWithOpts(opts, err)
		}
		scrubReportWarnings(&report, opts, snap.ProwlarrAPIKey)
		return &report, nil
	}

	if err := st.WithTx(ctx, func(q *sqlc.Queries) error {
		var err error
		report, err = applyWithQueries(ctx, q, snap, opts, false)
		return err
	}); err != nil {
		return nil, redactErrorWithOpts(opts, err)
	}

	extractedKey := strings.TrimSpace(snap.ProwlarrAPIKey)
	if opts.PreserveAPIKey && extractedKey != "" {
		if cfgPath := strings.TrimSpace(opts.TargetConfigPath); cfgPath != "" {
			baseCfg := config.Default()
			if st.Path() != "" {
				baseCfg.DBPath = st.Path()
			} else if strings.TrimSpace(opts.TargetDB) != "" {
				baseCfg.DBPath = opts.TargetDB
			}
			if err := config.SaveAPIKey(cfgPath, baseCfg, extractedKey); err != nil {
				return nil, redactErrorWithOpts(opts, fmt.Errorf("save preserved API key to %q: %w", cfgPath, err))
			}
		}
		report.APIKeyPreserved = true
	}

	scrubReportWarnings(&report, opts, extractedKey)
	return &report, nil
}

type maskedProviderKey struct {
	kind string
	name string
}

func buildMaskedLookup(entries []MaskedCredentialProvider) map[maskedProviderKey]map[string]bool {
	out := make(map[maskedProviderKey]map[string]bool, len(entries))
	for _, entry := range entries {
		key := maskedProviderKey{
			kind: strings.ToLower(strings.TrimSpace(entry.Kind)),
			name: strings.TrimSpace(entry.Name),
		}
		fields := out[key]
		if fields == nil {
			fields = make(map[string]bool, len(entry.MaskedFields))
			out[key] = fields
		}
		for _, f := range entry.MaskedFields {
			fields[strings.ToLower(strings.TrimSpace(f))] = true
		}
	}
	return out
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
	maskedFields := slices.Clone(snap.MaskedSecretFields)
	if maskedFields == nil {
		maskedFields = []MaskedCredentialProvider{}
	}

	report := Report{
		Source:             snap.Source,
		DryRun:             dryRun,
		ExtractedAPIKey:    strings.TrimSpace(snap.ProwlarrAPIKey),
		SkippedProviders:   skippedProviders,
		MaskedSecretFields: maskedFields,
		Warnings:           slices.Clone(snap.Warnings),
	}

	maskedLookup := buildMaskedLookup(snap.MaskedSecretFields)

	tagIDMap, err := applyTags(ctx, q, snap.Tags, dryRun, &report)
	if err != nil {
		return Report{}, err
	}
	// In Prowlarr, indexer tags bind indexers to Indexer Proxies (e.g. FlareSolverr) rather than
	// restricting which Radarr movies or Sonarr series may search them. Keep only proxy-referenced
	// tags on imported Prowlarr indexers so operational Prowlarr tags ("usenet", "private", etc.)
	// never hide indexers from untagged movies or series.
	proxyTagIDs := make(map[int64]struct{})
	for _, p := range snap.IndexerProxies {
		for _, remapped := range remapTagIDs(p.Tags, tagIDMap) {
			proxyTagIDs[remapped] = struct{}{}
		}
	}
	if err := applyIndexers(ctx, q, snap.Indexers, tagIDMap, proxyTagIDs, maskedLookup, dryRun, &report); err != nil {
		return Report{}, err
	}
	if err := applyIndexerProxies(ctx, q, snap.IndexerProxies, tagIDMap, maskedLookup, dryRun, &report); err != nil {
		return Report{}, err
	}
	if err := applyDownloadClients(ctx, q, snap.DownloadClients, tagIDMap, maskedLookup, dryRun, &report); err != nil {
		return Report{}, err
	}
	if err := applyNotifications(ctx, q, snap.Notifications, tagIDMap, maskedLookup, dryRun, &report); err != nil {
		return Report{}, err
	}

	if opts.PreserveAPIKey && !dryRun && report.ExtractedAPIKey != "" {
		if err := syncHostSettingAPIKey(ctx, q, report.ExtractedAPIKey, nowStr); err != nil {
			return Report{}, err
		}
	}

	return report, nil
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

func applyIndexers(
	ctx context.Context,
	q *sqlc.Queries,
	indexers []domain.IndexerConfig,
	tagIDMap map[int64]int64,
	proxyTagIDs map[int64]struct{},
	maskedLookup map[maskedProviderKey]map[string]bool,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListIndexers(ctx)
	if err != nil {
		return fmt.Errorf("list indexers: %w", err)
	}
	byName := make(map[string]sqlc.Indexer, len(existingRows))
	for _, r := range existingRows {
		byName[r.Name] = r
	}

	for _, idx := range indexers {
		name := strings.TrimSpace(idx.Name)
		report.Counts.Indexers.Total++
		if name == "" {
			report.Counts.Indexers.Skipped++
			report.Warnings = append(report.Warnings, "skipped indexer with empty name")
			continue
		}

		remapped := remapTagIDs(idx.Tags, tagIDMap)
		tags := make([]int64, 0, len(remapped))
		for _, tid := range remapped {
			if _, isProxyTag := proxyTagIDs[tid]; isProxyTag {
				tags = append(tags, tid)
			}
		}
		tagsJSON, _ := json.Marshal(tags)
		maskedFields := maskedLookup[maskedProviderKey{kind: "indexer", name: name}]

		if ex, ok := byName[name]; ok {
			var exSettings domain.IndexerSettings
			if domain.IndexerKind(ex.Kind).Valid() {
				if decoded, uerr := domain.UnmarshalIndexerSettings(domain.IndexerKind(ex.Kind), []byte(ex.SettingsJson)); uerr == nil {
					exSettings = decoded
				}
			}

			exBase := normalizeBaseURL(indexerBaseURL(domain.IndexerKind(ex.Kind), exSettings))
			inBase := normalizeBaseURL(indexerBaseURL(idx.Kind, idx.Settings))
			if ex.Kind != string(idx.Kind) || exBase != inBase {
				report.Counts.Indexers.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"skipped indexer %q: name collides with existing %s indexer (%s) vs incoming %s (%s)",
					name, ex.Kind, exBase, idx.Kind, inBase,
				))
				continue
			}

			// Preserve any existing Radarr/Sonarr tags on the indexer and union incoming proxy tags.
			var exTags []int64
			if strings.TrimSpace(ex.TagsJson) != "" {
				_ = json.Unmarshal([]byte(ex.TagsJson), &exTags)
			}
			mergedTags := make([]int64, 0, len(exTags)+len(tags))
			seenTag := make(map[int64]struct{}, len(exTags)+len(tags))
			for _, tid := range exTags {
				if _, dup := seenTag[tid]; !dup {
					seenTag[tid] = struct{}{}
					mergedTags = append(mergedTags, tid)
				}
			}
			for _, tid := range tags {
				if _, dup := seenTag[tid]; !dup {
					seenTag[tid] = struct{}{}
					mergedTags = append(mergedTags, tid)
				}
			}
			slices.Sort(mergedTags)
			mergedTagsJSON, _ := json.Marshal(mergedTags)

			mergedSettings := mergeIndexerSecrets(idx.Settings, exSettings, maskedFields)
			settingsJSON, merr := json.Marshal(mergedSettings)
			if merr != nil {
				return fmt.Errorf("marshal indexer %q settings: %w", name, merr)
			}

			if ex.Kind == string(idx.Kind) &&
				ex.Enabled == boolToInt64(idx.Enabled) &&
				ex.EnableRss == boolToInt64(idx.EnableRSS) &&
				ex.EnableAutomaticSearch == boolToInt64(idx.EnableAutomaticSearch) &&
				ex.EnableInteractiveSearch == boolToInt64(idx.EnableInteractiveSearch) &&
				ex.Priority == int64(idx.Priority) &&
				ex.SettingsJson == string(settingsJSON) &&
				ex.TagsJson == string(mergedTagsJSON) {
				report.Counts.Indexers.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateIndexer(ctx, sqlc.UpdateIndexerParams{
					ID:                      ex.ID,
					Kind:                    string(idx.Kind),
					Name:                    name,
					Enabled:                 boolToInt64(idx.Enabled),
					EnableRss:               boolToInt64(idx.EnableRSS),
					EnableAutomaticSearch:   boolToInt64(idx.EnableAutomaticSearch),
					EnableInteractiveSearch: boolToInt64(idx.EnableInteractiveSearch),
					Priority:                int64(idx.Priority),
					SettingsJson:            string(settingsJSON),
					TagsJson:                string(mergedTagsJSON),
				})
				if uerr != nil {
					return fmt.Errorf("update indexer %q: %w", name, uerr)
				}
				byName[name] = upd
			}
			report.Counts.Indexers.Updated++
			continue
		}

		cleanSettings := mergeIndexerSecrets(idx.Settings, nil, maskedFields)
		settingsJSON, merr := json.Marshal(cleanSettings)
		if merr != nil {
			return fmt.Errorf("marshal indexer %q settings: %w", name, merr)
		}

		if !dryRun {
			created, cerr := q.CreateIndexer(ctx, sqlc.CreateIndexerParams{
				Kind:                    string(idx.Kind),
				Name:                    name,
				Enabled:                 boolToInt64(idx.Enabled),
				EnableRss:               boolToInt64(idx.EnableRSS),
				EnableAutomaticSearch:   boolToInt64(idx.EnableAutomaticSearch),
				EnableInteractiveSearch: boolToInt64(idx.EnableInteractiveSearch),
				Priority:                int64(idx.Priority),
				SettingsJson:            string(settingsJSON),
				TagsJson:                string(tagsJSON),
			})
			if cerr != nil {
				return fmt.Errorf("create indexer %q: %w", name, cerr)
			}
			byName[name] = created
		} else {
			byName[name] = sqlc.Indexer{
				Kind:                    string(idx.Kind),
				Name:                    name,
				Enabled:                 boolToInt64(idx.Enabled),
				EnableRss:               boolToInt64(idx.EnableRSS),
				EnableAutomaticSearch:   boolToInt64(idx.EnableAutomaticSearch),
				EnableInteractiveSearch: boolToInt64(idx.EnableInteractiveSearch),
				Priority:                int64(idx.Priority),
				SettingsJson:            string(settingsJSON),
				TagsJson:                string(tagsJSON),
			}
		}
		report.Counts.Indexers.Created++
	}
	return nil
}

func applyIndexerProxies(
	ctx context.Context,
	q *sqlc.Queries,
	proxies []domain.IndexerProxyConfig,
	tagIDMap map[int64]int64,
	maskedLookup map[maskedProviderKey]map[string]bool,
	dryRun bool,
	report *Report,
) error {
	existingRows, err := q.ListIndexerProxies(ctx)
	if err != nil {
		return fmt.Errorf("list indexer proxies: %w", err)
	}
	byName := make(map[string]sqlc.IndexerProxy, len(existingRows))
	for _, r := range existingRows {
		byName[r.Name] = r
	}

	for _, p := range proxies {
		name := strings.TrimSpace(p.Name)
		report.Counts.IndexerProxies.Total++
		if name == "" {
			report.Counts.IndexerProxies.Skipped++
			report.Warnings = append(report.Warnings, "skipped indexer proxy with empty name")
			continue
		}

		tags := remapTagIDs(p.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)
		maskedFields := maskedLookup[maskedProviderKey{kind: "indexer_proxy", name: name}]

		if ex, ok := byName[name]; ok {
			if ex.Kind != string(p.Kind) {
				report.Counts.IndexerProxies.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"skipped indexer proxy %q: name collides with existing kind %q vs incoming kind %q",
					name, ex.Kind, p.Kind,
				))
				continue
			}

			var exPayload indexerProxySettingsPayload
			_ = json.Unmarshal([]byte(ex.SettingsJson), &exPayload)

			password := mergeMaskedSecret(p.Password, exPayload.Password, maskedFields["password"])
			payload := indexerProxySettingsPayload{
				Host:           p.Host,
				Port:           p.Port,
				Username:       p.Username,
				Password:       password,
				RequestTimeout: p.RequestTimeout,
			}
			settingsJSON, merr := json.Marshal(payload)
			if merr != nil {
				return fmt.Errorf("marshal indexer proxy %q settings: %w", name, merr)
			}

			if ex.Kind == string(p.Kind) &&
				ex.SettingsJson == string(settingsJSON) &&
				ex.TagsJson == string(tagsJSON) {
				report.Counts.IndexerProxies.Unchanged++
				continue
			}
			if !dryRun {
				upd, uerr := q.UpdateIndexerProxy(ctx, sqlc.UpdateIndexerProxyParams{
					ID:           ex.ID,
					Kind:         string(p.Kind),
					Name:         name,
					SettingsJson: string(settingsJSON),
					TagsJson:     string(tagsJSON),
				})
				if uerr != nil {
					return fmt.Errorf("update indexer proxy %q: %w", name, uerr)
				}
				byName[name] = upd
			}
			report.Counts.IndexerProxies.Updated++
			continue
		}

		password := mergeMaskedSecret(p.Password, "", maskedFields["password"])
		payload := indexerProxySettingsPayload{
			Host:           p.Host,
			Port:           p.Port,
			Username:       p.Username,
			Password:       password,
			RequestTimeout: p.RequestTimeout,
		}
		settingsJSON, merr := json.Marshal(payload)
		if merr != nil {
			return fmt.Errorf("marshal indexer proxy %q settings: %w", name, merr)
		}

		if !dryRun {
			created, cerr := q.CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
				Kind:         string(p.Kind),
				Name:         name,
				SettingsJson: string(settingsJSON),
				TagsJson:     string(tagsJSON),
			})
			if cerr != nil {
				return fmt.Errorf("create indexer proxy %q: %w", name, cerr)
			}
			byName[name] = created
		} else {
			byName[name] = sqlc.IndexerProxy{
				Kind:         string(p.Kind),
				Name:         name,
				SettingsJson: string(settingsJSON),
				TagsJson:     string(tagsJSON),
			}
		}
		report.Counts.IndexerProxies.Created++
	}
	return nil
}

func applyDownloadClients(
	ctx context.Context,
	q *sqlc.Queries,
	clients []domain.DownloadClientConfig,
	tagIDMap map[int64]int64,
	maskedLookup map[maskedProviderKey]map[string]bool,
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
		name := strings.TrimSpace(dc.Name)
		report.Counts.DownloadClients.Total++
		if name == "" {
			report.Counts.DownloadClients.Skipped++
			report.Warnings = append(report.Warnings, "skipped download client with empty name")
			continue
		}

		tags := remapTagIDs(dc.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)
		maskedFields := maskedLookup[maskedProviderKey{kind: "download_client", name: name}]

		if ex, ok := byName[name]; ok {
			if ex.Kind != string(dc.Kind) {
				report.Counts.DownloadClients.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"skipped download client %q: name collides with existing kind %q vs incoming kind %q",
					name, ex.Kind, dc.Kind,
				))
				continue
			}

			var exSettings domain.DownloadClientSettings
			if domain.DownloadClientKind(ex.Kind).Valid() {
				if decoded, uerr := domain.UnmarshalDownloadClientSettings(domain.DownloadClientKind(ex.Kind), []byte(ex.SettingsJson)); uerr == nil {
					exSettings = decoded
				}
			}

			mergedSettings := mergeDownloadClientSecrets(dc.Settings, exSettings, maskedFields)
			settingsJSON, merr := json.Marshal(mergedSettings)
			if merr != nil {
				return fmt.Errorf("marshal download client %q settings: %w", name, merr)
			}

			if ex.Kind == string(dc.Kind) &&
				ex.Enabled == boolToInt64(dc.Enabled) &&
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
					Name:                     name,
					Enabled:                  boolToInt64(dc.Enabled),
					Priority:                 int64(dc.Priority),
					RemoveCompletedDownloads: boolToInt64(dc.RemoveCompletedDownloads),
					RemoveFailedDownloads:    boolToInt64(dc.RemoveFailedDownloads),
					SettingsJson:             string(settingsJSON),
					TagsJson:                 string(tagsJSON),
				})
				if uerr != nil {
					return fmt.Errorf("update download client %q: %w", name, uerr)
				}
				byName[name] = upd
			}
			report.Counts.DownloadClients.Updated++
			continue
		}

		cleanSettings := mergeDownloadClientSecrets(dc.Settings, nil, maskedFields)
		settingsJSON, merr := json.Marshal(cleanSettings)
		if merr != nil {
			return fmt.Errorf("marshal download client %q settings: %w", name, merr)
		}

		if !dryRun {
			created, cerr := q.CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
				Kind:                     string(dc.Kind),
				Name:                     name,
				Enabled:                  boolToInt64(dc.Enabled),
				Priority:                 int64(dc.Priority),
				RemoveCompletedDownloads: boolToInt64(dc.RemoveCompletedDownloads),
				RemoveFailedDownloads:    boolToInt64(dc.RemoveFailedDownloads),
				SettingsJson:             string(settingsJSON),
				TagsJson:                 string(tagsJSON),
			})
			if cerr != nil {
				return fmt.Errorf("create download client %q: %w", name, cerr)
			}
			byName[name] = created
		} else {
			byName[name] = sqlc.DownloadClient{
				Kind:                     string(dc.Kind),
				Name:                     name,
				Enabled:                  boolToInt64(dc.Enabled),
				Priority:                 int64(dc.Priority),
				RemoveCompletedDownloads: boolToInt64(dc.RemoveCompletedDownloads),
				RemoveFailedDownloads:    boolToInt64(dc.RemoveFailedDownloads),
				SettingsJson:             string(settingsJSON),
				TagsJson:                 string(tagsJSON),
			}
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
	maskedLookup map[maskedProviderKey]map[string]bool,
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
		name := strings.TrimSpace(n.Name)
		report.Counts.Notifications.Total++
		if name == "" {
			report.Counts.Notifications.Skipped++
			report.Warnings = append(report.Warnings, "skipped notification with empty name")
			continue
		}

		triggersJSON, merr := json.Marshal(n.Triggers)
		if merr != nil {
			return fmt.Errorf("marshal notification %q triggers: %w", name, merr)
		}
		tags := remapTagIDs(n.Tags, tagIDMap)
		tagsJSON, _ := json.Marshal(tags)
		maskedFields := maskedLookup[maskedProviderKey{kind: "notification", name: name}]

		if ex, ok := byName[name]; ok {
			if ex.Kind != string(n.Kind) {
				report.Counts.Notifications.Skipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"skipped notification %q: name collides with existing kind %q vs incoming kind %q",
					name, ex.Kind, n.Kind,
				))
				continue
			}

			var exSettings domain.NotificationSettings
			if domain.NotificationKind(ex.Kind).Valid() {
				if decoded, uerr := domain.UnmarshalNotificationSettings(domain.NotificationKind(ex.Kind), []byte(ex.SettingsJson)); uerr == nil {
					exSettings = decoded
				}
			}

			mergedSettings := mergeNotificationSecrets(n.Settings, exSettings, maskedFields)
			settingsJSON, merr := json.Marshal(mergedSettings)
			if merr != nil {
				return fmt.Errorf("marshal notification %q settings: %w", name, merr)
			}

			if ex.Kind == string(n.Kind) &&
				ex.Enabled == boolToInt64(n.Enabled) &&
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
					Name:         name,
					Enabled:      boolToInt64(n.Enabled),
					MediaScope:   string(n.MediaScope),
					TriggersJson: string(triggersJSON),
					SettingsJson: string(settingsJSON),
					TagsJson:     string(tagsJSON),
				})
				if uerr != nil {
					return fmt.Errorf("update notification %q: %w", name, uerr)
				}
				byName[name] = upd
			}
			report.Counts.Notifications.Updated++
			continue
		}

		cleanSettings := mergeNotificationSecrets(n.Settings, nil, maskedFields)
		settingsJSON, merr := json.Marshal(cleanSettings)
		if merr != nil {
			return fmt.Errorf("marshal notification %q settings: %w", name, merr)
		}

		if !dryRun {
			created, cerr := q.CreateNotification(ctx, sqlc.CreateNotificationParams{
				Kind:         string(n.Kind),
				Name:         name,
				Enabled:      boolToInt64(n.Enabled),
				MediaScope:   string(n.MediaScope),
				TriggersJson: string(triggersJSON),
				SettingsJson: string(settingsJSON),
				TagsJson:     string(tagsJSON),
			})
			if cerr != nil {
				return fmt.Errorf("create notification %q: %w", name, cerr)
			}
			byName[name] = created
		} else {
			byName[name] = sqlc.Notification{
				Kind:         string(n.Kind),
				Name:         name,
				Enabled:      boolToInt64(n.Enabled),
				TriggersJson: string(triggersJSON),
				SettingsJson: string(settingsJSON),
				TagsJson:     string(tagsJSON),
			}
		}
		report.Counts.Notifications.Created++
	}
	return nil
}

func indexerBaseURL(kind domain.IndexerKind, settings domain.IndexerSettings) string {
	if settings == nil {
		return ""
	}
	switch kind {
	case domain.IndexerKindTorznab:
		if s, ok := settings.(domain.TorznabSettings); ok {
			return s.BaseURL
		}
	case domain.IndexerKindNewznab:
		if s, ok := settings.(domain.NewznabSettings); ok {
			return s.BaseURL
		}
	}
	return ""
}

func mergeMaskedSecret(incomingVal, existingVal string, fieldMasked bool) string {
	if strings.TrimSpace(incomingVal) == maskedSecret || fieldMasked {
		if existingVal != "" && strings.TrimSpace(existingVal) != maskedSecret {
			return existingVal
		}
		return ""
	}
	return incomingVal
}

func mergeIndexerSecrets(incoming, existing domain.IndexerSettings, masked map[string]bool) domain.IndexerSettings {
	switch in := incoming.(type) {
	case domain.TorznabSettings:
		var exKey string
		if ex, ok := existing.(domain.TorznabSettings); ok {
			exKey = ex.APIKey
		}
		in.APIKey = mergeMaskedSecret(in.APIKey, exKey, masked["apikey"])
		return in
	case domain.NewznabSettings:
		var exKey string
		if ex, ok := existing.(domain.NewznabSettings); ok {
			exKey = ex.APIKey
		}
		in.APIKey = mergeMaskedSecret(in.APIKey, exKey, masked["apikey"])
		return in
	default:
		return incoming
	}
}

func mergeDownloadClientSecrets(incoming, existing domain.DownloadClientSettings, masked map[string]bool) domain.DownloadClientSettings {
	switch in := incoming.(type) {
	case domain.QBittorrentSettings:
		var exKey, exPass string
		if ex, ok := existing.(domain.QBittorrentSettings); ok {
			exKey = ex.APIKey
			exPass = ex.Password
		}
		in.APIKey = mergeMaskedSecret(in.APIKey, exKey, masked["apikey"])
		in.Password = mergeMaskedSecret(in.Password, exPass, masked["password"])
		return in
	case domain.TransmissionSettings:
		var exPass string
		if ex, ok := existing.(domain.TransmissionSettings); ok {
			exPass = ex.Password
		}
		in.Password = mergeMaskedSecret(in.Password, exPass, masked["password"])
		return in
	case domain.SABnzbdSettings:
		var exKey, exPass string
		if ex, ok := existing.(domain.SABnzbdSettings); ok {
			exKey = ex.APIKey
			exPass = ex.Password
		}
		in.APIKey = mergeMaskedSecret(in.APIKey, exKey, masked["apikey"])
		in.Password = mergeMaskedSecret(in.Password, exPass, masked["password"])
		return in
	case domain.NZBGetSettings:
		var exPass string
		if ex, ok := existing.(domain.NZBGetSettings); ok {
			exPass = ex.Password
		}
		in.Password = mergeMaskedSecret(in.Password, exPass, masked["password"])
		return in
	default:
		return incoming
	}
}

func mergeNotificationSecrets(incoming, existing domain.NotificationSettings, masked map[string]bool) domain.NotificationSettings {
	switch in := incoming.(type) {
	case domain.WebhookSettings:
		var exPass string
		if ex, ok := existing.(domain.WebhookSettings); ok {
			exPass = ex.Password
		}
		in.Password = mergeMaskedSecret(in.Password, exPass, masked["password"])
		return in
	case domain.AppriseSettings:
		var exPass string
		if ex, ok := existing.(domain.AppriseSettings); ok {
			exPass = ex.AuthPassword
		}
		in.AuthPassword = mergeMaskedSecret(in.AuthPassword, exPass, masked["authpassword"])
		return in
	case domain.PlexSettings:
		var exToken string
		if ex, ok := existing.(domain.PlexSettings); ok {
			exToken = ex.AuthToken
		}
		in.AuthToken = mergeMaskedSecret(in.AuthToken, exToken, masked["authtoken"])
		return in
	case domain.JellyfinSettings:
		var exKey string
		if ex, ok := existing.(domain.JellyfinSettings); ok {
			exKey = ex.APIKey
		}
		in.APIKey = mergeMaskedSecret(in.APIKey, exKey, masked["apikey"])
		return in
	default:
		return incoming
	}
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

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func redactStringWithOpts(opts Options, extraSecrets []string, s string) string {
	out := s
	for _, sec := range extraSecrets {
		if sec != "" {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
		}
	}
	if opts.Redactor != nil {
		out = opts.Redactor.RedactString(out)
	} else {
		out = config.NewRedactor().RedactString(out)
	}
	return out
}

func redactErrorWithOpts(opts Options, err error) error {
	if err == nil {
		return nil
	}
	return errors.New(redactStringWithOpts(opts, []string{strings.TrimSpace(opts.FromAPIKey)}, err.Error()))
}

func scrubReportWarnings(report *Report, opts Options, extractedKey string) {
	if report == nil || len(report.Warnings) == 0 {
		return
	}
	extra := []string{strings.TrimSpace(opts.FromAPIKey), extractedKey}
	for i, w := range report.Warnings {
		report.Warnings[i] = redactStringWithOpts(opts, extra, w)
	}
}
