package sonarrimport

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	_ "modernc.org/sqlite"
)

const (
	maxBackupDBBytes  int64 = 2 << 30 // 2 GiB safety limit when extracting sonarr.db from zip
	maxConfigXMLBytes int64 = 1 << 20 // 1 MiB safety limit for config.xml
)

var zipMagicBytes = []byte{0x50, 0x4b, 0x03, 0x04}

// isZipSource reports whether filePath looks like a zip archive by extension or PK\x03\x04 magic bytes.
func isZipSource(filePath string) (bool, error) {
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(filePath)), ".zip") {
		return true, nil
	}
	f, err := os.Open(filePath)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	var magic [4]byte
	n, err := io.ReadFull(f, magic[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false, err
	}
	if n == 4 && string(magic[:]) == string(zipMagicBytes) {
		return true, nil
	}
	return false, nil
}

func validateZipEntryName(name string) error {
	if name == "" {
		return fmt.Errorf("empty zip entry name")
	}
	if strings.Contains(name, "\\") {
		return fmt.Errorf("unsafe zip entry path %q: backslash not allowed", name)
	}
	if strings.HasPrefix(name, "/") || filepath.IsAbs(name) || (len(name) >= 2 && name[1] == ':') {
		return fmt.Errorf("unsafe zip entry path %q: absolute path not allowed", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return fmt.Errorf("unsafe zip entry path %q: directory traversal not allowed", name)
		}
	}
	cleaned := path.Clean(name)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return fmt.Errorf("unsafe zip entry path %q: directory traversal not allowed", name)
	}
	return nil
}

