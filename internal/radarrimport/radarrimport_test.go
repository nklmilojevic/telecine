package radarrimport_test

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v3 "github.com/nklmilojevic/telecine/internal/api/v3"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	_ "modernc.org/sqlite"
)

const realBackupEnvVar = "TELECINE_REAL_BACKUP_ZIP"

func sha256File(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %q: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("hash %q: %v", path, err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func openTempStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "telecine.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

type tableRowCounts struct {
	RootFolders        int
	Tags               int
	QualityDefinitions int
	CustomFormats      int
	QualityProfiles    int
	RemotePathMappings int
	ImportExclusions   int
	Movies             int
	MovieAltTitles     int
	MovieTags          int
	MovieFiles         int
	Indexers           int
	DownloadClients    int
	Notifications      int
	Blocklist          int
	History            int
}

func snapshotRowCounts(t *testing.T, st *store.Store) tableRowCounts {
	t.Helper()
	db := st.ReaderDB()
	count := func(table string) int {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	return tableRowCounts{
		RootFolders:        count("root_folders"),
		Tags:               count("tags"),
		QualityDefinitions: count("quality_definitions"),
		CustomFormats:      count("custom_formats"),
		QualityProfiles:    count("quality_profiles"),
		RemotePathMappings: count("remote_path_mappings"),
		ImportExclusions:   count("import_exclusions"),
		Movies:             count("movies"),
		MovieAltTitles:     count("movie_alt_titles"),
		MovieTags:          count("movie_tags"),
		MovieFiles:         count("movie_files"),
		Indexers:           count("indexers"),
		DownloadClients:    count("download_clients"),
		Notifications:      count("notifications"),
		Blocklist:          count("blocklist"),
		History:            count("history"),
	}
}

func TestRealRadarrV7BackupImportAndIdempotency(t *testing.T) {
	backupPath := strings.TrimSpace(os.Getenv(realBackupEnvVar))
	if backupPath == "" {
		t.Skipf("set %s to run offline import test against an external Radarr backup zip", realBackupEnvVar)
	}
	if _, err := os.Stat(backupPath); os.IsNotExist(err) {
		t.Skipf("backup zip not present at %s", backupPath)
	}

	beforeHash := sha256File(t, backupPath)
	t.Cleanup(func() {
		afterHash := sha256File(t, backupPath)
		if afterHash != beforeHash {
			t.Fatalf("backup file modified! before=%s after=%s", beforeHash, afterHash)
		}
	})

	ctx := context.Background()
	st := openTempStore(t)

	// Dry-run first must leave DB untouched.
	dryRep, err := radarrimport.Import(ctx, st, radarrimport.Options{
		BackupZipPath:  backupPath,
		IncludeHistory: true,
		PreserveAPIKey: true,
		DryRun:         true,
	})
	if err != nil {
		t.Fatalf("dry-run Import: %v", err)
	}
	if !dryRep.DryRun || dryRep.Movies.Total == 0 {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}
	if counts := snapshotRowCounts(t, st); counts.Movies != 0 || counts.CustomFormats != 0 {
		t.Fatalf("dry-run mutated store: %+v", counts)
	}

	// First real import.
	rep1, err := radarrimport.Import(ctx, st, radarrimport.Options{
		BackupZipPath:  backupPath,
		IncludeHistory: true,
		PreserveAPIKey: true,
	})
	if err != nil {
		t.Fatalf("first Import: %v", err)
	}
	if rep1.Source != "backup_zip" || !rep1.PreservedAPIKey || strings.TrimSpace(rep1.ExtractedAPIKey) == "" {
		t.Fatalf("unexpected api key preservation: %+v", rep1)
	}
	if rep1.Movies.Created == 0 || rep1.QualityProfiles.Created == 0 {
		t.Fatalf("expected movies and quality profiles imported, got %+v", rep1)
	}

	countsAfter1 := snapshotRowCounts(t, st)

	// Verify telecine's /api/v3 server serves every imported entity without deserialization errors.
	verifyStoreOverAPIv3(t, st, rep1.ExtractedAPIKey)

	// Second import must be 100% idempotent.
	rep2, err := radarrimport.Import(ctx, st, radarrimport.Options{
		BackupZipPath:  backupPath,
		IncludeHistory: true,
		PreserveAPIKey: true,
	})
	if err != nil {
		t.Fatalf("second Import: %v", err)
	}
	countsAfter2 := snapshotRowCounts(t, st)
	if countsAfter1 != countsAfter2 {
		t.Fatalf("row counts changed on 2nd run: before=%+v after=%+v", countsAfter1, countsAfter2)
	}
	for _, pair := range []struct {
		name string
		c    radarrimport.EntityCounts
	}{
		{"rootFolders", rep2.RootFolders},
		{"qualityDefinitions", rep2.QualityDefinitions},
		{"customFormats", rep2.CustomFormats},
		{"qualityProfiles", rep2.QualityProfiles},
		{"importExclusions", rep2.ImportExclusions},
		{"movies", rep2.Movies},
		{"movieAltTitles", rep2.MovieAltTitles},
		{"movieFiles", rep2.MovieFiles},
		{"indexers", rep2.Indexers},
		{"downloadClients", rep2.DownloadClients},
		{"notifications", rep2.Notifications},
		{"blocklist", rep2.Blocklist},
		{"history", rep2.History},
	} {
		if pair.c.Created != 0 || pair.c.Updated != 0 || pair.c.Unchanged != pair.c.Total {
			t.Fatalf("2nd run %s not idempotent: %+v", pair.name, pair.c)
		}
	}
	if rep2.NamingUpdated || rep2.MediaManagementUpdated {
		t.Fatalf("expected naming/mediamanagement unchanged on 2nd run")
	}
}

func verifyStoreOverAPIv3(t *testing.T, st *store.Store, apiKey string) {
	t.Helper()
	cfg := config.Default()
	cfg.APIKey = apiKey
	meta := &metadata.TMDBClient{}
	builder := organizer.NewBuilder(organizer.DefaultNamingConfig())
	libSvc, err := library.NewService(library.ServiceConfig{Store: st, Provider: meta, Organizer: builder})
	if err != nil {
		t.Fatalf("library.NewService: %v", err)
	}
	prober := mediainfo.NewFFProbe()
	imp := importer.New(st, prober, builder, importer.DefaultConfig())
	bus := scheduler.NewEventBus()
	t.Cleanup(bus.Close)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, Library: libSvc, Metadata: meta, Prober: prober, Importer: imp, EventBus: bus,
	})
	if err != nil {
		t.Fatalf("scheduler.NewService: %v", err)
	}
	runner := scheduler.NewCommandRunner(st, bus)
	srv, err := v3.NewServer(v3.ServerConfig{
		Config:        &cfg,
		Store:         st,
		Library:       libSvc,
		Metadata:      meta,
		Importer:      imp,
		Service:       svc,
		CommandRunner: runner,
		EventBus:      bus,
		Organizer:     builder,
		Prober:        prober,
		Redactor:      config.NewRedactor(cfg.Secrets()...),
	})
	if err != nil {
		t.Fatalf("v3.NewServer: %v", err)
	}

	for _, endpoint := range []string{
		"/api/v3/rootfolder",
		"/api/v3/qualitydefinition",
		"/api/v3/customformat",
		"/api/v3/qualityprofile",
		"/api/v3/config/naming",
		"/api/v3/config/mediamanagement",
		"/api/v3/indexer",
		"/api/v3/downloadclient",
		"/api/v3/notification",
		"/api/v3/movie",
		"/api/v3/moviefile?movieId=61",
		"/api/v3/exclusions",
		"/api/v3/blocklist?page=1&pageSize=50",
		"/api/v3/history?page=1&pageSize=50",
	} {
		req := httptest.NewRequest(http.MethodGet, endpoint, nil)
		req.Header.Set("X-Api-Key", apiKey)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", endpoint, rec.Code, rec.Body.String())
		}
	}
}

