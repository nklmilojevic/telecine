package prowlarrimport

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	_ "modernc.org/sqlite"
)

const (
	maxBackupDBBytes  = 2 << 30 // 2 GiB safety limit when extracting prowlarr.db from zip
	maxConfigXMLBytes = 1 << 20 // 1 MiB safety limit when extracting config.xml from zip
)

var zipMagic = []byte{'P', 'K', 0x03, 0x04}

// ReadBackupZip extracts prowlarr.db (and optional config.xml) from a Prowlarr backup zip
// into a temporary file, reads prowlarr.db strictly read-only, and returns a normalized Snapshot.
func ReadBackupZip(ctx context.Context, zipPath, configXMLOverride string) (Snapshot, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return Snapshot{}, fmt.Errorf("open prowlarr backup zip %q: %w", zipPath, err)
	}
	defer func() { _ = zr.Close() }()

	var dbFile, cfgFile *zip.File
	for _, f := range zr.File {
		if err := validateZipEntryPath(f.Name); err != nil {
			return Snapshot{}, fmt.Errorf("prowlarr backup zip %q: %w", zipPath, err)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.HasPrefix(f.Name, "__MACOSX/") {
			continue
		}
		base := strings.ToLower(path.Base(f.Name))
		switch base {
		case "prowlarr.db":
			if dbFile == nil || f.Name == "prowlarr.db" {
				dbFile = f
			}
		case "config.xml":
			if cfgFile == nil || f.Name == "config.xml" {
				cfgFile = f
			}
		}
	}
	if dbFile == nil {
		return Snapshot{}, fmt.Errorf("prowlarr backup zip %q does not contain prowlarr.db", zipPath)
	}

	tmpFile, err := os.CreateTemp("", "telecine-prowlarr-import-*.db")
	if err != nil {
		return Snapshot{}, fmt.Errorf("create temp prowlarr.db: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := copyZipEntryToFile(dbFile, tmpFile, maxBackupDBBytes); err != nil {
		_ = tmpFile.Close()
		return Snapshot{}, fmt.Errorf("extract prowlarr.db from %q: %w", zipPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return Snapshot{}, fmt.Errorf("close extracted prowlarr.db: %w", err)
	}

	snap, err := readSQLiteFile(ctx, tmpPath)
	if err != nil {
		return Snapshot{}, err
	}
	snap.Source = "backup_zip"

	if strings.TrimSpace(configXMLOverride) != "" {
		cfgXML, cerr := ReadConfigXMLFile(configXMLOverride)
		if cerr != nil {
			return Snapshot{}, cerr
		}
		snap.ProwlarrAPIKey = cfgXML.APIKey
	} else if cfgFile != nil {
		cfgData, cerr := readZipEntryBytes(cfgFile, maxConfigXMLBytes)
		if cerr != nil {
			return Snapshot{}, fmt.Errorf("read config.xml from %q: %w", zipPath, cerr)
		}
		cfgXML, perr := ParseConfigXML(cfgData)
		if perr != nil {
			return Snapshot{}, perr
		}
		snap.ProwlarrAPIKey = cfgXML.APIKey
	}

	return snap, nil
}

// ReadSQLiteDB reads an offline Prowlarr prowlarr.db strictly read-only (?mode=ro&_pragma=query_only(1))
// plus an optional config.xml file, returning a normalized Snapshot. If dbPath is a .zip file
// (by extension or PK\x03\x04 magic bytes), it automatically delegates to ReadBackupZip.
func ReadSQLiteDB(ctx context.Context, dbPath, configXMLPath string) (Snapshot, error) {
	isZip, err := looksLikeZipFile(dbPath)
	if err != nil {
		return Snapshot{}, fmt.Errorf("inspect prowlarr source %q: %w", dbPath, err)
	}
	if isZip {
		return ReadBackupZip(ctx, dbPath, configXMLPath)
	}

	snap, err := readSQLiteFile(ctx, dbPath)
	if err != nil {
		return Snapshot{}, err
	}
	snap.Source = "sqlite_db"

	if strings.TrimSpace(configXMLPath) != "" {
		cfgXML, cerr := ReadConfigXMLFile(configXMLPath)
		if cerr != nil {
			return Snapshot{}, cerr
		}
		snap.ProwlarrAPIKey = cfgXML.APIKey
	}
	return snap, nil
}

func looksLikeZipFile(filePath string) (bool, error) {
	trimmed := strings.TrimSpace(filePath)
	if trimmed == "" {
		return false, fmt.Errorf("prowlarr.db path must not be empty")
	}
	if strings.EqualFold(filepath.Ext(trimmed), ".zip") {
		if _, err := os.Stat(trimmed); err != nil {
			return false, err
		}
		return true, nil
	}
	f, err := os.Open(trimmed)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	var hdr [4]byte
	n, rerr := io.ReadFull(f, hdr[:])
	if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
		return false, rerr
	}
	return n == len(zipMagic) && bytes.Equal(hdr[:], zipMagic), nil
}

func validateZipEntryPath(name string) error {
	if name == "" {
		return fmt.Errorf("zip entry has empty path")
	}
	if strings.ContainsRune(name, '\\') {
		return fmt.Errorf("unsafe zip entry path %q: backslashes not allowed", name)
	}
	if strings.HasPrefix(name, "/") || filepath.IsAbs(name) {
		return fmt.Errorf("unsafe zip entry path %q: absolute paths not allowed", name)
	}
	if len(name) >= 2 && name[1] == ':' {
		return fmt.Errorf("unsafe zip entry path %q: drive-prefixed paths not allowed", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return fmt.Errorf("unsafe zip entry path %q: path traversal not allowed", name)
		}
	}
	cleaned := path.Clean(name)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return fmt.Errorf("unsafe zip entry path %q: traversal outside archive", name)
	}
	return nil
}