// ReadBackupZip extracts sonarr.db (and optional config.xml) from a Sonarr backup zip
// into a temporary file, reads sonarr.db strictly read-only, and returns a normalized Snapshot.
func ReadBackupZip(ctx context.Context, zipPath, configXMLOverride string) (Snapshot, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return Snapshot{}, fmt.Errorf("open sonarr backup zip %q: %w", zipPath, err)
	}
	defer func() { _ = zr.Close() }()

	var dbFile, cfgFile *zip.File
	for _, f := range zr.File {
		if err := validateZipEntryName(f.Name); err != nil {
			return Snapshot{}, err
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.HasPrefix(f.Name, "__MACOSX/") {
			continue
		}
		base := strings.ToLower(path.Base(f.Name))
		switch base {
		case "sonarr.db":
			if dbFile == nil || f.Name == "sonarr.db" {
				dbFile = f
			}
		case "config.xml":
			if cfgFile == nil || f.Name == "config.xml" {
				cfgFile = f
			}
		}
	}
	if dbFile == nil {
		return Snapshot{}, fmt.Errorf("sonarr backup zip %q does not contain sonarr.db", zipPath)
	}

	tmpFile, err := os.CreateTemp("", "telecine-sonarr-import-*.db")
	if err != nil {
		return Snapshot{}, fmt.Errorf("create temp sonarr.db: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := copyZipEntryToFile(dbFile, tmpFile, maxBackupDBBytes); err != nil {
		_ = tmpFile.Close()
		return Snapshot{}, fmt.Errorf("extract sonarr.db from %q: %w", zipPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return Snapshot{}, fmt.Errorf("close extracted sonarr.db: %w", err)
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
		snap.SonarrAPIKey = cfgXML.APIKey
	} else if cfgFile != nil {
		cfgData, cerr := readZipEntryBytes(cfgFile, maxConfigXMLBytes)
		if cerr != nil {
			return Snapshot{}, fmt.Errorf("read config.xml from %q: %w", zipPath, cerr)
		}
		cfgXML, perr := ParseConfigXML(cfgData)
		if perr != nil {
			return Snapshot{}, perr
		}
		snap.SonarrAPIKey = cfgXML.APIKey
	}

	return snap, nil
}

// ReadSQLiteDB reads an offline Sonarr sonarr.db strictly read-only (or delegates to ReadBackupZip
// if dbPath is a .zip file or starts with zip magic bytes), plus an optional config.xml file.
func ReadSQLiteDB(ctx context.Context, dbPath, configXMLPath string) (Snapshot, error) {
	if strings.TrimSpace(dbPath) == "" {
		return Snapshot{}, fmt.Errorf("sonarr.db path must not be empty")
	}
	isZip, err := isZipSource(dbPath)
	if err != nil {
		return Snapshot{}, fmt.Errorf("inspect sonarr source %q: %w", dbPath, err)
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
		snap.SonarrAPIKey = cfgXML.APIKey
	}
	return snap, nil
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

func openReadOnlySonarrDB(dbPath string) (*sql.DB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("sonarr.db path must not be empty")
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve sonarr.db path: %w", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return nil, fmt.Errorf("stat sonarr.db %q: %w", absPath, err)
	}

	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(1)")
	// Use immutable=1 whenever no non-empty -wal file exists so SQLite never creates -wal/-shm
	// sidecars and can read chmod 0444 databases even if their header specifies WAL mode.
	if walInfo, walErr := os.Stat(absPath + "-wal"); walErr != nil || walInfo.Size() == 0 {
		q.Set("immutable", "1")
	}
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: q.Encode(),
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open sonarr.db read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func readSQLiteFile(ctx context.Context, dbPath string) (Snapshot, error) {
	db, err := openReadOnlySonarrDB(dbPath)
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = db.Close() }()

	if err := db.PingContext(ctx); err != nil {
		return Snapshot{}, fmt.Errorf("ping sonarr.db: %w", err)
	}

	tables, err := listSQLiteTables(ctx, db)
	if err != nil {
		return Snapshot{}, err
	}

	var snap Snapshot

	if actual, ok := tables["rootfolders"]; ok {
		if snap.RootFolders, err = readSQLiteRootFolders(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["tags"]; ok {
		if snap.Tags, err = readSQLiteTags(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["namingconfig"]; ok {
		if snap.Naming, err = readSQLiteNamingConfig(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["qualitydefinitions"]; ok {
		if snap.QualityDefinitions, err = readSQLiteQualityDefinitions(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["customformats"]; ok {
		cfs, warns, cerr := readSQLiteCustomFormats(ctx, db, actual)
		if cerr != nil {
			return Snapshot{}, cerr
		}
		snap.CustomFormats = cfs
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if actual, ok := tables["qualityprofiles"]; ok {
		if snap.QualityProfiles, err = readSQLiteQualityProfiles(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["importlistexclusions"]; ok {
		if snap.ImportExclusions, err = readSQLiteImportExclusions(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	} else if actual, ok := tables["importexclusions"]; ok {
		if snap.ImportExclusions, err = readSQLiteImportExclusions(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}

	var altByTVDB map[int][]domain.SeriesAltTitle
	if actual, ok := tables["scenemappings"]; ok {
		altByTVDB, err = readSQLiteSceneMappings(ctx, db, actual)
		if err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["series"]; ok {
		series, warns, serr := readSQLiteSeries(ctx, db, actual, snap.RootFolders, altByTVDB)
		if serr != nil {
			return Snapshot{}, serr
		}
		snap.Series = series
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if actual, ok := tables["episodefiles"]; ok {
		if snap.EpisodeFiles, err = readSQLiteEpisodeFiles(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["episodes"]; ok {
		if snap.Episodes, err = readSQLiteEpisodes(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["indexers"]; ok {
		idx, skipped, warns, ierr := readSQLiteIndexers(ctx, db, actual)
		if ierr != nil {
			return Snapshot{}, ierr
		}
		snap.Indexers = idx
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if actual, ok := tables["downloadclients"]; ok {
		dcs, skipped, warns, derr := readSQLiteDownloadClients(ctx, db, actual)
		if derr != nil {
			return Snapshot{}, derr
		}
		snap.DownloadClients = dcs
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if actual, ok := tables["notifications"]; ok {
		notifs, skipped, warns, nerr := readSQLiteNotifications(ctx, db, actual)
		if nerr != nil {
			return Snapshot{}, nerr
		}
		snap.Notifications = notifs
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if actual, ok := tables["blocklist"]; ok {
		if snap.Blocklist, err = readSQLiteBlocklist(ctx, db, actual); err != nil {
			return Snapshot{}, err
		}
	}
	if actual, ok := tables["history"]; ok {
		hist, warns, herr := readSQLiteHistory(ctx, db, actual)
		if herr != nil {
			return Snapshot{}, herr
		}
		snap.History = hist
		snap.Warnings = append(snap.Warnings, warns...)
	}

	return snap, nil
}

func quoteSQLiteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func listSQLiteTables(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return nil, fmt.Errorf("list sonarr.db tables: %w", err)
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

func inspectTableColumns(ctx context.Context, db *sql.DB, tableName string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, quoteSQLiteIdent(tableName)))
	if err != nil {
		return nil, fmt.Errorf("inspect columns for %s: %w", tableName, err)
	}
	defer func() { _ = rows.Close() }()

	cols := make(map[string]string)
	for rows.Next() {
		var (
			cid         int
			name, ctype string
			notnull     int
			dflt        sql.NullString
			pk          int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan table_info for %s: %w", tableName, err)
		}
		cols[strings.ToLower(strings.TrimSpace(name))] = name
	}
	return cols, rows.Err()
}

func queryDynamicRows(ctx context.Context, db *sql.DB, tableName string, desiredCols []string) ([]propMap, map[string]string, error) {
	availCols, err := inspectTableColumns(ctx, db, tableName)
	if err != nil {
		return nil, nil, err
	}
	selected := make([]string, 0, len(desiredCols))
	seen := make(map[string]struct{}, len(desiredCols))
	for _, want := range desiredCols {
		lw := strings.ToLower(strings.TrimSpace(want))
		if actual, ok := availCols[lw]; ok {
			if _, dup := seen[lw]; !dup {
				seen[lw] = struct{}{}
				selected = append(selected, actual)
			}
		}
	}
	if len(selected) == 0 {
		return nil, availCols, nil
	}

	quoted := make([]string, len(selected))
	for i, c := range selected {
		quoted[i] = quoteSQLiteIdent(c)
	}
	query := fmt.Sprintf(`SELECT %s FROM %s`, strings.Join(quoted, ", "), quoteSQLiteIdent(tableName))
	if idCol, hasID := availCols["id"]; hasID {
		query += fmt.Sprintf(` ORDER BY %s`, quoteSQLiteIdent(idCol))
	}

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, availCols, fmt.Errorf("query %s: %w", tableName, err)
	}
	defer func() { _ = rows.Close() }()

	var out []propMap
	vals := make([]any, len(selected))
	ptrs := make([]any, len(selected))
	for i := range vals {
		ptrs[i] = &vals[i]
	}

	for rows.Next() {
		for i := range vals {
			vals[i] = nil
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, availCols, fmt.Errorf("scan %s: %w", tableName, err)
		}
		rowMap := make(map[string]any, len(selected))
		for i, col := range selected {
			v := vals[i]
			switch x := v.(type) {
			case []byte:
				rowMap[col] = string(x)
			case time.Time:
				rowMap[col] = x.UTC().Format(time.RFC3339Nano)
			default:
				rowMap[col] = x
			}
		}
		out = append(out, newPropMapFromMap(rowMap))
	}
	if err := rows.Err(); err != nil {
		return nil, availCols, err
	}
	return out, availCols, nil
}

func readSQLiteRootFolders(ctx context.Context, db *sql.DB, tableName string) ([]domain.RootFolder, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{"Id", "Path"})
	if err != nil {
		return nil, err
	}
	out := make([]domain.RootFolder, 0, len(rows))
	for _, r := range rows {
		cp := cleanPath(r.str("", "Path"))
		if cp == "" {
			continue
		}
		out = append(out, domain.RootFolder{
			ID:         int64(r.intVal(0, "Id")),
			Path:       cp,
			Accessible: true,
		})
	}
	return out, nil
}

func readSQLiteTags(ctx context.Context, db *sql.DB, tableName string) ([]domain.Tag, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{"Id", "Label"})
	if err != nil {
		return nil, err
	}
	out := make([]domain.Tag, 0, len(rows))
	for _, r := range rows {
		label := strings.TrimSpace(r.str("", "Label"))
		if label == "" {
			continue
		}
		out = append(out, domain.Tag{
			ID:    int64(r.intVal(0, "Id")),
			Label: label,
		})
	}
	return out, nil
}

func readSQLiteNamingConfig(ctx context.Context, db *sql.DB, tableName string) (*domain.TVNamingConfig, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id",
		"RenameEpisodes",
		"ReplaceIllegalCharacters",
		"ColonReplacementFormat",
		"CustomColonReplacementFormat",
		"MultiEpisodeStyle",
		"StandardEpisodeFormat",
		"DailyEpisodeFormat",
		"AnimeEpisodeFormat",
		"SeriesFolderFormat",
		"SeasonFolderFormat",
		"SpecialsFolderFormat",
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	r := rows[0]
	cfg := domain.DefaultTVNamingConfig()
	cfg.RenameEpisodes = r.boolVal(cfg.RenameEpisodes, "RenameEpisodes")
	cfg.ReplaceIllegalCharacters = r.boolVal(cfg.ReplaceIllegalCharacters, "ReplaceIllegalCharacters")
	if v, ok := r.get("ColonReplacementFormat"); ok && v != nil {
		cfg.ColonReplacementFormat = parseSonarrColonReplacement(v)
	}
	if custom := r.str("", "CustomColonReplacementFormat"); strings.TrimSpace(custom) != "" {
		cfg.CustomColonReplacementFormat = custom
	}
	if v, ok := r.get("MultiEpisodeStyle"); ok && v != nil {
		cfg.MultiEpisodeStyle = parseSonarrMultiEpisodeStyle(v)
	}
	if v := strings.TrimSpace(r.str("", "StandardEpisodeFormat")); v != "" {
		cfg.StandardEpisodeFormat = v
	}
	if v := strings.TrimSpace(r.str("", "DailyEpisodeFormat")); v != "" {
		cfg.DailyEpisodeFormat = v
	}
	if v := strings.TrimSpace(r.str("", "AnimeEpisodeFormat")); v != "" {
		cfg.AnimeEpisodeFormat = v
	}
	if v := strings.TrimSpace(r.str("", "SeriesFolderFormat")); v != "" {
		cfg.SeriesFolderFormat = v
	}
	if v := strings.TrimSpace(r.str("", "SeasonFolderFormat")); v != "" {
		cfg.SeasonFolderFormat = v
	}
	if v := strings.TrimSpace(r.str("", "SpecialsFolderFormat")); v != "" {
		cfg.SpecialsFolderFormat = v
	}
	return &cfg, nil
}

func readSQLiteQualityDefinitions(ctx context.Context, db *sql.DB, tableName string) ([]domain.QualityDefinition, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id", "Quality", "Title", "MinSize", "MaxSize", "PreferredSize",
	})
	if err != nil {
		return nil, err
	}
	defaultsByQID := make(map[int]domain.QualityDefinition)
	for _, d := range domain.DefaultQualityDefinitions() {
		defaultsByQID[d.Quality.ID] = d
	}

	out := make([]domain.QualityDefinition, 0, len(rows))
	for _, r := range rows {
		q := qualityByIDOrUnknown(r.intVal(0, "Quality"))
		def := defaultsByQID[q.ID]
		out = append(out, domain.QualityDefinition{
			ID:            int64(r.intVal(0, "Id")),
			Quality:       q,
			Title:         r.str(q.Name, "Title"),
			GroupName:     def.GroupName,
			Weight:        def.Weight,
			MinSize:       r.floatVal(0, "MinSize"),
			MaxSize:       r.floatPtr("MaxSize"),
			PreferredSize: r.floatPtr("PreferredSize"),
		})
	}
	return out, nil
}

type sqliteCFSpec struct {
	Type string         `json:"type"`
	Body map[string]any `json:"body"`
}

func readSQLiteCustomFormats(ctx context.Context, db *sql.DB, tableName string) ([]domain.CustomFormat, []string, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id", "Name", "Specifications", "IncludeCustomFormatWhenRenaming",
	})
	if err != nil {
		return nil, nil, err
	}

	var out []domain.CustomFormat
	var warnings []string

	for _, r := range rows {
		id := int64(r.intVal(0, "Id"))
		name := r.str("", "Name")
		specsRaw := r.str("", "Specifications")

		var rawSpecs []sqliteCFSpec
		if strings.TrimSpace(specsRaw) != "" {
			if err := json.Unmarshal([]byte(specsRaw), &rawSpecs); err != nil {
				warnings = append(warnings, fmt.Sprintf("custom format %q (id=%d): invalid specifications JSON: %v", name, id, err))
				continue
			}
		}

		specs := make([]domain.CustomFormatSpecification, 0, len(rawSpecs))
		specFailed := false
		for _, rs := range rawSpecs {
			pm := newPropMapFromMap(rs.Body)
			specName := pm.str("", "name")
			negate := pm.boolVal(false, "negate")
			required := pm.boolVal(false, "required")
			spec, cerr := convertCustomFormatSpec(rs.Type, specName, negate, required, pm)
			if cerr != nil {
				warnings = append(warnings, fmt.Sprintf("custom format %q (id=%d): %v", name, id, cerr))
				specFailed = true
				break
			}
			specs = append(specs, domain.CustomFormatSpecification{Spec: spec})
		}
		if specFailed {
			continue
		}

		out = append(out, domain.CustomFormat{
			ID:                              id,
			Name:                            strings.TrimSpace(name),
			IncludeCustomFormatWhenRenaming: r.boolVal(false, "IncludeCustomFormatWhenRenaming"),
			Specifications:                  specs,
		})
	}
	return out, warnings, nil
}

type sqliteQPItem struct {
	ID      int             `json:"id"`
	Name    string          `json:"name"`
	Quality json.RawMessage `json:"quality"`
	Items   []sqliteQPItem  `json:"items"`
	Allowed bool            `json:"allowed"`
}

type sqliteQPFormatItem struct {
	Format int64 `json:"format"`
	Score  int   `json:"score"`
}

func parseSQLiteQPQualityID(raw json.RawMessage) (int, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	var id int
	if err := json.Unmarshal(raw, &id); err == nil {
		return id, true
	}
	var obj struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.ID, true
	}
	return 0, false
}

func convertSQLiteQPItems(items []sqliteQPItem) []domain.QualityProfileItem {
	out := make([]domain.QualityProfileItem, 0, len(items))
	for _, it := range items {
		if qid, ok := parseSQLiteQPQualityID(it.Quality); ok && len(it.Items) == 0 {
			q := qualityByIDOrUnknown(qid)
			out = append(out, domain.QualityProfileItem{
				Quality: &q,
				Allowed: it.Allowed,
			})
			continue
		}
		out = append(out, domain.QualityProfileItem{
			ID:      it.ID,
			Name:    it.Name,
			Items:   convertSQLiteQPItems(it.Items),
			Allowed: it.Allowed,
		})
	}
	return out
}

func readSQLiteQualityProfiles(ctx context.Context, db *sql.DB, tableName string) ([]domain.QualityProfile, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id",
		"Name",
		"Cutoff",
		"Items",
		"Language",
		"FormatItems",
		"UpgradeAllowed",
		"MinFormatScore",
		"CutoffFormatScore",
		"MinUpgradeFormatScore",
	})
	if err != nil {
		return nil, err
	}

	out := make([]domain.QualityProfile, 0, len(rows))
	for _, r := range rows {
		id := int64(r.intVal(0, "Id"))
		name := strings.TrimSpace(r.str("", "Name"))
		cutoff := r.intVal(0, "Cutoff")
		itemsRaw := r.str("", "Items")
		formatItemsRaw := r.str("", "FormatItems")

		var rawItems []sqliteQPItem
		if strings.TrimSpace(itemsRaw) != "" && itemsRaw != "null" {
			if err := json.Unmarshal([]byte(itemsRaw), &rawItems); err != nil {
				return nil, fmt.Errorf("unmarshal QualityProfile %d items: %w", id, err)
			}
		}

		var rawFormatItems []sqliteQPFormatItem
		if strings.TrimSpace(formatItemsRaw) != "" && formatItemsRaw != "null" {
			if err := json.Unmarshal([]byte(formatItemsRaw), &rawFormatItems); err != nil {
				return nil, fmt.Errorf("unmarshal QualityProfile %d formatItems: %w", id, err)
			}
		}
		formatItems := make([]domain.ProfileFormatItem, 0, len(rawFormatItems))
		for _, fi := range rawFormatItems {
			formatItems = append(formatItems, domain.ProfileFormatItem{
				FormatID: fi.Format,
				Score:    fi.Score,
			})
		}

		lang := domain.LanguageOriginal
		if v, ok := r.get("Language"); ok && v != nil {
			if lid, err := toInt(v); err == nil {
				if l, ok := domain.LanguageByID(lid); ok {
					lang = l
				}
			} else if s, ok := v.(string); ok {
				var langObj struct {
					ID int `json:"id"`
				}
				if err := json.Unmarshal([]byte(s), &langObj); err == nil {
					if l, ok := domain.LanguageByID(langObj.ID); ok {
						lang = l
					}
				}
			}
		}

		minUpgradeScore := r.intVal(0, "MinUpgradeFormatScore")
		out = append(out, domain.QualityProfile{
			ID:                    id,
			Name:                  name,
			UpgradeAllowed:        r.boolVal(true, "UpgradeAllowed"),
			Cutoff:                cutoff,
			Items:                 convertSQLiteQPItems(rawItems),
			MinFormatScore:        r.intVal(0, "MinFormatScore"),
			CutoffFormatScore:     r.intVal(0, "CutoffFormatScore"),
			MinUpgradeFormatScore: minUpgradeScore,
			FormatItems:           formatItems,
			Language:              lang,
		})
	}
	return out, nil
}

func readSQLiteImportExclusions(ctx context.Context, db *sql.DB, tableName string) ([]domain.SeriesImportExclusion, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{"Id", "TvdbId", "Title"})
	if err != nil {
		return nil, err
	}
	out := make([]domain.SeriesImportExclusion, 0, len(rows))
	for _, r := range rows {
		tvdbID := r.intVal(0, "TvdbId")
		if tvdbID <= 0 {
			continue
		}
		out = append(out, domain.SeriesImportExclusion{
			ID:     int64(r.intVal(0, "Id")),
			TVDBID: tvdbID,
			Title:  strings.TrimSpace(r.str("", "Title")),
		})
	}
	return out, nil
}

func readSQLiteSceneMappings(ctx context.Context, db *sql.DB, tableName string) (map[int][]domain.SeriesAltTitle, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id", "TvdbId", "Title", "SeasonNumber", "SceneSeasonNumber",
	})
	if err != nil {
		return nil, err
	}
	out := make(map[int][]domain.SeriesAltTitle)
	for _, r := range rows {
		tvdbID := r.intVal(0, "TvdbId")
		title := strings.TrimSpace(r.str("", "Title"))
		if tvdbID <= 0 || title == "" {
			continue
		}
		out[tvdbID] = append(out[tvdbID], domain.SeriesAltTitle{
			ID:                int64(r.intVal(0, "Id")),
			Title:             title,
			CleanTitle:        organizer.CleanTitle(title),
			SeasonNumber:      r.intPtr("SeasonNumber"),
			SceneSeasonNumber: r.intPtr("SceneSeasonNumber"),
		})
	}
	return out, nil
}

func readSQLiteSeries(
	ctx context.Context,
	db *sql.DB,
	tableName string,
	rootFolders []domain.RootFolder,
	altByTVDB map[int][]domain.SeriesAltTitle,
) ([]domain.Series, []string, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id",
		"TvdbId",
		"ImdbId",
		"TvMazeId",
		"TmdbId",
		"Title",
		"OriginalTitle",
		"SortTitle",
		"CleanTitle",
		"TitleSlug",
		"Year",
		"Overview",
		"Runtime",
		"Network",
		"AirTime",
		"Certification",
		"Status",
		"SeriesType",
		"Monitored",
		"SeasonFolder",
		"UseSceneNumbering",
		"Path",
		"RootFolderPath",
		"QualityProfileId",
		"ProfileId",
		"OriginalLanguage",
		"Genres",
		"Tags",
		"Ratings",
		"Images",
		"FirstAired",
		"Added",
		"LastInfoSync",
		"Seasons",
		"AlternateTitles",
	})
	if err != nil {
		return nil, nil, err
	}

	rfPaths := make([]string, 0, len(rootFolders))
	for _, rf := range rootFolders {
		if rf.Path != "" {
			rfPaths = append(rfPaths, rf.Path)
		}
	}
	sort.Slice(rfPaths, func(i, j int) bool {
		return len(rfPaths[i]) > len(rfPaths[j])
	})

	var out []domain.Series
	var warnings []string

	for _, r := range rows {
		id := int64(r.intVal(0, "Id"))
		tvdbID := r.intVal(0, "TvdbId")
		title := r.str("", "Title")
		if tvdbID <= 0 {
			warnings = append(warnings, fmt.Sprintf("series %q (id=%d): missing tvdbId, skipping", title, id))
			continue
		}

		seriesPath := cleanPath(r.str("", "Path"))
		rfPath := cleanPath(r.str("", "RootFolderPath"))
		if rfPath == "" {
			rfPath = deriveRootFolderPath(seriesPath, rfPaths)
		}

		qpID := int64(r.intVal(0, "QualityProfileId", "ProfileId"))
		origLangID := r.intVal(0, "OriginalLanguage")
		lang, ok := domain.LanguageByID(origLangID)
		if !ok || origLangID == 0 {
			lang = domain.LanguageEnglish
		}

		var genres []string
		if raw := strings.TrimSpace(r.str("", "Genres")); raw != "" && raw != "null" {
			_ = json.Unmarshal([]byte(raw), &genres)
		}
		var images []domain.Image
		if raw := strings.TrimSpace(r.str("", "Images")); raw != "" && raw != "null" {
			_ = json.Unmarshal([]byte(raw), &images)
		}
		var tags []int64
		if raw := strings.TrimSpace(r.str("", "Tags")); raw != "" && raw != "null" {
			_ = json.Unmarshal([]byte(raw), &tags)
		}
		ratings := parseSonarrRatingsJSON(r.str("", "Ratings"))

		var seasons []domain.Season
		if raw := strings.TrimSpace(r.str("", "Seasons")); raw != "" && raw != "null" {
			var rawSeasons []struct {
				SeasonNumber int  `json:"seasonNumber"`
				Monitored    bool `json:"monitored"`
			}
			if err := json.Unmarshal([]byte(raw), &rawSeasons); err == nil {
				for _, rs := range rawSeasons {
					seasons = append(seasons, domain.Season{
						SeasonNumber: rs.SeasonNumber,
						Monitored:    rs.Monitored,
					})
				}
			}
		}

		var alts []domain.SeriesAltTitle
		if raw := strings.TrimSpace(r.str("", "AlternateTitles")); raw != "" && raw != "null" {
			var rawAlts []struct {
				Title             string `json:"title"`
				CleanTitle        string `json:"cleanTitle"`
				SeasonNumber      *int   `json:"seasonNumber"`
				SceneSeasonNumber *int   `json:"sceneSeasonNumber"`
			}
			if err := json.Unmarshal([]byte(raw), &rawAlts); err == nil {
				for _, at := range rawAlts {
					if strings.TrimSpace(at.Title) == "" {
						continue
					}
					clean := strings.TrimSpace(at.CleanTitle)
					if clean == "" {
						clean = organizer.CleanTitle(at.Title)
					}
					alts = append(alts, domain.SeriesAltTitle{
						Title:             strings.TrimSpace(at.Title),
						CleanTitle:        clean,
						SeasonNumber:      at.SeasonNumber,
						SceneSeasonNumber: at.SceneSeasonNumber,
					})
				}
			}
		}
		if altByTVDB != nil {
			for _, at := range altByTVDB[tvdbID] {
				alts = append(alts, domain.SeriesAltTitle{
					Title:             at.Title,
					CleanTitle:        at.CleanTitle,
					SeasonNumber:      at.SeasonNumber,
					SceneSeasonNumber: at.SceneSeasonNumber,
				})
			}
		}

		statusRaw, _ := r.get("Status")
		typeRaw, _ := r.get("SeriesType")

		addedAt, okAdded := parseSonarrTime(r.str("", "Added"))
		if !okAdded {
			addedAt = time.Now().UTC()
		}

		out = append(out, domain.Series{
			ID:                id,
			TVDBID:            tvdbID,
			TMDBID:            r.intVal(0, "TmdbId"),
			IMDbID:            strings.TrimSpace(r.str("", "ImdbId")),
			TVMazeID:          r.intVal(0, "TvMazeId"),
			Title:             title,
			OriginalTitle:     r.str("", "OriginalTitle"),
			SortTitle:         r.str("", "SortTitle"),
			CleanTitle:        r.str("", "CleanTitle"),
			TitleSlug:         r.str("", "TitleSlug"),
			Year:              r.intVal(0, "Year"),
			Overview:          r.str("", "Overview"),
			Runtime:           r.intVal(0, "Runtime"),
			Network:           r.str("", "Network"),
			AirTime:           r.str("", "AirTime"),
			Certification:     r.str("", "Certification"),
			Status:            mapSonarrSeriesStatusAny(statusRaw),
			SeriesType:        mapSonarrSeriesTypeAny(typeRaw),
			Monitored:         r.boolVal(true, "Monitored"),
			SeasonFolder:      r.boolVal(true, "SeasonFolder"),
			UseSceneNumbering: r.boolVal(false, "UseSceneNumbering"),
			Path:              seriesPath,
			RootFolderPath:    rfPath,
			QualityProfileID:  qpID,
			OriginalLanguage:  lang,
			Genres:            genres,
			Tags:              tags,
			Ratings:           ratings,
			Images:            images,
			FirstAired:        timePtrFromStr(r.str("", "FirstAired")),
			AddedAt:           addedAt,
			LastInfoSync:      timePtrFromStr(r.str("", "LastInfoSync")),
			Seasons:           seasons,
			AlternateTitles:   alts,
		})
	}
	return out, warnings, nil
}

func timePtrFromStr(raw string) *time.Time {
	t, ok := parseSonarrTime(raw)
	if !ok {
		return nil
	}
	return &t
}

type sqliteQualityModel struct {
	Quality  int             `json:"quality"`
	Revision domain.Revision `json:"revision"`
}

func decodeSQLiteQualityModel(raw string) domain.QualityModel {
	var sqm sqliteQualityModel
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &sqm); err == nil {
			return domain.NewQualityModel(qualityByIDOrUnknown(sqm.Quality), sqm.Revision)
		}
	}
	return domain.NewQualityModel(domain.QualityUnknown, domain.NewRevision())
}

func decodeSQLiteSonarrLanguages(pm propMap) []domain.Language {
	if raw := strings.TrimSpace(pm.str("", "Languages")); raw != "" && raw != "null" {
		var ids []int
		if err := json.Unmarshal([]byte(raw), &ids); err == nil {
			return languagesFromIDList(ids)
		}
		var objs []struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal([]byte(raw), &objs); err == nil && len(objs) > 0 {
			ids = make([]int, 0, len(objs))
			for _, o := range objs {
				ids = append(ids, o.ID)
			}
			return languagesFromIDList(ids)
		}
	}
	if v, ok := pm.get("Language"); ok && v != nil {
		if id, err := toInt(v); err == nil {
			return languagesFromIDList([]int{id})
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			var obj struct {
				ID int `json:"id"`
			}
			if err := json.Unmarshal([]byte(s), &obj); err == nil {
				return languagesFromIDList([]int{obj.ID})
			}
		}
	}
	return []domain.Language{domain.LanguageUnknown}
}

type sqliteMediaInfo struct {
	SchemaRevision               int                     `json:"schemaRevision"`
	ContainerFormat              string                  `json:"containerFormat"`
	VideoFormat                  string                  `json:"videoFormat"`
	VideoCodecID                 string                  `json:"videoCodecID"`
	VideoProfile                 string                  `json:"videoProfile"`
	VideoBitrate                 int64                   `json:"videoBitrate"`
	VideoBitDepth                int                     `json:"videoBitDepth"`
	VideoMultiViewCount          int                     `json:"videoMultiViewCount"`
	VideoColourPrimaries         string                  `json:"videoColourPrimaries"`
	VideoTransferCharacteristics string                  `json:"videoTransferCharacteristics"`
	VideoHDRFormat               any                     `json:"videoHdrFormat"`
	Height                       int                     `json:"height"`
	Width                        int                     `json:"width"`
	RunTime                      string                  `json:"runTime"`
	VideoFPS                     float64                 `json:"videoFps"`
	ScanType                     string                  `json:"scanType"`
	PrimaryAudioStream           *domain.AudioStream     `json:"primaryAudioStream"`
	AudioStreams                 []domain.AudioStream    `json:"audioStreams"`
	SubtitleStreams              []domain.SubtitleStream `json:"subtitleStreams"`
	// Sonarr v3 legacy flat MediaInfo fields
	VideoCodec     string  `json:"videoCodec"`
	AudioCodec     string  `json:"audioCodec"`
	AudioChannels  float64 `json:"audioChannels"`
	AudioLanguages string  `json:"audioLanguages"`
	Subtitles      string  `json:"subtitles"`
}

func decodeSQLiteMediaInfo(raw string) *domain.MediaInfo {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var smi sqliteMediaInfo
	if err := json.Unmarshal([]byte(trimmed), &smi); err != nil {
		return nil
	}
	videoFmt := smi.VideoFormat
	if videoFmt == "" {
		videoFmt = smi.VideoCodec
	}
	mi := &domain.MediaInfo{
		SchemaRevision:               smi.SchemaRevision,
		ContainerFormat:              smi.ContainerFormat,
		VideoFormat:                  videoFmt,
		VideoCodecID:                 smi.VideoCodecID,
		VideoProfile:                 smi.VideoProfile,
		VideoBitrate:                 smi.VideoBitrate,
		VideoBitDepth:                smi.VideoBitDepth,
		VideoMultiViewCount:          smi.VideoMultiViewCount,
		VideoColourPrimaries:         smi.VideoColourPrimaries,
		VideoTransferCharacteristics: smi.VideoTransferCharacteristics,
		VideoHDRFormat:               mapSonarrHDRFormat(smi.VideoHDRFormat),
		Height:                       smi.Height,
		Width:                        smi.Width,
		RuntimeSeconds:               parseClockDurationSeconds(smi.RunTime),
		VideoFPS:                     smi.VideoFPS,
		ScanType:                     smi.ScanType,
		AudioCodec:                   smi.AudioCodec,
		AudioChannels:                int(smi.AudioChannels),
		AudioStreams:                 smi.AudioStreams,
		SubtitleStreams:              smi.SubtitleStreams,
	}
	if smi.Width > 0 && smi.Height > 0 {
		mi.Resolution = fmt.Sprintf("%dx%d", smi.Width, smi.Height)
	}
	primary := smi.PrimaryAudioStream
	if primary == nil && len(smi.AudioStreams) > 0 {
		primary = &smi.AudioStreams[0]
	}
	if primary != nil {
		mi.AudioCodec = primary.Format
		mi.AudioChannels = primary.Channels
		mi.AudioAtmos = primary.IsAtmos ||
			strings.Contains(strings.ToLower(primary.Profile), "atmos") ||
			strings.Contains(strings.ToLower(primary.Title), "atmos")
	}
	seenAudioLang := make(map[string]struct{})
	for _, a := range smi.AudioStreams {
		if a.Language != "" {
			if _, ok := seenAudioLang[a.Language]; !ok {
				seenAudioLang[a.Language] = struct{}{}
				mi.AudioLanguages = append(mi.AudioLanguages, a.Language)
			}
		}
		if strings.Contains(strings.ToLower(a.Profile), "atmos") || strings.Contains(strings.ToLower(a.Title), "atmos") {
			mi.AudioAtmos = true
		}
	}
	if len(mi.AudioLanguages) == 0 && smi.AudioLanguages != "" {
		for _, part := range strings.Split(smi.AudioLanguages, "/") {
			if s := strings.TrimSpace(part); s != "" {
				mi.AudioLanguages = append(mi.AudioLanguages, s)
			}
		}
	}
	seenSubLang := make(map[string]struct{})
	for _, s := range smi.SubtitleStreams {
		if s.Language != "" {
			if _, ok := seenSubLang[s.Language]; !ok {
				seenSubLang[s.Language] = struct{}{}
				mi.Subtitles = append(mi.Subtitles, s.Language)
			}
		}
	}
	if len(mi.Subtitles) == 0 && smi.Subtitles != "" {
		for _, part := range strings.Split(smi.Subtitles, "/") {
			if s := strings.TrimSpace(part); s != "" {
				mi.Subtitles = append(mi.Subtitles, s)
			}
		}
	}
	return mi
}

func readSQLiteEpisodeFiles(ctx context.Context, db *sql.DB, tableName string) ([]domain.EpisodeFile, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id",
		"SeriesId",
		"SeasonNumber",
		"RelativePath",
		"Path",
		"Size",
		"DateAdded",
		"OriginalFilePath",
		"SceneName",
		"ReleaseGroup",
		"Quality",
		"Languages",
		"Language",
		"MediaInfo",
		"IndexerFlags",
	})
	if err != nil {
		return nil, err
	}

	out := make([]domain.EpisodeFile, 0, len(rows))
	for _, r := range rows {
		addedAt, ok := parseSonarrTime(r.str("", "DateAdded"))
		if !ok {
			addedAt = time.Now().UTC()
		}
		out = append(out, domain.EpisodeFile{
			ID:               int64(r.intVal(0, "Id")),
			SeriesID:         int64(r.intVal(0, "SeriesId")),
			SeasonNumber:     r.intVal(0, "SeasonNumber"),
			RelativePath:     r.str("", "RelativePath"),
			Path:             cleanPath(r.str("", "Path")),
			Size:             int64(r.intVal(0, "Size")),
			DateAdded:        addedAt,
			OriginalFilePath: r.str("", "OriginalFilePath"),
			SceneName:        r.str("", "SceneName"),
			ReleaseGroup:     r.str("", "ReleaseGroup"),
			Quality:          decodeSQLiteQualityModel(r.str("", "Quality")),
			Languages:        decodeSQLiteSonarrLanguages(r),
			IndexerFlags:     domain.IndexerFlag(r.intVal(0, "IndexerFlags")),
			MediaInfo:        decodeSQLiteMediaInfo(r.str("", "MediaInfo")),
		})
	}
	return out, nil
}

func readSQLiteEpisodes(ctx context.Context, db *sql.DB, tableName string) ([]domain.Episode, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id",
		"SeriesId",
		"TvdbId",
		"EpisodeFileId",
		"SeasonNumber",
		"EpisodeNumber",
		"AbsoluteEpisodeNumber",
		"SceneSeasonNumber",
		"SceneEpisodeNumber",
		"SceneAbsoluteEpisodeNumber",
		"Title",
		"Overview",
		"AirDate",
		"AirDateUtc",
		"Runtime",
		"Monitored",
		"FinaleType",
	})
	if err != nil {
		return nil, err
	}

	out := make([]domain.Episode, 0, len(rows))
	for _, r := range rows {
		var efPtr *int64
		if efID := r.intVal(0, "EpisodeFileId"); efID > 0 {
			v := int64(efID)
			efPtr = &v
		}
		out = append(out, domain.Episode{
			ID:                         int64(r.intVal(0, "Id")),
			SeriesID:                   int64(r.intVal(0, "SeriesId")),
			TVDBID:                     r.intVal(0, "TvdbId"),
			SeasonNumber:               r.intVal(0, "SeasonNumber"),
			EpisodeNumber:              r.intVal(0, "EpisodeNumber"),
			AbsoluteEpisodeNumber:      r.intPtr("AbsoluteEpisodeNumber"),
			SceneSeasonNumber:          r.intPtr("SceneSeasonNumber"),
			SceneEpisodeNumber:         r.intPtr("SceneEpisodeNumber"),
			SceneAbsoluteEpisodeNumber: r.intPtr("SceneAbsoluteEpisodeNumber"),
			Title:                      r.str("", "Title"),
			Overview:                   r.str("", "Overview"),
			AirDate:                    r.str("", "AirDate"),
			AirDateUTC:                 timePtrFromStr(r.str("", "AirDateUtc")),
			Runtime:                    r.intVal(0, "Runtime"),
			Monitored:                  r.boolVal(true, "Monitored"),
			EpisodeFileID:              efPtr,
			FinaleType:                 r.str("", "FinaleType"),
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
	_ = json.Unmarshal([]byte(trimmed), &ids)
	return ids
}

func readSQLiteIndexers(ctx context.Context, db *sql.DB, tableName string) ([]domain.IndexerConfig, []SkippedProvider, []string, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id", "Name", "Implementation", "Settings", "ConfigContract",
		"EnableRss", "EnableAutomaticSearch", "EnableInteractiveSearch",
		"Priority", "Tags",
	})
	if err != nil {
		return nil, nil, nil, err
	}

	var out []domain.IndexerConfig
	var skipped []SkippedProvider
	var warnings []string

	for _, r := range rows {
		id := int64(r.intVal(0, "Id"))
		name := r.str("", "Name")
		impl := r.str("", "Implementation")
		contract := r.str("", "ConfigContract")
		settingsMap, merr := decodeJSONMap(r.str("", "Settings"))
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("indexer %q: invalid settings JSON: %v", name, merr))
			continue
		}
		cfg, sp, _ := convertIndexer(
			id, name, impl, contract,
			r.boolVal(true, "EnableRss"),
			r.boolVal(true, "EnableAutomaticSearch"),
			r.boolVal(false, "EnableInteractiveSearch"),
			r.intVal(25, "Priority"),
			decodeTagIDs(r.str("", "Tags")),
			newPropMapFromMap(settingsMap),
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
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id", "Enable", "Name", "Implementation", "Settings", "ConfigContract",
		"Priority", "RemoveCompletedDownloads", "RemoveFailedDownloads", "Tags",
	})
	if err != nil {
		return nil, nil, nil, err
	}

	var out []domain.DownloadClientConfig
	var skipped []SkippedProvider
	var warnings []string

	for _, r := range rows {
		id := int64(r.intVal(0, "Id"))
		name := r.str("", "Name")
		impl := r.str("", "Implementation")
		contract := r.str("", "ConfigContract")
		settingsMap, merr := decodeJSONMap(r.str("", "Settings"))
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("download client %q: invalid settings JSON: %v", name, merr))
			continue
		}
		cfg, sp, _ := convertDownloadClient(
			id, name, impl, contract,
			r.boolVal(true, "Enable"),
			r.intVal(1, "Priority"),
			r.boolVal(true, "RemoveCompletedDownloads"),
			r.boolVal(true, "RemoveFailedDownloads"),
			decodeTagIDs(r.str("", "Tags")),
			newPropMapFromMap(settingsMap),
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
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id", "Name", "Implementation", "ConfigContract", "Settings", "Tags",
		"OnGrab", "OnDownload", "OnUpgrade", "OnRename",
		"OnSeriesAdd", "OnSeriesDelete", "OnEpisodeFileDelete", "OnEpisodeFileDeleteForUpgrade",
		"OnMovieAdded", "OnMovieDelete", "OnMovieFileDelete", "OnMovieFileDeleteForUpgrade",
		"OnHealthIssue", "OnHealthRestored", "OnApplicationUpdate",
		"OnManualInteractionRequired", "IncludeHealthWarnings",
	})
	if err != nil {
		return nil, nil, nil, err
	}

	var out []domain.NotificationConfig
	var skipped []SkippedProvider
	var warnings []string

	for _, r := range rows {
		id := int64(r.intVal(0, "Id"))
		name := r.str("", "Name")
		impl := r.str("", "Implementation")
		contract := r.str("", "ConfigContract")
		settingsMap, merr := decodeJSONMap(r.str("", "Settings"))
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("notification %q: invalid settings JSON: %v", name, merr))
			continue
		}
		triggers := domain.NotificationTriggers{
			OnGrab:                      r.boolVal(false, "OnGrab"),
			OnDownload:                  r.boolVal(false, "OnDownload"),
			OnUpgrade:                   r.boolVal(false, "OnUpgrade"),
			OnRename:                    r.boolVal(false, "OnRename"),
			OnMovieAdded:                r.boolVal(false, "OnSeriesAdd", "OnMovieAdded"),
			OnMovieDelete:               r.boolVal(false, "OnSeriesDelete", "OnMovieDelete"),
			OnMovieFileDelete:           r.boolVal(false, "OnEpisodeFileDelete", "OnMovieFileDelete"),
			OnMovieFileDeleteForUpgrade: r.boolVal(false, "OnEpisodeFileDeleteForUpgrade", "OnMovieFileDeleteForUpgrade"),
			OnHealthIssue:               r.boolVal(false, "OnHealthIssue"),
			OnHealthRestored:            r.boolVal(false, "OnHealthRestored"),
			OnApplicationUpdate:         r.boolVal(false, "OnApplicationUpdate"),
			OnManualInteractionRequired: r.boolVal(false, "OnManualInteractionRequired"),
			IncludeHealthWarnings:       r.boolVal(false, "IncludeHealthWarnings"),
		}
		cfg, sp, _ := convertNotification(
			id, name, impl, contract,
			triggers, decodeTagIDs(r.str("", "Tags")),
			newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, skipped, warnings, nil
}

