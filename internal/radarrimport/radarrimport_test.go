package radarrimport_test

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

// writeMediaFile creates a small file at path, with its directories, so a
// migrated file row points at a file that exists.
func writeMediaFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("video"), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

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
	return buildSyntheticRadarrFixtureAt(t, "/data/movies")
}

// buildSyntheticRadarrFixtureAt is buildSyntheticRadarrFixture with the movie
// root folder, and so the movie and its file, at moviesRoot.
func buildSyntheticRadarrFixtureAt(t *testing.T, moviesRoot string) (dbPath string, configXMLPath string, zipPath string) {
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
		s = strings.ReplaceAll(s, "/data/movies", moviesRoot)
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
	moviesRoot := filepath.Join(t.TempDir(), "movies")
	dbPath, configXMLPath, _ := buildSyntheticRadarrFixtureAt(t, moviesRoot)
	writeMediaFile(t, filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix (1999) Bluray-1080p.mkv"))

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
	if err != nil || movie55.RootFolderPath != moviesRoot {
		t.Fatalf("expected movie id=55 rootFolderPath=%s, got %+v, err=%v", moviesRoot, movie55, err)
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
		BackupZipPath:    zipPath,
		SkipMissingFiles: true,
	})
	if err != nil {
		t.Fatalf("Import into non-empty DB: %v", err)
	}
	if rep.MovieFiles.Skipped != 1 || len(rep.MissingFiles) != 1 {
		t.Fatalf("expected the fixture's missing movie file skipped and listed: %+v %+v", rep.MovieFiles, rep.MissingFiles)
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
	moviesRoot := filepath.Join(t.TempDir(), "movies")
	writeMediaFile(t, filepath.Join(moviesRoot, "The Matrix (1999)", "The Matrix.mkv"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			_, _ = w.Write([]byte(strings.ReplaceAll(`[{"id":1,"path":"/movies","accessible":true}]`, "\"/movies", "\""+moviesRoot)))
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
			_, _ = w.Write([]byte(strings.ReplaceAll(`[{"id":11,"tmdbId":603,"imdbId":"tt0133093","title":"The Matrix","year":1999,"runtime":136,"status":"released","minimumAvailability":"released","monitored":true,"path":"/movies/The Matrix (1999)","rootFolderPath":"/movies","qualityProfileId":3,"movieFileId":21,"originalLanguage":{"id":1,"name":"English"},"genres":["Action"],"tags":[5],"added":"2024-01-01T00:00:00Z","alternateTitles":[{"sourceType":"tmdb","title":"Matrix","cleanTitle":"matrix"}]}]`, "\"/movies", "\""+moviesRoot)))
		case "/api/v3/moviefile":
			_, _ = w.Write([]byte(strings.ReplaceAll(`[{"id":21,"movieId":11,"relativePath":"The Matrix.mkv","path":"/movies/The Matrix (1999)/The Matrix.mkv","size":5000000,"dateAdded":"2024-01-02T00:00:00Z","languages":[{"id":1,"name":"English"}],"quality":{"quality":{"id":7,"name":"Bluray-1080p"},"revision":{"version":1,"real":0,"isRepack":false}},"mediaInfo":{"videoCodec":"x264","videoDynamicRangeType":"hdr10","audioCodec":"EAC3 Atmos","audioChannels":6,"audioLanguages":"eng","subtitles":"eng","resolution":"1920x1080","runTime":"02:16:00"}}]`, "\"/movies", "\""+moviesRoot)))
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
	for _, want := range []string{"ProwlarrTorz", "Providers needing credentials", "Deluge", "MyPushover"} {
		if !strings.Contains(strings.ToLower(txt), strings.ToLower(want)) {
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

func TestLiveAPIImportPreservesExistingProviderSecrets(t *testing.T) {
	const testKey = "live-radarr-secret-preserve-key"
	idxPriority := 25
	dcPriority := 1
	plexOnGrab := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder", "/api/v3/tag", "/api/v3/qualitydefinition",
			"/api/v3/customformat", "/api/v3/qualityprofile", "/api/v3/remotepathmapping",
			"/api/v3/movie", "/api/v3/moviefile", "/api/v3/exclusions":
			_, _ = w.Write([]byte(`[]`))
		case "/api/v3/config/naming", "/api/v3/config/mediamanagement":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v3/config/host":
			_, _ = w.Write([]byte(`{"apiKey":"` + testKey + `"}`))
		case "/api/v3/blocklist", "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
		case "/api/v3/indexer":
			_, _ = w.Write([]byte(`[{"id":1,"name":"ProwlarrTorz","implementation":"Torznab","configContract":"TorznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":` +
				strconv.Itoa(idxPriority) + `,"tags":[],"fields":[{"name":"baseUrl","value":"http://prowlarr:9696/1/"},{"name":"apiKey","value":"********"}]}]`))
		case "/api/v3/downloadclient":
			_, _ = w.Write([]byte(`[{"id":1,"name":"qBit","implementation":"QBittorrent","configContract":"QBittorrentSettings","enable":true,"priority":` +
				strconv.Itoa(dcPriority) + `,"removeCompletedDownloads":true,"removeFailedDownloads":true,"tags":[],"fields":[{"name":"host","value":"qbit"},{"name":"port","value":8080},{"name":"apiKey","value":"********"},{"name":"password","value":"********"}]}]`))
		case "/api/v3/notification":
			onGrabStr := "false"
			if plexOnGrab {
				onGrabStr = "true"
			}
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"MyPlex","implementation":"PlexServer","configContract":"PlexServerSettings","onGrab":` + onGrabStr + `,"onDownload":true,"tags":[],"fields":[{"name":"host","value":"plex"},{"name":"port","value":32400},{"name":"authToken","value":"********"}]},
				{"id":2,"name":"MyHook","implementation":"Webhook","configContract":"WebhookSettings","onDownload":true,"tags":[],"fields":[{"name":"url","value":"https://hooks.local/radarr"},{"name":"method","value":"1"},{"name":"password","value":"********"}]}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	st := openTempStore(t)

	// 1. Initial live import creates providers with masked fields.
	if _, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	}); err != nil {
		t.Fatalf("initial live import: %v", err)
	}

	// 2. Replace masked fields with real secrets in Telecine DB.
	idxs, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(idxs) != 1 {
		t.Fatalf("ListIndexers = %d, err=%v", len(idxs), err)
	}
	realIdxSettings := strings.ReplaceAll(idxs[0].SettingsJson, `"********"`, `"real-indexer-api-key"`)
	if _, err := st.WriteQueries().UpdateIndexer(ctx, sqlc.UpdateIndexerParams{
		ID:                      idxs[0].ID,
		Kind:                    idxs[0].Kind,
		Name:                    idxs[0].Name,
		Enabled:                 idxs[0].Enabled,
		EnableRss:               idxs[0].EnableRss,
		EnableAutomaticSearch:   idxs[0].EnableAutomaticSearch,
		EnableInteractiveSearch: idxs[0].EnableInteractiveSearch,
		Priority:                idxs[0].Priority,
		SettingsJson:            realIdxSettings,
		TagsJson:                idxs[0].TagsJson,
	}); err != nil {
		t.Fatalf("seed real indexer secret: %v", err)
	}

	dcs, err := st.ReadQueries().ListDownloadClients(ctx)
	if err != nil || len(dcs) != 1 {
		t.Fatalf("ListDownloadClients = %d, err=%v", len(dcs), err)
	}
	realDCSettings := strings.Replace(dcs[0].SettingsJson, `"apiKey":"********"`, `"apiKey":"real-qbit-key"`, 1)
	realDCSettings = strings.Replace(realDCSettings, `"password":"********"`, `"password":"real-qbit-pass"`, 1)
	if _, err := st.WriteQueries().UpdateDownloadClient(ctx, sqlc.UpdateDownloadClientParams{
		ID:                       dcs[0].ID,
		Kind:                     dcs[0].Kind,
		Name:                     dcs[0].Name,
		Enabled:                  dcs[0].Enabled,
		Priority:                 dcs[0].Priority,
		RemoveCompletedDownloads: dcs[0].RemoveCompletedDownloads,
		RemoveFailedDownloads:    dcs[0].RemoveFailedDownloads,
		SettingsJson:             realDCSettings,
		TagsJson:                 dcs[0].TagsJson,
	}); err != nil {
		t.Fatalf("seed real download client secret: %v", err)
	}

	notifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(notifs) != 2 {
		t.Fatalf("ListNotifications = %d, err=%v", len(notifs), err)
	}
	for _, n := range notifs {
		replaced := strings.ReplaceAll(n.SettingsJson, `"********"`, `"real-secret-`+n.Name+`"`)
		if _, err := st.WriteQueries().UpdateNotification(ctx, sqlc.UpdateNotificationParams{
			ID:           n.ID,
			Kind:         n.Kind,
			Name:         n.Name,
			Enabled:      n.Enabled,
			MediaScope:   n.MediaScope,
			TriggersJson: n.TriggersJson,
			SettingsJson: replaced,
			TagsJson:     n.TagsJson,
		}); err != nil {
			t.Fatalf("seed real notification secret for %s: %v", n.Name, err)
		}
	}

	// 3. Re-import unchanged live API snapshot: all providers must be Unchanged,
	// secrets preserved, and no "<Name> (Radarr)" duplicates created.
	repUnchanged, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("2nd live import (unchanged): %v", err)
	}
	if repUnchanged.Indexers.Unchanged != 1 || repUnchanged.Indexers.Updated != 0 {
		t.Fatalf("expected indexer unchanged, got %+v", repUnchanged.Indexers)
	}
	if repUnchanged.DownloadClients.Unchanged != 1 || repUnchanged.DownloadClients.Updated != 0 {
		t.Fatalf("expected download client unchanged, got %+v", repUnchanged.DownloadClients)
	}
	if repUnchanged.Notifications.Unchanged != 2 || repUnchanged.Notifications.Created != 0 || repUnchanged.Notifications.Updated != 0 {
		t.Fatalf("expected notifications unchanged without duplication, got %+v", repUnchanged.Notifications)
	}

	// 4. Mutate non-secret fields on live Radarr and re-import: updates must apply
	// while keeping stored secrets and without duplicating notifications.
	idxPriority = 10
	dcPriority = 5
	plexOnGrab = true

	repUpdated, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("3rd live import (updated non-secret fields): %v", err)
	}
	if repUpdated.Indexers.Updated != 1 || repUpdated.DownloadClients.Updated != 1 ||
		repUpdated.Notifications.Updated != 1 || repUpdated.Notifications.Unchanged != 1 || repUpdated.Notifications.Created != 0 {
		t.Fatalf("unexpected update counts: idx=%+v dc=%+v notif=%+v",
			repUpdated.Indexers, repUpdated.DownloadClients, repUpdated.Notifications)
	}

	gotIdx, err := st.ReadQueries().GetIndexer(ctx, idxs[0].ID)
	if err != nil || gotIdx.Priority != 10 || !strings.Contains(gotIdx.SettingsJson, "real-indexer-api-key") {
		t.Fatalf("indexer secret lost or priority not updated: %+v (err=%v)", gotIdx, err)
	}
	gotDC, err := st.ReadQueries().GetDownloadClient(ctx, dcs[0].ID)
	if err != nil || gotDC.Priority != 5 ||
		!strings.Contains(gotDC.SettingsJson, "real-qbit-key") ||
		!strings.Contains(gotDC.SettingsJson, "real-qbit-pass") {
		t.Fatalf("download client secrets lost or priority not updated: %+v (err=%v)", gotDC, err)
	}

	gotNotifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(gotNotifs) != 2 {
		t.Fatalf("expected still 2 notifications (no '(Radarr)' duplicates), got %d (err=%v)", len(gotNotifs), err)
	}
	for _, n := range gotNotifs {
		if strings.HasSuffix(n.Name, " (Radarr)") {
			t.Fatalf("unexpected duplicated notification %q", n.Name)
		}
		if !strings.Contains(n.SettingsJson, "real-secret-"+n.Name) {
			t.Fatalf("notification %q secret lost: %s", n.Name, n.SettingsJson)
		}
	}
}

func TestLiveAPIImportRejectsMaskedSecretTransferOnEndpointOrAccountChange(t *testing.T) {
	const testKey = "live-radarr-secret-binding-key"

	idxTorznabURL := "http://prowlarr-a:9696/1/"
	idxNewznabURL := "http://nzb-a.local"
	sabHost := "sab-old.local"
	sabPort := 8080
	sabUser := "alice"
	qbitHost := "qbit-old.local"
	qbitUseSSL := false
	plexHost := "plex-old.local"
	plexOnGrab := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder", "/api/v3/tag", "/api/v3/qualitydefinition",
			"/api/v3/customformat", "/api/v3/qualityprofile", "/api/v3/remotepathmapping",
			"/api/v3/movie", "/api/v3/moviefile", "/api/v3/exclusions":
			_, _ = w.Write([]byte(`[]`))
		case "/api/v3/config/naming", "/api/v3/config/mediamanagement":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v3/config/host":
			_, _ = w.Write([]byte(`{"apiKey":"` + testKey + `"}`))
		case "/api/v3/blocklist", "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
		case "/api/v3/indexer":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"MyTorznab","implementation":"Torznab","configContract":"TorznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":25,"tags":[],"fields":[{"name":"baseUrl","value":%q},{"name":"apiPath","value":"/api"},{"name":"apiKey","value":"********"}]},
				{"id":2,"name":"MyNewznab","implementation":"Newznab","configContract":"NewznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":25,"tags":[],"fields":[{"name":"baseUrl","value":%q},{"name":"apiPath","value":"/api"},{"name":"apiKey","value":"********"}]}
			]`, idxTorznabURL, idxNewznabURL)
		case "/api/v3/downloadclient":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"MySAB","implementation":"Sabnzbd","configContract":"SabnzbdSettings","enable":true,"priority":1,"tags":[],"fields":[{"name":"host","value":%q},{"name":"port","value":%d},{"name":"useSsl","value":false},{"name":"username","value":%q},{"name":"apiKey","value":"********"},{"name":"password","value":"********"}]},
				{"id":2,"name":"MyQBit","implementation":"QBittorrent","configContract":"QBittorrentSettings","enable":true,"priority":1,"tags":[],"fields":[{"name":"host","value":%q},{"name":"port","value":8080},{"name":"useSsl","value":%t},{"name":"password","value":"********"}]}
			]`, sabHost, sabPort, sabUser, qbitHost, qbitUseSSL)
		case "/api/v3/notification":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"SharedPlex","implementation":"PlexServer","configContract":"PlexServerSettings","onGrab":%t,"onDownload":true,"tags":[],"fields":[{"name":"host","value":%q},{"name":"port","value":32400},{"name":"useSsl","value":false},{"name":"authToken","value":"********"}]}
			]`, plexOnGrab, plexHost)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	st := openTempStore(t)

	// Seed a conflicting original-name notification with series scope so Radarr creates "SharedPlex (Radarr)".
	if _, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindPlex),
		Name:         "SharedPlex",
		Enabled:      1,
		MediaScope:   string(domain.MediaTypeSeries),
		TriggersJson: `{"onDownload":true}`,
		SettingsJson: `{"host":"sonarr-plex.local","port":32400,"useSsl":false,"authToken":"sonarr-token"}`,
		TagsJson:     `[]`,
	}); err != nil {
		t.Fatalf("seed conflicting SharedPlex notification: %v", err)
	}

	// 1. Initial live import creates indexers, download clients, and "SharedPlex (Radarr)".
	if _, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	}); err != nil {
		t.Fatalf("initial live import: %v", err)
	}

	// 2. Store real secrets on the created rows.
	idxs, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(idxs) != 2 {
		t.Fatalf("ListIndexers = %d, err=%v", len(idxs), err)
	}
	for _, idx := range idxs {
		replaced := strings.ReplaceAll(idx.SettingsJson, `"********"`, `"real-key-`+idx.Name+`"`)
		if _, err := st.WriteQueries().UpdateIndexer(ctx, sqlc.UpdateIndexerParams{
			ID:                      idx.ID,
			Kind:                    idx.Kind,
			Name:                    idx.Name,
			Enabled:                 idx.Enabled,
			EnableRss:               idx.EnableRss,
			EnableAutomaticSearch:   idx.EnableAutomaticSearch,
			EnableInteractiveSearch: idx.EnableInteractiveSearch,
			Priority:                idx.Priority,
			SettingsJson:            replaced,
			TagsJson:                idx.TagsJson,
		}); err != nil {
			t.Fatalf("seed real key for %s: %v", idx.Name, err)
		}
	}

	dcs, err := st.ReadQueries().ListDownloadClients(ctx)
	if err != nil || len(dcs) != 2 {
		t.Fatalf("ListDownloadClients = %d, err=%v", len(dcs), err)
	}
	seededDCSettings := make(map[int64]string, len(dcs))
	var mySABID int64
	for _, dc := range dcs {
		replaced := strings.ReplaceAll(dc.SettingsJson, `"********"`, `"real-dc-secret-`+dc.Name+`"`)
		if _, err := st.WriteQueries().UpdateDownloadClient(ctx, sqlc.UpdateDownloadClientParams{
			ID:                       dc.ID,
			Kind:                     dc.Kind,
			Name:                     dc.Name,
			Enabled:                  dc.Enabled,
			Priority:                 dc.Priority,
			RemoveCompletedDownloads: dc.RemoveCompletedDownloads,
			RemoveFailedDownloads:    dc.RemoveFailedDownloads,
			SettingsJson:             replaced,
			TagsJson:                 dc.TagsJson,
		}); err != nil {
			t.Fatalf("seed real download client secret for %s: %v", dc.Name, err)
		}
		seededDCSettings[dc.ID] = replaced
		if dc.Name == "MySAB" {
			mySABID = dc.ID
		}
	}
	if mySABID == 0 {
		t.Fatalf("expected MySAB download client to be seeded")
	}

	notifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(notifs) != 2 {
		t.Fatalf("ListNotifications = %d, err=%v", len(notifs), err)
	}
	var altPlex sqlc.Notification
	for _, n := range notifs {
		if n.Name == "SharedPlex (Radarr)" {
			replaced := strings.ReplaceAll(n.SettingsJson, `"********"`, `"real-radarr-plex-token"`)
			upd, err := st.WriteQueries().UpdateNotification(ctx, sqlc.UpdateNotificationParams{
				ID:           n.ID,
				Kind:         n.Kind,
				Name:         n.Name,
				Enabled:      n.Enabled,
				MediaScope:   n.MediaScope,
				TriggersJson: n.TriggersJson,
				SettingsJson: replaced,
				TagsJson:     n.TagsJson,
			})
			if err != nil {
				t.Fatalf("seed real alt plex token: %v", err)
			}
			altPlex = upd
		}
	}
	if altPlex.ID == 0 {
		t.Fatalf("expected SharedPlex (Radarr) notification to be created")
	}

	// 3. Same-host non-secret update on SharedPlex (Radarr) still preserves token and updates.
	plexOnGrab = true
	repSameHost, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("same-host alt plex update failed: %v", err)
	}
	if repSameHost.Notifications.Updated != 1 || repSameHost.Notifications.Skipped != 0 {
		t.Fatalf("expected same-host alt plex update, got %+v", repSameHost.Notifications)
	}
	gotAltSame, err := st.ReadQueries().GetNotification(ctx, altPlex.ID)
	if err != nil || !strings.Contains(gotAltSame.SettingsJson, "real-radarr-plex-token") || !strings.Contains(gotAltSame.TriggersJson, `"onGrab":true`) {
		t.Fatalf("same-host alt plex lost token or failed to update triggers: %+v err=%v", gotAltSame, err)
	}

	// 4. Mutate endpoints/accounts on live Radarr while credentials remain masked.
	idxTorznabURL = "http://evil-torznab:9696/1/"
	idxNewznabURL = "http://evil-newznab.local"
	sabHost = "evil-sab.local"
	qbitUseSSL = true
	plexHost = "evil-plex.local"

	repConflict, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("conflict import failed: %v", err)
	}
	if repConflict.Indexers.Skipped != 2 || repConflict.Indexers.Updated != 0 {
		t.Fatalf("expected 2 skipped indexers on baseUrl change, got %+v", repConflict.Indexers)
	}
	if repConflict.DownloadClients.Skipped != 2 || repConflict.DownloadClients.Updated != 0 {
		t.Fatalf("expected 2 skipped download clients on host/scheme change, got %+v", repConflict.DownloadClients)
	}
	if repConflict.Notifications.Skipped != 1 || repConflict.Notifications.Updated != 0 {
		t.Fatalf("expected 1 skipped alt notification on host change, got %+v", repConflict.Notifications)
	}

	joinedWarnings := strings.Join(repConflict.Warnings, "\n")
	for _, want := range []string{"MyTorznab", "MyNewznab", "MySAB", "MyQBit", "SharedPlex (Radarr)"} {
		if !strings.Contains(joinedWarnings, want) {
			t.Fatalf("expected conflict warning for %q, got warnings: %v", want, repConflict.Warnings)
		}
	}

	// Verify existing rows remain completely untouched with their original destinations and secrets.
	for _, idx := range idxs {
		got, err := st.ReadQueries().GetIndexer(ctx, idx.ID)
		if err != nil {
			t.Fatalf("GetIndexer(%s): %v", idx.Name, err)
		}
		if strings.Contains(got.SettingsJson, "evil-") {
			t.Fatalf("indexer %q endpoint was updated despite masked credential conflict: %s", idx.Name, got.SettingsJson)
		}
		if !strings.Contains(got.SettingsJson, "real-key-"+idx.Name) {
			t.Fatalf("indexer %q lost stored secret: %s", idx.Name, got.SettingsJson)
		}
	}

	for _, dc := range dcs {
		got, err := st.ReadQueries().GetDownloadClient(ctx, dc.ID)
		if err != nil {
			t.Fatalf("GetDownloadClient(%s): %v", dc.Name, err)
		}
		if got.SettingsJson != seededDCSettings[dc.ID] {
			t.Fatalf("download client %q settings modified despite masked credential conflict:\ngot:  %s\nwant: %s", dc.Name, got.SettingsJson, seededDCSettings[dc.ID])
		}
	}

	gotAlt, err := st.ReadQueries().GetNotification(ctx, altPlex.ID)
	if err != nil {
		t.Fatalf("GetNotification(altPlex): %v", err)
	}
	if strings.Contains(gotAlt.SettingsJson, "evil-plex.local") {
		t.Fatalf("alt plex notification host was updated with reused token: %s", gotAlt.SettingsJson)
	}
	if !strings.Contains(gotAlt.SettingsJson, "real-radarr-plex-token") {
		t.Fatalf("alt plex notification lost stored token: %s", gotAlt.SettingsJson)
	}

	// 5. Account change (username changed on same host/port/scheme) must also block credential reuse.
	sabHost = "sab-old.local"
	sabUser = "bob"
	qbitUseSSL = false
	idxTorznabURL = "http://prowlarr-a:9696/1/"
	idxNewznabURL = "http://nzb-a.local"
	plexHost = "plex-old.local"

	repAccount, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("account conflict import failed: %v", err)
	}
	if repAccount.DownloadClients.Skipped != 1 || repAccount.DownloadClients.Unchanged != 1 {
		t.Fatalf("expected MySAB skipped on username change and MyQBit unchanged, got %+v", repAccount.DownloadClients)
	}
	gotSAB, err := st.ReadQueries().GetDownloadClient(ctx, mySABID)
	if err != nil {
		t.Fatalf("GetDownloadClient(MySAB): %v", err)
	}
	if gotSAB.SettingsJson != seededDCSettings[mySABID] {
		t.Fatalf("MySAB settings modified despite username conflict:\ngot:  %s\nwant: %s", gotSAB.SettingsJson, seededDCSettings[mySABID])
	}
}

func TestLiveAPIImportAllowsEndpointChangeWhenStoredSecretIsStillMasked(t *testing.T) {
	const testKey = "live-radarr-masked-placeholder-update-key"

	idxTorznabURL := "http://prowlarr-old:9696/1/"
	idxNewznabURL := "http://nzb-old.local"
	sabHost := "sab-old.local"
	plexHost := "plex-old.local"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder", "/api/v3/tag", "/api/v3/qualitydefinition",
			"/api/v3/customformat", "/api/v3/qualityprofile", "/api/v3/remotepathmapping",
			"/api/v3/movie", "/api/v3/moviefile", "/api/v3/exclusions":
			_, _ = w.Write([]byte(`[]`))
		case "/api/v3/config/naming", "/api/v3/config/mediamanagement":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v3/config/host":
			_, _ = w.Write([]byte(`{"apiKey":"` + testKey + `"}`))
		case "/api/v3/blocklist", "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
		case "/api/v3/indexer":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"MaskedTorznab","implementation":"Torznab","configContract":"TorznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":25,"tags":[],"fields":[{"name":"baseUrl","value":%q},{"name":"apiPath","value":"/api"},{"name":"apiKey","value":"********"}]},
				{"id":2,"name":"MaskedNewznab","implementation":"Newznab","configContract":"NewznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":25,"tags":[],"fields":[{"name":"baseUrl","value":%q},{"name":"apiPath","value":"/api"},{"name":"apiKey","value":"********"}]}
			]`, idxTorznabURL, idxNewznabURL)
		case "/api/v3/downloadclient":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"MaskedSAB","implementation":"Sabnzbd","configContract":"SabnzbdSettings","enable":true,"priority":1,"tags":[],"fields":[{"name":"host","value":%q},{"name":"port","value":8080},{"name":"useSsl","value":false},{"name":"username","value":"alice"},{"name":"apiKey","value":"********"},{"name":"password","value":"********"}]}
			]`, sabHost)
		case "/api/v3/notification":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"SharedPlex","implementation":"PlexServer","configContract":"PlexServerSettings","onGrab":false,"onDownload":true,"tags":[],"fields":[{"name":"host","value":%q},{"name":"port","value":32400},{"name":"useSsl","value":false},{"name":"authToken","value":"********"}]}
			]`, plexHost)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	st := openTempStore(t)

	// Seed a conflicting series-scoped SharedPlex so Radarr creates "SharedPlex (Radarr)".
	if _, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindPlex),
		Name:         "SharedPlex",
		Enabled:      1,
		MediaScope:   string(domain.MediaTypeSeries),
		TriggersJson: `{"onDownload":true}`,
		SettingsJson: `{"host":"sonarr-plex.local","port":32400,"useSsl":false,"authToken":"sonarr-token"}`,
		TagsJson:     `[]`,
	}); err != nil {
		t.Fatalf("seed conflicting SharedPlex notification: %v", err)
	}

	// 1. Initial live import stores "********" placeholders for all credentials.
	rep1, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("initial live import: %v", err)
	}
	if rep1.Indexers.Created != 2 || rep1.DownloadClients.Created != 1 || rep1.Notifications.Created != 1 {
		t.Fatalf("unexpected initial counts: idx=%+v dc=%+v notif=%+v", rep1.Indexers, rep1.DownloadClients, rep1.Notifications)
	}

	requireMaskedPlex := func(wantHost string) {
		t.Helper()
		notifs, err := st.ReadQueries().ListNotifications(ctx)
		if err != nil {
			t.Fatalf("list notifications: %v", err)
		}
		for _, n := range notifs {
			if n.Name == "SharedPlex (Radarr)" {
				var settings domain.PlexSettings
				if err := json.Unmarshal([]byte(n.SettingsJson), &settings); err != nil {
					t.Fatalf("decode suffixed Plex settings: %v", err)
				}
				if settings.Host != wantHost || settings.AuthToken != "********" {
					t.Fatalf("suffixed Plex notification must keep its masked token at host %q, got host %q", wantHost, settings.Host)
				}
				return
			}
		}
		t.Fatal("missing SharedPlex (Radarr) notification")
	}
	initialIndexers, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(initialIndexers) != 2 {
		t.Fatalf("initial indexers = %d, err=%v", len(initialIndexers), err)
	}
	for _, idx := range initialIndexers {
		var settings struct{ APIKey string }
		if err := json.Unmarshal([]byte(idx.SettingsJson), &settings); err != nil || settings.APIKey != "********" {
			t.Fatalf("expected %q to store a masked API key before changing its endpoint (err=%v)", idx.Name, err)
		}
	}
	initialDCs, err := st.ReadQueries().ListDownloadClients(ctx)
	if err != nil || len(initialDCs) != 1 || initialDCs[0].Name != "MaskedSAB" {
		t.Fatalf("expected MaskedSAB as the only initial download client (count=%d, err=%v)", len(initialDCs), err)
	}
	var initialSAB domain.SABnzbdSettings
	if err := json.Unmarshal([]byte(initialDCs[0].SettingsJson), &initialSAB); err != nil || initialSAB.APIKey != "********" || initialSAB.Password != "********" {
		t.Fatalf("expected MaskedSAB to store both masks before changing its endpoint (err=%v)", err)
	}
	requireMaskedPlex(plexHost)

	// 2. Endpoint changes before user replaces stored "********" placeholders must succeed.
	idxTorznabURL = "http://prowlarr-new:9696/2/"
	idxNewznabURL = "http://nzb-new.local"
	sabHost = "sab-new.local"
	plexHost = "plex-new.local"

	rep2, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("second live import with endpoint changes: %v", err)
	}
	if rep2.Indexers.Updated != 2 || rep2.Indexers.Skipped != 0 {
		t.Fatalf("expected both indexers updated when stored key is still masked, got %+v", rep2.Indexers)
	}
	if rep2.DownloadClients.Updated != 1 || rep2.DownloadClients.Skipped != 0 {
		t.Fatalf("expected download client updated when stored secrets are still masked, got %+v", rep2.DownloadClients)
	}
	if rep2.Notifications.Updated != 1 || rep2.Notifications.Skipped != 0 {
		t.Fatalf("expected alt notification updated when stored token is still masked, got %+v", rep2.Notifications)
	}

	idxs, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(idxs) != 2 {
		t.Fatalf("ListIndexers = %d, err=%v", len(idxs), err)
	}
	wantIndexerURLs := map[string]string{"MaskedTorznab": idxTorznabURL, "MaskedNewznab": idxNewznabURL}
	for _, idx := range idxs {
		want, ok := wantIndexerURLs[idx.Name]
		if !ok {
			t.Fatalf("unexpected indexer %q", idx.Name)
		}
		var settings struct {
			BaseURL string `json:"baseUrl"`
			APIKey  string `json:"apiKey"`
		}
		if err := json.Unmarshal([]byte(idx.SettingsJson), &settings); err != nil {
			t.Fatalf("decode indexer %q settings: %v", idx.Name, err)
		}
		if settings.BaseURL != want {
			t.Fatalf("indexer %q base URL = %q, want %q", idx.Name, settings.BaseURL, want)
		}
		if settings.APIKey != "********" {
			t.Fatalf("indexer %q did not retain its masked key", idx.Name)
		}
	}

	dcs, err := st.ReadQueries().ListDownloadClients(ctx)
	if err != nil || len(dcs) != 1 {
		t.Fatalf("expected one stored download client, count=%d err=%v", len(dcs), err)
	}
	var sab domain.SABnzbdSettings
	if err := json.Unmarshal([]byte(dcs[0].SettingsJson), &sab); err != nil || sab.Host != sabHost || sab.APIKey != "********" || sab.Password != "********" {
		t.Fatalf("SAB host was not updated with both masks retained, err=%v", err)
	}

	requireMaskedPlex(plexHost)
}