func copyZipEntryToFile(zf *zip.File, dst *os.File, limit int64) error {
	rc, err := zf.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	n, err := io.Copy(dst, io.LimitReader(rc, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("zip entry %q exceeds maximum size %d bytes", zf.Name, limit)
	}
	return nil
}

func readZipEntryBytes(zf *zip.File, limit int64) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("zip entry %q exceeds maximum size %d bytes", zf.Name, limit)
	}
	return data, nil
}

func openReadOnlyProwlarrDB(dbPath string) (*sql.DB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("prowlarr.db path must not be empty")
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve prowlarr.db path: %w", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return nil, fmt.Errorf("stat prowlarr.db %q: %w", absPath, err)
	}

	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("immutable", "1")
	q.Add("_pragma", "query_only(1)")
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: q.Encode(),
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open prowlarr.db read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func readSQLiteFile(ctx context.Context, dbPath string) (Snapshot, error) {
	db, err := openReadOnlyProwlarrDB(dbPath)
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = db.Close() }()

	if err := db.PingContext(ctx); err != nil {
		return Snapshot{}, fmt.Errorf("ping prowlarr.db: %w", err)
	}

	tables, err := listSQLiteTables(ctx, db)
	if err != nil {
		return Snapshot{}, err
	}

	var snap Snapshot

	if tbl, ok := tables["tags"]; ok {
		if snap.Tags, err = readSQLiteTags(ctx, db, tbl); err != nil {
			return Snapshot{}, err
		}
	}
	if tbl, ok := tables["indexers"]; ok {
		idx, skipped, warns, ierr := readSQLiteIndexers(ctx, db, tbl)
		if ierr != nil {
			return Snapshot{}, ierr
		}
		snap.Indexers = idx
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tbl, ok := tables["indexerproxies"]; ok {
		proxies, skipped, warns, perr := readSQLiteIndexerProxies(ctx, db, tbl)
		if perr != nil {
			return Snapshot{}, perr
		}
		snap.IndexerProxies = proxies
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tbl, ok := tables["downloadclients"]; ok {
		dcs, skipped, warns, derr := readSQLiteDownloadClients(ctx, db, tbl)
		if derr != nil {
			return Snapshot{}, derr
		}
		snap.DownloadClients = dcs
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tbl, ok := tables["notifications"]; ok {
		notifs, skipped, warns, nerr := readSQLiteNotifications(ctx, db, tbl)
		if nerr != nil {
			return Snapshot{}, nerr
		}
		snap.Notifications = notifs
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}

	return snap, nil
}

func listSQLiteTables(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return nil, fmt.Errorf("list prowlarr.db tables: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]string)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan table name: %w", err)
		}
		trimmed := strings.TrimSpace(name)
		if trimmed != "" {
			out[strings.ToLower(trimmed)] = trimmed
		}
	}
	return out, rows.Err()
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func listTableColumns(ctx context.Context, db *sql.DB, tableName string) (map[string]string, error) {
	query := fmt.Sprintf("PRAGMA table_info(%s)", quoteIdent(tableName))
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("inspect %s columns: %w", tableName, err)
	}
	defer func() { _ = rows.Close() }()

	cols := make(map[string]string)
	for rows.Next() {
		var (
			cid        int
			name, ctyp string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctyp, &notnull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan %s table_info: %w", tableName, err)
		}
		cols[strings.ToLower(strings.TrimSpace(name))] = name
	}
	return cols, rows.Err()
}

