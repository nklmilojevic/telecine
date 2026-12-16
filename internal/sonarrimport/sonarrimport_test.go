package sonarrimport_test

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	_ "modernc.org/sqlite"
)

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

func openTempStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "telecine.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, dbPath
}

type tableRowCounts struct {
	RootFolders            int
	Tags                   int
	QualityDefinitions     int
	CustomFormats          int
	QualityProfiles        int
	Movies                 int
	MovieAltTitles         int
	MovieTags              int
	MovieFiles             int
	Series                 int
	Seasons                int
	SeriesAltTitles        int
	SeriesTags             int
	EpisodeFiles           int
	Episodes               int
	SeriesImportExclusions int
	SeriesBlocklist        int
	Indexers               int
	DownloadClients        int
	Notifications          int
	Blocklist              int
	History                int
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
		RootFolders:            count("root_folders"),
		Tags:                   count("tags"),
		QualityDefinitions:     count("quality_definitions"),
		CustomFormats:          count("custom_formats"),
		QualityProfiles:        count("quality_profiles"),
		Movies:                 count("movies"),
		MovieAltTitles:         count("movie_alt_titles"),
		MovieTags:              count("movie_tags"),
		MovieFiles:             count("movie_files"),
		Series:                 count("series"),
		Seasons:                count("seasons"),
		SeriesAltTitles:        count("series_alt_titles"),
		SeriesTags:             count("series_tags"),
		EpisodeFiles:           count("episode_files"),
		Episodes:               count("episodes"),
		SeriesImportExclusions: count("series_import_exclusions"),
		SeriesBlocklist:        count("series_blocklist"),
		Indexers:               count("indexers"),
		DownloadClients:        count("download_clients"),
		Notifications:          count("notifications"),
		Blocklist:              count("blocklist"),
		History:                count("history"),
	}
}

func buildSyntheticSonarrV4Fixture(t *testing.T) (dbPath string, configXMLPath string, zipPath string) {
	t.Helper()
	return buildSyntheticSonarrV4FixtureAt(t, "/data/tv")
}

