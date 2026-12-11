package prowlarrimport

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/sqliteuri"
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

	snap, err := readImmutableSQLiteFile(ctx, tmpPath)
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
	var hdr [4]byte
	if err := sqlitesnap.ReadSourcePrefix(trimmed, hdr[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, err
	}
	return bytes.Equal(hdr[:], zipMagic), nil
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

var (
	mkStageDirFunc    = os.MkdirTemp
	afterTagsReadHook func()
)

type sqliteQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func openStagedOfflineWALDB(ctx context.Context, absPath string) (*sql.DB, func(), error) {
	tmpDir, err := mkStageDirFunc("", "telecine-prowlarr-wal-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create temp staging dir for prowlarr WAL: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	stagedDB := filepath.Join(tmpDir, "prowlarr.db")
	if err := sqlitesnap.StageOfflineWALFiles(ctx, absPath, stagedDB); err != nil {
		cleanup()
		return nil, nil, err
	}

	q := url.Values{}
	q.Set("mode", "rw")
	q.Add("_pragma", "busy_timeout(5000)")
	db, err := sql.Open("sqlite", sqliteuri.File(stagedDB, q))
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("open staged prowlarr.db: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, cleanup, nil
}

// openImmutableProwlarrDB opens a private, already-closed SQLite main file (such as
// one freshly extracted from a backup ZIP without sidecars) directly with mode=ro and
// immutable=1 so WAL-mode headers are read in place without copying the file a second time.
func openImmutableProwlarrDB(dbPath string) (*sql.DB, error) {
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
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}

	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("immutable", "1")
	q.Add("_pragma", "query_only(1)")
	db, err := sql.Open("sqlite", sqliteuri.File(absPath, q))
	if err != nil {
		return nil, fmt.Errorf("open prowlarr.db immutable: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func readImmutableSQLiteFile(ctx context.Context, dbPath string) (Snapshot, error) {
	db, err := openImmutableProwlarrDB(dbPath)
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = db.Close() }()
	return readSQLiteSnapshot(ctx, db)
}

func readSQLiteFile(ctx context.Context, dbPath string) (Snapshot, error) {
	if strings.TrimSpace(dbPath) == "" {
		return Snapshot{}, fmt.Errorf("prowlarr.db path must not be empty")
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return Snapshot{}, fmt.Errorf("resolve prowlarr.db path: %w", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return Snapshot{}, fmt.Errorf("stat prowlarr.db %q: %w", absPath, err)
	}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}

	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}

		walPath := absPath + "-wal"
		shmPath := absPath + "-shm"
		hasSHM, err := sqlitesnap.HasLiveSHMOrProbe(ctx, absPath)
		if err != nil {
			return Snapshot{}, err
		}

		if !hasSHM {
			walInfo, walErr := os.Stat(walPath)
			hasNonEmptyWAL := walErr == nil && walInfo.Size() > 0
			isWAL, hdrErr := sqlitesnap.IsSQLiteWALHeader(absPath)
			if hdrErr != nil {
				return Snapshot{}, fmt.Errorf("inspect prowlarr.db header: %w", hdrErr)
			}
			if hasNonEmptyWAL || isWAL {
				db, cleanup, stageErr := openStagedOfflineWALDB(ctx, absPath)
				if stageErr == nil {
					snap, readErr := readSQLiteSnapshot(ctx, db)
					_ = db.Close()
					cleanup()
					return snap, readErr
				}
				if !errors.Is(stageErr, sqlitesnap.ErrLiveSHMAppeared) {
					return Snapshot{}, stageErr
				}
				// A live WAL writer created -shm concurrently; fall through to live read-only open.
			}
		}

		db, guard, liveCleanup, err := sqlitesnap.OpenLiveReadOnly(absPath)
		if err != nil {
			return Snapshot{}, fmt.Errorf("open prowlarr.db read-only: %w", err)
		}
		snap, readErr := readSQLiteSnapshot(ctx, db)
		_ = db.Close()
		liveCleanup()
		if readErr == nil {
			return snap, nil
		}
		lastErr = readErr
		sidecarDisappeared := guard.WasSidecarBlocked()
		if !sidecarDisappeared {
			if _, statErr := os.Stat(shmPath); errors.Is(statErr, os.ErrNotExist) {
				if isWAL, hdrErr := sqlitesnap.IsSQLiteWALHeader(absPath); hdrErr == nil && isWAL {
					sidecarDisappeared = true
				}
			}
		}
		if sidecarDisappeared && attempt+1 < maxAttempts {
			continue
		}
		return Snapshot{}, readErr
	}
	return Snapshot{}, lastErr
}

func readSQLiteSnapshot(ctx context.Context, db *sql.DB) (Snapshot, error) {
	if err := db.PingContext(ctx); err != nil {
		return Snapshot{}, fmt.Errorf("ping prowlarr.db: %w", err)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Snapshot{}, fmt.Errorf("begin read-only prowlarr.db transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tables, err := listSQLiteTables(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}

	var snap Snapshot

	if tbl, ok := tables["tags"]; ok {
		if snap.Tags, err = readSQLiteTags(ctx, tx, tbl); err != nil {
			return Snapshot{}, err
		}
		if afterTagsReadHook != nil {
			afterTagsReadHook()
		}
	}
	if tbl, ok := tables["indexers"]; ok {
		idx, skipped, warns, ierr := readSQLiteIndexers(ctx, tx, tbl)
		if ierr != nil {
			return Snapshot{}, ierr
		}
		snap.Indexers = idx
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tbl, ok := tables["indexerproxies"]; ok {
		proxies, rejected, skipped, warns, perr := readSQLiteIndexerProxies(ctx, tx, tbl)
		if perr != nil {
			return Snapshot{}, perr
		}
		snap.IndexerProxies = proxies
		snap.rejectedProxySelectors = rejected
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tbl, ok := tables["downloadclients"]; ok {
		dcs, skipped, warns, derr := readSQLiteDownloadClients(ctx, tx, tbl)
		if derr != nil {
			return Snapshot{}, derr
		}
		snap.DownloadClients = dcs
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tbl, ok := tables["notifications"]; ok {
		notifs, skipped, warns, nerr := readSQLiteNotifications(ctx, tx, tbl)
		if nerr != nil {
			return Snapshot{}, nerr
		}
		snap.Notifications = notifs
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}

	return snap, nil
}

func listSQLiteTables(ctx context.Context, db sqliteQuerier) (map[string]string, error) {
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

func listTableColumns(ctx context.Context, db sqliteQuerier, tableName string) (map[string]string, error) {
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

func queryTableRows(ctx context.Context, db sqliteQuerier, tableName string, allowedCols []string) ([]propMap, map[string]string, error) {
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

func readSQLiteTags(ctx context.Context, db sqliteQuerier, tableName string) ([]domain.Tag, error) {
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

func readSQLiteIndexers(ctx context.Context, db sqliteQuerier, tableName string) ([]domain.IndexerConfig, []SkippedProvider, []string, error) {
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

func readSQLiteIndexerProxies(ctx context.Context, db sqliteQuerier, tableName string) ([]domain.IndexerProxyConfig, []rejectedProxySelector, []SkippedProvider, []string, error) {
	rows, _, err := queryTableRows(ctx, db, tableName, []string{
		"id", "name", "implementation", "settings", "configcontract", "tags",
	})
	if err != nil {
		return nil, nil, nil, nil, err
	}

	var out []domain.IndexerProxyConfig
	var rejected []rejectedProxySelector
	var skipped []SkippedProvider
	var warnings []string

	for pos, r := range rows {
		id := int64(r.intVal(0, "id"))
		name := r.str("", "name")
		impl := r.str("", "implementation")
		contract := r.str("", "configcontract")
		settingsRaw := r.str("", "settings")
		tags := decodeTagIDs(r.str("", "tags"))

		settingsMap, merr := decodeJSONMap(settingsRaw)
		if merr != nil {
			rejected = append(rejected, rejectedProxySelector{pos, strings.TrimSpace(name), tags})
			warnings = append(warnings, fmt.Sprintf("indexer proxy %q: invalid settings JSON: %v", name, merr))
			continue
		}
		cfg, sp, _ := convertIndexerProxy(
			id, name, impl, contract, tags, newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			rejected = append(rejected, rejectedProxySelector{pos, strings.TrimSpace(name), tags})
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, rejected, skipped, warnings, nil
}

func readSQLiteDownloadClients(ctx context.Context, db sqliteQuerier, tableName string) ([]domain.DownloadClientConfig, []SkippedProvider, []string, error) {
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

func readSQLiteNotifications(ctx context.Context, db sqliteQuerier, tableName string) ([]domain.NotificationConfig, []SkippedProvider, []string, error) {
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