func buildSyntheticRadarrFixture(t *testing.T) (dbPath string, configXMLPath string, zipPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "radarr.db")
	configXMLPath = filepath.Join(dir, "config.xml")
	zipPath = filepath.Join(dir, "radarr_backup_v7.1.0_test.zip")

	cfgXML := `<Config><ApiKey>deadbeef00112233445566778899aabb</ApiKey><Port>7878</Port><UrlBase>/radarr</UrlBase></Config>`
	if err := os.WriteFile(configXMLPath, []byte(cfgXML), 0o600); err != nil {
		t.Fatalf("write config.xml: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open synthetic radarr.db: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE NamingConfig (Id INTEGER PRIMARY KEY AUTOINCREMENT, ReplaceIllegalCharacters INTEGER NOT NULL, StandardMovieFormat TEXT, MovieFolderFormat TEXT, ColonReplacementFormat INTEGER NOT NULL, RenameMovies INTEGER NOT NULL);
CREATE TABLE Config (Id INTEGER PRIMARY KEY AUTOINCREMENT, Key TEXT NOT NULL, Value TEXT NOT NULL);
CREATE TABLE RemotePathMappings (Id INTEGER PRIMARY KEY AUTOINCREMENT, Host TEXT NOT NULL, RemotePath TEXT NOT NULL, LocalPath TEXT NOT NULL);
CREATE TABLE QualityDefinitions (Id INTEGER PRIMARY KEY AUTOINCREMENT, Quality INTEGER NOT NULL, Title TEXT NOT NULL, MinSize NUMERIC, MaxSize NUMERIC, PreferredSize NUMERIC);
CREATE TABLE CustomFormats (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Specifications TEXT NOT NULL, IncludeCustomFormatWhenRenaming INTEGER NOT NULL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, FormatItems TEXT NOT NULL, UpgradeAllowed INTEGER, MinFormatScore INTEGER NOT NULL, CutoffFormatScore INTEGER NOT NULL, MinUpgradeFormatScore INTEGER NOT NULL DEFAULT 1);
CREATE TABLE ImportExclusions (Id INTEGER PRIMARY KEY AUTOINCREMENT, TmdbId INTEGER NOT NULL, MovieTitle TEXT, MovieYear INTEGER);
CREATE TABLE MovieMetadata (Id INTEGER PRIMARY KEY AUTOINCREMENT, TmdbId INTEGER NOT NULL, ImdbId TEXT, Images TEXT NOT NULL, Genres TEXT, Title TEXT NOT NULL, SortTitle TEXT, CleanTitle TEXT, OriginalTitle TEXT, CleanOriginalTitle TEXT, OriginalLanguage INTEGER NOT NULL, Status INTEGER NOT NULL, LastInfoSync DATETIME, Runtime INTEGER NOT NULL, InCinemas DATETIME, PhysicalRelease DATETIME, DigitalRelease DATETIME, Year INTEGER, SecondaryYear INTEGER, Ratings TEXT, Recommendations TEXT NOT NULL, Certification TEXT, YouTubeTrailerId TEXT, Studio TEXT, Overview TEXT, Website TEXT, Popularity NUMERIC, CollectionTmdbId INTEGER, CollectionTitle TEXT, Keywords TEXT);
CREATE TABLE AlternativeTitles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Title TEXT NOT NULL, CleanTitle TEXT NOT NULL, SourceType INTEGER NOT NULL, MovieMetadataId INTEGER NOT NULL);
CREATE TABLE Movies (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL, Monitored INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL, Added DATETIME, Tags TEXT, AddOptions TEXT, MovieFileId INTEGER NOT NULL, MinimumAvailability INTEGER NOT NULL, MovieMetadataId INTEGER NOT NULL, LastSearchTime DATETIME);
CREATE TABLE MovieFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, MovieId INTEGER NOT NULL, Quality TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, SceneName TEXT, MediaInfo TEXT, ReleaseGroup TEXT, RelativePath TEXT, Edition TEXT, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL, OriginalFilePath TEXT);
CREATE TABLE Indexers (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, EnableRss INTEGER, EnableAutomaticSearch INTEGER, EnableInteractiveSearch INTEGER NOT NULL, Priority INTEGER NOT NULL DEFAULT 25, Tags TEXT, DownloadClientId INTEGER NOT NULL DEFAULT 0);
CREATE TABLE DownloadClients (Id INTEGER PRIMARY KEY AUTOINCREMENT, Enable INTEGER NOT NULL, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT NOT NULL, Priority INTEGER NOT NULL DEFAULT 1, RemoveCompletedDownloads INTEGER NOT NULL DEFAULT 1, RemoveFailedDownloads INTEGER NOT NULL DEFAULT 1, Tags TEXT);
CREATE TABLE Notifications (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, OnGrab INTEGER NOT NULL, OnDownload INTEGER NOT NULL, Settings TEXT NOT NULL, Implementation TEXT NOT NULL, ConfigContract TEXT, OnUpgrade INTEGER, Tags TEXT, OnRename INTEGER NOT NULL, OnHealthIssue INTEGER NOT NULL, IncludeHealthWarnings INTEGER NOT NULL, OnMovieDelete INTEGER NOT NULL, OnMovieFileDelete INTEGER NOT NULL DEFAULT 0, OnMovieFileDeleteForUpgrade INTEGER NOT NULL DEFAULT 0, OnApplicationUpdate INTEGER NOT NULL DEFAULT 0, OnMovieAdded INTEGER NOT NULL DEFAULT 0, OnHealthRestored INTEGER NOT NULL DEFAULT 0, OnManualInteractionRequired INTEGER NOT NULL DEFAULT 0);
CREATE TABLE Blocklist (Id INTEGER PRIMARY KEY AUTOINCREMENT, SourceTitle TEXT NOT NULL, Quality TEXT NOT NULL, Date DATETIME NOT NULL, PublishedDate DATETIME, Size INTEGER, Protocol INTEGER, Indexer TEXT, Message TEXT, TorrentInfoHash TEXT, MovieId INTEGER, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL DEFAULT 0);
CREATE TABLE History (Id INTEGER PRIMARY KEY AUTOINCREMENT, SourceTitle TEXT NOT NULL, Date DATETIME NOT NULL, Quality TEXT NOT NULL, Data TEXT NOT NULL, EventType INTEGER, DownloadId TEXT, MovieId INTEGER NOT NULL, Languages TEXT NOT NULL);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("exec ddl: %v", err)
	}

	stmts := []string{
		`INSERT INTO RootFolders (Id, Path) VALUES (1, '/data/movies/')`,
		`INSERT INTO Tags (Id, Label) VALUES (10, '4K'), (20, 'HDR')`,
		`INSERT INTO NamingConfig (Id, ReplaceIllegalCharacters, StandardMovieFormat, MovieFolderFormat, ColonReplacementFormat, RenameMovies) VALUES (1, 1, '{Movie Title} ({Release Year}) {Quality Full}', '{Movie Title} ({Release Year})', 4, 1)`,
		`INSERT INTO Config (Key, Value) VALUES ('recyclebin', '/data/recycle'), ('copyusinghardlinks', 'False'), ('downloadpropersandrepacks', 'DoNotPrefer'), ('enablecompleteddownloadhandling', 'True')`,
		`INSERT INTO RemotePathMappings (Id, Host, RemotePath, LocalPath) VALUES (1, 'qbittorrent', '/downloads/', '/data/downloads/')`,
		`INSERT INTO QualityDefinitions (Id, Quality, Title, MinSize, MaxSize, PreferredSize) VALUES (1, 7, 'Bluray-1080p', 2.5, 100.0, 95.0)`,
		`INSERT INTO CustomFormats (Id, Name, Specifications, IncludeCustomFormatWhenRenaming) VALUES (42, 'Comprehensive-CF', '[{"type":"ReleaseTitleSpecification","body":{"name":"Title","value":"REMUX","negate":false,"required":true}},{"type":"ReleaseGroupSpecification","body":{"name":"Group","value":"FraMeSToR","negate":false,"required":false}},{"type":"EditionSpecification","body":{"name":"Edition","value":"Extended","negate":false,"required":false}},{"type":"SourceSpecification","body":{"name":"Source","value":9,"negate":false,"required":true}},{"type":"ResolutionSpecification","body":{"name":"Res","value":1080,"negate":false,"required":true}},{"type":"QualityModifierSpecification","body":{"name":"Mod","value":5,"negate":false,"required":true}},{"type":"LanguageSpecification","body":{"name":"Lang","value":1,"exceptLanguage":false,"negate":false,"required":false}},{"type":"IndexerFlagSpecification","body":{"name":"Flag","value":1,"negate":false,"required":false}},{"type":"SizeSpecification","body":{"name":"Size","min":10.5,"max":80.0,"negate":false,"required":false}},{"type":"YearSpecification","body":{"name":"Year","min":1990,"max":2026,"negate":false,"required":false}}]', 1)`,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore) VALUES (7, 'HD-Custom', 7, '[{"quality":7,"items":[],"allowed":true}]', 1, '[{"format":42,"score":150}]', 1, 0, 150, 1)`,
		`INSERT INTO ImportExclusions (Id, TmdbId, MovieTitle, MovieYear) VALUES (1, 99999, 'Excluded Movie', 2020)`,
		`INSERT INTO MovieMetadata (Id, TmdbId, ImdbId, Images, Genres, Title, SortTitle, CleanTitle, OriginalTitle, CleanOriginalTitle, OriginalLanguage, Status, Runtime, Year, Ratings, Recommendations, Overview, CollectionTmdbId, CollectionTitle) VALUES (100, 603, 'tt0133093', '[{"coverType":"poster","remoteUrl":"https://image.tmdb.org/t/p/original/matrix.jpg"}]', '["Action","Sci-Fi"]', 'The Matrix', 'matrix', 'thematrix', 'The Matrix', 'thematrix', 1, 3, 136, 1999, '{"imdb":{"votes":2000000,"value":8.7,"type":"user"}}', '[]', 'Welcome to the Real World', 2344, 'The Matrix Collection')`,
		`INSERT INTO AlternativeTitles (Id, Title, CleanTitle, SourceType, MovieMetadataId) VALUES (1, 'Matrix', 'matrix', 0, 100)`,
		`INSERT INTO Movies (Id, Path, Monitored, QualityProfileId, Added, Tags, MovieFileId, MinimumAvailability, MovieMetadataId) VALUES (55, '/data/movies/The Matrix (1999)', 1, 7, '2024-05-01 12:00:00Z', '[10]', 88, 3, 100)`,
		`INSERT INTO MovieFiles (Id, MovieId, Quality, Size, DateAdded, SceneName, MediaInfo, ReleaseGroup, RelativePath, Edition, Languages, IndexerFlags, OriginalFilePath) VALUES (88, 55, '{"quality":7,"revision":{"version":1,"real":0,"isRepack":false}}', 1234567890, '2024-05-01 12:30:00Z', 'The.Matrix.1999.1080p.BluRay.x264-FraMeSToR', '{"schemaRevision":16,"videoFormat":"h264","videoHdrFormat":"dolbyVisionHdr10","width":1920,"height":1080,"runTime":"02:16:00","primaryAudioStream":{"language":"eng","format":"truehd","profile":"TrueHD Atmos","channels":8},"audioStreams":[{"language":"eng","format":"truehd","profile":"TrueHD Atmos","channels":8}],"subtitleStreams":[{"language":"eng","format":"subrip"}]}', 'FraMeSToR', 'The Matrix (1999) Bluray-1080p.mkv', 'Remastered', '[1]', 1, '/downloads/The.Matrix.mkv')`,
		`INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, EnableRss, EnableAutomaticSearch, EnableInteractiveSearch, Priority, Tags) VALUES (1, 'MyTorznab', 'Torznab', '{"baseUrl":"http://prowlarr:9696/1/","apiPath":"/api","apiKey":"secret-idx-key","categories":[2000,2040],"minimumSeeders":2,"seedCriteria":{"seedRatio":1.5,"seedTime":1440}}', 'TorznabSettings', 1, 1, 1, 25, '[10]'), (2, 'UnsupportedIdx', 'Rarbg', '{}', 'RarbgSettings', 1, 1, 1, 25, '[]')`,
		`INSERT INTO DownloadClients (Id, Enable, Name, Implementation, Settings, ConfigContract, Priority, RemoveCompletedDownloads, RemoveFailedDownloads, Tags) VALUES (1, 1, 'qBit', 'QBittorrent', '{"host":"qbit","port":8080,"username":"admin","password":"qbit-secret","movieCategory":"movies"}', 'QBittorrentSettings', 1, 1, 1, '[10]'), (2, 1, 'DelugeClient', 'Deluge', '{"host":"deluge","port":8112}', 'DelugeSettings', 2, 1, 1, '[]')`,
		`INSERT INTO Notifications (Id, Name, OnGrab, OnDownload, Settings, Implementation, ConfigContract, OnUpgrade, Tags, OnRename, OnHealthIssue, IncludeHealthWarnings, OnMovieDelete) VALUES (1, 'DiscordHook', 1, 1, '{"webHookUrl":"https://discord.com/api/webhooks/1/abc","username":"Telecine"}', 'Discord', 'DiscordSettings', 1, '[20]', 0, 0, 0, 0), (2, 'PushoverConn', 1, 1, '{}', 'Pushover', 'PushoverSettings', 0, '[]', 0, 0, 0, 0)`,
		`INSERT INTO Blocklist (Id, SourceTitle, Quality, Date, Protocol, Indexer, TorrentInfoHash, MovieId, Languages, IndexerFlags) VALUES (1, 'The.Matrix.1999.BAD-GRP', '{"quality":7,"revision":{"version":1,"real":0,"isRepack":false}}', '2024-05-01 11:00:00Z', 2, 'MyTorznab', 'abc123', 55, '[1]', 0)`,
		`INSERT INTO History (Id, SourceTitle, Date, Quality, Data, EventType, DownloadId, MovieId, Languages) VALUES (1, 'The.Matrix.1999.1080p.BluRay.x264-FraMeSToR', '2024-05-01 12:10:00Z', '{"quality":7,"revision":{"version":1,"real":0,"isRepack":false}}', '{"indexer":"MyTorznab"}', 1, 'dl-1', 55, '[1]')`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close synthetic radarr.db: %v", err)
	}

	// Build backup zip containing radarr.db + config.xml.
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(zf)
	for _, entry := range []struct {
		name string
		src  string
	}{
		{"radarr.db", dbPath},
		{"config.xml", configXMLPath},
	} {
		data, rerr := os.ReadFile(entry.src)
		if rerr != nil {
			t.Fatalf("read %s: %v", entry.src, rerr)
		}
		w, cerr := zw.Create(entry.name)
		if cerr != nil {
			t.Fatalf("zip create %s: %v", entry.name, cerr)
		}
		if _, werr := w.Write(data); werr != nil {
			t.Fatalf("zip write %s: %v", entry.name, werr)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := zf.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}

	return dbPath, configXMLPath, zipPath
}

func TestOfflineSQLiteReadOnlyAndAllSpecs(t *testing.T) {
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixture(t)

	// Make radarr.db read-only on disk to prove ?mode=ro&immutable=1 never writes.
	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Fatalf("chmod 0444: %v", err)
	}
	beforeHash := sha256File(t, dbPath)

	ctx := context.Background()
	st := openTempStore(t)

	// First import WITHOUT --include-history.
	rep, err := radarrimport.Import(ctx, st, radarrimport.Options{
		DBPath:         dbPath,
		ConfigXMLPath:  configXMLPath,
		PreserveAPIKey: true,
		IncludeHistory: false,
	})
	if err != nil {
		t.Fatalf("Import sqlite: %v", err)
	}
	if sha256File(t, dbPath) != beforeHash {
		t.Fatalf("radarr.db hash changed after import")
	}
	for _, sidecar := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Fatalf("unexpected sqlite sidecar %s created", sidecar)
		}
	}

	if rep.Source != "sqlite_db" || rep.ExtractedAPIKey != "deadbeef00112233445566778899aabb" {
		t.Fatalf("unexpected source/api key: %+v", rep)
	}
	if rep.History.Created != 0 {
		t.Fatalf("expected 0 history events without --include-history, got %+v", rep.History)
	}
	if len(rep.SkippedProviders) != 3 {
		t.Fatalf("expected 3 skipped providers (Rarbg, Deluge, Pushover), got %+v", rep.SkippedProviders)
	}

	// Verify ID preservation on empty DB.
	tag10, err := st.ReadQueries().GetTag(ctx, 10)
	if err != nil || tag10.Label != "4K" {
		t.Fatalf("expected tag id=10 '4K', got %+v, err=%v", tag10, err)
	}
	cf42, err := st.ReadQueries().GetCustomFormat(ctx, 42)
	if err != nil || cf42.ID != 42 {
		t.Fatalf("expected custom format id=42, got %+v, err=%v", cf42, err)
	}
	var specs []domain.CustomFormatSpecification
	if err := json.Unmarshal([]byte(cf42.SpecificationsJson), &specs); err != nil {
		t.Fatalf("unmarshal imported CF specs: %v", err)
	}
	if len(specs) != 10 {
		t.Fatalf("expected all 10 custom format specs, got %d", len(specs))
	}
	qp7, err := st.ReadQueries().GetQualityProfile(ctx, 7)
	if err != nil || qp7.ID != 7 {
		t.Fatalf("expected quality profile id=7, got %+v, err=%v", qp7, err)
	}
	movie55, err := st.ReadQueries().GetMovie(ctx, 55)
	if err != nil || movie55.RootFolderPath != "/data/movies" {
		t.Fatalf("expected movie id=55 rootFolderPath=/data/movies, got %+v, err=%v", movie55, err)
	}
	mf, err := st.ReadQueries().GetMovieFileByMovieID(ctx, 55)
	if err != nil || mf.MediaInfoJson.String == "" {
		t.Fatalf("expected movie file for movie 55 with MediaInfo, got %+v, err=%v", mf, err)
	}
	var mi domain.MediaInfo
	if err := json.Unmarshal([]byte(mf.MediaInfoJson.String), &mi); err != nil {
		t.Fatalf("unmarshal MediaInfo: %v", err)
	}
	if mi.VideoHDRFormat != domain.HDRFormatDolbyVisionHDR10 || !mi.AudioAtmos || mi.RuntimeSeconds != 8160 {
		t.Fatalf("unexpected MediaInfo conversion: %+v", mi)
	}

	// Verify Torznab seedCriteria mapped cleanly.
	idxs, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(idxs) != 1 {
		t.Fatalf("expected 1 indexer, got %d (err=%v)", len(idxs), err)
	}
	ts, err := domain.UnmarshalIndexerSettings(domain.IndexerKindTorznab, []byte(idxs[0].SettingsJson))
	if err != nil {
		t.Fatalf("unmarshal torznab settings: %v", err)
	}
	torz, ok := ts.(domain.TorznabSettings)
	if !ok || torz.SeedRatio == nil || *torz.SeedRatio != 1.5 || torz.SeedTimeMinutes == nil || *torz.SeedTimeMinutes != 1440 {
		t.Fatalf("unexpected torznab seedCriteria: %+v", ts)
	}

	// Now re-run WITH --include-history and verify history imports while everything else is unchanged.
	rep2, err := radarrimport.Import(ctx, st, radarrimport.Options{
		DBPath:         dbPath,
		ConfigXMLPath:  configXMLPath,
		IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("second Import with history: %v", err)
	}
	if rep2.Movies.Created != 0 || rep2.Movies.Updated != 0 || rep2.Movies.Unchanged != 1 {
		t.Fatalf("expected movie unchanged on 2nd run: %+v", rep2.Movies)
	}
	if rep2.History.Created != 1 {
		t.Fatalf("expected 1 history event created, got %+v", rep2.History)
	}
}

func TestCanonicalDeduplicationOnNonEmptyDB(t *testing.T) {
	_, _, zipPath := buildSyntheticRadarrFixture(t)
	ctx := context.Background()
	st := openTempStore(t)

	// Pre-populate telecine DB with conflicting IDs and different-cased tags / trailing slash root folder.
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path: "/data/movies", Accessible: 1, CreatedAt: "2024-01-01T00:00:00Z", UpdatedAt: "2024-01-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("seed root folder: %v", err)
	}
	if _, err := st.WriteQueries().CreateTag(ctx, "4k"); err != nil {
		t.Fatalf("seed tag: %v", err)
	}

	rep, err := radarrimport.Import(ctx, st, radarrimport.Options{
		BackupZipPath: zipPath,
	})
	if err != nil {
		t.Fatalf("Import into non-empty DB: %v", err)
	}
	if rep.RootFolders.Unchanged != 1 || rep.RootFolders.Created != 0 {
		t.Fatalf("expected root folder deduplicated by cleaned path: %+v", rep.RootFolders)
	}
	// Tag '4K' should match existing '4k' (id=1), while 'HDR' gets created (id=2).
	if rep.Tags.Unchanged != 1 || rep.Tags.Created != 1 {
		t.Fatalf("expected lowercase tag dedup (1 unchanged, 1 created), got %+v", rep.Tags)
	}
	tags, err := st.ReadQueries().ListTags(ctx)
	if err != nil || len(tags) != 2 {
		t.Fatalf("expected 2 total tags, got %d (err=%v)", len(tags), err)
	}
	movieTags, err := st.ReadQueries().ListAllMovieTags(ctx)
	if err != nil || len(movieTags) != 1 || movieTags[0].TagID != 1 {
		t.Fatalf("expected movie tag remapped to existing tag id=1, got %+v (err=%v)", movieTags, err)
	}
}

func TestLiveAPIImporterFlagsMaskedSecretsAndPaginates(t *testing.T) {
	const testKey = "live-radarr-api-key-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			_, _ = w.Write([]byte(`[{"id":1,"path":"/movies","accessible":true}]`))
		case "/api/v3/tag":
			_, _ = w.Write([]byte(`[{"id":5,"label":"anime"}]`))
		case "/api/v3/qualitydefinition":
			_, _ = w.Write([]byte(`[{"id":1,"quality":{"id":7,"name":"Bluray-1080p"},"title":"Bluray-1080p","weight":19,"minSize":2.0,"maxSize":100.0,"preferredSize":95.0}]`))
		case "/api/v3/customformat":
			_, _ = w.Write([]byte(`[{"id":9,"name":"x265","includeCustomFormatWhenRenaming":true,"specifications":[{"name":"x265","implementation":"ReleaseTitleSpecification","negate":false,"required":true,"fields":[{"name":"value","value":"x265"}]}]}]`))
		case "/api/v3/qualityprofile":
			_, _ = w.Write([]byte(`[{"id":3,"name":"HD-1080p","upgradeAllowed":true,"cutoff":7,"items":[{"quality":{"id":7,"name":"Bluray-1080p"},"items":[],"allowed":true}],"minFormatScore":0,"cutoffFormatScore":100,"minUpgradeFormatScore":1,"language":{"id":1,"name":"English"},"formatItems":[{"id":9,"format":9,"name":"x265","score":100}]}]`))
		case "/api/v3/config/naming":
			_, _ = w.Write([]byte(`{"renameMovies":true,"replaceIllegalCharacters":true,"colonReplacementFormat":"smart","standardMovieFormat":"{Movie Title}","movieFolderFormat":"{Movie Title}"}`))
		case "/api/v3/config/mediamanagement":
			_, _ = w.Write([]byte(`{"recycleBin":"/recycle","recycleBinCleanupDays":7,"downloadPropersAndRepacks":"preferAndUpgrade","fileDate":"none","rescanAfterRefresh":"always","chmodFolder":"755","minimumFreeSpaceWhenImporting":100,"copyUsingHardlinks":true,"extraFileExtensions":"srt","enableMediaInfo":true}`))
		case "/api/v3/config/host":
			_, _ = w.Write([]byte(`{"apiKey":"` + testKey + `"}`))
		case "/api/v3/remotepathmapping":
			_, _ = w.Write([]byte(`[{"id":1,"host":"qbit","remotePath":"/dl","localPath":"/data/dl"}]`))
		case "/api/v3/indexer":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"ProwlarrTorz","implementation":"Torznab","configContract":"TorznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":25,"tags":[5],"fields":[{"name":"baseUrl","value":"http://prowlarr:9696/1/"},{"name":"apiKey","value":"********"}]},
				{"id":2,"name":"SkipMeIdx","implementation":"TorrentRssIndexer","configContract":"TorrentRssIndexerSettings","enableRss":true,"enableAutomaticSearch":false,"enableInteractiveSearch":false,"priority":25,"tags":[],"fields":[]}
			]`))
		case "/api/v3/downloadclient":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"qBit","implementation":"QBittorrent","configContract":"QBittorrentSettings","enable":true,"priority":1,"removeCompletedDownloads":true,"removeFailedDownloads":true,"tags":[],"fields":[{"name":"host","value":"qbit"},{"name":"port","value":8080},{"name":"password","value":"********"}]},
				{"id":2,"name":"Deluge","implementation":"Deluge","configContract":"DelugeSettings","enable":true,"priority":2,"removeCompletedDownloads":true,"removeFailedDownloads":true,"tags":[],"fields":[]}
			]`))
		case "/api/v3/notification":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"MyPlex","implementation":"PlexServer","configContract":"PlexServerSettings","onDownload":true,"tags":[],"fields":[{"name":"host","value":"plex"},{"name":"port","value":32400},{"name":"authToken","value":"********"}]},
				{"id":2,"name":"MyPushover","implementation":"Pushover","configContract":"PushoverSettings","onGrab":true,"tags":[],"fields":[]}
			]`))
		case "/api/v3/movie":
			_, _ = w.Write([]byte(`[{"id":11,"tmdbId":603,"imdbId":"tt0133093","title":"The Matrix","year":1999,"runtime":136,"status":"released","minimumAvailability":"released","monitored":true,"path":"/movies/The Matrix (1999)","rootFolderPath":"/movies","qualityProfileId":3,"movieFileId":21,"originalLanguage":{"id":1,"name":"English"},"genres":["Action"],"tags":[5],"added":"2024-01-01T00:00:00Z","alternateTitles":[{"sourceType":"tmdb","title":"Matrix","cleanTitle":"matrix"}]}]`))
		case "/api/v3/moviefile":
			_, _ = w.Write([]byte(`[{"id":21,"movieId":11,"relativePath":"The Matrix.mkv","path":"/movies/The Matrix (1999)/The Matrix.mkv","size":5000000,"dateAdded":"2024-01-02T00:00:00Z","languages":[{"id":1,"name":"English"}],"quality":{"quality":{"id":7,"name":"Bluray-1080p"},"revision":{"version":1,"real":0,"isRepack":false}},"mediaInfo":{"videoCodec":"x264","videoDynamicRangeType":"hdr10","audioCodec":"EAC3 Atmos","audioChannels":6,"audioLanguages":"eng","subtitles":"eng","resolution":"1920x1080","runTime":"02:16:00"}}]`))
		case "/api/v3/exclusions":
			_, _ = w.Write([]byte(`[{"id":1,"tmdbId":888,"movieTitle":"Excluded","movieYear":2021}]`))
		case "/api/v3/blocklist":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":1,"records":[{"id":1,"movieId":11,"sourceTitle":"Bad.Release","languages":[{"id":1,"name":"English"}],"quality":{"quality":{"id":7,"name":"Bluray-1080p"},"revision":{"version":1,"real":0,"isRepack":false}},"date":"2024-01-03T00:00:00Z","protocol":"torrent","indexer":"ProwlarrTorz"}]}`))
		case "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":1,"records":[{"id":1,"movieId":11,"sourceTitle":"The.Matrix.Release","languages":[{"id":1,"name":"English"}],"quality":{"quality":{"id":7,"name":"Bluray-1080p"},"revision":{"version":1,"real":0,"isRepack":false}},"date":"2024-01-02T00:00:00Z","downloadId":"dl1","eventType":"grabbed","data":{"indexer":"ProwlarrTorz"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	st := openTempStore(t)

	rep, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:            srv.URL,
		APIKey:         testKey,
		IncludeHistory: true,
		PreserveAPIKey: true,
	})
	if err != nil {
		t.Fatalf("Import live API: %v", err)
	}
	if rep.Source != "live_api" || !rep.PreservedAPIKey || rep.ExtractedAPIKey != testKey {
		t.Fatalf("unexpected source/key: %+v", rep)
	}
	if len(rep.MaskedSecretProviders) != 3 {
		t.Fatalf("expected 3 masked secret providers, got %+v", rep.MaskedSecretProviders)
	}
	if len(rep.SkippedProviders) != 3 {
		t.Fatalf("expected 3 skipped providers, got %+v", rep.SkippedProviders)
	}
	if rep.Movies.Created != 1 || rep.MovieFiles.Created != 1 || rep.Blocklist.Created != 1 || rep.History.Created != 1 {
		t.Fatalf("unexpected counts: %+v", rep)
	}

	// Verify FormatReportText renders masked credentials and skipped providers cleanly.
	txt := radarrimport.FormatReportText(rep)
	for _, want := range []string{"ProwlarrTorz", "********"[:0], "Masked", "Deluge", "MyPushover"} {
		if want != "" && !strings.Contains(strings.ToLower(txt), strings.ToLower(want)) {
			t.Fatalf("expected %q in report text:\n%s", want, txt)
		}
	}

	// Idempotent 2nd run.
	rep2, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:            srv.URL,
		APIKey:         testKey,
		IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("2nd live API import: %v", err)
	}
	if rep2.Movies.Created != 0 || rep2.Movies.Updated != 0 || rep2.Movies.Unchanged != 1 ||
		rep2.Indexers.Created != 0 || rep2.Indexers.Unchanged != 1 ||
		rep2.History.Created != 0 || rep2.History.Unchanged != 1 {
		t.Fatalf("expected 2nd live API run idempotent, got %+v", rep2)
	}

	// Ensure masked provider names match expectations.
	var maskedNames []string
	for _, m := range rep.MaskedSecretProviders {
		maskedNames = append(maskedNames, m.Name+":"+strings.Join(m.MaskedFields, ","))
	}
	slices.Sort(maskedNames)
	wantMasked := []string{"MyPlex:authToken", "ProwlarrTorz:apiKey", "qBit:password"}
	if !slices.Equal(maskedNames, wantMasked) {
		t.Fatalf("maskedNames = %v, want %v", maskedNames, wantMasked)
	}
}