// buildSyntheticSonarrV4FixtureAt is buildSyntheticSonarrV4Fixture with the
// series root folder, and so the series and its file, at tvRoot.
func buildSyntheticSonarrV4FixtureAt(t *testing.T, tvRoot string) (dbPath string, configXMLPath string, zipPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "sonarr.db")
	configXMLPath = filepath.Join(dir, "config.xml")
	zipPath = filepath.Join(dir, "sonarr_backup_v4.0_test.zip")

	cfgXML := `<Config><ApiKey>sonarr-v4-test-key-0123456789abcdef</ApiKey><Port>8989</Port><UrlBase>/sonarr</UrlBase></Config>`
	if err := os.WriteFile(configXMLPath, []byte(cfgXML), 0o600); err != nil {
		t.Fatalf("write config.xml: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open synthetic sonarr.db: %v", err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE NamingConfig (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	RenameEpisodes INTEGER NOT NULL,
	ReplaceIllegalCharacters INTEGER NOT NULL,
	ColonReplacementFormat INTEGER NOT NULL,
	CustomColonReplacementFormat TEXT,
	MultiEpisodeStyle INTEGER NOT NULL,
	StandardEpisodeFormat TEXT,
	DailyEpisodeFormat TEXT,
	AnimeEpisodeFormat TEXT,
	SeriesFolderFormat TEXT,
	SeasonFolderFormat TEXT,
	SpecialsFolderFormat TEXT
);
CREATE TABLE QualityDefinitions (Id INTEGER PRIMARY KEY AUTOINCREMENT, Quality INTEGER NOT NULL, Title TEXT NOT NULL, MinSize NUMERIC, MaxSize NUMERIC, PreferredSize NUMERIC);
CREATE TABLE CustomFormats (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Specifications TEXT NOT NULL, IncludeCustomFormatWhenRenaming INTEGER NOT NULL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, FormatItems TEXT NOT NULL, UpgradeAllowed INTEGER, MinFormatScore INTEGER NOT NULL, CutoffFormatScore INTEGER NOT NULL, MinUpgradeFormatScore INTEGER NOT NULL DEFAULT 1);
CREATE TABLE ImportListExclusions (Id INTEGER PRIMARY KEY AUTOINCREMENT, TvdbId INTEGER NOT NULL, Title TEXT NOT NULL);
CREATE TABLE SceneMappings (Id INTEGER PRIMARY KEY AUTOINCREMENT, Title TEXT NOT NULL, SearchTerm TEXT NOT NULL, TvdbId INTEGER NOT NULL, SeasonNumber INTEGER, SceneSeasonNumber INTEGER, Type TEXT);
CREATE TABLE Series (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	TvdbId INTEGER NOT NULL,
	TvRageId INTEGER NOT NULL DEFAULT 0,
	ImdbId TEXT,
	TvMazeId INTEGER NOT NULL DEFAULT 0,
	TmdbId INTEGER NOT NULL DEFAULT 0,
	Title TEXT NOT NULL,
	TitleSlug TEXT,
	CleanTitle TEXT,
	SortTitle TEXT,
	Status INTEGER NOT NULL,
	Overview TEXT,
	AirTime TEXT,
	Monitored INTEGER NOT NULL,
	QualityProfileId INTEGER NOT NULL,
	SeasonFolder INTEGER NOT NULL,
	SeriesType INTEGER NOT NULL,
	Network TEXT,
	Path TEXT NOT NULL,
	RootFolderPath TEXT,
	Year INTEGER NOT NULL,
	FirstAired DATETIME,
	LastInfoSync DATETIME,
	Runtime INTEGER NOT NULL,
	Images TEXT NOT NULL,
	Genres TEXT,
	Tags TEXT,
	Added DATETIME,
	Ratings TEXT,
	Certification TEXT,
	UseSceneNumbering INTEGER NOT NULL,
	OriginalLanguage INTEGER NOT NULL DEFAULT 1,
	Seasons TEXT NOT NULL,
	AlternateTitles TEXT
);
CREATE TABLE EpisodeFiles (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	SeriesId INTEGER NOT NULL,
	SeasonNumber INTEGER NOT NULL,
	RelativePath TEXT NOT NULL,
	Size INTEGER NOT NULL,
	DateAdded DATETIME NOT NULL,
	OriginalFilePath TEXT,
	SceneName TEXT,
	ReleaseGroup TEXT,
	Quality TEXT NOT NULL,
	Languages TEXT NOT NULL,
	MediaInfo TEXT,
	IndexerFlags INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE Episodes (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	SeriesId INTEGER NOT NULL,
	TvdbId INTEGER NOT NULL,
	EpisodeFileId INTEGER NOT NULL DEFAULT 0,
	SeasonNumber INTEGER NOT NULL,
	EpisodeNumber INTEGER NOT NULL,
	AbsoluteEpisodeNumber INTEGER,
	SceneSeasonNumber INTEGER,
	SceneEpisodeNumber INTEGER,
	SceneAbsoluteEpisodeNumber INTEGER,
	Title TEXT,
	Overview TEXT,
	AirDate TEXT,
	AirDateUtc DATETIME,
	Runtime INTEGER NOT NULL DEFAULT 0,
	Monitored INTEGER NOT NULL,
	FinaleType TEXT
);
CREATE TABLE Indexers (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, EnableRss INTEGER, EnableAutomaticSearch INTEGER, EnableInteractiveSearch INTEGER NOT NULL, Priority INTEGER NOT NULL DEFAULT 25, Tags TEXT);
CREATE TABLE DownloadClients (Id INTEGER PRIMARY KEY AUTOINCREMENT, Enable INTEGER NOT NULL, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT NOT NULL, Priority INTEGER NOT NULL DEFAULT 1, RemoveCompletedDownloads INTEGER NOT NULL DEFAULT 1, RemoveFailedDownloads INTEGER NOT NULL DEFAULT 1, Tags TEXT);
CREATE TABLE Notifications (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	Name TEXT NOT NULL,
	OnGrab INTEGER NOT NULL,
	OnDownload INTEGER NOT NULL,
	Settings TEXT NOT NULL,
	Implementation TEXT NOT NULL,
	ConfigContract TEXT,
	OnUpgrade INTEGER,
	Tags TEXT,
	OnRename INTEGER NOT NULL,
	OnSeriesAdd INTEGER NOT NULL DEFAULT 0,
	OnSeriesDelete INTEGER NOT NULL DEFAULT 0,
	OnEpisodeFileDelete INTEGER NOT NULL DEFAULT 0,
	OnEpisodeFileDeleteForUpgrade INTEGER NOT NULL DEFAULT 0,
	OnHealthIssue INTEGER NOT NULL,
	IncludeHealthWarnings INTEGER NOT NULL,
	OnHealthRestored INTEGER NOT NULL DEFAULT 0,
	OnApplicationUpdate INTEGER NOT NULL DEFAULT 0,
	OnManualInteractionRequired INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE Blocklist (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, EpisodeIds TEXT NOT NULL, SourceTitle TEXT NOT NULL, Quality TEXT NOT NULL, Date DATETIME NOT NULL, PublishedDate DATETIME, Protocol INTEGER, Indexer TEXT, Message TEXT, TorrentInfoHash TEXT, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL DEFAULT 0);
CREATE TABLE History (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, EpisodeId INTEGER NOT NULL DEFAULT 0, SourceTitle TEXT NOT NULL, Date DATETIME NOT NULL, Quality TEXT NOT NULL, Data TEXT NOT NULL, EventType INTEGER, DownloadId TEXT, Languages TEXT NOT NULL);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("exec ddl: %v", err)
	}

	stmts := []string{
		`INSERT INTO RootFolders (Id, Path) VALUES (1, '/data/tv/')`,
		`INSERT INTO Tags (Id, Label) VALUES (10, 'Anime'), (20, 'HDR')`,
		`INSERT INTO NamingConfig (Id, RenameEpisodes, ReplaceIllegalCharacters, ColonReplacementFormat, CustomColonReplacementFormat, MultiEpisodeStyle, StandardEpisodeFormat, DailyEpisodeFormat, AnimeEpisodeFormat, SeriesFolderFormat, SeasonFolderFormat, SpecialsFolderFormat) VALUES (1, 1, 1, 5, ' - ', 4, '{Series Title} - S{season:00}E{episode:00}', '{Series Title} - {Air-Date}', '{Series Title} - {absolute:000}', '{Series Title} ({Series Year})', 'Season {season:00}', 'Specials')`,
		`INSERT INTO QualityDefinitions (Id, Quality, Title, MinSize, MaxSize, PreferredSize) VALUES (1, 3, 'WEBDL-1080p', 2.0, 100.0, 95.0)`,
		`INSERT INTO CustomFormats (Id, Name, Specifications, IncludeCustomFormatWhenRenaming) VALUES (42, 'Sonarr-WEB-1080p', '[{"type":"SourceSpecification","body":{"name":"Web","value":3,"negate":false,"required":true}},{"type":"ResolutionSpecification","body":{"name":"1080p","value":1080,"negate":false,"required":true}},{"type":"ReleaseTitleSpecification","body":{"name":"Subs","value":"Multi","negate":false,"required":false}}]', 1)`,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore) VALUES (7, 'TV-1080p', 3, '[{"quality":3,"items":[],"allowed":true}]', 1, '[{"format":42,"score":100}]', 1, 0, 100, 1)`,
		`INSERT INTO ImportListExclusions (Id, TvdbId, Title) VALUES (1, 999001, 'Excluded Show')`,
		`INSERT INTO SceneMappings (Id, Title, SearchTerm, TvdbId, SeasonNumber, SceneSeasonNumber, Type) VALUES (1, 'Frieren Alt', 'frierenalt', 424536, 1, 1, 'Sonarr')`,
		`INSERT INTO Series (Id, TvdbId, ImdbId, TvMazeId, TmdbId, Title, TitleSlug, CleanTitle, SortTitle, Status, Overview, AirTime, Monitored, QualityProfileId, SeasonFolder, SeriesType, Network, Path, RootFolderPath, Year, FirstAired, LastInfoSync, Runtime, Images, Genres, Tags, Added, Ratings, Certification, UseSceneNumbering, OriginalLanguage, Seasons, AlternateTitles) VALUES (11, 424536, 'tt22248376', 65432, 209867, 'Frieren: Beyond Journey''s End', 'frieren-beyond-journeys-end', 'frierenbeyondjourneysend', 'frieren beyond journeys end', 0, 'An elf mage journeys onward.', '23:00', 1, 7, 1, 2, 'Nippon TV', '/data/tv/Frieren', '/data/tv', 2023, '2023-09-29', '2024-03-25 10:00:00Z', 24, '[{"coverType":"poster","remoteUrl":"https://artworks.thetvdb.com/poster.jpg"}]', '["Animation","Fantasy"]', '[10]', '2023-10-01 00:00:00Z', '{"votes":500,"value":9.1}', 'TV-14', 1, 8, '[{"seasonNumber":0,"monitored":false},{"seasonNumber":1,"monitored":true}]', '[{"title":"Sousou no Frieren","seasonNumber":1}]')`,
		`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, OriginalFilePath, SceneName, ReleaseGroup, Quality, Languages, MediaInfo, IndexerFlags) VALUES (88, 11, 1, 'Season 01/Frieren - S01E01.mkv', 987654321, '2024-01-02 12:00:00Z', '/downloads/Frieren.S01E01.1080p.WEB-DL.mkv', 'Frieren.S01E01.1080p.WEB-DL-SubsPlease', 'SubsPlease', '{"quality":3,"revision":{"version":1,"real":0,"isRepack":false}}', '[8]', '{"schemaRevision":16,"videoFormat":"hevc","videoHdrFormat":"hdr10","width":1920,"height":1080,"runTime":"00:24:00","primaryAudioStream":{"language":"jpn","format":"eac3","profile":"Dolby Digital Plus + Dolby Atmos","channels":6},"audioStreams":[{"language":"jpn","format":"eac3","profile":"Dolby Digital Plus + Dolby Atmos","channels":6}],"subtitleStreams":[{"language":"eng","format":"ass"}]}', 1)`,
		`INSERT INTO Episodes (Id, SeriesId, TvdbId, EpisodeFileId, SeasonNumber, EpisodeNumber, AbsoluteEpisodeNumber, SceneSeasonNumber, SceneEpisodeNumber, SceneAbsoluteEpisodeNumber, Title, Overview, AirDate, AirDateUtc, Runtime, Monitored, FinaleType) VALUES (101, 11, 9001, 88, 1, 1, 1, 1, 1, 1, 'The Journey''s End', 'Episode 1 overview', '2023-09-29', '2023-09-29 14:00:00Z', 24, 1, ''), (102, 11, 9002, 0, 1, 2, 2, 1, 2, 2, 'It Didn''t Have to Be Magic...', 'Episode 2 overview', '2023-09-29', '2023-09-29 14:30:00Z', 24, 1, 'midseason')`,
		`INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, EnableRss, EnableAutomaticSearch, EnableInteractiveSearch, Priority, Tags) VALUES (1, 'TVTorznab', 'Torznab', '{"baseUrl":"http://prowlarr:9696/2/","apiPath":"/api","apiKey":"idx-secret","categories":[5000,5070],"minimumSeeders":2,"seedCriteria":{"seedRatio":1.2,"seedTime":720}}', 'TorznabSettings', 1, 1, 1, 25, '[10]'), (2, 'SkipIdx', 'Rarbg', '{}', 'RarbgSettings', 1, 1, 1, 25, '[]')`,
		`INSERT INTO DownloadClients (Id, Enable, Name, Implementation, Settings, ConfigContract, Priority, RemoveCompletedDownloads, RemoveFailedDownloads, Tags) VALUES (1, 1, 'qBitTV', 'QBittorrent', '{"host":"qbit","port":8080,"username":"admin","password":"qbit-tv-password","tvCategory":"tv-sonarr","tvImportedCategory":"tv-imported","recentTvPriority":1,"olderTvPriority":0}', 'QBittorrentSettings', 1, 1, 1, '[10]'), (2, 1, 'TransTV', 'Transmission', '{"host":"trans","port":9091,"tvCategory":"sonarr-dl","tvDirectory":"/downloads/tv"}', 'TransmissionSettings', 2, 1, 1, '[]'), (3, 1, 'SkipClient', 'Deluge', '{}', 'DelugeSettings', 3, 1, 1, '[]')`,
		`INSERT INTO Notifications (Id, Name, OnGrab, OnDownload, Settings, Implementation, ConfigContract, OnUpgrade, Tags, OnRename, OnSeriesAdd, OnSeriesDelete, OnEpisodeFileDelete, OnEpisodeFileDeleteForUpgrade, OnHealthIssue, IncludeHealthWarnings) VALUES (1, 'SonarrDiscord', 1, 1, '{"webHookUrl":"https://discord.com/api/webhooks/99/xyz","username":"Sonarr"}', 'Discord', 'DiscordSettings', 1, '[20]', 1, 1, 1, 1, 1, 0, 0), (2, 'SkipNotif', 1, 0, '{}', 'Pushover', 'PushoverSettings', 0, '[]', 0, 0, 0, 0, 0, 0, 0)`,
		`INSERT INTO Blocklist (Id, SeriesId, EpisodeIds, SourceTitle, Quality, Date, Protocol, Indexer, TorrentInfoHash, Languages, IndexerFlags) VALUES (1, 11, '[101,102]', 'Frieren.S01E01.BAD', '{"quality":3,"revision":{"version":1,"real":0,"isRepack":false}}', '2024-01-01 10:00:00Z', 2, 'TVTorznab', 'badhash01', '[8]', 0)`,
		`INSERT INTO History (Id, SeriesId, EpisodeId, SourceTitle, Date, Quality, Data, EventType, DownloadId, Languages) VALUES (1, 11, 101, 'Frieren.S01E01.1080p', '2024-01-02 11:00:00Z', '{"quality":3,"revision":{"version":1,"real":0,"isRepack":false}}', '{"indexer":"TVTorznab"}', 1, 'dl-ep1', '[8]'), (2, 11, 101, 'Frieren.S01E01.1080p', '2024-01-02 12:00:00Z', '{"quality":3,"revision":{"version":1,"real":0,"isRepack":false}}', '{}', 3, 'dl-ep1', '[8]'), (3, 11, 101, 'Frieren.S01E01.1080p', '2024-01-02 12:05:00Z', '{"quality":3,"revision":{"version":1,"real":0,"isRepack":false}}', '{}', 6, 'dl-ep1', '[8]'), (4, 11, 0, 'Frieren.Series.Rename', '2024-01-02 12:06:00Z', '{"quality":3,"revision":{"version":1,"real":0,"isRepack":false}}', '{}', 8, '', '[8]'), (5, 11, 102, 'Frieren.S01E02.Ignored', '2024-01-02 12:07:00Z', '{"quality":3,"revision":{"version":1,"real":0,"isRepack":false}}', '{}', 7, '', '[8]')`,
	}
	for _, s := range stmts {
		s = strings.ReplaceAll(s, "/data/tv", tvRoot)
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close synthetic sonarr.db: %v", err)
	}

	writeZipFromFiles(t, zipPath, map[string]string{
		"sonarr.db":  dbPath,
		"config.xml": configXMLPath,
	})
	return dbPath, configXMLPath, zipPath
}

func writeZipFromFiles(t *testing.T, zipPath string, entries map[string]string) {
	t.Helper()
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(zf)
	for name, src := range entries {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := zf.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
}

func TestSonarrV4BackupAndReadOnlySQLiteImportAndRadarrCoexistence(t *testing.T) {
	tvRoot := filepath.Join(t.TempDir(), "tv")
	dbPath, configXMLPath, zipPath := buildSyntheticSonarrV4FixtureAt(t, tvRoot)
	writeMediaFile(t, filepath.Join(tvRoot, "Frieren", "Season 01", "Frieren - S01E01.mkv"))

	// Make sonarr.db read-only on disk to verify zero sidecars and unchanged hash.
	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Fatalf("chmod 0444: %v", err)
	}
	beforeHash := sha256File(t, dbPath)

	ctx := context.Background()
	st, targetDBPath := openTempStore(t)
	targetCfgPath := filepath.Join(t.TempDir(), "telecine.yaml")

	// Pre-seed Radarr movie data, movie root folder, movie history, movie blocklist, and host setting.
	nowStr := "2024-01-01T00:00:00Z"
	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: "/data/movies", Accessible: 1, MediaType: string(domain.MediaTypeMovie), CreatedAt: nowStr, UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("seed movie root folder: %v", err)
	}
	if _, err := st.WriteQueries().CreateTag(ctx, "anime"); err != nil {
		t.Fatalf("seed tag: %v", err)
	}
	movieQP, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "Radarr-1080p", UpgradeAllowed: 1, Cutoff: 7, ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("seed movie quality profile: %v", err)
	}
	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 603, Title: "The Matrix", Path: "/data/movies/The Matrix (1999)",
		RootFolderPath: "/data/movies", QualityProfileID: movieQP.ID, AddedAt: nowStr,
	})
	if err != nil {
		t.Fatalf("seed movie: %v", err)
	}
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: "The Matrix.mkv", Path: "/data/movies/The Matrix (1999)/The Matrix.mkv",
		Size: 1000, DateAdded: nowStr, QualityJson: `{"quality":{"id":7},"revision":{"version":1}}`, LanguagesJson: `[]`,
	}); err != nil {
		t.Fatalf("seed movie file: %v", err)
	}
	if err := st.WriteQueries().AddMovieTag(ctx, sqlc.AddMovieTagParams{MovieID: movie.ID, TagID: 1}); err != nil {
		t.Fatalf("seed movie tag: %v", err)
	}
	if _, err := st.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
		MovieID: sql.NullInt64{Int64: movie.ID, Valid: true}, SourceTitle: "Matrix.Grab",
		QualityJson: `{}`, LanguagesJson: `[]`, EventType: "grabbed", DownloadID: "m1", DataJson: `{}`, Date: nowStr,
	}); err != nil {
		t.Fatalf("seed movie history: %v", err)
	}
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key: "host", ValueJson: `{"port":7878,"apiKey":"old-key"}`, UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("seed host setting: %v", err)
	}

	// Run 1 against chmod 0444 sonarr.db.
	rep1, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:           dbPath,
		ConfigXML:        configXMLPath,
		TargetDB:         targetDBPath,
		TargetConfigPath: targetCfgPath,
		TargetStore:      st,
		PreserveAPIKey:   true,
	})
	if err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}
	if sha256File(t, dbPath) != beforeHash {
		t.Fatalf("sonarr.db hash changed after import")
	}
	for _, sidecar := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if _, statErr := os.Stat(sidecar); !os.IsNotExist(statErr) {
			t.Fatalf("unexpected sqlite sidecar %s created", sidecar)
		}
	}

	if rep1.Source != "sqlite_db" || !rep1.APIKeyPreserved || rep1.ExtractedAPIKey != "sonarr-v4-test-key-0123456789abcdef" {
		t.Fatalf("unexpected source/apiKey: %+v", rep1)
	}
	if rep1.Counts.RootFolders.Created != 1 || rep1.Counts.Series.Created != 1 ||
		rep1.Counts.Seasons.Created != 2 || rep1.Counts.EpisodeFiles.Created != 1 ||
		rep1.Counts.Episodes.Created != 2 || rep1.Counts.ImportExclusions.Created != 1 ||
		rep1.Counts.Blocklist.Created != 1 || rep1.Counts.History.Created != 4 ||
		rep1.Counts.NamingConfig.Created != 1 {
		t.Fatalf("unexpected counts on Run 1: %+v", rep1.Counts)
	}
	if len(rep1.SkippedProviders) != 3 {
		t.Fatalf("expected 3 skipped providers, got %+v", rep1.SkippedProviders)
	}

	// Verify Radarr data is completely intact.
	gotMovie, err := st.ReadQueries().GetMovieByTMDBID(ctx, 603)
	if err != nil || gotMovie.Title != "The Matrix" {
		t.Fatalf("Radarr movie disturbed: %+v, err=%v", gotMovie, err)
	}
	movieRFs, err := st.ReadQueries().ListRootFoldersByMediaType(ctx, string(domain.MediaTypeMovie))
	if err != nil || len(movieRFs) != 1 || movieRFs[0].Path != "/data/movies" {
		t.Fatalf("movie root folders disturbed: %+v, err=%v", movieRFs, err)
	}
	seriesRFs, err := st.ReadQueries().ListRootFoldersByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil || len(seriesRFs) != 1 || seriesRFs[0].Path != tvRoot {
		t.Fatalf("expected series root folder %s, got %+v, err=%v", tvRoot, seriesRFs, err)
	}
	movieHist, err := st.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: movie.ID, Valid: true})
	if err != nil || len(movieHist) != 1 {
		t.Fatalf("movie history disturbed: %+v, err=%v", movieHist, err)
	}

	// Verify tv_naming setting.
	tvNamingRow, err := st.ReadQueries().GetSetting(ctx, "tv_naming")
	if err != nil {
		t.Fatalf("get tv_naming setting: %v", err)
	}
	var tvNaming domain.TVNamingConfig
	if err := json.Unmarshal([]byte(tvNamingRow.ValueJson), &tvNaming); err != nil {
		t.Fatalf("unmarshal tv_naming: %v", err)
	}
	if !tvNaming.RenameEpisodes || tvNaming.ColonReplacementFormat != domain.ColonReplacementStyleCustom ||
		tvNaming.CustomColonReplacementFormat != " - " || tvNaming.MultiEpisodeStyle != domain.MultiEpisodeStyleRange {
		t.Fatalf("unexpected tv_naming: %+v", tvNaming)
	}

	// Verify series, episodes, episode_file_id linking & NULL when 0.
	gotSeries, err := st.ReadQueries().GetSeriesByTVDBID(ctx, 424536)
	if err != nil {
		t.Fatalf("GetSeriesByTVDBID: %v", err)
	}
	if gotSeries.SeriesType != string(domain.SeriesTypeAnime) || gotSeries.Status != string(domain.SeriesStatusContinuing) {
		t.Fatalf("unexpected series type/status: %+v", gotSeries)
	}
	eps, err := st.ReadQueries().ListEpisodesBySeries(ctx, gotSeries.ID)
	if err != nil || len(eps) != 2 {
		t.Fatalf("expected 2 episodes, got %d (err=%v)", len(eps), err)
	}
	if !eps[0].EpisodeFileID.Valid || eps[0].EpisodeFileID.Int64 <= 0 {
		t.Fatalf("expected episode 1 linked to episode_file_id, got %+v", eps[0].EpisodeFileID)
	}
	if eps[1].EpisodeFileID.Valid {
		t.Fatalf("expected episode 2 episode_file_id to be NULL when 0, got %+v", eps[1].EpisodeFileID)
	}
	seriesHist, err := st.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: gotSeries.ID, Valid: true})
	if err != nil || len(seriesHist) != 4 {
		t.Fatalf("expected 4 series history rows (eventType 7 skipped), got %d (err=%v)", len(seriesHist), err)
	}
	for _, h := range seriesHist {
		if h.MovieID.Valid {
			t.Fatalf("expected movie_id NULL on series history, got %+v", h)
		}
	}

	// Verify notification triggers mapped from Sonarr trigger columns.
	notifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(notifs) != 1 {
		t.Fatalf("expected 1 notification, got %d (err=%v)", len(notifs), err)
	}
	var tr domain.NotificationTriggers
	if err := json.Unmarshal([]byte(notifs[0].TriggersJson), &tr); err != nil {
		t.Fatalf("unmarshal triggers: %v", err)
	}
	if !tr.OnMovieAdded || !tr.OnMovieDelete || !tr.OnMovieFileDelete || !tr.OnMovieFileDeleteForUpgrade {
		t.Fatalf("expected Sonarr triggers mapped onto NotificationTriggers: %+v", tr)
	}

	// Verify download client TV fields (qBitTV + TransTV).
	dcs, err := st.ReadQueries().ListDownloadClients(ctx)
	if err != nil || len(dcs) != 2 {
		t.Fatalf("expected 2 download clients, got %d (err=%v)", len(dcs), err)
	}
	qbSettings, err := domain.UnmarshalDownloadClientSettings(domain.DownloadClientKindQBittorrent, []byte(dcs[0].SettingsJson))
	if err != nil {
		t.Fatalf("unmarshal qbit settings: %v", err)
	}
	qb, ok := qbSettings.(domain.QBittorrentSettings)
	if !ok || qb.Category != "tv-sonarr" || qb.PostImportCategory != "tv-imported" || qb.RecentPriority != 1 {
		t.Fatalf("unexpected qBitTV settings: %+v", qbSettings)
	}
	trSettings, err := domain.UnmarshalDownloadClientSettings(domain.DownloadClientKindTransmission, []byte(dcs[1].SettingsJson))
	if err != nil {
		t.Fatalf("unmarshal transmission settings: %v", err)
	}
	trans, ok := trSettings.(domain.TransmissionSettings)
	if !ok || trans.Directory != "/downloads/tv" || trans.Category != "sonarr-dl" {
		t.Fatalf("unexpected TransTV settings: %+v", trSettings)
	}

	// Verify PreserveAPIKey updated both TargetConfigPath and host setting.
	savedCfg, err := config.Load(targetCfgPath)
	if err != nil {
		t.Fatalf("config.Load TargetConfigPath: %v", err)
	}
	if savedCfg.APIKey != "sonarr-v4-test-key-0123456789abcdef" {
		t.Fatalf("expected TargetConfigPath api_key preserved, got %q", savedCfg.APIKey)
	}
	hostRow, err := st.ReadQueries().GetSetting(ctx, "host")
	if err != nil || !strings.Contains(hostRow.ValueJson, "sonarr-v4-test-key-0123456789abcdef") {
		t.Fatalf("expected host setting updated with Sonarr API key, got %+v (err=%v)", hostRow, err)
	}

	// Run 2 via .zip backup (passed via FromDB to test zip auto-detection!): must be 100% idempotent.
	countsAfter1 := snapshotRowCounts(t, st)
	rep2, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:      zipPath,
		TargetStore: st,
	})
	if err != nil {
		t.Fatalf("Run 2 (zip via FromDB) failed: %v", err)
	}
	if rep2.Source != "backup_zip" {
		t.Fatalf("expected source backup_zip on auto-detected zip, got %q", rep2.Source)
	}
	countsAfter2 := snapshotRowCounts(t, st)
	if countsAfter1 != countsAfter2 {
		t.Fatalf("row counts changed on 2nd run: before=%+v after=%+v", countsAfter1, countsAfter2)
	}
	for _, pair := range []struct {
		name string
		c    sonarrimport.EntityCounts
	}{
		{"series", rep2.Counts.Series},
		{"seasons", rep2.Counts.Seasons},
		{"episodes", rep2.Counts.Episodes},
		{"episodeFiles", rep2.Counts.EpisodeFiles},
		{"qualityProfiles", rep2.Counts.QualityProfiles},
		{"customFormats", rep2.Counts.CustomFormats},
		{"rootFolders", rep2.Counts.RootFolders},
		{"indexers", rep2.Counts.Indexers},
		{"downloadClients", rep2.Counts.DownloadClients},
		{"notifications", rep2.Counts.Notifications},
		{"tags", rep2.Counts.Tags},
		{"importExclusions", rep2.Counts.ImportExclusions},
		{"blocklist", rep2.Counts.Blocklist},
		{"history", rep2.Counts.History},
		{"namingConfig", rep2.Counts.NamingConfig},
	} {
		if pair.c.Created != 0 || pair.c.Updated != 0 || pair.c.Unchanged != pair.c.Total {
			t.Fatalf("2nd run %s not idempotent: %+v", pair.name, pair.c)
		}
	}
}

func TestSonarrV3SchemaCompatibilityAndSharedRootFolder(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sonarr-v3.db")
	sharedRoot := filepath.Join(dir, "shared", "media")
	writeMediaFile(t, filepath.Join(sharedRoot, "Breaking Bad", "Season 1", "Breaking Bad - S01E01.mkv"))
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open v3 db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Sonarr v3 schema: no CustomFormats table, no TmdbId/OriginalLanguage on Series,
	// no FinaleType/Runtime on Episodes, Language (int) instead of Languages on EpisodeFiles/History/Blocklist,
	// QualityProfiles without FormatItems/MinFormatScore/CutoffFormatScore/MinUpgradeFormatScore.
	ddl := `
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE NamingConfig (Id INTEGER PRIMARY KEY AUTOINCREMENT, RenameEpisodes INTEGER NOT NULL, ReplaceIllegalCharacters INTEGER NOT NULL, ColonReplacementFormat INTEGER NOT NULL, MultiEpisodeStyle INTEGER NOT NULL, StandardEpisodeFormat TEXT, DailyEpisodeFormat TEXT, AnimeEpisodeFormat TEXT, SeriesFolderFormat TEXT, SeasonFolderFormat TEXT);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, UpgradeAllowed INTEGER);
CREATE TABLE Series (Id INTEGER PRIMARY KEY AUTOINCREMENT, TvdbId INTEGER NOT NULL, ImdbId TEXT, TvMazeId INTEGER NOT NULL DEFAULT 0, Title TEXT NOT NULL, TitleSlug TEXT, CleanTitle TEXT, SortTitle TEXT, Status INTEGER NOT NULL, Overview TEXT, AirTime TEXT, Monitored INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL, SeasonFolder INTEGER NOT NULL, SeriesType INTEGER NOT NULL, Network TEXT, Path TEXT NOT NULL, Year INTEGER NOT NULL, FirstAired DATETIME, LastInfoSync DATETIME, Runtime INTEGER NOT NULL, Images TEXT NOT NULL, Genres TEXT, Tags TEXT, Added DATETIME, Ratings TEXT, Certification TEXT, UseSceneNumbering INTEGER NOT NULL, Seasons TEXT NOT NULL);
CREATE TABLE EpisodeFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, RelativePath TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, OriginalFilePath TEXT, SceneName TEXT, ReleaseGroup TEXT, Quality TEXT NOT NULL, Language INTEGER NOT NULL, MediaInfo TEXT);
CREATE TABLE Episodes (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, TvdbId INTEGER NOT NULL, EpisodeFileId INTEGER NOT NULL DEFAULT 0, SeasonNumber INTEGER NOT NULL, EpisodeNumber INTEGER NOT NULL, AbsoluteEpisodeNumber INTEGER, Title TEXT, Overview TEXT, AirDate TEXT, AirDateUtc DATETIME, Monitored INTEGER NOT NULL);
CREATE TABLE Blocklist (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, EpisodeIds TEXT NOT NULL, SourceTitle TEXT NOT NULL, Quality TEXT NOT NULL, Date DATETIME NOT NULL, Protocol INTEGER, Indexer TEXT, Message TEXT, TorrentInfoHash TEXT, Language INTEGER NOT NULL);
CREATE TABLE History (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, EpisodeId INTEGER NOT NULL DEFAULT 0, SourceTitle TEXT NOT NULL, Date DATETIME NOT NULL, Quality TEXT NOT NULL, Data TEXT NOT NULL, EventType INTEGER, DownloadId TEXT, Language INTEGER NOT NULL);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("exec v3 ddl: %v", err)
	}
	stmts := []string{
		`INSERT INTO RootFolders (Id, Path) VALUES (1, '/shared/media')`,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, UpgradeAllowed) VALUES (1, 'V3-HD', 4, '[{"quality":4,"items":[],"allowed":true}]', 1, 1)`,
		`INSERT INTO NamingConfig (Id, RenameEpisodes, ReplaceIllegalCharacters, ColonReplacementFormat, MultiEpisodeStyle, StandardEpisodeFormat, SeriesFolderFormat, SeasonFolderFormat) VALUES (1, 0, 1, 1, 0, '{Series Title} - S{season:00}E{episode:00}', '{Series Title}', 'Season {season}')`,
		`INSERT INTO Series (Id, TvdbId, ImdbId, TvMazeId, Title, TitleSlug, CleanTitle, SortTitle, Status, Overview, AirTime, Monitored, QualityProfileId, SeasonFolder, SeriesType, Network, Path, Year, Runtime, Images, Genres, Tags, Added, Ratings, Certification, UseSceneNumbering, Seasons) VALUES (1, 81189, 'tt0903747', 169, 'Breaking Bad', 'breaking-bad', 'breakingbad', 'breaking bad', 1, 'Chemistry teacher', '21:00', 1, 1, 1, 0, 'AMC', '/shared/media/Breaking Bad', 2008, 45, '[]', '["Drama"]', '[]', '2020-01-01 00:00:00Z', '{"votes":1000,"value":9.5}', 'TV-MA', 0, '[{"seasonNumber":1,"monitored":true}]')`,
		`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, Quality, Language) VALUES (5, 1, 1, 'Season 1/Breaking Bad - S01E01.mkv', 500000, '2020-01-02 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', 1)`,
		`INSERT INTO Episodes (Id, SeriesId, TvdbId, EpisodeFileId, SeasonNumber, EpisodeNumber, Title, AirDate, AirDateUtc, Monitored) VALUES (10, 1, 349232, 5, 1, 1, 'Pilot', '2008-01-20', '2008-01-21 02:00:00Z', 1)`,
		`INSERT INTO Blocklist (Id, SeriesId, EpisodeIds, SourceTitle, Quality, Date, Protocol, Indexer, TorrentInfoHash, Language) VALUES (1, 1, '[10]', 'BB.S01E01.BAD', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', '2020-01-03 00:00:00Z', 1, 'UsenetIdx', '', 1)`,
		`INSERT INTO History (Id, SeriesId, EpisodeId, SourceTitle, Date, Quality, Data, EventType, DownloadId, Language) VALUES (1, 1, 10, 'BB.S01E01.HDTV', '2020-01-02 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', '{}', 2, 'dl-v3', 1), (2, 1, 10, 'BB.S01E01.DEL', '2020-01-04 00:00:00Z', '{"quality":4,"revision":{"version":1,"real":0,"isRepack":false}}', '{}', 5, '', 1)`,
	}
	for _, s := range stmts {
		s = strings.ReplaceAll(s, "/shared/media", sharedRoot)
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec v3 %q: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v3 db: %v", err)
	}

	ctx := context.Background()
	st, _ := openTempStore(t)

	// Pre-seed a movie root folder at the exact same path '/shared/media' to prove UNIQUE(path) never fails.
	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: sharedRoot, Accessible: 1, MediaType: string(domain.MediaTypeMovie), CreatedAt: "2024-01-01T00:00:00Z", UpdatedAt: "2024-01-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("seed shared root folder: %v", err)
	}

	rep, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:      dbPath,
		TargetStore: st,
	})
	if err != nil {
		t.Fatalf("Sonarr v3 Run failed: %v", err)
	}
	if rep.Counts.RootFolders.Unchanged != 1 || rep.Counts.RootFolders.Created != 0 {
		t.Fatalf("expected shared root folder unchanged (no UNIQUE violation), got %+v", rep.Counts.RootFolders)
	}
	if rep.Counts.Series.Created != 1 || rep.Counts.EpisodeFiles.Created != 1 || rep.Counts.Episodes.Created != 1 || rep.Counts.History.Created != 2 {
		t.Fatalf("unexpected v3 counts: %+v", rep.Counts)
	}

	s, err := st.ReadQueries().GetSeriesByTVDBID(ctx, 81189)
	if err != nil || s.Status != string(domain.SeriesStatusEnded) || s.SeriesType != string(domain.SeriesTypeStandard) {
		t.Fatalf("unexpected v3 series: %+v, err=%v", s, err)
	}
	ef, err := st.ReadQueries().ListEpisodeFilesBySeries(ctx, s.ID)
	if err != nil || len(ef) != 1 || !strings.Contains(ef[0].LanguagesJson, `"English"`) {
		t.Fatalf("expected v3 single Language mapped to English, got %+v (err=%v)", ef, err)
	}
}

