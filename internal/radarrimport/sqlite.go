package radarrimport

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	_ "modernc.org/sqlite"
)

const maxBackupDBBytes = 2 << 30 // 2 GiB safety limit when extracting radarr.db from zip

// ReadBackupZip extracts radarr.db (and optional config.xml) from a Radarr backup zip
// into a temporary file, reads radarr.db strictly read-only, and returns a normalized Snapshot.
func ReadBackupZip(ctx context.Context, zipPath, configXMLOverride string, includeHistory bool) (Snapshot, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return Snapshot{}, fmt.Errorf("open radarr backup zip %q: %w", zipPath, err)
	}
	defer func() { _ = zr.Close() }()

	var dbFile, cfgFile *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.HasPrefix(f.Name, "__MACOSX/") {
			continue
		}
		base := strings.ToLower(filepath.Base(f.Name))
		switch base {
		case "radarr.db":
			if dbFile == nil || f.Name == "radarr.db" {
				dbFile = f
			}
		case "config.xml":
			if cfgFile == nil || f.Name == "config.xml" {
				cfgFile = f
			}
		}
	}
	if dbFile == nil {
		return Snapshot{}, fmt.Errorf("radarr backup zip %q does not contain radarr.db", zipPath)
	}

	tmpFile, err := os.CreateTemp("", "telecine-radarr-import-*.db")
	if err != nil {
		return Snapshot{}, fmt.Errorf("create temp radarr.db: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := copyZipEntryToFile(dbFile, tmpFile, maxBackupDBBytes); err != nil {
		_ = tmpFile.Close()
		return Snapshot{}, fmt.Errorf("extract radarr.db from %q: %w", zipPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return Snapshot{}, fmt.Errorf("close extracted radarr.db: %w", err)
	}

	snap, err := readSQLiteFile(ctx, tmpPath, includeHistory)
	if err != nil {
		return Snapshot{}, err
	}
	snap.Source = "backup_zip"

	if strings.TrimSpace(configXMLOverride) != "" {
		cfgXML, cerr := ReadConfigXMLFile(configXMLOverride)
		if cerr != nil {
			return Snapshot{}, cerr
		}
		snap.RadarrAPIKey = cfgXML.APIKey
	} else if cfgFile != nil {
		cfgData, cerr := readZipEntryBytes(cfgFile, 1<<20)
		if cerr != nil {
			return Snapshot{}, fmt.Errorf("read config.xml from %q: %w", zipPath, cerr)
		}
		cfgXML, perr := ParseConfigXML(cfgData)
		if perr != nil {
			return Snapshot{}, perr
		}
		snap.RadarrAPIKey = cfgXML.APIKey
	}

	return snap, nil
}

// ReadSQLiteDB reads an offline Radarr radarr.db strictly read-only (?mode=ro&immutable=1)
// plus an optional config.xml file, returning a normalized Snapshot.
func ReadSQLiteDB(ctx context.Context, dbPath, configXMLPath string, includeHistory bool) (Snapshot, error) {
	snap, err := readSQLiteFile(ctx, dbPath, includeHistory)
	if err != nil {
		return Snapshot{}, err
	}
	snap.Source = "sqlite_db"

	if strings.TrimSpace(configXMLPath) != "" {
		cfgXML, cerr := ReadConfigXMLFile(configXMLPath)
		if cerr != nil {
			return Snapshot{}, cerr
		}
		snap.RadarrAPIKey = cfgXML.APIKey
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

func openReadOnlyRadarrDB(dbPath string) (*sql.DB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("radarr.db path must not be empty")
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve radarr.db path: %w", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return nil, fmt.Errorf("stat radarr.db %q: %w", absPath, err)
	}

	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("immutable", "1")
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: q.Encode(),
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open radarr.db read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func readSQLiteFile(ctx context.Context, dbPath string, includeHistory bool) (Snapshot, error) {
	db, err := openReadOnlyRadarrDB(dbPath)
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = db.Close() }()

	if err := db.PingContext(ctx); err != nil {
		return Snapshot{}, fmt.Errorf("ping radarr.db: %w", err)
	}

	tables, err := listSQLiteTables(ctx, db)
	if err != nil {
		return Snapshot{}, err
	}

	var snap Snapshot

	if tables["rootfolders"] {
		if snap.RootFolders, err = readSQLiteRootFolders(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["tags"] {
		if snap.Tags, err = readSQLiteTags(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["namingconfig"] {
		if snap.Naming, err = readSQLiteNamingConfig(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["config"] {
		if snap.MediaManagement, err = readSQLiteConfigTable(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["remotepathmappings"] {
		if snap.RemotePathMappings, err = readSQLiteRemotePathMappings(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["qualitydefinitions"] {
		if snap.QualityDefinitions, err = readSQLiteQualityDefinitions(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["customformats"] {
		cfs, warns, cerr := readSQLiteCustomFormats(ctx, db)
		if cerr != nil {
			return Snapshot{}, cerr
		}
		snap.CustomFormats = cfs
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tables["qualityprofiles"] {
		if snap.QualityProfiles, err = readSQLiteQualityProfiles(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["importexclusions"] {
		if snap.ImportExclusions, err = readSQLiteImportExclusions(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["movies"] && tables["moviemetadata"] {
		var altByMeta map[int64][]domain.MovieAltTitle
		if tables["alternativetitles"] {
			altByMeta, err = readSQLiteAlternativeTitles(ctx, db)
			if err != nil {
				return Snapshot{}, err
			}
		}
		movies, warns, merr := readSQLiteMovies(ctx, db, snap.RootFolders, altByMeta)
		if merr != nil {
			return Snapshot{}, merr
		}
		snap.Movies = movies
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tables["moviefiles"] {
		if snap.MovieFiles, err = readSQLiteMovieFiles(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if tables["indexers"] {
		idx, skipped, warns, ierr := readSQLiteIndexers(ctx, db)
		if ierr != nil {
			return Snapshot{}, ierr
		}
		snap.Indexers = idx
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tables["downloadclients"] {
		dcs, skipped, warns, derr := readSQLiteDownloadClients(ctx, db)
		if derr != nil {
			return Snapshot{}, derr
		}
		snap.DownloadClients = dcs
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tables["notifications"] {
		notifs, skipped, warns, nerr := readSQLiteNotifications(ctx, db)
		if nerr != nil {
			return Snapshot{}, nerr
		}
		snap.Notifications = notifs
		snap.SkippedProviders = append(snap.SkippedProviders, skipped...)
		snap.Warnings = append(snap.Warnings, warns...)
	}
	if tables["blocklist"] {
		if snap.Blocklist, err = readSQLiteBlocklist(ctx, db); err != nil {
			return Snapshot{}, err
		}
	}
	if includeHistory && tables["history"] {
		hist, warns, herr := readSQLiteHistory(ctx, db)
		if herr != nil {
			return Snapshot{}, herr
		}
		snap.History = hist
		snap.Warnings = append(snap.Warnings, warns...)
	}

	return snap, nil
}

func listSQLiteTables(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return nil, fmt.Errorf("list radarr.db tables: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan table name: %w", err)
		}
		out[strings.ToLower(strings.TrimSpace(name))] = true
	}
	return out, rows.Err()
}

func readSQLiteRootFolders(ctx context.Context, db *sql.DB) ([]domain.RootFolder, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Path FROM RootFolders ORDER BY Id`)
	if err != nil {
		return nil, fmt.Errorf("query RootFolders: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.RootFolder
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, fmt.Errorf("scan RootFolders: %w", err)
		}
		cp := cleanPath(path)
		if cp == "" {
			continue
		}
		out = append(out, domain.RootFolder{
			ID:         id,
			Path:       cp,
			Accessible: true,
		})
	}
	return out, rows.Err()
}

func readSQLiteTags(ctx context.Context, db *sql.DB) ([]domain.Tag, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Label FROM Tags ORDER BY Id`)
	if err != nil {
		return nil, fmt.Errorf("query Tags: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.Tag
	for rows.Next() {
		var t domain.Tag
		if err := rows.Scan(&t.ID, &t.Label); err != nil {
			return nil, fmt.Errorf("scan Tags: %w", err)
		}
		t.Label = strings.TrimSpace(t.Label)
		if t.Label == "" {
			continue
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func readSQLiteNamingConfig(ctx context.Context, db *sql.DB) (*organizer.NamingConfig, error) {
	rows, err := db.QueryContext(ctx, `SELECT ReplaceIllegalCharacters, StandardMovieFormat, MovieFolderFormat, ColonReplacementFormat, RenameMovies FROM NamingConfig ORDER BY Id LIMIT 1`)
	if err != nil {
		return nil, fmt.Errorf("query NamingConfig: %w", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		return nil, rows.Err()
	}
	var replaceIllegal, colonFmt, renameMovies int
	var stdMovie, movieFolder sql.NullString
	if err := rows.Scan(&replaceIllegal, &stdMovie, &movieFolder, &colonFmt, &renameMovies); err != nil {
		return nil, fmt.Errorf("scan NamingConfig: %w", err)
	}
	cfg := organizer.DefaultNamingConfig()
	cfg.RenameMovies = renameMovies != 0
	cfg.ReplaceIllegalCharacters = replaceIllegal != 0
	if organizer.ColonReplacementFormat(colonFmt).Valid() {
		cfg.ColonReplacementFormat = organizer.ColonReplacementFormat(colonFmt)
	}
	if strings.TrimSpace(stdMovie.String) != "" {
		cfg.StandardMovieFormat = stdMovie.String
	}
	if strings.TrimSpace(movieFolder.String) != "" {
		cfg.MovieFolderFormat = movieFolder.String
	}
	return &cfg, rows.Err()
}

func readSQLiteConfigTable(ctx context.Context, db *sql.DB) (*MediaManagementSnapshot, error) {
	rows, err := db.QueryContext(ctx, `SELECT Key, Value FROM Config`)
	if err != nil {
		return nil, fmt.Errorf("query Config: %w", err)
	}
	defer func() { _ = rows.Close() }()

	mm := defaultMediaManagementSnapshot()
	hasAny := false
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("scan Config: %w", err)
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		switch key {
		case "autounmonitorpreviouslydownloadedmovies":
			mm.AutoUnmonitorPreviouslyDownloadedMovies = parseSQLiteBoolStr(val)
			hasAny = true
		case "recyclebin":
			mm.RecycleBin = val
			mm.RecycleBinPath = val
			hasAny = true
		case "recyclebincleanupdays":
			if n, err := strconv.Atoi(val); err == nil {
				mm.RecycleBinCleanupDays = n
				hasAny = true
			}
		case "downloadpropersandrepacks":
			mm.DownloadPropersAndRepacks = mapRadarrMediaManagementEnum(val, "preferAndUpgrade", "doNotUpgrade", "doNotPrefer")
			hasAny = true
		case "createemptymoviefolders":
			mm.CreateEmptyMovieFolders = parseSQLiteBoolStr(val)
			hasAny = true
		case "deleteemptyfolders":
			mm.DeleteEmptyFolders = parseSQLiteBoolStr(val)
			hasAny = true
		case "filedate":
			mm.FileDate = mapRadarrMediaManagementEnum(val, "none", "cinemas", "release")
			hasAny = true
		case "rescanafterrefresh":
			mm.RescanAfterRefresh = mapRadarrMediaManagementEnum(val, "always", "afterManual", "never")
			hasAny = true
		case "autorenamefolders":
			mm.AutoRenameFolders = parseSQLiteBoolStr(val)
			hasAny = true
		case "pathsdefaultstatic":
			mm.PathsDefaultStatic = parseSQLiteBoolStr(val)
			hasAny = true
		case "setpermissionslinux":
			mm.SetPermissionsLinux = parseSQLiteBoolStr(val)
			hasAny = true
		case "chmodfolder":
			mm.ChmodFolder = val
			hasAny = true
		case "chowngroup":
			mm.ChownGroup = val
			hasAny = true
		case "skipfreespacecheckwhenimporting":
			mm.SkipFreeSpaceCheckWhenImporting = parseSQLiteBoolStr(val)
			hasAny = true
		case "minimumfreespacewhenimporting":
			if n, err := strconv.ParseInt(val, 10, 64); err == nil {
				mm.MinimumFreeSpaceWhenImporting = n
				hasAny = true
			}
		case "copyusinghardlinks":
			b := parseSQLiteBoolStr(val)
			mm.CopyUsingHardlinks = b
			mm.HardlinkEnabled = &b
			hasAny = true
		case "usescriptimport":
			mm.UseScriptImport = parseSQLiteBoolStr(val)
			hasAny = true
		case "scriptimportpath":
			mm.ScriptImportPath = val
			hasAny = true
		case "importextrafiles":
			mm.ImportExtraFiles = parseSQLiteBoolStr(val)
			hasAny = true
		case "extrafileextensions":
			mm.ExtraFileExtensions = val
			hasAny = true
		case "enablemediainfo":
			mm.EnableMediaInfo = parseSQLiteBoolStr(val)
			hasAny = true
		case "enablecompleteddownloadhandling":
			b := parseSQLiteBoolStr(val)
			mm.EnableCompletedDownloadHandling = &b
			hasAny = true
		case "preferindexerflags":
			mm.PreferIndexerFlags = parseSQLiteBoolStr(val)
			hasAny = true
		case "maximumsize":
			if n, err := strconv.Atoi(val); err == nil {
				mm.MaximumSize = n
				hasAny = true
			}
		case "minimumage":
			if n, err := strconv.Atoi(val); err == nil {
				mm.MinimumAge = n
				hasAny = true
			}
		case "retention":
			if n, err := strconv.Atoi(val); err == nil {
				mm.Retention = n
				hasAny = true
			}
		case "availabilitydelay":
			if n, err := strconv.Atoi(val); err == nil {
				mm.AvailabilityDelay = n
				hasAny = true
			}
		case "allowhardcodedsubs":
			mm.AllowHardcodedSubs = parseSQLiteBoolStr(val)
			hasAny = true
		case "whitelistedhardcodedsubs":
			if val != "" {
				parts := strings.Split(val, ",")
				var cleaned []string
				for _, p := range parts {
					if s := strings.TrimSpace(p); s != "" {
						cleaned = append(cleaned, s)
					}
				}
				mm.WhitelistedHardcodedSubs = cleaned
			}
			hasAny = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !hasAny {
		return nil, nil
	}
	return &mm, nil
}

func parseSQLiteBoolStr(raw string) bool {
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return raw == "1"
	}
	return b
}

func readSQLiteRemotePathMappings(ctx context.Context, db *sql.DB) ([]domain.RemotePathMapping, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Host, RemotePath, LocalPath FROM RemotePathMappings ORDER BY Id`)
	if err != nil {
		return nil, fmt.Errorf("query RemotePathMappings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.RemotePathMapping
	for rows.Next() {
		var m domain.RemotePathMapping
		if err := rows.Scan(&m.ID, &m.Host, &m.RemotePath, &m.LocalPath); err != nil {
			return nil, fmt.Errorf("scan RemotePathMappings: %w", err)
		}
		m.Host = strings.TrimSpace(m.Host)
		m.RemotePath = strings.TrimSpace(m.RemotePath)
		m.LocalPath = strings.TrimSpace(m.LocalPath)
		out = append(out, m)
	}
	return out, rows.Err()
}

func readSQLiteQualityDefinitions(ctx context.Context, db *sql.DB) ([]domain.QualityDefinition, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Quality, Title, MinSize, MaxSize, PreferredSize FROM QualityDefinitions ORDER BY Id`)
	if err != nil {
		return nil, fmt.Errorf("query QualityDefinitions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	defaultsByQID := make(map[int]domain.QualityDefinition)
	for _, d := range domain.DefaultQualityDefinitions() {
		defaultsByQID[d.Quality.ID] = d
	}

	var out []domain.QualityDefinition
	for rows.Next() {
		var (
			id, qID           int64
			title             string
			minSize           sql.NullFloat64
			maxSize, prefSize sql.NullFloat64
		)
		if err := rows.Scan(&id, &qID, &title, &minSize, &maxSize, &prefSize); err != nil {
			return nil, fmt.Errorf("scan QualityDefinitions: %w", err)
		}
		q := qualityByIDOrUnknown(int(qID))
		def := defaultsByQID[q.ID]
		var maxPtr, prefPtr *float64
		if maxSize.Valid {
			v := maxSize.Float64
			maxPtr = &v
		}
		if prefSize.Valid {
			v := prefSize.Float64
			prefPtr = &v
		}
		out = append(out, domain.QualityDefinition{
			ID:            id,
			Quality:       q,
			Title:         title,
			GroupName:     def.GroupName,
			Weight:        def.Weight,
			MinSize:       minSize.Float64,
			MaxSize:       maxPtr,
			PreferredSize: prefPtr,
		})
	}
	return out, rows.Err()
}

type sqliteCFSpec struct {
	Type string         `json:"type"`
	Body map[string]any `json:"body"`
}

func readSQLiteCustomFormats(ctx context.Context, db *sql.DB) ([]domain.CustomFormat, []string, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Name, Specifications, IncludeCustomFormatWhenRenaming FROM CustomFormats ORDER BY Id`)
	if err != nil {
		return nil, nil, fmt.Errorf("query CustomFormats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.CustomFormat
	var warnings []string

	for rows.Next() {
		var (
			id        int64
			name      string
			specsRaw  string
			incRename int
		)
		if err := rows.Scan(&id, &name, &specsRaw, &incRename); err != nil {
			return nil, nil, fmt.Errorf("scan CustomFormats: %w", err)
		}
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
			IncludeCustomFormatWhenRenaming: incRename != 0,
			Specifications:                  specs,
		})
	}
	return out, warnings, rows.Err()
}

type sqliteQPItem struct {
	ID      int            `json:"id"`
	Name    string         `json:"name"`
	Quality *int           `json:"quality"`
	Items   []sqliteQPItem `json:"items"`
	Allowed bool           `json:"allowed"`
}

type sqliteQPFormatItem struct {
	Format int64 `json:"format"`
	Score  int   `json:"score"`
}

func convertSQLiteQPItems(items []sqliteQPItem) []domain.QualityProfileItem {
	out := make([]domain.QualityProfileItem, 0, len(items))
	for _, it := range items {
		if it.Quality != nil && len(it.Items) == 0 {
			q := qualityByIDOrUnknown(*it.Quality)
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

func readSQLiteQualityProfiles(ctx context.Context, db *sql.DB) ([]domain.QualityProfile, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore FROM QualityProfiles ORDER BY Id`)
	if err != nil {
		return nil, fmt.Errorf("query QualityProfiles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.QualityProfile
	for rows.Next() {
		var (
			id, cutoff, minScore, cutoffScore, minUpgradeScore int64
			name, itemsRaw, formatItemsRaw                     string
			langID, upgradeAllowed                             sql.NullInt64
		)
		if err := rows.Scan(&id, &name, &cutoff, &itemsRaw, &langID, &formatItemsRaw, &upgradeAllowed, &minScore, &cutoffScore, &minUpgradeScore); err != nil {
			return nil, fmt.Errorf("scan QualityProfiles: %w", err)
		}

		var rawItems []sqliteQPItem
		if strings.TrimSpace(itemsRaw) != "" {
			if err := json.Unmarshal([]byte(itemsRaw), &rawItems); err != nil {
				return nil, fmt.Errorf("unmarshal QualityProfile %d items: %w", id, err)
			}
		}

		var rawFormatItems []sqliteQPFormatItem
		if strings.TrimSpace(formatItemsRaw) != "" {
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
		if langID.Valid {
			if l, ok := domain.LanguageByID(int(langID.Int64)); ok {
				lang = l
			}
		}

		out = append(out, domain.QualityProfile{
			ID:                    id,
			Name:                  strings.TrimSpace(name),
			UpgradeAllowed:        !upgradeAllowed.Valid || upgradeAllowed.Int64 != 0,
			Cutoff:                int(cutoff),
			Items:                 convertSQLiteQPItems(rawItems),
			MinFormatScore:        int(minScore),
			CutoffFormatScore:     int(cutoffScore),
			MinUpgradeFormatScore: int(minUpgradeScore),
			FormatItems:           formatItems,
			Language:              lang,
		})
	}
	return out, rows.Err()
}

func readSQLiteImportExclusions(ctx context.Context, db *sql.DB) ([]domain.ImportExclusion, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, TmdbId, MovieTitle, MovieYear FROM ImportExclusions ORDER BY Id`)
	if err != nil {
		return nil, fmt.Errorf("query ImportExclusions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.ImportExclusion
	for rows.Next() {
		var id int64
		var tmdbID int
		var title sql.NullString
		var year sql.NullInt64
		if err := rows.Scan(&id, &tmdbID, &title, &year); err != nil {
			return nil, fmt.Errorf("scan ImportExclusions: %w", err)
		}
		out = append(out, domain.ImportExclusion{
			ID:         id,
			TMDBID:     tmdbID,
			MovieTitle: strings.TrimSpace(title.String),
			MovieYear:  int(year.Int64),
		})
	}
	return out, rows.Err()
}

func readSQLiteAlternativeTitles(ctx context.Context, db *sql.DB) (map[int64][]domain.MovieAltTitle, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Title, CleanTitle, SourceType, MovieMetadataId FROM AlternativeTitles ORDER BY Id`)
	if err != nil {
		return nil, fmt.Errorf("query AlternativeTitles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]domain.MovieAltTitle)
	for rows.Next() {
		var id, metaID int64
		var srcType int
		var title, clean string
		if err := rows.Scan(&id, &title, &clean, &srcType, &metaID); err != nil {
			return nil, fmt.Errorf("scan AlternativeTitles: %w", err)
		}
		out[metaID] = append(out[metaID], domain.MovieAltTitle{
			ID:         id,
			SourceType: mapRadarrAltTitleSourceInt(srcType),
			Title:      title,
			CleanTitle: clean,
		})
	}
	return out, rows.Err()
}

func readSQLiteMovies(
	ctx context.Context,
	db *sql.DB,
	rootFolders []domain.RootFolder,
	altByMeta map[int64][]domain.MovieAltTitle,
) ([]domain.Movie, []string, error) {
	query := `
		SELECT
			m.Id, m.Path, m.Monitored, m.QualityProfileId, m.Added, m.Tags,
			m.MovieFileId, m.MinimumAvailability, m.MovieMetadataId, m.LastSearchTime,
			mm.TmdbId, mm.ImdbId, mm.Images, mm.Genres, mm.Title, mm.SortTitle,
			mm.CleanTitle, mm.OriginalTitle, mm.OriginalLanguage, mm.Status,
			mm.LastInfoSync, mm.Runtime, mm.InCinemas, mm.PhysicalRelease, mm.DigitalRelease,
			mm.Year, mm.SecondaryYear, mm.Ratings, mm.Certification, mm.YouTubeTrailerId,
			mm.Studio, mm.Overview, mm.Website, mm.Popularity, mm.CollectionTmdbId, mm.CollectionTitle
		FROM Movies m
		JOIN MovieMetadata mm ON mm.Id = m.MovieMetadataId
		ORDER BY m.Id`

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, fmt.Errorf("query Movies: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// Sort root folder paths longest-first for accurate prefix matching.
	rfPaths := make([]string, 0, len(rootFolders))
	for _, rf := range rootFolders {
		if rf.Path != "" {
			rfPaths = append(rfPaths, rf.Path)
		}
	}
	sort.Slice(rfPaths, func(i, j int) bool {
		return len(rfPaths[i]) > len(rfPaths[j])
	})

	var out []domain.Movie
	var warnings []string

	for rows.Next() {
		var (
			id, qpID, mfID, metaID, tmdbID int64
			monitored, minAvail, origLang  int
			status, runtime, year          int
			path, imagesRaw, title         string
			added, tagsRaw, lastSearch     sql.NullString
			imdbID, genresRaw, sortTitle   sql.NullString
			cleanTitle, origTitle          sql.NullString
			lastInfoSync, inCinemas        sql.NullString
			physRel, digRel                sql.NullString
			secYear, colTMDBID             sql.NullInt64
			ratingsRaw, cert, ytTrailer    sql.NullString
			studio, overview, website      sql.NullString
			popularity                     sql.NullFloat64
			colTitle                       sql.NullString
		)

		if err := rows.Scan(
			&id, &path, &monitored, &qpID, &added, &tagsRaw,
			&mfID, &minAvail, &metaID, &lastSearch,
			&tmdbID, &imdbID, &imagesRaw, &genresRaw, &title, &sortTitle,
			&cleanTitle, &origTitle, &origLang, &status,
			&lastInfoSync, &runtime, &inCinemas, &physRel, &digRel,
			&year, &secYear, &ratingsRaw, &cert, &ytTrailer,
			&studio, &overview, &website, &popularity, &colTMDBID, &colTitle,
		); err != nil {
			return nil, nil, fmt.Errorf("scan Movies: %w", err)
		}

		if tmdbID <= 0 {
			warnings = append(warnings, fmt.Sprintf("movie %q (id=%d): missing tmdbId, skipping", title, id))
			continue
		}

		moviePath := cleanPath(path)
		rfPath := deriveRootFolderPath(moviePath, rfPaths)

		var genres []string
		if strings.TrimSpace(genresRaw.String) != "" && genresRaw.String != "null" {
			_ = json.Unmarshal([]byte(genresRaw.String), &genres)
		}

		var images []domain.Image
		if strings.TrimSpace(imagesRaw) != "" && imagesRaw != "null" {
			_ = json.Unmarshal([]byte(imagesRaw), &images)
		}

		var ratings domain.Ratings
		if strings.TrimSpace(ratingsRaw.String) != "" && ratingsRaw.String != "null" {
			_ = json.Unmarshal([]byte(ratingsRaw.String), &ratings)
		}

		var tags []int64
		if strings.TrimSpace(tagsRaw.String) != "" && tagsRaw.String != "null" {
			_ = json.Unmarshal([]byte(tagsRaw.String), &tags)
		}

		var mfPtr *int64
		if mfID > 0 {
			v := mfID
			mfPtr = &v
		}
		var secYearPtr *int
		if secYear.Valid && secYear.Int64 > 0 {
			v := int(secYear.Int64)
			secYearPtr = &v
		}
		var colPtr *domain.Collection
		if colTMDBID.Valid && colTMDBID.Int64 > 0 {
			colPtr = &domain.Collection{
				TMDBID: int(colTMDBID.Int64),
				Title:  colTitle.String,
			}
		}

		lang, ok := domain.LanguageByID(origLang)
		if !ok {
			lang = domain.LanguageEnglish
		}

		addedAt, okAdded := parseRadarrTime(added.String)
		if !okAdded {
			addedAt = time.Now().UTC()
		}

		var alts []domain.MovieAltTitle
		if altByMeta != nil {
			for _, at := range altByMeta[metaID] {
				alts = append(alts, domain.MovieAltTitle{
					SourceType: at.SourceType,
					Title:      at.Title,
					CleanTitle: at.CleanTitle,
				})
			}
		}

		out = append(out, domain.Movie{
			ID:                  id,
			TMDBID:              int(tmdbID),
			IMDbID:              strings.TrimSpace(imdbID.String),
			Title:               title,
			OriginalTitle:       origTitle.String,
			SortTitle:           sortTitle.String,
			CleanTitle:          cleanTitle.String,
			Year:                year,
			SecondaryYear:       secYearPtr,
			Overview:            overview.String,
			Runtime:             runtime,
			Status:              mapRadarrMovieStatusInt(status),
			MinimumAvailability: mapRadarrMovieStatusInt(minAvail),
			Monitored:           monitored != 0,
			Path:                moviePath,
			RootFolderPath:      rfPath,
			QualityProfileID:    qpID,
			MovieFileID:         mfPtr,
			Collection:          colPtr,
			OriginalLanguage:    lang,
			Genres:              genres,
			Certification:       cert.String,
			Studio:              studio.String,
			Website:             website.String,
			YouTubeTrailerID:    ytTrailer.String,
			Popularity:          popularity.Float64,
			Ratings:             ratings,
			Images:              images,
			AlternateTitles:     alts,
			Tags:                tags,
			InCinemas:           timePtrFromSQL(inCinemas),
			PhysicalRelease:     timePtrFromSQL(physRel),
			DigitalRelease:      timePtrFromSQL(digRel),
			AddedAt:             addedAt,
			LastInfoSync:        timePtrFromSQL(lastInfoSync),
			LastSearchTime:      timePtrFromSQL(lastSearch),
		})
	}
	return out, warnings, rows.Err()
}

func deriveRootFolderPath(moviePath string, sortedRootFolders []string) string {
	for _, rf := range sortedRootFolders {
		if moviePath == rf || strings.HasPrefix(moviePath, rf+string(filepath.Separator)) || (rf == "/" && strings.HasPrefix(moviePath, "/")) {
			return rf
		}
	}
	if moviePath == "" {
		return ""
	}
	return filepath.Dir(moviePath)
}

func timePtrFromSQL(s sql.NullString) *time.Time {
	if !s.Valid {
		return nil
	}
	t, ok := parseRadarrTime(s.String)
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

func decodeSQLiteLanguages(raw string) []domain.Language {
	var ids []int
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &ids)
	}
	return languagesFromIDList(ids)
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
	mi := &domain.MediaInfo{
		SchemaRevision:               smi.SchemaRevision,
		ContainerFormat:              smi.ContainerFormat,
		VideoFormat:                  smi.VideoFormat,
		VideoCodecID:                 smi.VideoCodecID,
		VideoProfile:                 smi.VideoProfile,
		VideoBitrate:                 smi.VideoBitrate,
		VideoBitDepth:                smi.VideoBitDepth,
		VideoMultiViewCount:          smi.VideoMultiViewCount,
		VideoColourPrimaries:         smi.VideoColourPrimaries,
		VideoTransferCharacteristics: smi.VideoTransferCharacteristics,
		VideoHDRFormat:               mapRadarrHDRFormat(smi.VideoHDRFormat),
		Height:                       smi.Height,
		Width:                        smi.Width,
		RuntimeSeconds:               parseClockDurationSeconds(smi.RunTime),
		VideoFPS:                     smi.VideoFPS,
		ScanType:                     smi.ScanType,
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
	seenSubLang := make(map[string]struct{})
	for _, s := range smi.SubtitleStreams {
		if s.Language != "" {
			if _, ok := seenSubLang[s.Language]; !ok {
				seenSubLang[s.Language] = struct{}{}
				mi.Subtitles = append(mi.Subtitles, s.Language)
			}
		}
	}
	return mi
}

func readSQLiteMovieFiles(ctx context.Context, db *sql.DB) ([]domain.MovieFile, error) {
	query := `
		SELECT Id, MovieId, Quality, Size, DateAdded, SceneName, MediaInfo,
			ReleaseGroup, RelativePath, Edition, Languages, IndexerFlags, OriginalFilePath
		FROM MovieFiles ORDER BY Id`

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("query MovieFiles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.MovieFile
	for rows.Next() {
		var (
			id, movieID, size       int64
			qualityRaw, dateAdded   string
			langsRaw                string
			indexerFlags            int
			sceneName, mediaInfoRaw sql.NullString
			releaseGroup, relPath   sql.NullString
			edition, origFilePath   sql.NullString
		)
		if err := rows.Scan(
			&id, &movieID, &qualityRaw, &size, &dateAdded,
			&sceneName, &mediaInfoRaw, &releaseGroup, &relPath,
			&edition, &langsRaw, &indexerFlags, &origFilePath,
		); err != nil {
			return nil, fmt.Errorf("scan MovieFiles: %w", err)
		}

		addedAt, ok := parseRadarrTime(dateAdded)
		if !ok {
			addedAt = time.Now().UTC()
		}

		out = append(out, domain.MovieFile{
			ID:               id,
			MovieID:          movieID,
			RelativePath:     relPath.String,
			Size:             size,
			DateAdded:        addedAt,
			OriginalFilePath: origFilePath.String,
			SceneName:        sceneName.String,
			ReleaseGroup:     releaseGroup.String,
			Edition:          edition.String,
			Quality:          decodeSQLiteQualityModel(qualityRaw),
			Languages:        decodeSQLiteLanguages(langsRaw),
			IndexerFlags:     domain.IndexerFlag(indexerFlags),
			MediaInfo:        decodeSQLiteMediaInfo(mediaInfoRaw.String),
		})
	}
	return out, rows.Err()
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

func readSQLiteIndexers(ctx context.Context, db *sql.DB) ([]domain.IndexerConfig, []SkippedProvider, []string, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Name, Implementation, Settings, ConfigContract, EnableRss, EnableAutomaticSearch, EnableInteractiveSearch, Priority, Tags FROM Indexers ORDER BY Id`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("query Indexers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.IndexerConfig
	var skipped []SkippedProvider
	var warnings []string

	for rows.Next() {
		var (
			id                             int64
			name, impl                     string
			settingsRaw, contract, tagsRaw sql.NullString
			enableRSS, enableAuto          sql.NullInt64
			enableInteractive, priority    int
		)
		if err := rows.Scan(&id, &name, &impl, &settingsRaw, &contract, &enableRSS, &enableAuto, &enableInteractive, &priority, &tagsRaw); err != nil {
			return nil, nil, nil, fmt.Errorf("scan Indexers: %w", err)
		}
		settingsMap, merr := decodeJSONMap(settingsRaw.String)
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("indexer %q: invalid settings JSON: %v", name, merr))
			continue
		}
		cfg, sp, _ := convertIndexer(
			id, name, impl, contract.String,
			!enableRSS.Valid || enableRSS.Int64 != 0,
			!enableAuto.Valid || enableAuto.Int64 != 0,
			enableInteractive != 0,
			priority,
			decodeTagIDs(tagsRaw.String),
			newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, skipped, warnings, rows.Err()
}

func readSQLiteDownloadClients(ctx context.Context, db *sql.DB) ([]domain.DownloadClientConfig, []SkippedProvider, []string, error) {
	rows, err := db.QueryContext(ctx, `SELECT Id, Enable, Name, Implementation, Settings, ConfigContract, Priority, RemoveCompletedDownloads, RemoveFailedDownloads, Tags FROM DownloadClients ORDER BY Id`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("query DownloadClients: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.DownloadClientConfig
	var skipped []SkippedProvider
	var warnings []string

	for rows.Next() {
		var (
			id                                         int64
			enable, priority, removeComp, removeFailed int
			name, impl, settingsRaw, contract          string
			tagsRaw                                    sql.NullString
		)
		if err := rows.Scan(&id, &enable, &name, &impl, &settingsRaw, &contract, &priority, &removeComp, &removeFailed, &tagsRaw); err != nil {
			return nil, nil, nil, fmt.Errorf("scan DownloadClients: %w", err)
		}
		settingsMap, merr := decodeJSONMap(settingsRaw)
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("download client %q: invalid settings JSON: %v", name, merr))
			continue
		}
		cfg, sp, _ := convertDownloadClient(
			id, name, impl, contract,
			enable != 0, priority, removeComp != 0, removeFailed != 0,
			decodeTagIDs(tagsRaw.String),
			newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, skipped, warnings, rows.Err()
}

func readSQLiteNotifications(ctx context.Context, db *sql.DB) ([]domain.NotificationConfig, []SkippedProvider, []string, error) {
	query := `
		SELECT Id, Name, Implementation, ConfigContract, Settings, Tags,
			OnGrab, OnDownload, OnUpgrade, OnRename, OnMovieAdded,
			OnMovieDelete, OnMovieFileDelete, OnMovieFileDeleteForUpgrade,
			OnHealthIssue, OnHealthRestored, OnApplicationUpdate,
			OnManualInteractionRequired, IncludeHealthWarnings
		FROM Notifications ORDER BY Id`

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("query Notifications: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.NotificationConfig
	var skipped []SkippedProvider
	var warnings []string

	for rows.Next() {
		var (
			id                                           int64
			name, impl, settingsRaw                      string
			contract, tagsRaw                            sql.NullString
			onGrab, onDownload, onRename, onHealthIssue  int
			incHealthWarn, onMovieDelete, onMovieFileDel int
			onMovieFileDelUpg, onAppUpdate, onMovieAdded int
			onHealthRestored, onManualInteraction        int
			onUpgrade                                    sql.NullInt64
		)
		if err := rows.Scan(
			&id, &name, &impl, &contract, &settingsRaw, &tagsRaw,
			&onGrab, &onDownload, &onUpgrade, &onRename, &onMovieAdded,
			&onMovieDelete, &onMovieFileDel, &onMovieFileDelUpg,
			&onHealthIssue, &onHealthRestored, &onAppUpdate,
			&onManualInteraction, &incHealthWarn,
		); err != nil {
			return nil, nil, nil, fmt.Errorf("scan Notifications: %w", err)
		}
		settingsMap, merr := decodeJSONMap(settingsRaw)
		if merr != nil {
			warnings = append(warnings, fmt.Sprintf("notification %q: invalid settings JSON: %v", name, merr))
			continue
		}
		triggers := domain.NotificationTriggers{
			OnGrab:                      onGrab != 0,
			OnDownload:                  onDownload != 0,
			OnUpgrade:                   onUpgrade.Valid && onUpgrade.Int64 != 0,
			OnRename:                    onRename != 0,
			OnMovieAdded:                onMovieAdded != 0,
			OnMovieDelete:               onMovieDelete != 0,
			OnMovieFileDelete:           onMovieFileDel != 0,
			OnMovieFileDeleteForUpgrade: onMovieFileDelUpg != 0,
			OnHealthIssue:               onHealthIssue != 0,
			OnHealthRestored:            onHealthRestored != 0,
			OnApplicationUpdate:         onAppUpdate != 0,
			OnManualInteractionRequired: onManualInteraction != 0,
			IncludeHealthWarnings:       incHealthWarn != 0,
		}
		cfg, sp, _ := convertNotification(
			id, name, impl, contract.String,
			triggers, decodeTagIDs(tagsRaw.String),
			newPropMapFromMap(settingsMap),
		)
		if sp != nil {
			skipped = append(skipped, *sp)
			continue
		}
		out = append(out, cfg)
	}
	return out, skipped, warnings, rows.Err()
}

func readSQLiteBlocklist(ctx context.Context, db *sql.DB) ([]domain.BlocklistItem, error) {
	query := `
		SELECT Id, MovieId, SourceTitle, Quality, Date, PublishedDate,
			Protocol, Indexer, Message, TorrentInfoHash, Languages, IndexerFlags
		FROM Blocklist ORDER BY Id`

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("query Blocklist: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.BlocklistItem
	for rows.Next() {
		var (
			id                               int64
			movieID, protocol                sql.NullInt64
			sourceTitle, qualityRaw, dateRaw string
			langsRaw                         string
			indexerFlags                     int
			pubDate, indexer, msg, infohash  sql.NullString
		)
		if err := rows.Scan(
			&id, &movieID, &sourceTitle, &qualityRaw, &dateRaw, &pubDate,
			&protocol, &indexer, &msg, &infohash, &langsRaw, &indexerFlags,
		); err != nil {
			return nil, fmt.Errorf("scan Blocklist: %w", err)
		}
		if !movieID.Valid || movieID.Int64 <= 0 {
			continue
		}
		dt, ok := parseRadarrTime(dateRaw)
		if !ok {
			dt = time.Now().UTC()
		}
		out = append(out, domain.BlocklistItem{
			ID:              id,
			MovieID:         movieID.Int64,
			SourceTitle:     sourceTitle,
			Quality:         decodeSQLiteQualityModel(qualityRaw),
			Languages:       decodeSQLiteLanguages(langsRaw),
			Protocol:        mapRadarrProtocolInt(int(protocol.Int64)),
			Indexer:         indexer.String,
			IndexerFlags:    domain.IndexerFlag(indexerFlags),
			TorrentInfoHash: infohash.String,
			Message:         msg.String,
			PublishedDate:   timePtrFromSQL(pubDate),
			Date:            dt,
		})
	}
	return out, rows.Err()
}

func readSQLiteHistory(ctx context.Context, db *sql.DB) ([]domain.HistoryEvent, []string, error) {
	query := `SELECT Id, MovieId, SourceTitle, Date, Quality, Data, EventType, DownloadId, Languages FROM History ORDER BY Id`
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, fmt.Errorf("query History: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.HistoryEvent
	var warnings []string
	skippedTypes := 0

	for rows.Next() {
		var (
			id, movieID                      int64
			sourceTitle, dateRaw, qualityRaw string
			dataRaw, langsRaw                string
			eventType                        sql.NullInt64
			downloadID                       sql.NullString
		)
		if err := rows.Scan(&id, &movieID, &sourceTitle, &dateRaw, &qualityRaw, &dataRaw, &eventType, &downloadID, &langsRaw); err != nil {
			return nil, nil, fmt.Errorf("scan History: %w", err)
		}
		mappedType, ok := mapRadarrHistoryEventTypeInt(int(eventType.Int64))
		if !ok {
			skippedTypes++
			continue
		}
		var dataMap map[string]string
		if strings.TrimSpace(dataRaw) != "" && dataRaw != "null" {
			var rawMap map[string]any
			if err := json.Unmarshal([]byte(dataRaw), &rawMap); err == nil {
				dataMap = make(map[string]string, len(rawMap))
				for k, v := range rawMap {
					dataMap[k] = fmt.Sprint(v)
				}
			}
		}
		dt, okDate := parseRadarrTime(dateRaw)
		if !okDate {
			dt = time.Now().UTC()
		}
		mid := movieID
		out = append(out, domain.HistoryEvent{
			ID:          id,
			MovieID:     &mid,
			SourceTitle: sourceTitle,
			Quality:     decodeSQLiteQualityModel(qualityRaw),
			Languages:   decodeSQLiteLanguages(langsRaw),
			EventType:   mappedType,
			DownloadID:  downloadID.String,
			Data:        dataMap,
			Date:        dt,
		})
	}
	if skippedTypes > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d history events with unsupported Radarr eventType", skippedTypes))
	}
	return out, warnings, rows.Err()
}