func queryTableRows(ctx context.Context, db *sql.DB, tableName string, allowedCols []string) ([]propMap, map[string]string, error) {
	existingCols, err := listTableColumns(ctx, db, tableName)
	if err != nil {
		return nil, nil, err
	}

	var selectCols []string
	var lowerCols []string
	for _, want := range allowedCols {
		lk := strings.ToLower(want)
		if actual, ok := existingCols[lk]; ok {
			selectCols = append(selectCols, quoteIdent(actual))
			lowerCols = append(lowerCols, lk)
		}
	}
	if len(selectCols) == 0 {
		return nil, existingCols, nil
	}

	query := fmt.Sprintf("SELECT %s FROM %s", strings.Join(selectCols, ", "), quoteIdent(tableName))
	if idCol, ok := existingCols["id"]; ok {
		query += fmt.Sprintf(" ORDER BY %s", quoteIdent(idCol))
	}

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, fmt.Errorf("query %s: %w", tableName, err)
	}
	defer func() { _ = rows.Close() }()

	var out []propMap
	dest := make([]any, len(lowerCols))
	ptrs := make([]any, len(lowerCols))
	for i := range dest {
		ptrs[i] = &dest[i]
	}

	for rows.Next() {
		clear(dest)
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, fmt.Errorf("scan %s: %w", tableName, err)
		}
		row := make(propMap, len(lowerCols))
		for i, col := range lowerCols {
			val := dest[i]
			if b, ok := val.([]byte); ok {
				val = string(b)
			}
			row[col] = val
		}
		out = append(out, row)
	}
	return out, existingCols, rows.Err()
}

func readSQLiteTags(ctx context.Context, db *sql.DB, tableName string) ([]domain.Tag, error) {
	rows, _, err := queryTableRows(ctx, db, tableName, []string{"id", "label"})
	if err != nil {
		return nil, err
	}
	var out []domain.Tag
	for _, r := range rows {
		label := strings.TrimSpace(r.str("", "label"))
		if label == "" {
			continue
		}
		out = append(out, domain.Tag{
			ID:    int64(r.intVal(0, "id")),
			Label: label,
		})
	}
	return out, nil
}

func decodeJSONMap(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return nil, err
	}
	return m, nil
}

func decodeTagIDs(raw string) []int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var ids []int64
	if err := json.Unmarshal([]byte(trimmed), &ids); err == nil {
		return ids
	}
	return nil
}

func readSQLiteIndexers(ctx context.Context, db *sql.DB, tableName string) ([]domain.IndexerConfig, []SkippedProvider, []string, error) {
	rows, cols, err := queryTableRows(ctx, db, tableName, []string{
		"id", "name", "implementation", "settings", "configcontract",
		"enable", "enablerss", "enableautomaticsearch", "enableinteractivesearch",
		"priority", "tags",
	})
	if err != nil {
		return nil, nil, nil, err
	}

	var out []domain.IndexerConfig
	var skipped []SkippedProvider
	var warnings []string

	_, hasEnable := cols["enable"]
	_, hasEnableRSS := cols["enablerss"]
	_, hasEnableAuto := cols["enableautomaticsearch"]
	_, hasEnableInteractive := cols["enableinteractivesearch"]

	for _, r := range rows {
		id := int64(r.intVal(0, "id"))
		name := r.str("", "name")
		impl := r.str("", "implementation")
		contract := r.str("", "configcontract")
		settingsRaw := r.str("", "settings")
		priority := r.intVal(25, "priority")
		tags := decodeTagIDs(r.str("", "tags"))

		settingsMap, merr := decodeJSONMap(settingsRaw)
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("indexer %q: invalid settings JSON: %v", name, merr))
			continue
		}

		enable := true
		if hasEnable {
			enable = r.boolVal(true, "enable")
		}
		enableRSS := enable
		if hasEnableRSS {
			enableRSS = r.boolVal(enable, "enablerss")
		}
		enableAuto := enable
		if hasEnableAuto {
			enableAuto = r.boolVal(enable, "enableautomaticsearch")
		}
		enableInteractive := enable
		if hasEnableInteractive {
			enableInteractive = r.boolVal(enable, "enableinteractivesearch")
		}

		cfg, sp, _ := convertIndexer(
			id, name, impl, contract,
			enableRSS, enableAuto, enableInteractive,
			priority, tags, newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, skipped, warnings, nil
}