func TestZipSlipAndMagicBytesDetection(t *testing.T) {
	dir := t.TempDir()

	// 1. Zip-slip traversal rejected.
	for _, badName := range []string{"../../etc/passwd", "/abs/sonarr.db", `dir\sonarr.db`} {
		badZip := filepath.Join(dir, "bad.zip")
		zf, err := os.Create(badZip)
		if err != nil {
			t.Fatalf("create bad zip: %v", err)
		}
		zw := zip.NewWriter(zf)
		w, err := zw.Create(badName)
		if err != nil {
			t.Fatalf("create entry %q: %v", badName, err)
		}
		_, _ = w.Write([]byte("evil"))
		_ = zw.Close()
		_ = zf.Close()

		if _, err := sonarrimport.ReadBackupZip(context.Background(), badZip, ""); err == nil {
			t.Fatalf("expected zip-slip entry %q to be rejected", badName)
		}
	}

	// 2. Zip magic bytes auto-detection even without .zip extension.
	_, _, validZip := buildSyntheticSonarrV4Fixture(t)
	noExtZip := filepath.Join(dir, "backup-archive.bin")
	data, err := os.ReadFile(validZip)
	if err != nil {
		t.Fatalf("read valid zip: %v", err)
	}
	if err := os.WriteFile(noExtZip, data, 0o600); err != nil {
		t.Fatalf("write magic-bytes zip: %v", err)
	}
	snap, err := sonarrimport.ReadSQLiteDB(context.Background(), noExtZip, "")
	if err != nil {
		t.Fatalf("ReadSQLiteDB auto-detect zip magic failed: %v", err)
	}
	if snap.Source != "backup_zip" || len(snap.Series) != 1 {
		t.Fatalf("unexpected magic-byte zip snapshot: source=%q series=%d", snap.Source, len(snap.Series))
	}
}