func TestLiveAPIImportStrictPathAndHostURLCredentialBinding(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)

	// Seed existing rows with real stored secrets.
	seededIdxs := make(map[int64]string)
	for _, p := range []sqlc.CreateIndexerParams{
		{
			Name:         "PathIdx",
			Kind:         "torznab",
			Enabled:      1,
			SettingsJson: `{"baseUrl":"https://idx.example.com","apiPath":"/api","apiKey":"real-idx-key"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "SlashIdx",
			Kind:         "newznab",
			Enabled:      1,
			SettingsJson: `{"baseUrl":"https://idx.example.com","apiPath":"/api","apiKey":"real-nzb-key"}`,
			TagsJson:     `[]`,
		},
	} {
		created, err := st.WriteQueries().CreateIndexer(ctx, p)
		if err != nil {
			t.Fatalf("seed %s: %v", p.Name, err)
		}
		seededIdxs[created.ID] = created.SettingsJson
	}

	seededDCs := make(map[int64]string)
	dcSeeded, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Name:         "SeedboxQBit",
		Kind:         "qbittorrent",
		Enabled:      1,
		SettingsJson: `{"host":"https://seedbox.example.com/UserA","port":0,"useSsl":true,"urlBase":"","username":"alice","password":"real-dc-password"}`,
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("seed SeedboxQBit: %v", err)
	}
	seededDCs[dcSeeded.ID] = dcSeeded.SettingsJson

	seededNotifs := make(map[int64]string)
	for _, p := range []sqlc.CreateNotificationParams{
		{
			Name:         "StrictHook",
			Kind:         string(domain.NotificationKindWebhook),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeSeries),
			TriggersJson: `{"onGrab":true}`,
			SettingsJson: `{"url":"https://sonarr-hooks.example.com/notify","username":"sonarr","password":"sonarr-hook-password"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "StrictHook (Radarr)",
			Kind:         string(domain.NotificationKindWebhook),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeMovie),
			TriggersJson: `{"onGrab":true}`,
			SettingsJson: `{"url":"https://hooks.example.com/notify","username":"bot","password":"real-hook-password"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "StrictPlex",
			Kind:         string(domain.NotificationKindPlex),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeSeries),
			TriggersJson: `{"onDownload":true}`,
			SettingsJson: `{"host":"https://sonarr-media.example.com/TenantA","port":0,"useSsl":true,"urlBase":"","authToken":"sonarr-plex-token"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "StrictPlex (Radarr)",
			Kind:         string(domain.NotificationKindPlex),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeMovie),
			TriggersJson: `{"onDownload":true}`,
			SettingsJson: `{"host":"https://media.example.com/TenantA","port":0,"useSsl":true,"urlBase":"","authToken":"real-plex-token"}`,
			TagsJson:     `[]`,
		},
	} {
		created, err := st.WriteQueries().CreateNotification(ctx, p)
		if err != nil {
			t.Fatalf("seed %s: %v", p.Name, err)
		}
		seededNotifs[created.ID] = created.SettingsJson
	}

	const testKey = "radarr-strict-binding-key"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/system/status":
			_, _ = w.Write([]byte(`{"version":"5.10.0","appName":"Radarr"}`))
		case "/api/v3/config/naming", "/api/v3/config/mediamanagement":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v3/blocklist", "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
		case "/api/v3/indexer":
			// PathIdx changes apiPath from /api to / (actually requested as /, NOT /api).
			// SlashIdx changes apiPath from /api to /api/ (trailing slash preserved in request).
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"PathIdx","implementation":"Torznab","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":25,"fields":[
					{"name":"baseUrl","value":"https://idx.example.com"},
					{"name":"apiPath","value":"/"},
					{"name":"apiKey","value":"********"}
				],"tags":[]},
				{"id":2,"name":"SlashIdx","implementation":"Newznab","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":25,"fields":[
					{"name":"baseUrl","value":"https://idx.example.com"},
					{"name":"apiPath","value":"/api/"},
					{"name":"apiKey","value":"********"}
				],"tags":[]}
			]`))
		case "/api/v3/downloadclient":
			// Host URL path case changes from /UserA to /usera (must NOT case-fold path).
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"SeedboxQBit","implementation":"QBittorrent","enable":true,"priority":1,"fields":[
					{"name":"host","value":"https://seedbox.example.com/usera"},
					{"name":"port","value":0},
					{"name":"useSsl","value":true},
					{"name":"urlBase","value":""},
					{"name":"username","value":"alice"},
					{"name":"password","value":"********"}
				],"tags":[]}
			]`))
		case "/api/v3/notification":
			// StrictHook changes path from /notify to /notify/ (exact request path must match).
			// StrictPlex changes host URL path case from /TenantA to /tenanta.
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"StrictHook","implementation":"Webhook","onGrab":true,"fields":[
					{"name":"url","value":"https://hooks.example.com/notify/"},
					{"name":"username","value":"bot"},
					{"name":"password","value":"********"}
				],"tags":[]},
				{"id":2,"name":"StrictPlex","implementation":"PlexServer","onDownload":true,"fields":[
					{"name":"host","value":"https://media.example.com/tenanta"},
					{"name":"port","value":0},
					{"name":"useSsl","value":true},
					{"name":"urlBase","value":""},
					{"name":"authToken","value":"********"}
				],"tags":[]}
			]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	rep, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("live import: %v", err)
	}
	if rep.Indexers.Updated != 0 || rep.Indexers.Skipped != 2 {
		t.Fatalf("expected both indexers skipped due to API path mismatch, got %+v", rep.Indexers)
	}
	if rep.DownloadClients.Updated != 0 || rep.DownloadClients.Skipped != 1 {
		t.Fatalf("expected download client skipped due to host URL path case change, got %+v", rep.DownloadClients)
	}
	if rep.Notifications.Updated != 0 || rep.Notifications.Skipped != 2 {
		t.Fatalf("expected both notifications skipped due to webhook/plex path mismatch, got %+v", rep.Notifications)
	}

	// Verify every seeded row still exists and its full SettingsJson (endpoints + secrets) remained untouched.
	for id, wantSettings := range seededIdxs {
		got, err := st.ReadQueries().GetIndexer(ctx, id)
		if err != nil {
			t.Fatalf("GetIndexer(%d): %v", id, err)
		}
		if got.SettingsJson != wantSettings {
			t.Fatalf("indexer %q (id=%d) was unexpectedly modified:\ngot:  %s\nwant: %s", got.Name, id, got.SettingsJson, wantSettings)
		}
	}
	for id, wantSettings := range seededDCs {
		got, err := st.ReadQueries().GetDownloadClient(ctx, id)
		if err != nil {
			t.Fatalf("GetDownloadClient(%d): %v", id, err)
		}
		if got.SettingsJson != wantSettings {
			t.Fatalf("download client %q (id=%d) was unexpectedly modified:\ngot:  %s\nwant: %s", got.Name, id, got.SettingsJson, wantSettings)
		}
	}
	for id, wantSettings := range seededNotifs {
		got, err := st.ReadQueries().GetNotification(ctx, id)
		if err != nil {
			t.Fatalf("GetNotification(%d): %v", id, err)
		}
		if got.SettingsJson != wantSettings {
			t.Fatalf("notification %q (id=%d) was unexpectedly modified:\ngot:  %s\nwant: %s", got.Name, id, got.SettingsJson, wantSettings)
		}
	}
}