func readSQLiteBlocklist(ctx context.Context, db *sql.DB, tableName string) ([]SeriesBlocklistItem, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id", "SeriesId", "EpisodeIds", "SourceTitle", "Quality", "Date",
		"PublishedDate", "Protocol", "Indexer", "Message", "TorrentInfoHash",
		"Languages", "Language", "IndexerFlags",
	})
	if err != nil {
		return nil, err
	}

	out := make([]SeriesBlocklistItem, 0, len(rows))
	for _, r := range rows {
		seriesID := int64(r.intVal(0, "SeriesId"))
		if seriesID <= 0 {
			continue
		}
		dt, ok := parseSonarrTime(r.str("", "Date"))
		if !ok {
			dt = time.Now().UTC()
		}
		var epIDs []int64
		if raw := strings.TrimSpace(r.str("", "EpisodeIds")); raw != "" && raw != "null" {
			_ = json.Unmarshal([]byte(raw), &epIDs)
		}
		out = append(out, SeriesBlocklistItem{
			ID:              int64(r.intVal(0, "Id")),
			SeriesID:        seriesID,
			EpisodeIDs:      epIDs,
			SourceTitle:     r.str("", "SourceTitle"),
			Quality:         decodeSQLiteQualityModel(r.str("", "Quality")),
			Languages:       decodeSQLiteSonarrLanguages(r),
			Protocol:        mapSonarrProtocolString(r.str("0", "Protocol")),
			Indexer:         r.str("", "Indexer"),
			IndexerFlags:    domain.IndexerFlag(r.intVal(0, "IndexerFlags")),
			TorrentInfoHash: r.str("", "TorrentInfoHash"),
			Message:         r.str("", "Message"),
			PublishedDate:   timePtrFromStr(r.str("", "PublishedDate")),
			Date:            dt,
		})
	}
	return out, nil
}