func TestLiveAPIImportMaskedSecretsAndKindMismatchAndDryRun(t *testing.T) {
	const testKey = "live-sonarr-secret-key-999"
	customHTTPClient := &http.Client{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized for key " + testKey))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			_, _ = w.Write([]byte(`[{"id":1,"path":"/tv","accessible":true}]`))
		case "/api/v3/tag":
			_, _ = w.Write([]byte(`[{"id":5,"label":"4k"}]`))
		case "/api/v3/customformat":
			// Simulate Sonarr v3 returning 404 for customformat.
			w.WriteHeader(http.StatusNotFound)
		case "/api/v3/qualityprofile":
			_, _ = w.Write([]byte(`[{"id":3,"name":"HDTV-1080p","upgradeAllowed":true,"cutoff":9,"items":[{"quality":{"id":9,"name":"HDTV-1080p"},"items":[],"allowed":true}],"language":{"id":1,"name":"English"}}]`))
		case "/api/v3/config/naming":
			_, _ = w.Write([]byte(`{"renameEpisodes":true,"replaceIllegalCharacters":true,"colonReplacementFormat":"smart","multiEpisodeStyle":"extend","standardEpisodeFormat":"{Series Title} - S{season:00}E{episode:00}","seriesFolderFormat":"{Series Title}","seasonFolderFormat":"Season {season:00}"}`))
		case "/api/v3/config/host":
			_, _ = w.Write([]byte(`{"apiKey":"` + testKey + `"}`))
		case "/api/v3/indexer":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"ExistingIdx","implementation":"Torznab","configContract":"TorznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":15,"tags":[5],"fields":[{"name":"baseUrl","value":"http://prowlarr:9696/1/"},{"name":"apiKey","value":"********"}]},
				{"id":2,"name":"BrandNewIdx","implementation":"Newznab","configContract":"NewznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":false,"priority":25,"tags":[],"fields":[{"name":"baseUrl","value":"https://nzb.example.com"},{"name":"apiKey","value":"********"}]},
				{"id":3,"name":"MismatchIdx","implementation":"Torznab","configContract":"TorznabSettings","enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true,"priority":25,"tags":[],"fields":[{"name":"baseUrl","value":"http://example.com"},{"name":"apiKey","value":"abc"}]}
			]`))
		case "/api/v3/downloadclient":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"qBitTV","implementation":"QBittorrent","configContract":"QBittorrentSettings","enable":true,"priority":1,"removeCompletedDownloads":true,"removeFailedDownloads":true,"tags":[],"fields":[{"name":"host","value":"qbit"},{"name":"port","value":8080},{"name":"password","value":"********"},{"name":"tvCategory","value":"tv-sonarr"}]}
			]`))
		case "/api/v3/notification":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"MyPlex","implementation":"PlexServer","configContract":"PlexServerSettings","onDownload":true,"onSeriesAdd":true,"tags":[],"fields":[{"name":"host","value":"plex"},{"name":"port","value":32400},{"name":"authToken","value":"********"}]}
			]`))
		case "/api/v3/series":
			_, _ = w.Write([]byte(`[{"id":11,"tvdbId":121361,"imdbId":"tt0944947","title":"Game of Thrones","year":2011,"runtime":60,"status":"ended","seriesType":"standard","monitored":true,"seasonFolder":true,"path":"/tv/Game of Thrones","rootFolderPath":"/tv","qualityProfileId":3,"genres":["Drama"],"tags":[5],"added":"2024-01-01T00:00:00Z","seasons":[{"seasonNumber":1,"monitored":true}]}]`))
		case "/api/v3/episode":
			_, _ = w.Write([]byte(`[{"id":201,"seriesId":11,"tvdbId":3254641,"episodeFileId":301,"seasonNumber":1,"episodeNumber":1,"title":"Winter Is Coming","airDate":"2011-04-17","airDateUtc":"2011-04-18T01:00:00Z","runtime":60,"monitored":true}]`))
		case "/api/v3/episodefile":
			_, _ = w.Write([]byte(`[{"id":301,"seriesId":11,"seasonNumber":1,"relativePath":"Season 01/S01E01.mkv","path":"/tv/Game of Thrones/Season 01/S01E01.mkv","size":4000000,"dateAdded":"2024-01-02T00:00:00Z","language":{"id":1,"name":"English"},"quality":{"quality":{"id":9,"name":"HDTV-1080p"},"revision":{"version":1,"real":0,"isRepack":false}}}]`))
		case "/api/v3/importlistexclusion":
			_, _ = w.Write([]byte(`[{"id":1,"tvdbId":555,"title":"Excluded Live"}]`))
		case "/api/v3/blocklist":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":1,"records":[{"id":1,"seriesId":11,"episodeIds":[201],"sourceTitle":"GoT.S01E01.BAD","languages":[{"id":1,"name":"English"}],"quality":{"quality":{"id":9,"name":"HDTV-1080p"},"revision":{"version":1,"real":0,"isRepack":false}},"date":"2024-01-03T00:00:00Z","protocol":"torrent","indexer":"ExistingIdx"}]}`))
		case "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":1,"records":[{"id":1,"seriesId":11,"episodeId":201,"sourceTitle":"GoT.S01E01.HDTV","language":{"id":1,"name":"English"},"quality":{"quality":{"id":9,"name":"HDTV-1080p"},"revision":{"version":1,"real":0,"isRepack":false}},"date":"2024-01-02T00:00:00Z","downloadId":"dl-got","eventType":"grabbed","data":{"indexer":"ExistingIdx"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	redactor := config.NewRedactor(testKey)

	// 1. DryRun against non-existent TargetDB must not create TargetDB or TargetConfigPath.
	dryDir := t.TempDir()
	dryTargetDB := filepath.Join(dryDir, "should-not-exist.db")
	dryTargetCfg := filepath.Join(dryDir, "should-not-exist.yaml")
	dryRep, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromURL:          srv.URL,
		FromAPIKey:       testKey,
		TargetDB:         dryTargetDB,
		TargetConfigPath: dryTargetCfg,
		PreserveAPIKey:   true,
		DryRun:           true,
		HTTPClient:       customHTTPClient,
		Redactor:         redactor,
	})
	if err != nil {
		t.Fatalf("DryRun Run failed: %v", err)
	}
	if !dryRep.DryRun || dryRep.APIKeyPreserved || dryRep.Counts.Series.Created != 1 || dryRep.Counts.Episodes.Created != 1 {
		t.Fatalf("unexpected DryRun report: %+v", dryRep)
	}
	if dryRep.Counts.EpisodeFiles.Skipped != 1 || len(dryRep.MissingFiles) != 1 {
		t.Fatalf("expected the DryRun to list the missing episode file: %+v %+v", dryRep.Counts.EpisodeFiles, dryRep.MissingFiles)
	}
	if _, statErr := os.Stat(dryTargetDB); !os.IsNotExist(statErr) {
		t.Fatalf("DryRun created TargetDB %s", dryTargetDB)
	}
	if _, statErr := os.Stat(dryTargetCfg); !os.IsNotExist(statErr) {
		t.Fatalf("DryRun created TargetConfigPath %s", dryTargetCfg)
	}

	// 2. Real live import onto a store that already has:
	//    - ExistingIdx (same kind=torznab, real apiKey="real-existing-idx-key", priority=25 -> will update priority to 15 while keeping real-existing-idx-key!)
	//    - MismatchIdx (kind=newznab vs incoming torznab -> must skip with warning instead of clobbering!)
	st, _ := openTempStore(t)
	if _, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind: string(domain.IndexerKindTorznab), Name: "ExistingIdx", Enabled: 1,
		EnableRss: 1, EnableAutomaticSearch: 1, EnableInteractiveSearch: 1, Priority: 25,
		SettingsJson: `{"baseUrl":"http://prowlarr:9696/1/","apiPath":"/api","apiKey":"real-existing-idx-key","categories":[5000,5030,5040],"minimumSeeders":1}`,
		TagsJson:     `[]`,
	}); err != nil {
		t.Fatalf("seed ExistingIdx: %v", err)
	}
	if _, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind: string(domain.IndexerKindNewznab), Name: "MismatchIdx", Enabled: 1,
		EnableRss: 1, EnableAutomaticSearch: 1, EnableInteractiveSearch: 1, Priority: 25,
		SettingsJson: `{"baseUrl":"http://keep-me","apiPath":"/api","apiKey":"keep-my-key","categories":[5000]}`,
		TagsJson:     `[]`,
	}); err != nil {
		t.Fatalf("seed MismatchIdx: %v", err)
	}

	rep, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromURL:          srv.URL,
		FromAPIKey:       testKey,
		TargetStore:      st,
		PreserveAPIKey:   true,
		HTTPClient:       customHTTPClient,
		Redactor:         redactor,
		SkipMissingFiles: true,
	})
	if err != nil {
		t.Fatalf("live Run failed: %v", err)
	}
	if rep.Counts.EpisodeFiles.Skipped != 1 || len(rep.MissingFiles) != 1 {
		t.Fatalf("expected the missing episode file skipped and listed: %+v %+v", rep.Counts.EpisodeFiles, rep.MissingFiles)
	}

	if rep.Counts.Indexers.Updated != 1 || rep.Counts.Indexers.Created != 1 || rep.Counts.Indexers.Skipped != 1 {
		t.Fatalf("unexpected indexer counts (expected 1 updated, 1 created, 1 skipped): %+v", rep.Counts.Indexers)
	}
	if len(rep.MaskedSecretFields) != 4 {
		t.Fatalf("expected 4 masked secret providers, got %+v", rep.MaskedSecretFields)
	}
	var maskedNames []string
	for _, m := range rep.MaskedSecretFields {
		maskedNames = append(maskedNames, m.Name+":"+strings.Join(m.MaskedFields, ","))
	}
	slices.Sort(maskedNames)
	wantMasked := []string{"BrandNewIdx:apiKey", "ExistingIdx:apiKey", "MyPlex:authToken", "qBitTV:password"}
	if !slices.Equal(maskedNames, wantMasked) {
		t.Fatalf("maskedNames = %v, want %v", maskedNames, wantMasked)
	}

	// Verify ExistingIdx kept real-existing-idx-key, BrandNewIdx scrubbed ******** to "", MismatchIdx kept newznab.
	idxs, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil {
		t.Fatalf("ListIndexers: %v", err)
	}
	idxByName := make(map[string]sqlc.Indexer, len(idxs))
	for _, idx := range idxs {
		idxByName[idx.Name] = idx
	}
	existingSettings, err := domain.UnmarshalIndexerSettings(domain.IndexerKindTorznab, []byte(idxByName["ExistingIdx"].SettingsJson))
	if err != nil {
		t.Fatalf("unmarshal ExistingIdx: %v", err)
	}
	if ts, ok := existingSettings.(domain.TorznabSettings); !ok || ts.APIKey != "real-existing-idx-key" {
		t.Fatalf("expected ExistingIdx real secret preserved, got %+v", existingSettings)
	}
	newSettings, err := domain.UnmarshalIndexerSettings(domain.IndexerKindNewznab, []byte(idxByName["BrandNewIdx"].SettingsJson))
	if err != nil {
		t.Fatalf("unmarshal BrandNewIdx: %v", err)
	}
	if ns, ok := newSettings.(domain.NewznabSettings); !ok || ns.APIKey != "" {
		t.Fatalf("expected BrandNewIdx masked secret scrubbed to empty string, got %+v", newSettings)
	}
	if idxByName["MismatchIdx"].Kind != string(domain.IndexerKindNewznab) {
		t.Fatalf("expected MismatchIdx kind preserved as newznab, got %q", idxByName["MismatchIdx"].Kind)
	}

	// Verify warnings include masked credentials and kind mismatch, and FormatReportText renders cleanly.
	txt := sonarrimport.FormatReportText(*rep)
	for _, want := range []string{"Sonarr import complete", "BrandNewIdx", "ExistingIdx", "MismatchIdx"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("expected %q in FormatReportText:\n%s", want, txt)
		}
	}

	// Re-run live API import: ExistingIdx must now be Unchanged (and still keep real-existing-idx-key!).
	rep2, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromURL:          srv.URL,
		FromAPIKey:       testKey,
		TargetStore:      st,
		HTTPClient:       customHTTPClient,
		Redactor:         redactor,
		SkipMissingFiles: true,
	})
	if err != nil {
		t.Fatalf("2nd live Run failed: %v", err)
	}
	if rep2.Counts.Indexers.Unchanged != 2 || rep2.Counts.Indexers.Skipped != 1 || rep2.Counts.Indexers.Updated != 0 {
		t.Fatalf("expected 2nd live run indexers unchanged=2 skipped=1 updated=0, got %+v", rep2.Counts.Indexers)
	}

	// 3. Verify Redactor scrubs API key from live API error messages.
	_, err = sonarrimport.Run(ctx, sonarrimport.Options{
		FromURL:     srv.URL,
		FromAPIKey:  "wrong-key-should-be-redacted",
		TargetStore: st,
		Redactor:    config.NewRedactor("wrong-key-should-be-redacted"),
	})
	if err == nil {
		t.Fatal("expected error for wrong API key")
	}
	if strings.Contains(err.Error(), "wrong-key-should-be-redacted") {
		t.Fatalf("API key leaked in error: %v", err)
	}
}

func TestRealSonarrBackupZipImport(t *testing.T) {
	zipPath := strings.TrimSpace(os.Getenv("TELECINE_REAL_SONARR_BACKUP_ZIP"))
	if zipPath == "" {
		t.Skip("set TELECINE_REAL_SONARR_BACKUP_ZIP to run against a real Sonarr backup archive")
	}

	ctx := context.Background()
	targetDB := filepath.Join(t.TempDir(), "telecine.db")

	rep1, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:   zipPath,
		TargetDB: targetDB,
	})
	if err != nil {
		t.Fatalf("1st Run failed: %v", err)
	}
	t.Logf("1st Run report:\n%s", sonarrimport.FormatReportText(*rep1))

	rep2, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:   zipPath,
		TargetDB: targetDB,
	})
	if err != nil {
		t.Fatalf("2nd Run (idempotency) failed: %v", err)
	}
	t.Logf("2nd Run report:\n%s", sonarrimport.FormatReportText(*rep2))

	if rep2.Counts.Series.Created != 0 {
		t.Fatalf("expected 0 duplicate series on 2nd run, got %d", rep2.Counts.Series.Created)
	}
	if rep2.Counts.Episodes.Created != 0 {
		t.Fatalf("expected 0 duplicate episodes on 2nd run, got %d", rep2.Counts.Episodes.Created)
	}
	if rep2.Counts.EpisodeFiles.Created != 0 {
		t.Fatalf("expected 0 duplicate episode files on 2nd run, got %d", rep2.Counts.EpisodeFiles.Created)
	}
}