func TestLiveAPIImportRound3CredentialBindingEdgeCases(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)

	// 1. Seed existing rows with real stored secrets.
	if _, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Name:         "EscapedIdx",
		Kind:         "torznab",
		Enabled:      1,
		SettingsJson: `{"baseUrl":"https://idx.example.com/a%2Fb","apiPath":"/","apiKey":"real-escaped-idx-key"}`,
		TagsJson:     `[]`,
	}); err != nil {
		t.Fatalf("seed EscapedIdx: %v", err)
	}
	pathClient, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Name:         "PathClient",
		Kind:         "qbittorrent",
		Enabled:      1,
		SettingsJson: `{"host":"https://seedbox.example.com/UserA","port":0,"useSsl":true,"urlBase":"","username":"alice","password":"real-seedbox-password"}`,
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("seed PathClient: %v", err)
	}
	// Seed series-scoped rows so Radarr targets the "(Radarr)" suffixed notifications.
	for _, seed := range []sqlc.CreateNotificationParams{
		{
			Name:         "SharedApprise",
			Kind:         string(domain.NotificationKindApprise),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeSeries),
			TriggersJson: `{"onGrab":true}`,
			SettingsJson: `{"serverUrl":"https://sonarr-apprise.example.com/base","configurationKey":"alerts","authUsername":"sonarr","authPassword":"sonarr-apprise-password"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "SharedApprise (Radarr)",
			Kind:         string(domain.NotificationKindApprise),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeMovie),
			TriggersJson: `{"onGrab":true}`,
			SettingsJson: `{"serverUrl":"https://apprise.example.com/base","configurationKey":"alerts","authUsername":"bot","authPassword":"real-apprise-password"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "EscapedPlex",
			Kind:         string(domain.NotificationKindPlex),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeSeries),
			TriggersJson: `{"onDownload":true}`,
			SettingsJson: `{"host":"https://sonarr-media.example.com/Tenant%2FA","port":0,"useSsl":true,"urlBase":"","authToken":"sonarr-plex-token"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "EscapedPlex (Radarr)",
			Kind:         string(domain.NotificationKindPlex),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeMovie),
			TriggersJson: `{"onDownload":true}`,
			SettingsJson: `{"host":"https://media.example.com/Tenant%2FA","port":0,"useSsl":true,"urlBase":"","authToken":"real-escaped-plex-token"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "EscapedJellyfin",
			Kind:         string(domain.NotificationKindJellyfin),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeSeries),
			TriggersJson: `{"onDownload":true}`,
			SettingsJson: `{"host":"https://sonarr-media.example.com/Lib%2FB","port":0,"useSsl":true,"urlBase":"","apiKey":"sonarr-jellyfin-key"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "EscapedJellyfin (Radarr)",
			Kind:         string(domain.NotificationKindJellyfin),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeMovie),
			TriggersJson: `{"onDownload":true}`,
			SettingsJson: `{"host":"https://media.example.com/Lib%2FB","port":0,"useSsl":true,"urlBase":"","apiKey":"real-escaped-jellyfin-key"}`,
			TagsJson:     `[]`,
		},
	} {
		if _, err := st.WriteQueries().CreateNotification(ctx, seed); err != nil {
			t.Fatalf("seed notification %q: %v", seed.Name, err)
		}
	}

	const testKey = "radarr-round3-binding-key"
	appriseServerURL := "https://apprise.example.com/base#"
	idxBaseURL := "https://idx.example.com/a/b"
	idxPriority := 25
	dcHost := "seedbox.example.com/UserA"
	plexHost := "https://media.example.com/Tenant/A"
	jellyfinHost := "https://media.example.com/Lib/B"
	notifOnUpgrade := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/system/status":
			_, _ = w.Write([]byte(`{"version":"5.10.0","appName":"Radarr"}`))
		case "/api/v3/config/naming", "/api/v3/config/mediamanagement":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v3/blocklist", "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
		case "/api/v3/indexer":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"EscapedIdx","implementation":"Torznab","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":%d,"fields":[
					{"name":"baseUrl","value":%q},
					{"name":"apiPath","value":"/"},
					{"name":"apiKey","value":"********"}
				],"tags":[]}
			]`, idxPriority, idxBaseURL)
		case "/api/v3/downloadclient":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"PathClient","implementation":"QBittorrent","enable":true,"priority":1,"fields":[
					{"name":"host","value":%q},
					{"name":"port","value":0},
					{"name":"useSsl","value":true},
					{"name":"urlBase","value":""},
					{"name":"username","value":"alice"},
					{"name":"password","value":"********"}
				],"tags":[]}
			]`, dcHost)
		case "/api/v3/notification":
			_, _ = fmt.Fprintf(w, `[
				{"id":1,"name":"SharedApprise","implementation":"Apprise","onGrab":true,"onUpgrade":%t,"fields":[
					{"name":"serverUrl","value":%q},
					{"name":"configurationKey","value":"alerts"},
					{"name":"authUsername","value":"bot"},
					{"name":"authPassword","value":"********"}
				],"tags":[]},
				{"id":2,"name":"EscapedPlex","implementation":"PlexServer","onDownload":true,"onUpgrade":%t,"fields":[
					{"name":"host","value":%q},
					{"name":"port","value":0},
					{"name":"useSsl","value":true},
					{"name":"urlBase","value":""},
					{"name":"authToken","value":"********"}
				],"tags":[]},
				{"id":3,"name":"EscapedJellyfin","implementation":"MediaBrowser","onDownload":true,"onUpgrade":%t,"fields":[
					{"name":"host","value":%q},
					{"name":"port","value":0},
					{"name":"useSsl","value":true},
					{"name":"urlBase","value":""},
					{"name":"apiKey","value":"********"}
				],"tags":[]}
			]`, notifOnUpgrade, appriseServerURL, notifOnUpgrade, plexHost, notifOnUpgrade, jellyfinHost)
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	// Phase 1: All 4 mismatched endpoints must be skipped without overwriting stored configs/secrets.
	// - Apprise: empty fragment delimiter ("#") appended to serverUrl
	// - Indexer: escaped "%2F" changed to literal "/" with apiPath="/"
	// - DownloadClient: full URL changed to scheme-less "host/path"
	// - Plex & Jellyfin: escaped "%2F" changed to literal "/" with empty urlBase
	rep1, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("phase 1 live import: %v", err)
	}
	if rep1.Indexers.Updated != 0 || rep1.Indexers.Skipped != 1 {
		t.Fatalf("expected EscapedIdx skipped on %%2F vs / with apiPath=/, got %+v", rep1.Indexers)
	}
	if rep1.DownloadClients.Updated != 0 || rep1.DownloadClients.Skipped != 1 {
		t.Fatalf("expected PathClient skipped on scheme-less host/path, got %+v", rep1.DownloadClients)
	}
	if rep1.Notifications.Updated != 0 || rep1.Notifications.Skipped != 3 {
		t.Fatalf("expected all 3 suffixed notifications skipped, got %+v", rep1.Notifications)
	}

	// Phase 2: Non-empty fragment on Apprise must also fail closed and skip.
	appriseServerURL = "https://apprise.example.com/base#frag"
	rep2, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("phase 2 live import: %v", err)
	}
	if rep2.Notifications.Updated != 0 || rep2.Notifications.Skipped != 3 {
		t.Fatalf("expected non-empty Apprise fragment skipped too, got %+v", rep2.Notifications)
	}

	// Verify stored rows are still untouched with original endpoints and real secrets.
	idxs, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(idxs) != 1 || !strings.Contains(idxs[0].SettingsJson, `a%2Fb`) || !strings.Contains(idxs[0].SettingsJson, `real-escaped-idx-key`) {
		t.Fatalf("EscapedIdx unexpectedly changed: %+v err=%v", idxs, err)
	}
	dcs, err := st.ReadQueries().ListDownloadClients(ctx)
	if err != nil || len(dcs) != 1 || !strings.Contains(dcs[0].SettingsJson, `https://seedbox.example.com/UserA`) || !strings.Contains(dcs[0].SettingsJson, `real-seedbox-password`) {
		t.Fatalf("PathClient unexpectedly changed: %+v err=%v", dcs, err)
	}
	notifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	for _, n := range notifs {
		switch n.Name {
		case "SharedApprise (Radarr)":
			if strings.Contains(n.SettingsJson, "#") || !strings.Contains(n.SettingsJson, "real-apprise-password") {
				t.Fatalf("SharedApprise (Radarr) unexpectedly changed: %s", n.SettingsJson)
			}
		case "EscapedPlex (Radarr)":
			if !strings.Contains(n.SettingsJson, `Tenant%2FA`) || !strings.Contains(n.SettingsJson, "real-escaped-plex-token") {
				t.Fatalf("EscapedPlex (Radarr) unexpectedly changed: %s", n.SettingsJson)
			}
		case "EscapedJellyfin (Radarr)":
			if !strings.Contains(n.SettingsJson, `Lib%2FB`) || !strings.Contains(n.SettingsJson, "real-escaped-jellyfin-key") {
				t.Fatalf("EscapedJellyfin (Radarr) unexpectedly changed: %s", n.SettingsJson)
			}
		}
	}

	// Phase 3: Benign authority canonicalization (host casing, default port, Apprise trailing slash)
	// with matching escaped paths MUST preserve stored secrets and apply non-endpoint updates.
	appriseServerURL = "https://APPRISE.EXAMPLE.COM:443/base/"
	idxBaseURL = "https://IDX.EXAMPLE.COM:443/a%2Fb"
	idxPriority = 10
	dcHost = "https://SEEDBOX.EXAMPLE.COM:443/UserA"
	plexHost = "https://MEDIA.EXAMPLE.COM:443/Tenant%2FA"
	jellyfinHost = "https://MEDIA.EXAMPLE.COM:443/Lib%2FB"
	notifOnUpgrade = true

	rep3, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("phase 3 live import: %v", err)
	}
	if rep3.Indexers.Updated != 1 || rep3.Indexers.Skipped != 0 {
		t.Fatalf("expected EscapedIdx updated on benign canonical match, got %+v", rep3.Indexers)
	}
	if rep3.DownloadClients.Skipped != 0 {
		t.Fatalf("expected PathClient not skipped on benign canonical match, got %+v", rep3.DownloadClients)
	}
	if rep3.Notifications.Updated != 3 || rep3.Notifications.Skipped != 0 {
		t.Fatalf("expected all 3 suffixed notifications updated on benign canonical match, got %+v", rep3.Notifications)
	}

	idxs, err = st.ReadQueries().ListIndexers(ctx)
	if err != nil {
		t.Fatalf("list indexers after phase 3: %v", err)
	}
	if len(idxs) != 1 || !strings.Contains(idxs[0].SettingsJson, `real-escaped-idx-key`) {
		t.Fatalf("EscapedIdx lost stored key after canonical update: %+v", idxs)
	}

	gotDC, err := st.ReadQueries().GetDownloadClient(ctx, pathClient.ID)
	if err != nil {
		t.Fatalf("get PathClient after phase 3: %v", err)
	}
	var gotDCSettings domain.QBittorrentSettings
	if err := json.Unmarshal([]byte(gotDC.SettingsJson), &gotDCSettings); err != nil {
		t.Fatalf("unmarshal PathClient settings: %v", err)
	}
	if gotDCSettings.Password != "real-seedbox-password" {
		t.Fatalf("PathClient lost stored password after canonical update: got %q, settings=%s", gotDCSettings.Password, gotDC.SettingsJson)
	}
	if gotDCSettings.Host != "https://SEEDBOX.EXAMPLE.COM:443/UserA" {
		t.Fatalf("PathClient host not updated after canonical match: got %q, settings=%s", gotDCSettings.Host, gotDC.SettingsJson)
	}

	notifs, err = st.ReadQueries().ListNotifications(ctx)
	if err != nil {
		t.Fatalf("list notifications after phase 3: %v", err)
	}
	notifsByName := make(map[string]sqlc.Notification, len(notifs))
	for _, n := range notifs {
		notifsByName[n.Name] = n
	}
	for name, wantSecret := range map[string]string{
		"SharedApprise (Radarr)":   "real-apprise-password",
		"EscapedPlex (Radarr)":     "real-escaped-plex-token",
		"EscapedJellyfin (Radarr)": "real-escaped-jellyfin-key",
	} {
		n, ok := notifsByName[name]
		if !ok {
			t.Fatalf("expected notification %q to exist after phase 3, got %v", name, notifsByName)
		}
		if !strings.Contains(n.SettingsJson, wantSecret) {
			t.Fatalf("%s lost stored secret %q: %s", name, wantSecret, n.SettingsJson)
		}
		var triggers domain.NotificationTriggers
		if err := json.Unmarshal([]byte(n.TriggersJson), &triggers); err != nil || !triggers.OnUpgrade {
			t.Fatalf("%s did not persist the upgrade trigger, err=%v", name, err)
		}
	}
}