func readSQLiteIndexerProxies(ctx context.Context, db *sql.DB, tableName string) ([]domain.IndexerProxyConfig, []SkippedProvider, []string, error) {
	rows, _, err := queryTableRows(ctx, db, tableName, []string{
		"id", "name", "implementation", "settings", "configcontract", "tags",
	})
	if err != nil {
		return nil, nil, nil, err
	}

	var out []domain.IndexerProxyConfig
	var skipped []SkippedProvider
	var warnings []string

	for _, r := range rows {
		id := int64(r.intVal(0, "id"))
		name := r.str("", "name")
		impl := r.str("", "implementation")
		contract := r.str("", "configcontract")
		settingsRaw := r.str("", "settings")
		tags := decodeTagIDs(r.str("", "tags"))

		settingsMap, merr := decodeJSONMap(settingsRaw)
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("indexer proxy %q: invalid settings JSON: %v", name, merr))
			continue
		}
		cfg, sp, _ := convertIndexerProxy(
			id, name, impl, contract, tags, newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, skipped, warnings, nil
}

func readSQLiteDownloadClients(ctx context.Context, db *sql.DB, tableName string) ([]domain.DownloadClientConfig, []SkippedProvider, []string, error) {
	rows, _, err := queryTableRows(ctx, db, tableName, []string{
		"id", "enable", "name", "implementation", "settings", "configcontract",
		"priority", "removecompleteddownloads", "removefaileddownloads", "tags",
	})
	if err != nil {
		return nil, nil, nil, err
	}

	var out []domain.DownloadClientConfig
	var skipped []SkippedProvider
	var warnings []string

	for _, r := range rows {
		id := int64(r.intVal(0, "id"))
		name := r.str("", "name")
		impl := r.str("", "implementation")
		contract := r.str("", "configcontract")
		settingsRaw := r.str("", "settings")
		enable := r.boolVal(true, "enable")
		priority := r.intVal(1, "priority")
		removeCompleted := r.boolVal(true, "removecompleteddownloads")
		removeFailed := r.boolVal(true, "removefaileddownloads")
		tags := decodeTagIDs(r.str("", "tags"))

		settingsMap, merr := decodeJSONMap(settingsRaw)
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("download client %q: invalid settings JSON: %v", name, merr))
			continue
		}
		cfg, sp, _ := convertDownloadClient(
			id, name, impl, contract,
			enable, priority, removeCompleted, removeFailed,
			tags, newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, skipped, warnings, nil
}

func readSQLiteNotifications(ctx context.Context, db *sql.DB, tableName string) ([]domain.NotificationConfig, []SkippedProvider, []string, error) {
	rows, _, err := queryTableRows(ctx, db, tableName, []string{
		"id", "name", "implementation", "configcontract", "settings", "tags",
		"ongrab", "ondownload", "onupgrade", "onrename", "onmovieadded",
		"onmoviedelete", "onmoviefiledelete", "onmoviefiledeleteforupgrade",
		"onhealthissue", "onhealthrestored", "onapplicationupdate",
		"onmanualinteractionrequired", "includehealthwarnings",
	})
	if err != nil {
		return nil, nil, nil, err
	}

	var out []domain.NotificationConfig
	var skipped []SkippedProvider
	var warnings []string

	for _, r := range rows {
		id := int64(r.intVal(0, "id"))
		name := r.str("", "name")
		impl := r.str("", "implementation")
		contract := r.str("", "configcontract")
		settingsRaw := r.str("", "settings")
		tags := decodeTagIDs(r.str("", "tags"))

		settingsMap, merr := decodeJSONMap(settingsRaw)
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("notification %q: invalid settings JSON: %v", name, merr))
			continue
		}
		triggers := domain.NotificationTriggers{
			OnGrab:                      r.boolVal(false, "ongrab"),
			OnDownload:                  r.boolVal(false, "ondownload"),
			OnUpgrade:                   r.boolVal(false, "onupgrade"),
			OnRename:                    r.boolVal(false, "onrename"),
			OnMovieAdded:                r.boolVal(false, "onmovieadded"),
			OnMovieDelete:               r.boolVal(false, "onmoviedelete"),
			OnMovieFileDelete:           r.boolVal(false, "onmoviefiledelete"),
			OnMovieFileDeleteForUpgrade: r.boolVal(false, "onmoviefiledeleteforupgrade"),
			OnHealthIssue:               r.boolVal(false, "onhealthissue"),
			OnHealthRestored:            r.boolVal(false, "onhealthrestored"),
			OnApplicationUpdate:         r.boolVal(false, "onapplicationupdate"),
			OnManualInteractionRequired: r.boolVal(false, "onmanualinteractionrequired"),
			IncludeHealthWarnings:       r.boolVal(false, "includehealthwarnings"),
		}
		cfg, sp, _ := convertNotification(
			id, name, impl, contract, triggers, tags, newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, skipped, warnings, nil
}