func TestSonarrImportWebhookCollisionPreservesRadarrAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed an existing Radarr webhook named "Chaski" pointing to /hooks/radarr.
	radarrTrig, _ := json.Marshal(domain.NotificationTriggers{OnGrab: true, OnDownload: true})
	radarrSettings, _ := json.Marshal(domain.WebhookSettings{URL: "https://chaski.local/hooks/radarr", Method: http.MethodPost})
	seeded, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindWebhook),
		Name:         "Chaski",
		Enabled:      1,
		MediaScope:   string(domain.MediaTypeMovie),
		TriggersJson: string(radarrTrig),
		SettingsJson: string(radarrSettings),
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("seed Radarr Chaski webhook: %v", err)
	}

	// Build a minimal Sonarr SQLite DB with a webhook also named "Chaski" pointing to /hooks/sonarr.
	sonarrDBPath := filepath.Join(t.TempDir(), "sonarr.db")
	rawDB, err := sql.Open("sqlite", sonarrDBPath)
	if err != nil {
		t.Fatalf("open sonarr db: %v", err)
	}
	schema := `
CREATE TABLE Config (Id INTEGER PRIMARY KEY AUTOINCREMENT, Key TEXT NOT NULL, Value TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE QualityDefinitions (Id INTEGER PRIMARY KEY AUTOINCREMENT, Quality INTEGER NOT NULL, Title TEXT NOT NULL, MinSize REAL, MaxSize REAL, PreferredSize REAL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, UpgradeAllowed INTEGER NOT NULL DEFAULT 0, Cutoff INTEGER NOT NULL DEFAULT 1, Items TEXT NOT NULL, MinFormatScore INTEGER NOT NULL DEFAULT 0, CutoffFormatScore INTEGER NOT NULL DEFAULT 0, FormatItems TEXT NOT NULL DEFAULT '[]', Language INTEGER NOT NULL DEFAULT 1);
CREATE TABLE CustomFormats (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, IncludeCustomFormatWhenRenaming INTEGER NOT NULL DEFAULT 0, Specifications TEXT NOT NULL DEFAULT '[]');
CREATE TABLE Indexers (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT, EnableRss INTEGER NOT NULL DEFAULT 1, EnableAutomaticSearch INTEGER NOT NULL DEFAULT 1, EnableInteractiveSearch INTEGER NOT NULL DEFAULT 1, Priority INTEGER NOT NULL DEFAULT 25, Tags TEXT);
CREATE TABLE DownloadClients (Id INTEGER PRIMARY KEY AUTOINCREMENT, Enable INTEGER NOT NULL, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT, Priority INTEGER NOT NULL DEFAULT 1, RemoveCompletedDownloads INTEGER NOT NULL DEFAULT 1, RemoveFailedDownloads INTEGER NOT NULL DEFAULT 1, Tags TEXT);
CREATE TABLE Notifications (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, OnGrab INTEGER NOT NULL, OnDownload INTEGER NOT NULL, Settings TEXT NOT NULL, Implementation TEXT NOT NULL, ConfigContract TEXT, OnUpgrade INTEGER NOT NULL DEFAULT 0, Tags TEXT, OnRename INTEGER NOT NULL DEFAULT 0, OnSeriesAdd INTEGER NOT NULL DEFAULT 0, OnSeriesDelete INTEGER NOT NULL DEFAULT 0, OnEpisodeFileDelete INTEGER NOT NULL DEFAULT 0, OnEpisodeFileDeleteForUpgrade INTEGER NOT NULL DEFAULT 0, OnHealthIssue INTEGER NOT NULL DEFAULT 0, IncludeHealthWarnings INTEGER NOT NULL DEFAULT 0, OnHealthRestored INTEGER NOT NULL DEFAULT 0, OnApplicationUpdate INTEGER NOT NULL DEFAULT 0, OnManualInteractionRequired INTEGER NOT NULL DEFAULT 0);
CREATE TABLE Series (Id INTEGER PRIMARY KEY AUTOINCREMENT, TvdbId INTEGER NOT NULL, TvMazeId INTEGER NOT NULL DEFAULT 0, ImDbId TEXT, Title TEXT NOT NULL, CleanTitle TEXT NOT NULL, SortTitle TEXT NOT NULL, Status INTEGER NOT NULL DEFAULT 0, Overview TEXT, Monitored INTEGER NOT NULL DEFAULT 1, MonitorNewItems INTEGER NOT NULL DEFAULT 0, QualityProfileId INTEGER NOT NULL DEFAULT 1, SeriesType INTEGER NOT NULL DEFAULT 0, SeasonFolder INTEGER NOT NULL DEFAULT 1, Path TEXT NOT NULL, RootFolderPath TEXT NOT NULL, Year INTEGER NOT NULL DEFAULT 0, Runtime INTEGER NOT NULL DEFAULT 0, Genres TEXT NOT NULL DEFAULT '[]', Images TEXT NOT NULL DEFAULT '[]', Tags TEXT NOT NULL DEFAULT '[]', Added TEXT, Ratings TEXT NOT NULL DEFAULT '{}', Seasons TEXT NOT NULL DEFAULT '[]', TitleSlug TEXT NOT NULL DEFAULT '', Certification TEXT, Network TEXT, UseSceneNumbering INTEGER NOT NULL DEFAULT 0, FirstAired TEXT, NextAiring TEXT, PreviousAiring TEXT);
CREATE TABLE Episodes (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, EpisodeNumber INTEGER NOT NULL, EpisodeFileId INTEGER NOT NULL DEFAULT 0, AbsoluteEpisodeNumber INTEGER, SceneAbsoluteEpisodeNumber INTEGER, SceneEpisodeNumber INTEGER, SceneSeasonNumber INTEGER, TvDbId INTEGER NOT NULL DEFAULT 0, Title TEXT NOT NULL, AirDate TEXT, AirDateUtc TEXT, Overview TEXT, Monitored INTEGER NOT NULL DEFAULT 1, Ratings TEXT NOT NULL DEFAULT '{}', Images TEXT NOT NULL DEFAULT '[]', LastSearchTime TEXT, UnverifiedSceneNumbering INTEGER NOT NULL DEFAULT 0);
CREATE TABLE EpisodeFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, RelativePath TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded TEXT NOT NULL, SceneName TEXT, ReleaseGroup TEXT, Quality TEXT NOT NULL, Languages TEXT NOT NULL DEFAULT '[]', MediaInfo TEXT, OriginalFilePath TEXT, IndexerFlags INTEGER NOT NULL DEFAULT 0);
CREATE TABLE History (Id INTEGER PRIMARY KEY AUTOINCREMENT, EpisodeId INTEGER NOT NULL DEFAULT 0, SeriesId INTEGER NOT NULL DEFAULT 0, SourceTitle TEXT NOT NULL, Quality TEXT NOT NULL, Languages TEXT NOT NULL DEFAULT '[]', Date TEXT NOT NULL, EventType INTEGER NOT NULL, Data TEXT NOT NULL DEFAULT '{}', DownloadId TEXT);
CREATE TABLE Blocklist (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, EpisodeIds TEXT NOT NULL DEFAULT '[]', SourceTitle TEXT NOT NULL, Quality TEXT NOT NULL, Languages TEXT NOT NULL DEFAULT '[]', Date TEXT NOT NULL, Protocol INTEGER NOT NULL DEFAULT 1, Indexer TEXT, Message TEXT, TorrentInfo TEXT);
CREATE TABLE RemotePathMappings (Id INTEGER PRIMARY KEY AUTOINCREMENT, Host TEXT NOT NULL, RemotePath TEXT NOT NULL, LocalPath TEXT NOT NULL);
CREATE TABLE ImportListExclusions (Id INTEGER PRIMARY KEY AUTOINCREMENT, TvdbId INTEGER NOT NULL, Title TEXT NOT NULL);
INSERT INTO Notifications (Name, OnGrab, OnDownload, Settings, Implementation, ConfigContract, Tags)
VALUES ('Chaski', 1, 1, '{"url":"https://chaski.local/hooks/sonarr","method":1}', 'Webhook', 'WebhookSettings', '[]');
`
	if _, err := rawDB.Exec(schema); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed sonarr db: %v", err)
	}
	_ = rawDB.Close()

	// Run 1: must preserve Radarr's "Chaski" and create "Chaski (Sonarr)" scoped to series.
	rep1, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:      sonarrDBPath,
		TargetStore: st,
	})
	if err != nil {
		t.Fatalf("1st sonarrimport.Run: %v", err)
	}
	if rep1.Counts.Notifications.Created != 1 || rep1.Counts.Notifications.Updated != 0 {
		t.Fatalf("1st run notifications = %+v, want created=1 updated=0", rep1.Counts.Notifications)
	}

	notifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	if len(notifs) != 2 {
		t.Fatalf("expected 2 notifications, got %d: %+v", len(notifs), notifs)
	}

	byName := make(map[string]sqlc.Notification, len(notifs))
	for _, n := range notifs {
		byName[n.Name] = n
	}
	radarrRow, ok := byName["Chaski"]
	if !ok {
		t.Fatalf("Radarr Chaski webhook missing")
	}
	if radarrRow.ID != seeded.ID || radarrRow.MediaScope != string(domain.MediaTypeMovie) || !strings.Contains(radarrRow.SettingsJson, "/hooks/radarr") {
		t.Fatalf("Radarr Chaski webhook was clobbered: %+v", radarrRow)
	}
	sonarrRow, ok := byName["Chaski (Sonarr)"]
	if !ok {
		t.Fatalf("expected disambiguated 'Chaski (Sonarr)' notification, got keys %+v", byName)
	}
	if sonarrRow.MediaScope != string(domain.MediaTypeSeries) || !strings.Contains(sonarrRow.SettingsJson, "/hooks/sonarr") {
		t.Fatalf("unexpected Sonarr Chaski webhook: %+v", sonarrRow)
	}

	// Run 2: must be 100% idempotent (unchanged=1, 0 duplicates).
	rep2, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:      sonarrDBPath,
		TargetStore: st,
	})
	if err != nil {
		t.Fatalf("2nd sonarrimport.Run: %v", err)
	}
	if rep2.Counts.Notifications.Unchanged != 1 || rep2.Counts.Notifications.Created != 0 || rep2.Counts.Notifications.Updated != 0 {
		t.Fatalf("2nd run notifications = %+v, want unchanged=1 created=0 updated=0", rep2.Counts.Notifications)
	}
	notifs2, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(notifs2) != 2 {
		t.Fatalf("expected 2 notifications after 2nd run, got %d (err=%v)", len(notifs2), err)
	}
}

func TestSharedDownloadClientCategoriesPreservedAcrossRadarrAndSonarr(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. Apply Radarr snapshot with shared SABnzbd & qBittorrent download clients.
	radarrSnap := radarrimport.Snapshot{
		Source: "sqlite_db",
		DownloadClients: []domain.DownloadClientConfig{
			{
				Kind:     domain.DownloadClientKindSABnzbd,
				Name:     "SABnzbd",
				Enabled:  true,
				Priority: 1,
				Settings: domain.SABnzbdSettings{
					Host:     "sabnzbd",
					Port:     8080,
					APIKey:   "sab-key",
					Category: "movies",
				},
			},
			{
				Kind:     domain.DownloadClientKindQBittorrent,
				Name:     "qBittorrent",
				Enabled:  true,
				Priority: 2,
				Settings: domain.QBittorrentSettings{
					Host:     "qbittorrent",
					Port:     8081,
					Username: "admin",
					Password: "secret",
					Category: "radarr",
				},
			},
		},
	}
	if _, err := radarrimport.ApplySnapshot(ctx, st, radarrSnap, radarrimport.Options{}); err != nil {
		t.Fatalf("radarr ApplySnapshot: %v", err)
	}

	// 2. Apply Sonarr snapshot with the SAME download client names and TV categories.
	sonarrSnap := sonarrimport.Snapshot{
		Source: "sqlite_db",
		DownloadClients: []domain.DownloadClientConfig{
			{
				Kind:     domain.DownloadClientKindSABnzbd,
				Name:     "SABnzbd",
				Enabled:  true,
				Priority: 1,
				Settings: domain.SABnzbdSettings{
					Host:       "sabnzbd",
					Port:       8080,
					APIKey:     "sab-key",
					Category:   "tv-sonarr",
					TVCategory: "tv-sonarr",
				},
			},
			{
				Kind:     domain.DownloadClientKindQBittorrent,
				Name:     "qBittorrent",
				Enabled:  true,
				Priority: 2,
				Settings: domain.QBittorrentSettings{
					Host:       "qbittorrent",
					Port:       8081,
					Username:   "admin",
					Password:   "secret",
					Category:   "tv-qbit",
					TVCategory: "tv-qbit",
				},
			},
		},
	}
	rep1, err := sonarrimport.ApplySnapshot(ctx, st, sonarrSnap, sonarrimport.Options{})
	if err != nil {
		t.Fatalf("1st sonarr ApplySnapshot: %v", err)
	}
	if rep1.Counts.DownloadClients.Updated != 2 {
		t.Fatalf("expected 2 updated download clients, got %+v", rep1.Counts.DownloadClients)
	}

	assertBothCategories := func(step string) {
		t.Helper()
		rows, lerr := st.ReadQueries().ListDownloadClients(ctx)
		if lerr != nil || len(rows) != 2 {
			t.Fatalf("%s: expected 2 download clients, got %d (err=%v)", step, len(rows), lerr)
		}
		for _, r := range rows {
			settings, uerr := domain.UnmarshalDownloadClientSettings(domain.DownloadClientKind(r.Kind), []byte(r.SettingsJson))
			if uerr != nil {
				t.Fatalf("%s: unmarshal %s settings: %v", step, r.Name, uerr)
			}
			dlClient, cerr := download.NewClient(domain.DownloadClientConfig{
				ID:       r.ID,
				Kind:     domain.DownloadClientKind(r.Kind),
				Name:     r.Name,
				Enabled:  true,
				Settings: settings,
			})
			if cerr != nil {
				t.Fatalf("%s: NewClient(%s): %v", step, r.Name, cerr)
			}
			movieCat := download.CategoryForMedia(dlClient, domain.MediaTypeMovie)
			tvCat := download.CategoryForMedia(dlClient, domain.MediaTypeSeries)
			switch r.Name {
			case "SABnzbd":
				if movieCat != "movies" || tvCat != "tv-sonarr" {
					t.Fatalf("%s: SABnzbd categories=(%q, %q), want (movies, tv-sonarr)", step, movieCat, tvCat)
				}
			case "qBittorrent":
				if movieCat != "radarr" || tvCat != "tv-qbit" {
					t.Fatalf("%s: qBittorrent categories=(%q, %q), want (radarr, tv-qbit)", step, movieCat, tvCat)
				}
			}
		}
	}

	assertBothCategories("after radarr->sonarr")

	// 3. Re-running Sonarr must be idempotent (Unchanged=2) and keep both categories.
	rep2, err := sonarrimport.ApplySnapshot(ctx, st, sonarrSnap, sonarrimport.Options{})
	if err != nil {
		t.Fatalf("2nd sonarr ApplySnapshot: %v", err)
	}
	if rep2.Counts.DownloadClients.Unchanged != 2 {
		t.Fatalf("expected 2 unchanged download clients on 2nd sonarr run, got %+v", rep2.Counts.DownloadClients)
	}
	assertBothCategories("after 2nd sonarr")

	// 4. Re-running Radarr must NOT wipe out TVCategory (Unchanged=2).
	rep3, err := radarrimport.ApplySnapshot(ctx, st, radarrSnap, radarrimport.Options{})
	if err != nil {
		t.Fatalf("2nd radarr ApplySnapshot: %v", err)
	}
	if rep3.DownloadClients.Unchanged != 2 {
		t.Fatalf("expected 2 unchanged download clients on 2nd radarr run, got %+v", rep3.DownloadClients)
	}
	assertBothCategories("after radarr->sonarr->radarr")
}