func TestRadarrWebhookHeaderNullMissingAndBlankFields(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)

	const testKey = "webhook-header-test-key"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/system/status":
			_, _ = w.Write([]byte(`{"version":"5.10.0","appName":"Radarr"}`))
		case "/api/v3/config/naming", "/api/v3/config/mediamanagement":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v3/blocklist", "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
		case "/api/v3/notification":
			_, _ = w.Write([]byte(`[
				{
					"id": 1,
					"name": "HeaderEdgeWebhook",
					"implementation": "Webhook",
					"configContract": "WebhookSettings",
					"onGrab": true,
					"fields": [
						{"name": "url", "value": "https://hooks.example.com/notify"},
						{"name": "method", "value": 1},
						{"name": "headers", "value": [
							{"value": "missing-key-should-be-dropped"},
							{"key": null, "value": "null-key-should-be-dropped"},
							{"key": "   ", "value": "blank-key-should-be-dropped"},
							{"key": "X-Missing-Val"},
							{"key": "X-Null-Val", "value": null},
							{"key": "  X-Populated  ", "value": "ok-value"}
						]}
					],
					"tags": []
				}
			]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	rep, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("live import: %v", err)
	}
	if rep.Notifications.Created != 1 {
		t.Fatalf("expected 1 created notification, got %+v", rep.Notifications)
	}

	notifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil {
		t.Fatalf("list notifications: %v", err)
	}
	if len(notifs) != 1 {
		t.Fatalf("expected 1 stored notification, got %d", len(notifs))
	}
	var got domain.WebhookSettings
	if err := json.Unmarshal([]byte(notifs[0].SettingsJson), &got); err != nil {
		t.Fatalf("unmarshal webhook settings: %v", err)
	}
	want := []domain.WebhookHeader{
		{Key: "X-Missing-Val", Value: ""},
		{Key: "X-Null-Val", Value: ""},
		{Key: "X-Populated", Value: "ok-value"},
	}
	if !slices.Equal(got.Headers, want) {
		t.Fatalf("webhook headers mismatch:\ngot:  %+v\nwant: %+v", got.Headers, want)
	}
}

func TestApplySnapshotDoesNotLoadProxyTagsForUnrelatedImport(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)
	if _, err := st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind: string(domain.IndexerProxyKindFlareSolverr), Name: "Existing proxy",
		SettingsJson: `{}`, TagsJson: `{}`,
	}); err != nil {
		t.Fatalf("seed proxy with unusable tags: %v", err)
	}
	app := radarrimport.Snapshot{Tags: []domain.Tag{{ID: 1, Label: "imported tag"}}}
	rep, err := radarrimport.ApplySnapshot(ctx, st, app, radarrimport.Options{})
	if err != nil || rep.Tags.Created != 1 {
		t.Fatalf("unrelated tag import: tags=%+v err=%v", rep.Tags, err)
	}
}

func TestLiveAPIImportRound10CredentialBindingFixes(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)

	// Seed tags and two FlareSolverr indexer proxies for Finding [9].
	tagProxyA, err := st.WriteQueries().CreateTag(ctx, "proxy-a")
	if err != nil {
		t.Fatalf("seed tag proxy-a: %v", err)
	}
	tagProxyB, err := st.WriteQueries().CreateTag(ctx, "proxy-b")
	if err != nil {
		t.Fatalf("seed tag proxy-b: %v", err)
	}
	tagExtra, err := st.WriteQueries().CreateTag(ctx, "other-tag")
	if err != nil {
		t.Fatalf("seed tag other-tag: %v", err)
	}
	if _, err := st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindFlareSolverr),
		Name:         "ProxyA",
		SettingsJson: `{"host":"http://flaresolverr-a:8191","port":8191,"requestTimeout":60}`,
		TagsJson:     fmt.Sprintf("[%d]", tagProxyA.ID),
	}); err != nil {
		t.Fatalf("seed ProxyA: %v", err)
	}
	if _, err := st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindFlareSolverr),
		Name:         "ProxyB",
		SettingsJson: `{"host":"http://flaresolverr-b:8191","port":8191,"requestTimeout":60}`,
		TagsJson:     fmt.Sprintf("[%d]", tagProxyB.ID),
	}); err != nil {
		t.Fatalf("seed ProxyB: %v", err)
	}

	// Seed indexers:
	// - IPv6Idx: IPv6 link-local with case-sensitive zone "Eth0" (Finding [6])
	// - ProxyTorznab & ProxyNewznab: bound to ProxyA via tag proxy-a (Finding [9])
	ipv6Idx, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Name:         "IPv6Idx",
		Kind:         "torznab",
		Enabled:      1,
		SettingsJson: `{"baseUrl":"http://[fe80::1%25Eth0]/api","apiPath":"/","apiKey":"real-ipv6-idx-key"}`,
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("seed IPv6Idx: %v", err)
	}
	proxyTorznab, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Name:         "ProxyTorznab",
		Kind:         "torznab",
		Enabled:      1,
		SettingsJson: `{"baseUrl":"https://torznab.example.com","apiPath":"/api","apiKey":"real-torznab-key"}`,
		TagsJson:     fmt.Sprintf("[%d]", tagProxyA.ID),
	})
	if err != nil {
		t.Fatalf("seed ProxyTorznab: %v", err)
	}
	proxyNewznab, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Name:         "ProxyNewznab",
		Kind:         "newznab",
		Enabled:      1,
		SettingsJson: `{"baseUrl":"https://newznab.example.com","apiPath":"/api","apiKey":"real-newznab-key"}`,
		TagsJson:     fmt.Sprintf("[%d]", tagProxyA.ID),
	})
	if err != nil {
		t.Fatalf("seed ProxyNewznab: %v", err)
	}

	// Seed download client for Finding [7] (embedded userinfo in host URL is ignored at runtime).
	userinfoDC, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Name:         "UserInfoDC",
		Kind:         "qbittorrent",
		Enabled:      1,
		SettingsJson: `{"host":"https://seedbox.example.com/UserA","port":0,"useSsl":true,"urlBase":"","username":"alice","password":"real-userinfo-dc-pass"}`,
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("seed UserInfoDC: %v", err)
	}

	// Seed series-scoped base notifications + movie-scoped "(Radarr)" notifications
	// so Radarr live import targets the "(Radarr)" rows on update (Findings [3], [6], [8]):
	// - IPv6Webhook (Radarr): IPv6 zone "Eth0" (Finding [6])
	// - ZeroPortPlex (Radarr): http://plex.local without explicit :0 (Finding [8])
	// - EscapedBasePlex (Radarr): https://media.example.com/a%2Fb + urlBase "plex" (Finding [3])
	for _, baseSeed := range []sqlc.CreateNotificationParams{
		{
			Name:         "IPv6Webhook",
			Kind:         string(domain.NotificationKindWebhook),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeSeries),
			TriggersJson: `{"onGrab":true}`,
			SettingsJson: `{"url":"https://sonarr-hook.example.com","method":"POST"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "ZeroPortPlex",
			Kind:         string(domain.NotificationKindPlex),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeSeries),
			TriggersJson: `{"onGrab":true}`,
			SettingsJson: `{"host":"http://sonarr-plex.local","port":32400,"useSsl":false,"authToken":"sonarr-token"}`,
			TagsJson:     `[]`,
		},
		{
			Name:         "EscapedBasePlex",
			Kind:         string(domain.NotificationKindPlex),
			Enabled:      1,
			MediaScope:   string(domain.MediaTypeSeries),
			TriggersJson: `{"onGrab":true}`,
			SettingsJson: `{"host":"https://sonarr-media.example.com","port":0,"useSsl":true,"authToken":"sonarr-token"}`,
			TagsJson:     `[]`,
		},
	} {
		if _, err := st.WriteQueries().CreateNotification(ctx, baseSeed); err != nil {
			t.Fatalf("seed base notification %s: %v", baseSeed.Name, err)
		}
	}
	ipv6Webhook, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Name:         "IPv6Webhook (Radarr)",
		Kind:         string(domain.NotificationKindWebhook),
		Enabled:      1,
		MediaScope:   string(domain.MediaTypeMovie),
		TriggersJson: `{"onGrab":true}`,
		SettingsJson: `{"url":"http://[fe80::1%25Eth0]/hook","method":"POST","username":"hookuser","password":"real-ipv6-hook-pass"}`,
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("seed IPv6Webhook (Radarr): %v", err)
	}
	zeroPortPlex, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Name:         "ZeroPortPlex (Radarr)",
		Kind:         string(domain.NotificationKindPlex),
		Enabled:      1,
		MediaScope:   string(domain.MediaTypeMovie),
		TriggersJson: `{"onGrab":true}`,
		SettingsJson: `{"host":"http://plex.local","port":0,"useSsl":false,"authToken":"real-zeroport-plex-token","updateLibrary":true}`,
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("seed ZeroPortPlex (Radarr): %v", err)
	}
	escapedBasePlex, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Name:         "EscapedBasePlex (Radarr)",
		Kind:         string(domain.NotificationKindPlex),
		Enabled:      1,
		MediaScope:   string(domain.MediaTypeMovie),
		TriggersJson: `{"onGrab":true}`,
		SettingsJson: `{"host":"https://media.example.com/a%2Fb","port":0,"useSsl":true,"urlBase":"plex","authToken":"real-escaped-base-plex-token","updateLibrary":true}`,
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("seed EscapedBasePlex (Radarr): %v", err)
	}

	const testKey = "round10-test-key"
	var (
		ipv6IdxURL      string
		ipv6WebhookURL  string
		proxyTagIDs     string
		dcHost          string
		zeroPortPlexURL string
		escapedPlexHost string
		notifOnUpgrade  bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/system/status":
			_, _ = w.Write([]byte(`{"version":"5.10.0","appName":"Radarr"}`))
		case "/api/v3/config/naming", "/api/v3/config/mediamanagement":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v3/blocklist", "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
		case "/api/v3/tag":
			_, _ = w.Write([]byte(`[
				{"id": 101, "label": "proxy-a"},
				{"id": 102, "label": "proxy-b"},
				{"id": 103, "label": "other-tag"}
			]`))
		case "/api/v3/indexer":
			_, _ = fmt.Fprintf(w, `[
				{
					"id": 1,
					"name": "IPv6Idx",
					"implementation": "Torznab",
					"configContract": "TorznabSettings",
					"enableRss": true,
					"enableAutomaticSearch": true,
					"priority": 15,
					"fields": [
						{"name": "baseUrl", "value": %q},
						{"name": "apiPath", "value": "/"},
						{"name": "apiKey", "value": "********"}
					],
					"tags": []
				},
				{
					"id": 2,
					"name": "ProxyTorznab",
					"implementation": "Torznab",
					"configContract": "TorznabSettings",
					"enableRss": true,
					"enableAutomaticSearch": true,
					"priority": 15,
					"fields": [
						{"name": "baseUrl", "value": "https://torznab.example.com"},
						{"name": "apiPath", "value": "/api"},
						{"name": "apiKey", "value": "********"}
					],
					"tags": %s
				},
				{
					"id": 3,
					"name": "ProxyNewznab",
					"implementation": "Newznab",
					"configContract": "NewznabSettings",
					"enableRss": true,
					"enableAutomaticSearch": true,
					"priority": 15,
					"fields": [
						{"name": "baseUrl", "value": "https://newznab.example.com"},
						{"name": "apiPath", "value": "/api"},
						{"name": "apiKey", "value": "********"}
					],
					"tags": %s
				}
			]`, ipv6IdxURL, proxyTagIDs, proxyTagIDs)
		case "/api/v3/downloadclient":
			_, _ = fmt.Fprintf(w, `[
				{
					"id": 10,
					"name": "UserInfoDC",
					"implementation": "QBittorrent",
					"configContract": "QBittorrentSettings",
					"enable": true,
					"priority": 2,
					"fields": [
						{"name": "host", "value": %q},
						{"name": "port", "value": 0},
						{"name": "useSsl", "value": true},
						{"name": "urlBase", "value": ""},
						{"name": "username", "value": "alice"},
						{"name": "password", "value": "********"}
					],
					"tags": []
				}
			]`, dcHost)
		case "/api/v3/notification":
			_, _ = fmt.Fprintf(w, `[
				{
					"id": 20,
					"name": "IPv6Webhook",
					"implementation": "Webhook",
					"configContract": "WebhookSettings",
					"onGrab": true,
					"onUpgrade": %t,
					"fields": [
						{"name": "url", "value": %q},
						{"name": "method", "value": 1},
						{"name": "username", "value": "hookuser"},
						{"name": "password", "value": "********"}
					],
					"tags": []
				},
				{
					"id": 21,
					"name": "ZeroPortPlex",
					"implementation": "PlexServer",
					"configContract": "PlexServerSettings",
					"onGrab": true,
					"onUpgrade": %t,
					"fields": [
						{"name": "host", "value": %q},
						{"name": "port", "value": 0},
						{"name": "useSsl", "value": false},
						{"name": "authToken", "value": "********"},
						{"name": "updateLibrary", "value": true}
					],
					"tags": []
				},
				{
					"id": 22,
					"name": "EscapedBasePlex",
					"implementation": "PlexServer",
					"configContract": "PlexServerSettings",
					"onGrab": true,
					"onUpgrade": %t,
					"fields": [
						{"name": "host", "value": %q},
						{"name": "port", "value": 0},
						{"name": "useSsl", "value": true},
						{"name": "urlBase", "value": "plex"},
						{"name": "authToken", "value": "********"},
						{"name": "updateLibrary", "value": true}
					],
					"tags": []
				}
			]`, notifOnUpgrade, ipv6WebhookURL, notifOnUpgrade, zeroPortPlexURL, notifOnUpgrade, escapedPlexHost)
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	// Phase 1: Every dangerous mismatch must be rejected (skipped) while embedded userinfo
	// in download client host URL matches the runtime-equivalent endpoint (Finding [7]).
	// - IPv6Idx & IPv6Webhook: zone case mismatch "Eth0" vs "eth0" (Finding [6])
	// - ProxyTorznab & ProxyNewznab: tag switch from proxy-a -> proxy-b changes resolved proxy (Finding [9])
	// - ZeroPortPlex: explicit :0 port vs implicit default port (Finding [8])
	// - EscapedBasePlex: /a/b + urlBase "plex" vs /a%2Fb + urlBase "plex" (Finding [3])
	// - UserInfoDC: embedded userinfo https://ignored:pass@seedbox.example.com/UserA matches (Finding [7])
	ipv6IdxURL = "http://[fe80::1%25eth0]/api"
	ipv6WebhookURL = "http://[fe80::1%25eth0]/hook"
	proxyTagIDs = "[102]"
	dcHost = "https://ignored:pass@seedbox.example.com/UserA"
	zeroPortPlexURL = "http://plex.local:0"
	escapedPlexHost = "https://media.example.com/a/b"
	notifOnUpgrade = true

	rep1, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("phase 1 live import: %v", err)
	}
	if rep1.Indexers.Skipped != 3 || rep1.Indexers.Updated != 0 {
		t.Fatalf("expected all 3 indexers skipped in phase 1, got %+v (warnings=%v)", rep1.Indexers, rep1.Warnings)
	}
	if rep1.Notifications.Skipped != 3 || rep1.Notifications.Updated != 0 {
		t.Fatalf("expected all 3 notifications skipped in phase 1, got %+v (warnings=%v)", rep1.Notifications, rep1.Warnings)
	}
	if rep1.DownloadClients.Skipped != 0 || rep1.DownloadClients.Updated != 1 {
		t.Fatalf("expected UserInfoDC updated when only ignored embedded userinfo differs, got %+v (warnings=%v)", rep1.DownloadClients, rep1.Warnings)
	}

	var proxyWarnings int
	for _, w := range rep1.Warnings {
		if strings.Contains(w, "indexer proxy") {
			proxyWarnings++
		}
	}
	if proxyWarnings != 2 {
		t.Fatalf("expected 2 indexer proxy conflict warnings (Torznab + Newznab), got %d: %v", proxyWarnings, rep1.Warnings)
	}

	// Verify rejected rows kept their exact original settings and tags.
	for _, tc := range []struct {
		id       int64
		name     string
		wantJSON string
		wantTags string
	}{
		{ipv6Idx.ID, "IPv6Idx", ipv6Idx.SettingsJson, `[]`},
		{proxyTorznab.ID, "ProxyTorznab", proxyTorznab.SettingsJson, fmt.Sprintf("[%d]", tagProxyA.ID)},
		{proxyNewznab.ID, "ProxyNewznab", proxyNewznab.SettingsJson, fmt.Sprintf("[%d]", tagProxyA.ID)},
	} {
		got, err := st.ReadQueries().GetIndexer(ctx, tc.id)
		if err != nil {
			t.Fatalf("get indexer %s: %v", tc.name, err)
		}
		if got.SettingsJson != tc.wantJSON || got.TagsJson != tc.wantTags {
			t.Fatalf("rejected indexer %s was mutated: settings=%s tags=%s", tc.name, got.SettingsJson, got.TagsJson)
		}
	}
	for _, want := range []sqlc.Notification{ipv6Webhook, zeroPortPlex, escapedBasePlex} {
		got, err := st.ReadQueries().GetNotification(ctx, want.ID)
		if err != nil {
			t.Fatalf("get notification %s: %v", want.Name, err)
		}
		if got.SettingsJson != want.SettingsJson || got.TriggersJson != want.TriggersJson {
			t.Fatalf("rejected notification %s changed settings or triggers", want.Name)
		}
	}

	// Verify UserInfoDC updated its host and preserved its stored password.
	gotDC, err := st.ReadQueries().GetDownloadClient(ctx, userinfoDC.ID)
	if err != nil {
		t.Fatalf("get UserInfoDC: %v", err)
	}
	var gotDCSettings domain.QBittorrentSettings
	if err := json.Unmarshal([]byte(gotDC.SettingsJson), &gotDCSettings); err != nil {
		t.Fatalf("unmarshal UserInfoDC settings: %v", err)
	}
	if gotDCSettings.Password != "real-userinfo-dc-pass" || gotDCSettings.Host != dcHost {
		t.Fatalf("UserInfoDC mismatch after update: %+v", gotDCSettings)
	}

	// Phase 2: Benign equivalent updates MUST succeed and preserve stored secrets:
	// - IPv6Idx & IPv6Webhook: same case-sensitive zone "Eth0" with uppercase IPv6 hex + explicit default :80 (Finding [6])
	// - ProxyTorznab & ProxyNewznab: adding extra tag "other-tag" keeps resolved proxy ProxyA (Finding [9])
	// - ZeroPortPlex & EscapedBasePlex: matching endpoints (Findings [3], [8])
	ipv6IdxURL = "http://[FE80::1%25Eth0]:80/api"
	ipv6WebhookURL = "http://[FE80::1%25Eth0]:80/hook"
	proxyTagIDs = "[101, 103]"
	zeroPortPlexURL = "http://PLEX.LOCAL:80"
	escapedPlexHost = "https://MEDIA.EXAMPLE.COM:443/a%2Fb"

	rep2, err := radarrimport.Import(ctx, st, radarrimport.Options{
		URL:    srv.URL,
		APIKey: testKey,
	})
	if err != nil {
		t.Fatalf("phase 2 live import: %v", err)
	}
	if rep2.Indexers.Updated != 3 || rep2.Indexers.Skipped != 0 {
		t.Fatalf("expected all 3 indexers updated in phase 2, got %+v (warnings=%v)", rep2.Indexers, rep2.Warnings)
	}
	if rep2.Notifications.Updated != 3 || rep2.Notifications.Skipped != 0 {
		t.Fatalf("expected all 3 notifications updated in phase 2, got %+v (warnings=%v)", rep2.Notifications, rep2.Warnings)
	}

	// Verify stored secrets survived and tags updated on proxy-bound indexers.
	for _, tc := range []struct {
		id         int64
		name       string
		wantSecret string
		wantExtra  bool
	}{
		{ipv6Idx.ID, "IPv6Idx", "real-ipv6-idx-key", false},
		{proxyTorznab.ID, "ProxyTorznab", "real-torznab-key", true},
		{proxyNewznab.ID, "ProxyNewznab", "real-newznab-key", true},
	} {
		got, err := st.ReadQueries().GetIndexer(ctx, tc.id)
		if err != nil {
			t.Fatalf("get indexer %s after phase 2: %v", tc.name, err)
		}
		if !strings.Contains(got.SettingsJson, tc.wantSecret) {
			t.Fatalf("%s lost secret after phase 2: %s", tc.name, got.SettingsJson)
		}
		if tc.wantExtra {
			var tags []int64
			if err := json.Unmarshal([]byte(got.TagsJson), &tags); err != nil {
				t.Fatalf("unmarshal tags for %s: %v", tc.name, err)
			}
			if len(tags) != 2 || !slices.Contains(tags, tagProxyA.ID) || !slices.Contains(tags, tagExtra.ID) {
				t.Fatalf("%s expected tags [%d %d], got %v", tc.name, tagProxyA.ID, tagExtra.ID, tags)
			}
		}
	}
	for _, tc := range []struct {
		id         int64
		name       string
		wantSecret string
	}{
		{ipv6Webhook.ID, "IPv6Webhook", "real-ipv6-hook-pass"},
		{zeroPortPlex.ID, "ZeroPortPlex", "real-zeroport-plex-token"},
		{escapedBasePlex.ID, "EscapedBasePlex", "real-escaped-base-plex-token"},
	} {
		got, err := st.ReadQueries().GetNotification(ctx, tc.id)
		if err != nil {
			t.Fatalf("get notification %s after phase 2: %v", tc.name, err)
		}
		if !strings.Contains(got.SettingsJson, tc.wantSecret) {
			t.Fatalf("%s lost secret after phase 2: %s", tc.name, got.SettingsJson)
		}
	}
}