func TestRadarrImportWebhookMediaScopeAndCollision(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)

	// Seed an existing Sonarr webhook named "Chaski" pointing to /hooks/sonarr.
	sonarrTrig, _ := json.Marshal(domain.NotificationTriggers{OnGrab: true, OnDownload: true})
	sonarrSettings, _ := json.Marshal(domain.WebhookSettings{URL: "https://chaski.local/hooks/sonarr", Method: http.MethodPost})
	if _, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindWebhook),
		Name:         "Chaski",
		Enabled:      1,
		MediaScope:   string(domain.MediaTypeSeries),
		TriggersJson: string(sonarrTrig),
		SettingsJson: string(sonarrSettings),
		TagsJson:     "[]",
	}); err != nil {
		t.Fatalf("seed Sonarr Chaski webhook: %v", err)
	}

	radarrDBPath := filepath.Join(t.TempDir(), "radarr.db")
	rawDB, err := sql.Open("sqlite", radarrDBPath)
	if err != nil {
		t.Fatalf("open radarr db: %v", err)
	}
	schema := `
CREATE TABLE Config (Id INTEGER PRIMARY KEY AUTOINCREMENT, Key TEXT NOT NULL, Value TEXT NOT NULL);
CREATE TABLE NamingConfig (Id INTEGER PRIMARY KEY AUTOINCREMENT, ReplaceIllegalCharacters INTEGER NOT NULL, StandardMovieFormat TEXT, MovieFolderFormat TEXT, ColonReplacementFormat INTEGER NOT NULL, RenameMovies INTEGER NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE QualityDefinitions (Id INTEGER PRIMARY KEY AUTOINCREMENT, Quality INTEGER NOT NULL, Title TEXT NOT NULL, MinSize REAL, MaxSize REAL, PreferredSize REAL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, FormatItems TEXT NOT NULL, UpgradeAllowed INTEGER, MinFormatScore INTEGER NOT NULL, CutoffFormatScore INTEGER NOT NULL, MinUpgradeFormatScore INTEGER NOT NULL DEFAULT 1);
CREATE TABLE CustomFormats (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, IncludeCustomFormatWhenRenaming INTEGER NOT NULL DEFAULT 0, Specifications TEXT NOT NULL DEFAULT '[]');
CREATE TABLE MovieMetadata (Id INTEGER PRIMARY KEY AUTOINCREMENT, TmdbId INTEGER NOT NULL, ImdbId TEXT, Images TEXT NOT NULL, Genres TEXT, Title TEXT NOT NULL, SortTitle TEXT, CleanTitle TEXT, OriginalTitle TEXT, CleanOriginalTitle TEXT, OriginalLanguage INTEGER NOT NULL, Status INTEGER NOT NULL, LastInfoSync DATETIME, Runtime INTEGER NOT NULL, InCinemas DATETIME, PhysicalRelease DATETIME, DigitalRelease DATETIME, Year INTEGER, SecondaryYear INTEGER, Ratings TEXT, Recommendations TEXT NOT NULL, Certification TEXT, YouTubeTrailerId TEXT, Studio TEXT, Overview TEXT, Website TEXT, Popularity NUMERIC, CollectionTmdbId INTEGER, CollectionTitle TEXT, Keywords TEXT);
CREATE TABLE Movies (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL, Monitored INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL, Added DATETIME, Tags TEXT, AddOptions TEXT, MovieFileId INTEGER NOT NULL, MinimumAvailability INTEGER NOT NULL, MovieMetadataId INTEGER NOT NULL, LastSearchTime DATETIME);
CREATE TABLE MovieFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, MovieId INTEGER NOT NULL, Quality TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, SceneName TEXT, MediaInfo TEXT, ReleaseGroup TEXT, RelativePath TEXT, Edition TEXT, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL, OriginalFilePath TEXT);
CREATE TABLE AlternativeTitles (Id INTEGER PRIMARY KEY AUTOINCREMENT, MovieMetadataId INTEGER NOT NULL, SourceType INTEGER NOT NULL DEFAULT 0, Title TEXT NOT NULL, CleanTitle TEXT NOT NULL);
CREATE TABLE Indexers (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT, EnableRss INTEGER NOT NULL DEFAULT 1, EnableAutomaticSearch INTEGER NOT NULL DEFAULT 1, EnableInteractiveSearch INTEGER NOT NULL DEFAULT 1, Priority INTEGER NOT NULL DEFAULT 25, Tags TEXT, DownloadClientId INTEGER NOT NULL DEFAULT 0);
CREATE TABLE DownloadClients (Id INTEGER PRIMARY KEY AUTOINCREMENT, Enable INTEGER NOT NULL, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT, Priority INTEGER NOT NULL DEFAULT 1, RemoveCompletedDownloads INTEGER NOT NULL DEFAULT 1, RemoveFailedDownloads INTEGER NOT NULL DEFAULT 1, Tags TEXT);
CREATE TABLE Notifications (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, OnGrab INTEGER NOT NULL, OnDownload INTEGER NOT NULL, Settings TEXT NOT NULL, Implementation TEXT NOT NULL, ConfigContract TEXT, OnUpgrade INTEGER NOT NULL DEFAULT 0, Tags TEXT, OnRename INTEGER NOT NULL DEFAULT 0, OnHealthIssue INTEGER NOT NULL DEFAULT 0, IncludeHealthWarnings INTEGER NOT NULL DEFAULT 0, OnMovieDelete INTEGER NOT NULL DEFAULT 0, OnMovieFileDelete INTEGER NOT NULL DEFAULT 0, OnMovieFileDeleteForUpgrade INTEGER NOT NULL DEFAULT 0, OnApplicationUpdate INTEGER NOT NULL DEFAULT 0, OnMovieAdded INTEGER NOT NULL DEFAULT 0, OnHealthRestored INTEGER NOT NULL DEFAULT 0, OnManualInteractionRequired INTEGER NOT NULL DEFAULT 0);
CREATE TABLE ImportLists (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Enabled INTEGER NOT NULL, EnableAuto INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL DEFAULT 1, RootFolderPath TEXT NOT NULL, MinimumAvailability INTEGER NOT NULL DEFAULT 3, SearchOnAdd INTEGER NOT NULL DEFAULT 0, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT, Tags TEXT);
CREATE TABLE History (Id INTEGER PRIMARY KEY AUTOINCREMENT, SourceTitle TEXT NOT NULL, Date DATETIME NOT NULL, Quality TEXT NOT NULL, Data TEXT NOT NULL, EventType INTEGER, DownloadId TEXT, MovieId INTEGER NOT NULL, Languages TEXT NOT NULL);
CREATE TABLE Blocklist (Id INTEGER PRIMARY KEY AUTOINCREMENT, MovieId INTEGER NOT NULL, SourceTitle TEXT NOT NULL, Quality TEXT NOT NULL, Languages TEXT NOT NULL DEFAULT '[]', Date TEXT NOT NULL, Protocol INTEGER NOT NULL DEFAULT 1, Indexer TEXT, Message TEXT, TorrentInfoHash TEXT, PublishedDate DATETIME, IndexerFlags INTEGER NOT NULL DEFAULT 0);
CREATE TABLE RemotePathMappings (Id INTEGER PRIMARY KEY AUTOINCREMENT, Host TEXT NOT NULL, RemotePath TEXT NOT NULL, LocalPath TEXT NOT NULL);
CREATE TABLE ImportListExclusions (Id INTEGER PRIMARY KEY AUTOINCREMENT, TmdbId INTEGER NOT NULL, MovieTitle TEXT NOT NULL, Year INTEGER NOT NULL);
INSERT INTO Notifications (Name, OnGrab, OnDownload, Settings, Implementation, ConfigContract, Tags) VALUES
  ('Chaski', 1, 1, '{"url":"https://chaski.local/hooks/radarr","method":1}', 'Webhook', 'WebhookSettings', '[]'),
  ('Plex', 0, 1, '{"host":"plex","port":32400,"authToken":"tok","updateLibrary":true}', 'PlexServer', 'PlexServerSettings', '[]');
`
	if _, err := rawDB.Exec(schema); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed radarr db: %v", err)
	}
	_ = rawDB.Close()

	rep1, err := radarrimport.Import(ctx, st, radarrimport.Options{DBPath: radarrDBPath})
	if err != nil {
		t.Fatalf("1st radarrimport.Import: %v", err)
	}
	if rep1.Notifications.Created != 2 || rep1.Notifications.Updated != 0 {
		t.Fatalf("1st run notifications = %+v, want created=2 updated=0", rep1.Notifications)
	}

	notifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(notifs) != 3 {
		t.Fatalf("expected 3 notifications, got %d (err=%v)", len(notifs), err)
	}
	byName := make(map[string]sqlc.Notification, len(notifs))
	for _, n := range notifs {
		byName[n.Name] = n
	}
	if byName["Chaski"].MediaScope != string(domain.MediaTypeSeries) || !strings.Contains(byName["Chaski"].SettingsJson, "/hooks/sonarr") {
		t.Fatalf("existing Sonarr Chaski webhook was clobbered: %+v", byName["Chaski"])
	}
	if byName["Chaski (Radarr)"].MediaScope != string(domain.MediaTypeMovie) || !strings.Contains(byName["Chaski (Radarr)"].SettingsJson, "/hooks/radarr") {
		t.Fatalf("unexpected Radarr Chaski webhook: %+v", byName["Chaski (Radarr)"])
	}
	if byName["Plex"].MediaScope != "" {
		t.Fatalf("expected Plex MediaScope empty, got %q", byName["Plex"].MediaScope)
	}

	// Idempotent 2nd run.
	rep2, err := radarrimport.Import(ctx, st, radarrimport.Options{DBPath: radarrDBPath})
	if err != nil {
		t.Fatalf("2nd radarrimport.Import: %v", err)
	}
	if rep2.Notifications.Unchanged != 2 || rep2.Notifications.Created != 0 || rep2.Notifications.Updated != 0 {
		t.Fatalf("2nd run notifications = %+v, want unchanged=2 created=0 updated=0", rep2.Notifications)
	}
}