func TestSameNamedQualityProfilesAndCustomFormatsStayIsolatedAcrossRadarrAndSonarr(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	qBluray := domain.QualityBluray1080p
	qHDTV := domain.QualityHDTV1080p

	// 1. Radarr imports "HD-1080p" (cutoff=Bluray-1080p, LQ=-10000) and "LQ" (movie bad group "YIFY").
	radarrSnap := radarrimport.Snapshot{
		Source: "sqlite_db",
		CustomFormats: []domain.CustomFormat{
			{
				ID:   1,
				Name: "LQ",
				Specifications: []domain.CustomFormatSpecification{
					{Spec: domain.ReleaseGroupSpecification{Name: "YIFY", Pattern: `^(YIFY)$`}},
				},
			},
		},
		QualityProfiles: []domain.QualityProfile{
			{
				ID:                4,
				Name:              "HD-1080p",
				UpgradeAllowed:    false,
				Cutoff:            qBluray.ID,
				CutoffFormatScore: 10000,
				Items:             []domain.QualityProfileItem{{Quality: &qBluray, Allowed: true}},
				FormatItems:       []domain.ProfileFormatItem{{FormatID: 1, FormatName: "LQ", Score: -10000}},
				Language:          domain.LanguageOriginal,
			},
		},
	}
	if _, err := radarrimport.ApplySnapshot(ctx, st, radarrSnap, radarrimport.Options{}); err != nil {
		t.Fatalf("radarr ApplySnapshot: %v", err)
	}

	// 2. Sonarr imports "HD-1080p" (cutoff=HDTV-1080p, 0 CF scores) and "LQ" (TV bad group "MeGusta").
	sonarrSnap := sonarrimport.Snapshot{
		Source: "sqlite_db",
		CustomFormats: []domain.CustomFormat{
			{
				ID:   1,
				Name: "LQ",
				Specifications: []domain.CustomFormatSpecification{
					{Spec: domain.ReleaseGroupSpecification{Name: "MeGusta", Pattern: `^(MeGusta)$`}},
				},
			},
		},
		QualityProfiles: []domain.QualityProfile{
			{
				ID:                4,
				Name:              "HD-1080p",
				UpgradeAllowed:    true,
				Cutoff:            qHDTV.ID,
				CutoffFormatScore: 0,
				Items:             []domain.QualityProfileItem{{Quality: &qHDTV, Allowed: true}},
				FormatItems:       []domain.ProfileFormatItem{{FormatID: 1, FormatName: "LQ", Score: 0}},
				Language:          domain.LanguageOriginal,
			},
		},
	}
	rep1, err := sonarrimport.ApplySnapshot(ctx, st, sonarrSnap, sonarrimport.Options{})
	if err != nil {
		t.Fatalf("sonarr ApplySnapshot: %v", err)
	}
	if rep1.Counts.QualityProfiles.Created != 1 || rep1.Counts.CustomFormats.Created != 1 {
		t.Fatalf("expected Sonarr to create separate series profile+CF, got qp=%+v cf=%+v", rep1.Counts.QualityProfiles, rep1.Counts.CustomFormats)
	}

	// Verify Radarr's HD-1080p & LQ are 100% intact.
	movieProfs, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeMovie))
	if err != nil || len(movieProfs) != 1 {
		t.Fatalf("movie profiles = %+v (err=%v)", movieProfs, err)
	}
	if movieProfs[0].Cutoff != int64(qBluray.ID) || movieProfs[0].CutoffFormatScore != 10000 || !strings.Contains(movieProfs[0].FormatItemsJson, `-10000`) {
		t.Fatalf("Radarr HD-1080p was clobbered: %+v", movieProfs[0])
	}
	movieCFs, err := st.ReadQueries().ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeMovie))
	if err != nil || len(movieCFs) != 1 || !strings.Contains(movieCFs[0].SpecificationsJson, "YIFY") {
		t.Fatalf("Radarr LQ CF was clobbered: %+v (err=%v)", movieCFs, err)
	}

	// Verify Sonarr's HD-1080p & LQ are separate and intact.
	tvProfs, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil || len(tvProfs) != 1 {
		t.Fatalf("series profiles = %+v (err=%v)", tvProfs, err)
	}
	if tvProfs[0].Cutoff != int64(qHDTV.ID) || tvProfs[0].ID == movieProfs[0].ID {
		t.Fatalf("unexpected Sonarr HD-1080p: %+v", tvProfs[0])
	}
	tvCFs, err := st.ReadQueries().ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil || len(tvCFs) != 1 || !strings.Contains(tvCFs[0].SpecificationsJson, "MeGusta") {
		t.Fatalf("unexpected Sonarr LQ CF: %+v (err=%v)", tvCFs, err)
	}

	// Re-running both must be 100% idempotent.
	rep2, err := sonarrimport.ApplySnapshot(ctx, st, sonarrSnap, sonarrimport.Options{})
	if err != nil || rep2.Counts.QualityProfiles.Unchanged != 1 || rep2.Counts.CustomFormats.Unchanged != 1 {
		t.Fatalf("2nd sonarr run not idempotent: qp=%+v cf=%+v err=%v", rep2.Counts.QualityProfiles, rep2.Counts.CustomFormats, err)
	}
	rep3, err := radarrimport.ApplySnapshot(ctx, st, radarrSnap, radarrimport.Options{})
	if err != nil || rep3.QualityProfiles.Unchanged != 1 || rep3.CustomFormats.Unchanged != 1 {
		t.Fatalf("2nd radarr run not idempotent: qp=%+v cf=%+v err=%v", rep3.QualityProfiles, rep3.CustomFormats, err)
	}
}

func TestReadLiveAPIBlocksCrossOriginRedirect(t *testing.T) {
	var foreignHits atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer foreign.Close()

	sonarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, foreign.URL+"/signin/secret-path?token=unique-login-token-42#secretfrag", http.StatusFound)
	}))
	defer sonarrSrv.Close()

	_, err := sonarrimport.ReadLiveAPI(context.Background(), sonarrSrv.URL, "secret-sonarr-key", sonarrSrv.Client(), nil)
	if err == nil {
		t.Fatal("expected error on cross-origin redirect")
	}
	if !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect error, got: %v", err)
	}
	for _, secret := range []string{foreign.URL, "unique-login-token-42", "/signin", "secret-path", "secretfrag"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("redirect error leaked %q: %v", secret, err)
		}
	}
	if foreignHits.Load() != 0 {
		t.Fatalf("foreign host received %d requests; API key may have leaked", foreignHits.Load())
	}
}

func TestReadLiveAPIPaginationBoundsAndNonProgress(t *testing.T) {
	newMinimalSonarrServer := func(blocklistHandler, historyHandler http.HandlerFunc) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v3/rootfolder", "/api/v3/tag", "/api/v3/qualitydefinition",
				"/api/v3/customformat", "/api/v3/qualityprofile", "/api/v3/indexer",
				"/api/v3/downloadclient", "/api/v3/notification", "/api/v3/series",
				"/api/v3/importlistexclusion":
				_, _ = w.Write([]byte(`[]`))
			case "/api/v3/config/naming", "/api/v3/config/host":
				_, _ = w.Write([]byte(`{}`))
			case "/api/v3/blocklist":
				if blocklistHandler != nil {
					blocklistHandler(w, r)
					return
				}
				_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
			case "/api/v3/history":
				if historyHandler != nil {
					historyHandler(w, r)
					return
				}
				_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}

	t.Run("blocklist identical page loop terminates", func(t *testing.T) {
		var calls atomic.Int32
		srv := newMinimalSonarrServer(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":99999,"records":[{"seriesId":1,"sourceTitle":"Loop","date":"2024-01-01T00:00:00Z","protocol":"torrent"}]}`))
		}, nil)
		defer srv.Close()

		_, err := sonarrimport.ReadLiveAPI(context.Background(), srv.URL, "key", srv.Client(), nil)
		if err == nil {
			t.Fatal("expected error for identical blocklist page loop")
		}
		if !strings.Contains(err.Error(), "repeated identical page") {
			t.Fatalf("expected repeated identical page diagnostic, got: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected loop to stop on page 2, got %d requests (err=%v)", calls.Load(), err)
		}
	})

	t.Run("history duplicate IDs with advancing page number terminates", func(t *testing.T) {
		var calls atomic.Int32
		srv := newMinimalSonarrServer(nil, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			page := r.URL.Query().Get("page")
			_, _ = fmt.Fprintf(w, `{"page":%s,"pageSize":200,"totalRecords":99999,"records":[{"id":42,"seriesId":1,"sourceTitle":"Dup","date":"2024-01-01T00:00:00Z","eventType":"grabbed"}]}`, page)
		})
		defer srv.Close()

		_, err := sonarrimport.ReadLiveAPI(context.Background(), srv.URL, "key", srv.Client(), nil)
		if err == nil {
			t.Fatal("expected error for duplicate history record IDs")
		}
		if calls.Load() != 2 {
			t.Fatalf("expected loop to stop on page 2, got %d requests (err=%v)", calls.Load(), err)
		}
	})

	t.Run("history imports both pages", func(t *testing.T) {
		var calls atomic.Int32
		srv := newMinimalSonarrServer(nil, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			first, last := 1, 200
			if page == 2 {
				first, last = 201, 201
			} else if page != 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			records := make([]json.RawMessage, 0, last-first+1)
			for id := first; id <= last; id++ {
				records = append(records, json.RawMessage(fmt.Sprintf(`{"id":%d,"seriesId":1,"sourceTitle":"Item%d","date":"2024-01-01T00:00:00Z","eventType":"grabbed"}`, id, id)))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"page": page, "pageSize": 200, "totalRecords": 201, "records": records})
		})
		defer srv.Close()

		snap, err := sonarrimport.ReadLiveAPI(context.Background(), srv.URL, "key", srv.Client(), nil)
		if err != nil || len(snap.History) != 201 || calls.Load() != 2 {
			t.Fatalf("expected 201 history events in two requests, got %d events and %d requests, err=%v", len(snap.History), calls.Load(), err)
		}
		for i, event := range snap.History {
			if event.ID != int64(i+1) {
				t.Fatalf("history[%d] has ID %d", i, event.ID)
			}
		}
	})

	t.Run("blocklist exceeding max page cap terminates", func(t *testing.T) {
		var calls atomic.Int32
		srv := newMinimalSonarrServer(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			_, _ = fmt.Fprintf(w, `{"page":%d,"pageSize":200,"totalRecords":999999999,"records":[{"id":%d,"seriesId":1,"sourceTitle":"Item%d","date":"2024-01-01T00:00:00Z","protocol":"torrent"}]}`, page, n, n)
		}, nil)
		defer srv.Close()

		_, err := sonarrimport.ReadLiveAPI(context.Background(), srv.URL, "key", srv.Client(), nil)
		if err == nil {
			t.Fatal("expected error when blocklist exceeds max page cap")
		}
		if !strings.Contains(err.Error(), "safety limit") {
			t.Fatalf("expected safety limit error, got: %v", err)
		}
		if calls.Load() != 500 {
			t.Fatalf("expected exactly 500 page requests before cap, got %d", calls.Load())
		}
	})
}

func TestRunRejectsSameSourceAndTargetDB(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sonarrDB := filepath.Join(dir, "sonarr.db")

	db, err := sql.Open("sqlite", sonarrDB)
	if err != nil {
		t.Fatalf("open sonarr.db: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL); INSERT INTO Tags VALUES (1, 'anime');`); err != nil {
		t.Fatalf("seed sonarr.db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sonarr.db: %v", err)
	}

	beforeHash := sha256File(t, sonarrDB)

	t.Run("direct same path", func(t *testing.T) {
		if _, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   sonarrDB,
			TargetDB: sonarrDB,
		}); err == nil || !strings.Contains(err.Error(), "refer to the same file") {
			t.Fatalf("expected error when FromDB and TargetDB are the same path, got %v", err)
		}
		if gotHash := sha256File(t, sonarrDB); gotHash != beforeHash {
			t.Fatalf("source DB was modified despite same-file rejection")
		}
	})

	t.Run("missing source fails path comparison", func(t *testing.T) {
		_, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB: filepath.Join(dir, "missing-source.db"), TargetDB: filepath.Join(dir, "new-target.db"),
		})
		if err == nil || !strings.Contains(err.Error(), "compare source and target DB paths") {
			t.Fatalf("expected path comparison error, got %v", err)
		}
	})

	t.Run("uninspectable target fails path comparison", func(t *testing.T) {
		target := filepath.Join(dir, "loop.db")
		createTestSymlink(t, target, target)
		_, err := sonarrimport.Run(ctx, sonarrimport.Options{FromDB: sonarrDB, TargetDB: target})
		if err == nil || !strings.Contains(err.Error(), "compare source and target DB paths") {
			t.Fatalf("expected path comparison error, got %v", err)
		}
	})

	t.Run("symlink to same file", func(t *testing.T) {
		symlinkDB := filepath.Join(dir, "telecine-link.db")
		createTestSymlink(t, sonarrDB, symlinkDB)
		if _, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   sonarrDB,
			TargetDB: symlinkDB,
		}); err == nil || !strings.Contains(err.Error(), "refer to the same file") {
			t.Fatalf("expected error when FromDB and TargetDB refer to the same file via symlink, got %v", err)
		}
		if gotHash := sha256File(t, sonarrDB); gotHash != beforeHash {
			t.Fatalf("source DB was modified despite same-file rejection")
		}
	})

	t.Run("trailing whitespace hard link", func(t *testing.T) {
		trailingSrc := filepath.Join(dir, "sonarr-trailing.db ")
		tdb, err := sql.Open("sqlite", trailingSrc)
		if err != nil {
			t.Fatalf("open trailing-space sonarr db: %v", err)
		}
		if _, err := tdb.Exec(`CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL); INSERT INTO Tags VALUES (1, 'trailing');`); err != nil {
			_ = tdb.Close()
			t.Fatalf("seed trailing-space sonarr db: %v", err)
		}
		if err := tdb.Close(); err != nil {
			t.Fatalf("close trailing-space sonarr db: %v", err)
		}
		trailingHashBefore := sha256File(t, trailingSrc)
		hardlinkTarget := filepath.Join(dir, "hardlink-target.db")
		if err := os.Link(trailingSrc, hardlinkTarget); err != nil {
			t.Fatalf("create hard link: %v", err)
		}
		if _, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   trailingSrc,
			TargetDB: hardlinkTarget,
		}); err == nil || !strings.Contains(err.Error(), "refer to the same file") {
			t.Fatalf("expected error when trailing-whitespace FromDB is hard-linked to TargetDB, got %v", err)
		}
		if gotHash := sha256File(t, trailingSrc); gotHash != trailingHashBefore {
			t.Fatalf("trailing-whitespace source DB was modified despite same-file rejection")
		}
	})

	t.Run("injected TargetStore aliased via symlink", func(t *testing.T) {
		storeDB := filepath.Join(dir, "injected-store.db")
		st, err := store.Open(ctx, storeDB)
		if err != nil {
			t.Fatalf("open injected store: %v", err)
		}
		defer func() { _ = st.Close() }()

		storeAlias := filepath.Join(dir, "injected-store-link.db")
		createTestSymlink(t, storeDB, storeAlias)
		if _, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:      storeAlias,
			TargetStore: st,
		}); err == nil || !strings.Contains(err.Error(), "refer to the same file") {
			t.Fatalf("expected error when FromDB aliases injected TargetStore.Path(), got %v", err)
		}
	})
}

func createTestSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink %q -> %q: %v", link, target, err)
	}
}

func TestSonarrWebhookNullAndAbsentHeaderFields(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "sonarr-webhook.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sonarr-webhook.db: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE Notifications (
			Id INTEGER PRIMARY KEY,
			Name TEXT NOT NULL,
			Implementation TEXT NOT NULL,
			Settings TEXT NOT NULL,
			ConfigContract TEXT NOT NULL,
			OnGrab INTEGER NOT NULL DEFAULT 1,
			OnDownload INTEGER NOT NULL DEFAULT 1,
			OnUpgrade INTEGER NOT NULL DEFAULT 0,
			OnRename INTEGER NOT NULL DEFAULT 0,
			OnSeriesAdd INTEGER NOT NULL DEFAULT 0,
			OnSeriesDelete INTEGER NOT NULL DEFAULT 0,
			OnEpisodeFileDelete INTEGER NOT NULL DEFAULT 0,
			OnEpisodeFileDeleteForUpgrade INTEGER NOT NULL DEFAULT 0,
			OnHealthIssue INTEGER NOT NULL DEFAULT 0,
			OnHealthRestored INTEGER NOT NULL DEFAULT 0,
			OnApplicationUpdate INTEGER NOT NULL DEFAULT 0,
			OnManualInteractionRequired INTEGER NOT NULL DEFAULT 0,
			IncludeHealthWarnings INTEGER NOT NULL DEFAULT 0,
			Tags TEXT NOT NULL DEFAULT '[]'
		);
		INSERT INTO Notifications (Id, Name, Implementation, Settings, ConfigContract, OnGrab, OnDownload)
		VALUES (
			1,
			'HeaderEdgeCases',
			'Webhook',
			'{"url":"https://hooks.local/sonarr","method":1,"headers":[{"key":null,"value":"skip-null-key"},{"value":"skip-missing-key"},{"key":"   ","value":"skip-blank-key"},{"key":"X-Null-Val","value":null},{"key":"X-Missing-Val"},{"key":"X-Real","value":"ok"}]}',
			'WebhookSettings',
			1,
			1
		);
	`); err != nil {
		_ = db.Close()
		t.Fatalf("seed sonarr webhook notification: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sonarr-webhook.db: %v", err)
	}

	snap, err := sonarrimport.ReadSQLiteDB(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("ReadSQLiteDB: %v", err)
	}
	if len(snap.Notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(snap.Notifications))
	}
	ws, ok := snap.Notifications[0].Settings.(domain.WebhookSettings)
	if !ok {
		t.Fatalf("expected WebhookSettings, got %T", snap.Notifications[0].Settings)
	}
	want := []domain.WebhookHeader{
		{Key: "X-Null-Val", Value: ""},
		{Key: "X-Missing-Val", Value: ""},
		{Key: "X-Real", Value: "ok"},
	}
	if !slices.Equal(ws.Headers, want) {
		t.Fatalf("webhook headers = %+v, want %+v", ws.Headers, want)
	}
}

func TestRunDryRunSnapshotsExistingTargetDBWithoutMutation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	sonarrDB := filepath.Join(dir, "sonarr.db")
	sdb, err := sql.Open("sqlite", sonarrDB)
	if err != nil {
		t.Fatalf("open sonarr.db: %v", err)
	}
	if _, err := sdb.Exec(`
		CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL);
		INSERT INTO Tags VALUES (1, 'existing-tag'), (2, 'new-tag');
	`); err != nil {
		t.Fatalf("seed sonarr.db: %v", err)
	}
	if err := sdb.Close(); err != nil {
		t.Fatalf("close sonarr.db: %v", err)
	}

	t.Run("closed existing DB bytes mtime and WAL untouched", func(t *testing.T) {
		targetDB := filepath.Join(dir, "unmigrated-target.db")
		tdb, err := sql.Open("sqlite", targetDB)
		if err != nil {
			t.Fatalf("create target db: %v", err)
		}
		if _, err := tdb.Exec(`CREATE TABLE sentinel (id INTEGER PRIMARY KEY); INSERT INTO sentinel VALUES (1);`); err != nil {
			t.Fatalf("seed target db: %v", err)
		}
		if err := tdb.Close(); err != nil {
			t.Fatalf("close target db: %v", err)
		}

		beforeHash := sha256File(t, targetDB)
		beforeInfo, err := os.Stat(targetDB)
		if err != nil {
			t.Fatalf("stat target db: %v", err)
		}

		rep, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   sonarrDB,
			TargetDB: targetDB,
			DryRun:   true,
		})
		if err != nil {
			t.Fatalf("dry-run against existing target DB failed: %v", err)
		}
		if rep.Counts.Tags.Created != 2 {
			t.Fatalf("expected dry-run tags created=2, got %+v", rep.Counts.Tags)
		}

		afterHash := sha256File(t, targetDB)
		afterInfo, err := os.Stat(targetDB)
		if err != nil {
			t.Fatalf("stat target db after dry-run: %v", err)
		}
		if afterHash != beforeHash {
			t.Fatalf("dry-run mutated existing target DB bytes")
		}
		if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
			t.Fatalf("dry-run changed target DB mtime: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
		}
		if _, err := os.Stat(targetDB + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("dry-run created unexpected -wal sidecar on existing target DB")
		}
		if _, err := os.Stat(targetDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("dry-run created unexpected -shm sidecar on existing target DB")
		}
	})

	t.Run("active WAL target DB sees committed state without mutating live store", func(t *testing.T) {
		targetDB := filepath.Join(dir, "live-wal-target.db")
		liveStore, err := store.Open(ctx, targetDB)
		if err != nil {
			t.Fatalf("open live store: %v", err)
		}
		defer func() { _ = liveStore.Close() }()

		if _, err := liveStore.WriteQueries().CreateTag(ctx, "existing-tag"); err != nil {
			t.Fatalf("seed existing-tag: %v", err)
		}

		rep, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   sonarrDB,
			TargetDB: targetDB,
			DryRun:   true,
		})
		if err != nil {
			t.Fatalf("dry-run against live WAL store failed: %v", err)
		}
		if rep.Counts.Tags.Unchanged != 1 || rep.Counts.Tags.Created != 1 {
			t.Fatalf("expected dry-run tags unchanged=1 created=1, got %+v", rep.Counts.Tags)
		}

		tags, err := liveStore.ReadQueries().ListTags(ctx)
		if err != nil {
			t.Fatalf("ListTags: %v", err)
		}
		if len(tags) != 1 || tags[0].Label != "existing-tag" {
			t.Fatalf("dry-run mutated live store tags: %+v", tags)
		}
	})

	t.Run("symlink to active WAL target DB sees committed uncheckpointed data", func(t *testing.T) {
		realDir := filepath.Join(dir, "real-wal")
		linkDir := filepath.Join(dir, "link-wal")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatalf("mkdir realDir: %v", err)
		}
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			t.Fatalf("mkdir linkDir: %v", err)
		}

		realDB := filepath.Join(realDir, "live-wal-target.db")
		liveStore, err := store.Open(ctx, realDB)
		if err != nil {
			t.Fatalf("open live store: %v", err)
		}
		defer func() { _ = liveStore.Close() }()

		if _, err := liveStore.WriterDB().ExecContext(ctx, `PRAGMA wal_autocheckpoint=0; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
			t.Fatalf("disable wal_autocheckpoint: %v", err)
		}
		if _, err := liveStore.WriteQueries().CreateTag(ctx, "existing-tag"); err != nil {
			t.Fatalf("seed WAL-only existing-tag: %v", err)
		}
		walInfo, err := os.Stat(realDB + "-wal")
		if err != nil || walInfo.Size() == 0 {
			t.Fatalf("expected non-empty -wal file next to referent DB (info=%v err=%v)", walInfo, err)
		}

		linkDB := filepath.Join(linkDir, "telecine-link.db")
		createTestSymlink(t, realDB, linkDB)

		rep, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   sonarrDB,
			TargetDB: linkDB,
			DryRun:   true,
		})
		if err != nil {
			t.Fatalf("dry-run through symlink to live WAL store failed: %v", err)
		}
		if rep.Counts.Tags.Unchanged != 1 || rep.Counts.Tags.Created != 1 {
			t.Fatalf("expected symlink dry-run to see WAL-only tag (unchanged=1 created=1), got %+v", rep.Counts.Tags)
		}

		tags, err := liveStore.ReadQueries().ListTags(ctx)
		if err != nil {
			t.Fatalf("ListTags: %v", err)
		}
		if len(tags) != 1 || tags[0].Label != "existing-tag" {
			t.Fatalf("symlink dry-run mutated live store tags: %+v", tags)
		}
	})

	t.Run("cleanly closed WAL store target without sidecars on read-only mount", func(t *testing.T) {
		roDir := filepath.Join(t.TempDir(), "ro-closed-wal")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatalf("mkdir roDir: %v", err)
		}
		roDB := filepath.Join(roDir, "telecine.db")
		st, err := store.Open(ctx, roDB)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		if _, err := st.WriteQueries().CreateTag(ctx, "existing-tag"); err != nil {
			_ = st.Close()
			t.Fatalf("seed existing-tag: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		if _, err := os.Stat(roDB + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("expected cleanly closed WAL target to have no -wal sidecar, got err=%v", err)
		}
		if _, err := os.Stat(roDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("expected cleanly closed WAL target to have no -shm sidecar, got err=%v", err)
		}

		if err := os.Chmod(roDB, 0o444); err != nil {
			t.Fatalf("chmod roDB 0444: %v", err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatalf("chmod roDir 0555: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(roDir, 0o755)
			_ = os.Chmod(roDB, 0o644)
		})
		if probe, err := os.OpenFile(roDB, os.O_RDWR, 0); err == nil {
			_ = probe.Close()
			t.Skip("environment permits writes to 0444 file (e.g., running as root)")
		}

		_, err = sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   sonarrDB,
			TargetDB: roDB,
			DryRun:   true,
		})
		if err == nil || !strings.Contains(err.Error(), "private writable directory") {
			t.Fatalf("expected actionable error for read-only offline WAL preview, got %v", err)
		}
		if _, err := os.Stat(roDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("read-only target received an unexpected -shm sidecar: %v", err)
		}
	})

	t.Run("cleanly closed WAL store target in writable dir creates no sidecars", func(t *testing.T) {
		wDir := t.TempDir()
		wDB := filepath.Join(wDir, "telecine.db")
		st, err := store.Open(ctx, wDB)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		if _, err := st.WriteQueries().CreateTag(ctx, "existing-tag"); err != nil {
			_ = st.Close()
			t.Fatalf("seed existing-tag: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}

		beforeHash := sha256File(t, wDB)
		beforeInfo, err := os.Stat(wDB)
		if err != nil {
			t.Fatalf("stat wDB: %v", err)
		}

		rep, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   sonarrDB,
			TargetDB: wDB,
			DryRun:   true,
		})
		if err != nil {
			t.Fatalf("dry-run against writable closed WAL store failed: %v", err)
		}
		if rep.Counts.Tags.Unchanged != 1 || rep.Counts.Tags.Created != 1 {
			t.Fatalf("expected dry-run tags unchanged=1 created=1, got %+v", rep.Counts.Tags)
		}

		if gotHash := sha256File(t, wDB); gotHash != beforeHash {
			t.Fatalf("dry-run mutated closed WAL target DB bytes")
		}
		afterInfo, err := os.Stat(wDB)
		if err != nil {
			t.Fatalf("stat wDB after dry-run: %v", err)
		}
		if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
			t.Fatalf("dry-run changed closed WAL target DB mtime: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
		}
		if _, err := os.Stat(wDB + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("dry-run created unexpected -wal sidecar on closed WAL target")
		}
		if _, err := os.Stat(wDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("dry-run created unexpected -shm sidecar on closed WAL target")
		}
	})

	t.Run("offline detached WAL pair without shm previews uncheckpointed data without mutation", func(t *testing.T) {
		srcDir := t.TempDir()
		srcDB := filepath.Join(srcDir, "telecine.db")
		st, err := store.Open(ctx, srcDB)
		if err != nil {
			t.Fatalf("open source store: %v", err)
		}
		if _, err := st.WriterDB().ExecContext(ctx, `PRAGMA wal_autocheckpoint=0; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
			_ = st.Close()
			t.Fatalf("configure wal_autocheckpoint=0: %v", err)
		}
		if _, err := st.WriteQueries().CreateTag(ctx, "existing-tag"); err != nil {
			_ = st.Close()
			t.Fatalf("seed uncheckpointed existing-tag: %v", err)
		}
		srcDBBytes, err := os.ReadFile(srcDB)
		if err != nil {
			_ = st.Close()
			t.Fatalf("read srcDB: %v", err)
		}
		srcWALBytes, err := os.ReadFile(srcDB + "-wal")
		if err != nil || len(srcWALBytes) == 0 {
			_ = st.Close()
			t.Fatalf("expected nonempty srcDB -wal (len=%d err=%v)", len(srcWALBytes), err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close source store: %v", err)
		}

		offlineDir := t.TempDir()
		offlineDB := filepath.Join(offlineDir, "telecine.db")
		if err := os.WriteFile(offlineDB, srcDBBytes, 0o600); err != nil {
			t.Fatalf("write offlineDB: %v", err)
		}
		if err := os.WriteFile(offlineDB+"-wal", srcWALBytes, 0o600); err != nil {
			t.Fatalf("write offlineDB -wal: %v", err)
		}

		beforeDBHash := sha256File(t, offlineDB)
		beforeWALHash := sha256File(t, offlineDB+"-wal")

		rep, err := sonarrimport.Run(ctx, sonarrimport.Options{
			FromDB:   sonarrDB,
			TargetDB: offlineDB,
			DryRun:   true,
		})
		if err != nil {
			t.Fatalf("dry-run against offline detached WAL pair failed: %v", err)
		}
		if rep.Counts.Tags.Unchanged != 1 || rep.Counts.Tags.Created != 1 {
			t.Fatalf("expected offline WAL dry-run tags unchanged=1 created=1, got %+v", rep.Counts.Tags)
		}
		if got := sha256File(t, offlineDB); got != beforeDBHash {
			t.Fatalf("dry-run mutated offline target DB bytes")
		}
		if got := sha256File(t, offlineDB+"-wal"); got != beforeWALHash {
			t.Fatalf("dry-run mutated offline target -wal bytes")
		}
		if _, err := os.Stat(offlineDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("dry-run created unexpected -shm sidecar on offline WAL target")
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestReadLiveAPIRedirectIPv6ZoneCaseSensitivity(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects redirect when IPv6 zone case differs", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://[fe80::1%25eth0]/api/v3/rootfolder"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}),
		}

		_, err := sonarrimport.ReadLiveAPI(ctx, "http://[fe80::1%25Eth0]", "secret-key", client, nil)
		if err == nil {
			t.Fatal("expected cross-origin redirect error for IPv6 zone case mismatch")
		}
		if !strings.Contains(err.Error(), "refusing cross-origin redirect") {
			t.Fatalf("expected cross-origin redirect error, got: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected transport to be called once before redirect rejection, got %d", calls.Load())
		}
	})

	t.Run("allows redirect when IPv6 hex case and default port differ but zone matches", func(t *testing.T) {
		sentinel := errors.New("followed-same-origin-redirect")
		var calls atomic.Int32
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{"http://[fe80::1%25Eth0]/api/v3/rootfolder"}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    r,
					}, nil
				}
				return nil, sentinel
			}),
		}

		_, err := sonarrimport.ReadLiveAPI(ctx, "http://[FE80::1%25Eth0]:80", "secret-key", client, nil)
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected redirect to be followed and return sentinel error, got: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2 transport calls (initial + followed redirect), got %d", calls.Load())
		}
	})
}

func TestReadLiveAPICustomCheckRedirectPreservesSentinelError(t *testing.T) {
	const location = "/private-fixture-path?value=private-fixture-query"
	for _, tc := range []struct {
		name     string
		sentinel error
		wrap     bool
	}{
		{"custom sentinel", errors.New("custom-redirect-blocked"), true},
		{"wrapped ErrUseLastResponse", http.ErrUseLastResponse, true},
		{"exact ErrUseLastResponse", http.ErrUseLastResponse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{location}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				}),
				CheckRedirect: func(req *http.Request, _ []*http.Request) error {
					if tc.wrap {
						return fmt.Errorf("%w: %s", tc.sentinel, req.URL.RequestURI())
					}
					return tc.sentinel
				},
			}
			_, err := sonarrimport.ReadLiveAPI(context.Background(), "http://sonarr.example", "secret-key", client, config.NewRedactor())
			if err == nil || errors.Is(err, tc.sentinel) != tc.wrap {
				t.Fatalf("ReadLiveAPI error = %v, want error matching callback sentinel: %t", err, tc.wrap)
			}
			wantMessage := "returned HTTP 302"
			if tc.wrap {
				wantMessage = "redirect rejected by HTTP client policy"
			}
			if !strings.Contains(err.Error(), wantMessage) {
				t.Fatalf("ReadLiveAPI error = %v, want diagnostic %q", err, wantMessage)
			}
			if strings.Contains(err.Error(), "private-fixture-path") || strings.Contains(err.Error(), "private-fixture-query") {
				t.Fatalf("redirect error exposed its location: %v", err)
			}
		})
	}
}

func TestRunPreservesContextErrorsAfterRedaction(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Time{})
	defer cancelExpired()

	const apiKey = "test-sonarr-context-key"
	for _, tc := range []struct {
		ctx  context.Context
		want error
	}{
		{canceled, context.Canceled},
		{expired, context.DeadlineExceeded},
	} {
		t.Run(tc.want.Error(), func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("request with key %s: %w", req.Header.Get("X-Api-Key"), req.Context().Err())
			})}
			_, err := sonarrimport.Run(tc.ctx, sonarrimport.Options{
				FromURL:    "http://sonarr.example",
				FromAPIKey: apiKey,
				HTTPClient: client,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Run error = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), apiKey) {
				t.Fatalf("Run error exposed the API key: %v", err)
			}
		})
	}
}

func TestApplySnapshotSkipsMaskedWebhookBindingConflictWithoutDuplicate(t *testing.T) {
	ctx := context.Background()
	st, _ := openTempStore(t)
	stored, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Name: "Series webhook", Kind: string(domain.NotificationKindWebhook), MediaScope: string(domain.MediaTypeSeries), Enabled: 1,
		SettingsJson: `{"url":"https://original.example/notify","method":"POST","username":"admin","password":"stored-password"}`,
		TriggersJson: `{"onGrab":true}`, TagsJson: `[]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := sonarrimport.Snapshot{
		Source: "live_api",
		Notifications: []domain.NotificationConfig{{
			Name: stored.Name, Kind: domain.NotificationKindWebhook, MediaScope: domain.MediaTypeSeries, Enabled: true,
			Settings: domain.WebhookSettings{URL: "https://new.example/notify", Method: "POST", Username: "admin"},
			Triggers: domain.NotificationTriggers{OnGrab: true},
		}},
		MaskedSecretFields: []sonarrimport.MaskedCredentialProvider{{Kind: "notification", Name: stored.Name, MaskedFields: []string{"password"}}},
	}
	for _, dryRun := range []bool{true, false} {
		rep, err := sonarrimport.ApplySnapshot(ctx, st, snap, sonarrimport.Options{DryRun: dryRun})
		if err != nil || rep.Counts.Notifications.Skipped != 1 || rep.Counts.Notifications.Created != 0 ||
			!strings.Contains(strings.Join(rep.Warnings, "\n"), "notification endpoint or account changed") {
			t.Fatalf("dryRun=%t: expected notification skip, report=%+v err=%v", dryRun, rep, err)
		}
		if rows, err := st.ReadQueries().ListNotifications(ctx); err != nil || !slices.Equal(rows, []sqlc.Notification{stored}) {
			t.Fatalf("dryRun=%t: original row was changed or duplicated, err=%v", dryRun, err)
		}
	}
}

func TestSonarrImportCustomFormatSourceMappingAndDistinguishRaw(t *testing.T) {
	t.Parallel()

	dbPath, _, _ := buildSyntheticSonarrV4Fixture(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open synthetic sonarr.db: %v", err)
	}
	specsJSON := `[
		{"type":"SourceSpecification","body":{"name":"TV","value":1,"negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"TVRaw","value":2,"negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"Bluray","value":6,"negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"BlurayRaw","value":7,"negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"WEBRipRadarrFallback","value":8,"negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"BlurayRadarrFallback","value":9,"negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"TVRawStr1","value":"televisionraw","negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"TVRawStr2","value":"tvraw","negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"BlurayRawStr","value":"blurayraw","negate":false,"required":false}},
		{"type":"SourceSpecification","body":{"name":"CAM","value":"cam","negate":false,"required":false}}
	]`
	if _, err := db.Exec(`INSERT INTO CustomFormats (Id, Name, Specifications, IncludeCustomFormatWhenRenaming) VALUES (99, 'Sonarr-Sources-Test', ?, 0)`, specsJSON); err != nil {
		_ = db.Close()
		t.Fatalf("insert custom format: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close synthetic sonarr.db: %v", err)
	}

	ctx := context.Background()
	st, targetDBPath := openTempStore(t)
	rep, err := sonarrimport.Run(ctx, sonarrimport.Options{
		FromDB:           dbPath,
		TargetDB:         targetDBPath,
		SkipMissingFiles: true,
	})
	if err != nil {
		t.Fatalf("sonarrimport.Run: %v", err)
	}
	if rep.Counts.EpisodeFiles.Skipped != 1 || len(rep.MissingFiles) != 1 {
		t.Fatalf("expected the fixture's missing episode file skipped and listed: %+v %+v", rep.Counts.EpisodeFiles, rep.MissingFiles)
	}

	cfs, err := st.ReadQueries().ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeSeries))
	if err != nil {
		t.Fatalf("ListCustomFormatsByMediaType: %v", err)
	}
	var found *sqlc.CustomFormat
	for i := range cfs {
		if cfs[i].Name == "Sonarr-Sources-Test" {
			found = &cfs[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected imported custom format 'Sonarr-Sources-Test', got %+v", cfs)
	}

	const key = "sonarr-custom-format-test-key"
	srv, err := sonarr.NewServer(sonarr.ServerConfig{Store: st, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/v3/customformat/%d", found.ID)
	get := httptest.NewRequest(http.MethodGet, path, nil)
	get.Header.Set("X-Api-Key", key)
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, get)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET imported custom format: %d %s", getRec.Code, getRec.Body.String())
	}
	var updated sonarr.CustomFormatResource
	if err := json.Unmarshal(getRec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	returned := map[string]any{}
	for _, spec := range updated.Specifications {
		for _, field := range spec.Fields {
			if field.Name == "value" {
				returned[spec.Name] = field.Value
			}
		}
	}
	if returned["CAM"] != "cam" || returned["BlurayRadarrFallback"] != float64(6) {
		t.Fatalf("CAM and fallback Blu-ray API values = %v and %v, want cam and 6", returned["CAM"], returned["BlurayRadarrFallback"])
	}
	updated.Name += " (edited)"
	body, err := json.Marshal(updated)
	if err != nil {
		t.Fatal(err)
	}
	put := httptest.NewRequest(http.MethodPut, path, strings.NewReader(string(body)))
	put.Header.Set("X-Api-Key", key)
	put.Header.Set("Content-Type", "application/json")
	putRec := httptest.NewRecorder()
	srv.ServeHTTP(putRec, put)
	if putRec.Code != http.StatusAccepted {
		t.Fatalf("PUT imported custom format: %d %s", putRec.Code, putRec.Body.String())
	}
	row, err := st.ReadQueries().GetCustomFormat(ctx, found.ID)
	if err != nil || row.Name != updated.Name {
		t.Fatalf("custom format edit was not persisted: %v", err)
	}

	var specs []domain.CustomFormatSpecification
	if err := json.Unmarshal([]byte(row.SpecificationsJson), &specs); err != nil {
		t.Fatalf("unmarshal specifications: %v", err)
	}
	type wantSpec struct {
		source         domain.QualitySource
		distinguishRaw bool
	}
	wantByName := map[string]wantSpec{
		"TV":                   {source: domain.QualitySourceTV, distinguishRaw: true},
		"TVRaw":                {source: domain.QualitySourceTVRaw, distinguishRaw: false},
		"Bluray":               {source: domain.QualitySourceBluray, distinguishRaw: true},
		"BlurayRaw":            {source: domain.QualitySourceBlurayRaw, distinguishRaw: false},
		"WEBRipRadarrFallback": {source: domain.QualitySourceWEBRip, distinguishRaw: false},
		"BlurayRadarrFallback": {source: domain.QualitySourceBluray, distinguishRaw: false},
		"TVRawStr1":            {source: domain.QualitySourceTVRaw, distinguishRaw: false},
		"TVRawStr2":            {source: domain.QualitySourceTVRaw, distinguishRaw: false},
		"BlurayRawStr":         {source: domain.QualitySourceBlurayRaw, distinguishRaw: false},
		"CAM":                  {source: domain.QualitySourceCAM, distinguishRaw: false},
	}
	if len(specs) != len(wantByName) {
		t.Fatalf("got %d specifications, want %d", len(specs), len(wantByName))
	}
	seen := make(map[string]domain.SourceSpecification, len(wantByName))
	for _, wrapped := range specs {
		ss, ok := wrapped.Spec.(domain.SourceSpecification)
		if !ok {
			t.Fatalf("expected SourceSpecification, got %T", wrapped.Spec)
		}
		if _, dup := seen[ss.Name]; dup {
			t.Fatalf("duplicate specification name %q", ss.Name)
		}
		want, ok := wantByName[ss.Name]
		if !ok {
			t.Fatalf("unexpected spec name %q", ss.Name)
		}
		if ss.Source != want.source || ss.DistinguishRaw != want.distinguishRaw {
			t.Fatalf("spec %q = {Source:%q DistinguishRaw:%v}, want {Source:%q DistinguishRaw:%v}",
				ss.Name, ss.Source, ss.DistinguishRaw, want.source, want.distinguishRaw)
		}
		seen[ss.Name] = ss
	}
	for name := range wantByName {
		if _, ok := seen[name]; !ok {
			t.Fatalf("missing expected specification %q", name)
		}
	}

	// Radarr Blu-ray fallback (ID 9) must stay inclusive of Remux (DistinguishRaw=false),
	// whereas Sonarr Blu-ray (ID 6) distinguishes raw/remux (DistinguishRaw=true).
	eval := customformat.NewEvaluator()
	remuxInput := customformat.Input{Quality: domain.QualityModel{Quality: domain.QualityRemux1080p}}
	radarrMatched, err := eval.Calculate([]domain.CustomFormat{{
		ID:             1,
		Name:           "BlurayRadarrFallback",
		Specifications: []domain.CustomFormatSpecification{{Spec: seen["BlurayRadarrFallback"]}},
	}}, remuxInput)
	if err != nil {
		t.Fatalf("evaluate BlurayRadarrFallback: %v", err)
	}
	if len(radarrMatched) != 1 {
		t.Fatalf("expected Radarr Blu-ray fallback to match Remux-1080p, got %+v", radarrMatched)
	}
	sonarrMatched, err := eval.Calculate([]domain.CustomFormat{{
		ID:             2,
		Name:           "BluraySonarr",
		Specifications: []domain.CustomFormatSpecification{{Spec: seen["Bluray"]}},
	}}, remuxInput)
	if err != nil {
		t.Fatalf("evaluate Bluray: %v", err)
	}
	if len(sonarrMatched) != 0 {
		t.Fatalf("expected Sonarr Blu-ray (DistinguishRaw=true) NOT to match Remux-1080p, got %+v", sonarrMatched)
	}
}