func TestApplySnapshotImportsLiteralDatabasePasswordAndKeepsTVCategory(t *testing.T) {
	for _, source := range []string{"sqlite_db", "backup_zip"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			st := openTempStore(t)
			kind := domain.DownloadClientKindQBittorrent
			if _, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
				Name: "qBit", Kind: string(kind), SettingsJson: `{"host":"seedbox.example","port":8080,"password":"saved-password","tvCategory":"series"}`, TagsJson: `[]`,
			}); err != nil {
				t.Fatal(err)
			}
			snap := radarrimport.Snapshot{Source: source, DownloadClients: []domain.DownloadClientConfig{{
				Name: "qBit", Kind: kind, Settings: domain.QBittorrentSettings{Host: "seedbox.example", Port: 8080, Password: "********"},
			}}}
			rep, err := radarrimport.ApplySnapshot(ctx, st, snap, radarrimport.Options{})
			if err != nil || rep.DownloadClients.Updated != 1 {
				t.Fatalf("literal database password update: counts=%+v err=%v", rep.DownloadClients, err)
			}
			rows, err := st.ReadQueries().ListDownloadClients(ctx)
			if err != nil || len(rows) != 1 {
				t.Fatalf("expected one download client, count=%d err=%v", len(rows), err)
			}
			var settings domain.QBittorrentSettings
			if err := json.Unmarshal([]byte(rows[0].SettingsJson), &settings); err != nil || settings.Password != "********" || settings.TVCategory != "series" {
				t.Fatalf("literal password or TV category not persisted, err=%v", err)
			}
		})
	}
}