func readSQLiteHistory(ctx context.Context, db *sql.DB, tableName string) ([]SeriesHistoryEvent, []string, error) {
	rows, _, err := queryDynamicRows(ctx, db, tableName, []string{
		"Id", "SeriesId", "EpisodeId", "SourceTitle", "Date", "Quality",
		"Data", "EventType", "DownloadId", "Languages", "Language",
	})
	if err != nil {
		return nil, nil, err
	}

	var out []SeriesHistoryEvent
	var warnings []string
	skippedTypes := 0

	for _, r := range rows {
		evRaw, _ := r.get("EventType")
		var (
			mappedType domain.HistoryEventType
			ok         bool
		)
		if s, isStr := evRaw.(string); isStr {
			if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
				mappedType, ok = mapSonarrHistoryEventTypeInt(n)
			} else {
				mappedType, ok = mapSonarrHistoryEventTypeString(s)
			}
		} else if n, err := toInt(evRaw); err == nil {
			mappedType, ok = mapSonarrHistoryEventTypeInt(n)
		}
		if !ok {
			skippedTypes++
			continue
		}

		seriesID := int64(r.intVal(0, "SeriesId"))
		if seriesID <= 0 {
			continue
		}
		var epPtr *int64
		if epID := r.intVal(0, "EpisodeId"); epID > 0 {
			v := int64(epID)
			epPtr = &v
		}

		var dataMap map[string]string
		if dataRaw := strings.TrimSpace(r.str("", "Data")); dataRaw != "" && dataRaw != "null" {
			var rawMap map[string]any
			if err := json.Unmarshal([]byte(dataRaw), &rawMap); err == nil {
				dataMap = make(map[string]string, len(rawMap))
				for k, v := range rawMap {
					dataMap[k] = fmt.Sprint(v)
				}
			}
		}
		dt, okDate := parseSonarrTime(r.str("", "Date"))
		if !okDate {
			dt = time.Now().UTC()
		}
		out = append(out, SeriesHistoryEvent{
			ID:          int64(r.intVal(0, "Id")),
			SeriesID:    seriesID,
			EpisodeID:   epPtr,
			SourceTitle: r.str("", "SourceTitle"),
			Quality:     decodeSQLiteQualityModel(r.str("", "Quality")),
			Languages:   decodeSQLiteSonarrLanguages(r),
			EventType:   mappedType,
			DownloadID:  r.str("", "DownloadId"),
			Data:        dataMap,
			Date:        dt,
		})
	}
	if skippedTypes > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d history events with unsupported Sonarr eventType", skippedTypes))
	}
	return out, warnings, nil
}