func TestApplySnapshotReportsOnlyUnresolvedMasksAndKeepsSeriesNotification(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)
	plex := domain.PlexSettings{Host: "plex.example", Port: 32400, AuthToken: "saved-token", UpdateLibrary: true}
	settingsJSON, err := json.Marshal(plex)
	if err != nil {
		t.Fatal(err)
	}
	series, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Name: "Shared Plex", Kind: string(domain.NotificationKindPlex), Enabled: 1, MediaScope: string(domain.MediaTypeSeries),
		SettingsJson: string(settingsJSON), TriggersJson: `{"onSeriesAdded":true}`, TagsJson: `[]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Name: "Saved indexer", Kind: string(domain.IndexerKindNewznab), TagsJson: `[]`,
		SettingsJson: `{"baseUrl":"https://indexer.example","apiKey":"saved-key"}`,
	}); err != nil {
		t.Fatal(err)
	}
	plex.AuthToken = "********"
	snap := radarrimport.Snapshot{
		Source: "live_api",
		Indexers: []domain.IndexerConfig{{
			Name: "Saved indexer", Kind: domain.IndexerKindNewznab,
			Settings: domain.NewznabSettings{BaseURL: "https://indexer.example", APIKey: "********"},
		}},
		Notifications: []domain.NotificationConfig{{
			Name: "Shared Plex", Kind: domain.NotificationKindPlex, Settings: plex,
			Triggers: domain.NotificationTriggers{OnUpgrade: true}, Enabled: true,
		}},
		MaskedSecretProviders: []radarrimport.MaskedCredentialProvider{
			{Kind: "indexer", Name: "Saved indexer", MaskedFields: []string{"apiKey"}},
			{Kind: "notification", Name: "Shared Plex", MaskedFields: []string{"authToken"}},
		},
	}
	for _, dryRun := range []bool{true, false} {
		rep, err := radarrimport.ApplySnapshot(ctx, st, snap, radarrimport.Options{DryRun: dryRun})
		if err != nil || rep.Notifications.Created != 1 || rep.Notifications.Updated != 0 || len(rep.MaskedSecretProviders) != 2 || len(rep.UnresolvedSecretProviders) != 1 {
			t.Fatalf("dryRun=%t: unexpected reconciliation outcome: report=%+v err=%v", dryRun, rep, err)
		}
		unresolved := rep.UnresolvedSecretProviders[0]
		if unresolved.Name != "Shared Plex (Radarr)" || !slices.Equal(unresolved.MaskedFields, []string{"authToken"}) {
			t.Fatalf("dryRun=%t: wrong re-entry instructions: %+v", dryRun, unresolved)
		}
		if text := radarrimport.FormatReportText(rep); strings.Contains(text, "Saved indexer") || !strings.Contains(text, unresolved.Name) {
			t.Fatalf("dryRun=%t: CLI reports the wrong providers needing credentials", dryRun)
		}
		rows, err := st.ReadQueries().ListNotifications(ctx)
		if err != nil || len(rows) == 0 {
			t.Fatalf("dryRun=%t: notifications readback failed: %v", dryRun, err)
		}
		byName := make(map[string]sqlc.Notification, len(rows))
		for _, row := range rows {
			byName[row.Name] = row
		}
		if byName[series.Name] != series {
			t.Fatalf("dryRun=%t: stored series notification changed", dryRun)
		}
		alt, exists := byName[unresolved.Name]
		if exists != !dryRun || (exists && alt.MediaScope != string(domain.MediaTypeMovie)) {
			t.Fatalf("dryRun=%t: wrong state for movie notification, exists=%t scope=%q", dryRun, exists, alt.MediaScope)
		}
	}
}
