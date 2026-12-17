package main

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// BackupPaths holds the generated realistic Radarr, Sonarr, and Prowlarr backup zip paths.
type BackupPaths struct {
	Radarr   string `json:"radarr"`
	Sonarr   string `json:"sonarr"`
	Prowlarr string `json:"prowlarr"`
	// MissingFiles are the paths each backup catalogs without the file
	// existing, by backup: what a migration must list as missing on disk.
	MissingFiles map[string][]string `json:"missingFiles"`
}

// BackupConfig supplies live sandbox endpoints and paths embedded in generated backups.
type BackupConfig struct {
	BackupsDir string
	MediaDir   string
	SABPort    int
	QBitPort   int
	IndexerURL string
	ChaskiURL  string
	PosterURL  func(slug string) string
}

// GenerateAllBackups builds realistic-scale radarr.zip, sonarr.zip, and prowlarr.zip
// matching Telecine's exact radarrimport, sonarrimport, and prowlarrimport SQLite schemas.
func GenerateAllBackups(ctx context.Context, cfg BackupConfig) (BackupPaths, error) {
	if err := os.MkdirAll(cfg.BackupsDir, 0o750); err != nil {
		return BackupPaths{}, fmt.Errorf("mkdir backups dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.MediaDir, "movies"), 0o750); err != nil {
		return BackupPaths{}, fmt.Errorf("mkdir media movies dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.MediaDir, "tv"), 0o750); err != nil {
		return BackupPaths{}, fmt.Errorf("mkdir media tv dir: %w", err)
	}

	radarrZip := filepath.Join(cfg.BackupsDir, "radarr.zip")
	sonarrZip := filepath.Join(cfg.BackupsDir, "sonarr.zip")
	prowlarrZip := filepath.Join(cfg.BackupsDir, "prowlarr.zip")

	var radarrMissing, sonarrMissing []string
	if err := generateRadarrBackup(ctx, cfg, radarrZip, &radarrMissing); err != nil {
		return BackupPaths{}, fmt.Errorf("generate radarr backup: %w", err)
	}
	if err := generateSonarrBackup(ctx, cfg, sonarrZip, &sonarrMissing); err != nil {
		return BackupPaths{}, fmt.Errorf("generate sonarr backup: %w", err)
	}
	if err := generateProwlarrBackup(ctx, cfg, prowlarrZip); err != nil {
		return BackupPaths{}, fmt.Errorf("generate prowlarr backup: %w", err)
	}

	return BackupPaths{
		Radarr:       radarrZip,
		Sonarr:       sonarrZip,
		Prowlarr:     prowlarrZip,
		MissingFiles: map[string][]string{"radarr": radarrMissing, "sonarr": sonarrMissing},
	}, nil
}

type cfDef struct {
	Name    string
	Pattern string
	Score   int
}

var radarrTrashCFs = []cfDef{
	{"AMZN", `\b(amzn|amazon)\b`, 75},
	{"DV", `\b(dv|dovi|dolby[ ._-]?vision)\b`, 1500},
	{"HDR10Plus", `\bhdr10(plus|\+|p)\b`, 600},
	{"ATVP", `\b(atvp|apple[ ._-]?tv\+?)\b`, 90},
	{"NF", `\b(nf|netflix)\b`, 75},
	{"DSNP", `\b(dsnp|disney\+?)\b`, 75},
	{"HBO", `\b(hbo|hmax|max)\b`, 70},
	{"MA", `\b(ma|movies[ ._-]?anywhere)\b`, 85},
	{"HULU", `\bhulu\b`, 50},
	{"PCOK", `\b(pcok|peacock)\b`, 50},
	{"PMTP", `\b(pmtp|paramount\+?)\b`, 50},
	{"IMAX", `\bimax\b`, 800},
	{"IMAX Enhanced", `\bimax[ ._-]?enhanced\b`, 900},
	{"TrueHD ATMOS", `\btruehd.*atmos\b`, 1200},
	{"DTS X", `\bdts[ ._-]?x\b`, 1000},
	{"ATMOS (undefined)", `\batmos\b`, 400},
	{"DDPlus ATMOS", `\bdd(p|\+).*atmos\b`, 600},
	{"DDPlus", `\b(ddp|dd\+|eac3)\b`, 200},
	{"TrueHD", `\btruehd\b`, 500},
	{"DTS-HD MA", `\bdts[ ._-]?hd[ ._-]?ma\b`, 450},
	{"FLAC", `\bflac\b`, 150},
	{"HDR", `\bhdr\b`, 500},
	{"HDR10", `\bhdr10\b`, 525},
	{"DV HDR10", `\b(dv|dovi).*hdr10\b`, 1600},
	{"DV HDR10Plus", `\b(dv|dovi).*hdr10(plus|\+)\b`, 1700},
	{"Hybrid", `\bhybrid\b`, 250},
	{"Remaster", `\bremaster(ed)?\b`, 100},
	{"4K Remaster", `\b4k[ ._-]?remaster(ed)?\b`, 150},
	{"Criterion Collection", `\bcriterion\b`, 120},
	{"Repack/Proper", `\b(repack|proper)\b`, 5},
	{"Repack2", `\brepack2\b`, 6},
	{"x265 (HD)", `\b(x265|h265|hevc)\b`, 50},
	{"HQ", `\b(framestor|flux|ntb|epsilon)\b`, 300},
	{"HQ-Remux", `\bremux\b`, 350},
	{"HQ-WEBDL", `\bweb[ ._-]?dl\b`, 200},
	{"Uncut", `\buncut\b`, 40},
	{"Extended", `\bextended\b`, 40},
	{"Theatrical Cut", `\btheatrical\b`, 20},
	{"Special Edition", `\bspecial[ ._-]?edition\b`, 30},
	{"Directors Cut", `\bdirector'?s[ ._-]?cut\b`, 60},
}

var sonarrTrashCFs = []cfDef{
	{"AMZN", `\b(amzn|amazon)\b`, 75},
	{"ATVP", `\b(atvp|apple[ ._-]?tv\+?)\b`, 90},
	{"NF", `\b(nf|netflix)\b`, 75},
	{"DSNP", `\b(dsnp|disney\+?)\b`, 75},
	{"HBO", `\b(hbo|hmax|max)\b`, 70},
	{"HULU", `\bhulu\b`, 50},
	{"PCOK", `\b(pcok|peacock)\b`, 50},
	{"PMTP", `\b(pmtp|paramount\+?)\b`, 50},
	{"MA", `\b(ma|movies[ ._-]?anywhere)\b`, 85},
	{"DV", `\b(dv|dovi|dolby[ ._-]?vision)\b`, 1500},
	{"HDR10Plus", `\bhdr10(plus|\+|p)\b`, 600},
	{"HDR", `\bhdr\b`, 500},
	{"TrueHD ATMOS", `\btruehd.*atmos\b`, 1200},
	{"DDPlus ATMOS", `\bdd(p|\+).*atmos\b`, 600},
	{"TrueHD", `\btruehd\b`, 500},
	{"DTS-HD MA", `\bdts[ ._-]?hd[ ._-]?ma\b`, 450},
	{"FLAC", `\bflac\b`, 150},
	{"Repack/Proper", `\b(repack|proper)\b`, 5},
	{"Repack2", `\brepack2\b`, 6},
	{"AV1", `\bav1\b`, 10},
	{"10bit", `\b10bit\b`, 40},
	{"Uncensored", `\buncensored\b`, 50},
	{"Multi", `\bmulti\b`, 15},
	{"Hybrid", `\bhybrid\b`, 250},
	{"IMAX", `\bimax\b`, 400},
}

func buildCFSpecsJSON(name, pattern string) string {
	specs := []map[string]any{
		{
			"type": "ReleaseTitleSpecification",
			"body": map[string]any{
				"name":     name,
				"value":    pattern,
				"negate":   false,
				"required": true,
			},
		},
	}
	raw, _ := json.Marshal(specs)
	return string(raw)
}

// generateRadarrBackup writes the Radarr backup and appends to missing
// each movie file path it catalogs, none of which exist.
func generateRadarrBackup(ctx context.Context, cfg BackupConfig, zipPath string, missing *[]string) error {
	tmpDir, err := os.MkdirTemp("", "qa-radarr-db-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	dbPath := filepath.Join(tmpDir, "radarr.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}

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
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		_ = db.Close()
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = db.Close()
		return err
	}

	moviesRoot := filepath.Join(cfg.MediaDir, "movies")
	if _, err := tx.ExecContext(ctx, `INSERT INTO RootFolders (Id, Path) VALUES (1, ?)`, moviesRoot); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	for i, lbl := range []string{"4k", "hdr", "trash", "web", "remux"} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO Tags (Id, Label) VALUES (?, ?)`, i+1, lbl); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO NamingConfig (Id, ReplaceIllegalCharacters, StandardMovieFormat, MovieFolderFormat, ColonReplacementFormat, RenameMovies)
		 VALUES (1, 1, ?, ?, 4, 1)`,
		`{Movie CleanTitle} ({Release Year}) {tmdb-{TmdbId}} {[Custom Formats]} [{Quality Full}]`,
		`{Movie CleanTitle} ({Release Year}) {tmdb-{TmdbId}}`,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	configKVs := [][2]string{
		{"copyusinghardlinks", "True"},
		{"enablecompleteddownloadhandling", "True"},
		{"enablemediainfo", "True"},
		{"importextrafiles", "True"},
		{"extrafileextensions", "srt"},
		{"downloadpropersandrepacks", "PreferAndUpgrade"},
	}
	for _, kv := range configKVs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO Config (Key, Value) VALUES (?, ?)`, kv[0], kv[1]); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
	}

	// 40 TRaSH Custom Formats with IncludeCustomFormatWhenRenaming=1.
	formatItemsHD := make([]map[string]any, 0, len(radarrTrashCFs))
	formatItemsUHD := make([]map[string]any, 0, len(radarrTrashCFs))
	for i, cf := range radarrTrashCFs {
		cfID := i + 1
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO CustomFormats (Id, Name, Specifications, IncludeCustomFormatWhenRenaming) VALUES (?, ?, ?, 1)`,
			cfID, cf.Name, buildCFSpecsJSON(cf.Name, cf.Pattern),
		); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
		formatItemsHD = append(formatItemsHD, map[string]any{"format": cfID, "score": cf.Score / 2})
		formatItemsUHD = append(formatItemsUHD, map[string]any{"format": cfID, "score": cf.Score})
	}

	hdItemsJSON := mustJSON([]map[string]any{
		{"quality": 3, "items": []any{}, "allowed": true},  // WEBDL-1080p
		{"quality": 15, "items": []any{}, "allowed": true}, // WEBRip-1080p
		{"quality": 7, "items": []any{}, "allowed": true},  // Bluray-1080p
		{"quality": 30, "items": []any{}, "allowed": true}, // Remux-1080p
	})
	uhdItemsJSON := mustJSON([]map[string]any{
		{"quality": 3, "items": []any{}, "allowed": true},  // WEBDL-1080p
		{"quality": 7, "items": []any{}, "allowed": true},  // Bluray-1080p
		{"quality": 18, "items": []any{}, "allowed": true}, // WEBDL-2160p
		{"quality": 17, "items": []any{}, "allowed": true}, // WEBRip-2160p
		{"quality": 19, "items": []any{}, "allowed": true}, // Bluray-2160p
		{"quality": 31, "items": []any{}, "allowed": true}, // Remux-2160p
	})

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore)
		 VALUES (1, 'HD Bluray + WEB', 7, ?, 1, ?, 1, 0, 10000, 1),
		        (2, 'UHD Bluray + WEB', 19, ?, 1, ?, 1, 0, 10000, 1),
		        (3, 'HD-1080p', 7, ?, 1, ?, 0, 0, 10000, 1)`,
		hdItemsJSON, mustJSON(formatItemsHD),
		uhdItemsJSON, mustJSON(formatItemsUHD),
		hdItemsJSON, mustJSON(formatItemsHD),
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	// 250 movies (TMDB IDs 900001..900250 so QA journeys can freshly add Dune/Arrival/How to Rob a Bank).
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	stmtMeta, err := tx.PrepareContext(ctx,
		`INSERT INTO MovieMetadata (Id, TmdbId, ImdbId, Images, Genres, Title, SortTitle, CleanTitle, OriginalTitle, CleanOriginalTitle, OriginalLanguage, Status, Runtime, Year, Ratings, Recommendations, Certification, Studio, Overview, Popularity)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 3, ?, ?, ?, '[]', 'PG-13', 'Archive Studio', ?, ?)`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}
	stmtMovie, err := tx.PrepareContext(ctx,
		`INSERT INTO Movies (Id, Path, Monitored, QualityProfileId, Added, Tags, MovieFileId, MinimumAvailability, MovieMetadataId)
		 VALUES (?, ?, 1, ?, ?, ?, ?, 3, ?)`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}
	stmtMovieFile, err := tx.PrepareContext(ctx,
		`INSERT INTO MovieFiles (Id, MovieId, Quality, Size, DateAdded, SceneName, MediaInfo, ReleaseGroup, RelativePath, Languages, IndexerFlags, OriginalFilePath)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'FLUX', ?, '[1]', 0, ?)`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	mediaInfoJSON := `{"schemaRevision":16,"containerFormat":"Matroska","videoFormat":"h265","videoBitDepth":10,"videoHdrFormat":"hdr10","width":3840,"height":2160,"runTime":"02:05:00","videoFps":23.976,"primaryAudioStream":{"language":"eng","format":"eac3","profile":"Dolby Digital Plus Atmos","channels":6,"isAtmos":true},"audioStreams":[{"language":"eng","format":"eac3","profile":"Dolby Digital Plus Atmos","channels":6,"isAtmos":true}],"subtitleStreams":[{"language":"eng","format":"subrip"}]}`
	movieQualities := []string{
		`{"quality":18,"revision":{"version":1,"real":0,"isRepack":false}}`,
		`{"quality":7,"revision":{"version":1,"real":0,"isRepack":false}}`,
		`{"quality":3,"revision":{"version":1,"real":0,"isRepack":false}}`,
	}

	const movieCount = 250
	for i := 1; i <= movieCount; i++ {
		tmdbID := 900000 + i
		imdbID := fmt.Sprintf("tt%07d", tmdbID)
		year := 1995 + (i % 30)
		title := fmt.Sprintf("Archive Cinema %03d", i)
		clean := fmt.Sprintf("archivecinema%03d", i)
		posterURL := cfg.PosterURL(fmt.Sprintf("movie-%d", tmdbID))
		images := mustJSON([]map[string]string{{"coverType": "poster", "url": posterURL, "remoteUrl": posterURL}})
		genres := `["Drama","Sci-Fi"]`
		ratings := `{"imdb":{"votes":42000,"value":7.6,"type":"user"}}`
		runtime := 95 + (i % 60)

		if _, err := stmtMeta.ExecContext(ctx,
			i, tmdbID, imdbID, images, genres, title, strings.ToLower(title), clean, title, clean,
			runtime, year, ratings, fmt.Sprintf("Archive movie fixture #%d.", i), 20.0+float64(i%50),
		); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}

		movieFileID := 0
		if i <= 150 {
			movieFileID = i
		}
		qpID := 1 + (i % 2)
		moviePath := filepath.Join(moviesRoot, fmt.Sprintf("%s (%d) {tmdb-%d}", title, year, tmdbID))
		added := baseTime.Add(time.Duration(i) * time.Hour).Format(time.RFC3339)
		tags := "[1]"
		if i%2 == 0 {
			tags = "[1,2]"
		}

		if _, err := stmtMovie.ExecContext(ctx, i, moviePath, qpID, added, tags, movieFileID, i); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}

		if movieFileID > 0 {
			scene := fmt.Sprintf("Archive.Cinema.%03d.%d.2160p.AMZN.WEB-DL.DDP5.1.H.265-FLUX", i, year)
			relFile := fmt.Sprintf("%s (%d) {tmdb-%d} [AMZN] [WEBDL-2160p].mkv", title, year, tmdbID)
			origPath := filepath.Join(cfg.MediaDir, "downloads", "usenet", "complete", "movies", scene, scene+".mkv")
			if _, err := stmtMovieFile.ExecContext(ctx,
				movieFileID, i, movieQualities[i%len(movieQualities)], int64(8_000_000_000+i*1_000_000),
				added, scene, mediaInfoJSON, relFile, origPath,
			); err != nil {
				_ = tx.Rollback()
				_ = db.Close()
				return err
			}
			*missing = append(*missing, filepath.Join(moviePath, relFile))
		}
	}
	_ = stmtMeta.Close()
	_ = stmtMovie.Close()
	_ = stmtMovieFile.Close()

	// 2,000 Radarr history rows across the 250 movies (valid Radarr event types: 1, 3, 4, 6, 8).
	stmtHist, err := tx.PrepareContext(ctx,
		`INSERT INTO History (Id, SourceTitle, Date, Quality, Data, EventType, DownloadId, MovieId, Languages)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, '[1]')`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}
	radarrEvents := []int{1, 3, 1, 3, 8, 4, 6, 3}
	for i := 1; i <= 2000; i++ {
		movieID := ((i - 1) % movieCount) + 1
		evType := radarrEvents[(i-1)%len(radarrEvents)]
		srcTitle := fmt.Sprintf("Archive.Cinema.%03d.2024.2160p.AMZN.WEB-DL.H.265-FLUX", movieID)
		dt := baseTime.Add(time.Duration(i) * 15 * time.Minute).Format(time.RFC3339)
		dlID := fmt.Sprintf("radarr-hist-dl-%04d", i)
		if _, err := stmtHist.ExecContext(ctx,
			i, srcTitle, dt, movieQualities[i%len(movieQualities)],
			`{"indexer":"Sandbox Newznab","downloadClient":"SABnzbd"}`, evType, dlID, movieID,
		); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
	}
	_ = stmtHist.Close()

	// Download clients pointing to sandbox's live local ports.
	sabSettings := mustJSON(map[string]any{
		"host":          "127.0.0.1",
		"port":          cfg.SABPort,
		"useSsl":        false,
		"apiKey":        "qa-sab-key",
		"movieCategory": "movies",
	})
	qbitSettings := mustJSON(map[string]any{
		"host":          "127.0.0.1",
		"port":          cfg.QBitPort,
		"useSsl":        false,
		"username":      "admin",
		"password":      "adminadmin",
		"movieCategory": "movies",
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO DownloadClients (Id, Enable, Name, Implementation, Settings, ConfigContract, Priority, RemoveCompletedDownloads, RemoveFailedDownloads, Tags)
		 VALUES (1, 1, 'SABnzbd', 'Sabnzbd', ?, 'SabnzbdSettings', 1, 1, 1, '[]'),
		        (2, 1, 'qBittorrent', 'QBittorrent', ?, 'QBittorrentSettings', 2, 1, 1, '[]')`,
		sabSettings, qbitSettings,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	// Newznab indexer pointing to sandbox's live local port.
	idxSettings := mustJSON(map[string]any{
		"baseUrl":    cfg.IndexerURL,
		"apiPath":    "/api",
		"apiKey":     "qa-idx-key",
		"categories": []int{2000, 2030, 2040, 2045},
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, EnableRss, EnableAutomaticSearch, EnableInteractiveSearch, Priority, Tags)
		 VALUES (1, 'Sandbox Newznab', 'Newznab', ?, 'NewznabSettings', 1, 1, 1, 25, '[]')`,
		idxSettings,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	// Chaski webhook pointing to <chaskiUrl>/hooks/radarr.
	chaskiSettings := mustJSON(map[string]any{
		"url":    cfg.ChaskiURL + "/hooks/radarr",
		"method": 1,
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO Notifications (Id, Name, OnGrab, OnDownload, Settings, Implementation, ConfigContract, OnUpgrade, Tags, OnRename, OnHealthIssue, IncludeHealthWarnings, OnMovieDelete, OnMovieAdded)
		 VALUES (1, 'Chaski', 1, 1, ?, 'Webhook', 'WebhookSettings', 1, '[]', 1, 1, 0, 0, 1)`,
		chaskiSettings,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	if err := tx.Commit(); err != nil {
		_ = db.Close()
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}

	configXML := `<Config><ApiKey>radarrqa0123456789abcdef01234567</ApiKey><Port>7878</Port><UrlBase></UrlBase></Config>`
	return writeBackupZip(zipPath, map[string][]byte{
		"radarr.db":  mustReadFileBytes(dbPath),
		"config.xml": []byte(configXML),
	})
}

// generateSonarrBackup writes the Sonarr backup and appends to missing
// each episode file path it catalogs, none of which exist.
func generateSonarrBackup(ctx context.Context, cfg BackupConfig, zipPath string, missing *[]string) error {
	tmpDir, err := os.MkdirTemp("", "qa-sonarr-db-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	dbPath := filepath.Join(tmpDir, "sonarr.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}

	ddl := `
CREATE TABLE RootFolders (Id INTEGER PRIMARY KEY AUTOINCREMENT, Path TEXT NOT NULL);
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE NamingConfig (Id INTEGER PRIMARY KEY AUTOINCREMENT, RenameEpisodes INTEGER NOT NULL, ReplaceIllegalCharacters INTEGER NOT NULL, ColonReplacementFormat INTEGER NOT NULL, CustomColonReplacementFormat TEXT, MultiEpisodeStyle INTEGER NOT NULL, StandardEpisodeFormat TEXT, DailyEpisodeFormat TEXT, AnimeEpisodeFormat TEXT, SeriesFolderFormat TEXT, SeasonFolderFormat TEXT, SpecialsFolderFormat TEXT);
CREATE TABLE QualityDefinitions (Id INTEGER PRIMARY KEY AUTOINCREMENT, Quality INTEGER NOT NULL, Title TEXT NOT NULL, MinSize NUMERIC, MaxSize NUMERIC, PreferredSize NUMERIC);
CREATE TABLE CustomFormats (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Specifications TEXT NOT NULL, IncludeCustomFormatWhenRenaming INTEGER NOT NULL);
CREATE TABLE QualityProfiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Cutoff INTEGER NOT NULL, Items TEXT NOT NULL, Language INTEGER, FormatItems TEXT NOT NULL, UpgradeAllowed INTEGER, MinFormatScore INTEGER NOT NULL, CutoffFormatScore INTEGER NOT NULL, MinUpgradeFormatScore INTEGER NOT NULL DEFAULT 1);
CREATE TABLE Series (Id INTEGER PRIMARY KEY AUTOINCREMENT, TvdbId INTEGER NOT NULL, TvRageId INTEGER NOT NULL DEFAULT 0, ImdbId TEXT, TvMazeId INTEGER NOT NULL DEFAULT 0, TmdbId INTEGER NOT NULL DEFAULT 0, Title TEXT NOT NULL, TitleSlug TEXT, CleanTitle TEXT, SortTitle TEXT, Status INTEGER NOT NULL, Overview TEXT, AirTime TEXT, Monitored INTEGER NOT NULL, QualityProfileId INTEGER NOT NULL, SeasonFolder INTEGER NOT NULL, SeriesType INTEGER NOT NULL, Network TEXT, Path TEXT NOT NULL, RootFolderPath TEXT, Year INTEGER NOT NULL, FirstAired DATETIME, LastInfoSync DATETIME, Runtime INTEGER NOT NULL, Images TEXT NOT NULL, Genres TEXT, Tags TEXT, Added DATETIME, Ratings TEXT, Certification TEXT, UseSceneNumbering INTEGER NOT NULL, OriginalLanguage INTEGER NOT NULL DEFAULT 1, Seasons TEXT NOT NULL, AlternateTitles TEXT);
CREATE TABLE EpisodeFiles (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, SeasonNumber INTEGER NOT NULL, RelativePath TEXT NOT NULL, Size INTEGER NOT NULL, DateAdded DATETIME NOT NULL, OriginalFilePath TEXT, SceneName TEXT, ReleaseGroup TEXT, Quality TEXT NOT NULL, Languages TEXT NOT NULL, MediaInfo TEXT, IndexerFlags INTEGER NOT NULL DEFAULT 0);
CREATE TABLE Episodes (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, TvdbId INTEGER NOT NULL, EpisodeFileId INTEGER NOT NULL DEFAULT 0, SeasonNumber INTEGER NOT NULL, EpisodeNumber INTEGER NOT NULL, AbsoluteEpisodeNumber INTEGER, SceneSeasonNumber INTEGER, SceneEpisodeNumber INTEGER, SceneAbsoluteEpisodeNumber INTEGER, Title TEXT, Overview TEXT, AirDate TEXT, AirDateUtc DATETIME, Runtime INTEGER NOT NULL DEFAULT 0, Monitored INTEGER NOT NULL, FinaleType TEXT);
CREATE TABLE Indexers (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, EnableRss INTEGER, EnableAutomaticSearch INTEGER, EnableInteractiveSearch INTEGER NOT NULL, Priority INTEGER NOT NULL DEFAULT 25, Tags TEXT);
CREATE TABLE DownloadClients (Id INTEGER PRIMARY KEY AUTOINCREMENT, Enable INTEGER NOT NULL, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT NOT NULL, Priority INTEGER NOT NULL DEFAULT 1, RemoveCompletedDownloads INTEGER NOT NULL DEFAULT 1, RemoveFailedDownloads INTEGER NOT NULL DEFAULT 1, Tags TEXT);
CREATE TABLE Notifications (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, OnGrab INTEGER NOT NULL, OnDownload INTEGER NOT NULL, Settings TEXT NOT NULL, Implementation TEXT NOT NULL, ConfigContract TEXT, OnUpgrade INTEGER, Tags TEXT, OnRename INTEGER NOT NULL, OnSeriesAdd INTEGER NOT NULL DEFAULT 0, OnSeriesDelete INTEGER NOT NULL DEFAULT 0, OnEpisodeFileDelete INTEGER NOT NULL DEFAULT 0, OnEpisodeFileDeleteForUpgrade INTEGER NOT NULL DEFAULT 0, OnHealthIssue INTEGER NOT NULL, IncludeHealthWarnings INTEGER NOT NULL, OnHealthRestored INTEGER NOT NULL DEFAULT 0, OnApplicationUpdate INTEGER NOT NULL DEFAULT 0, OnManualInteractionRequired INTEGER NOT NULL DEFAULT 0);
CREATE TABLE Blocklist (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, EpisodeIds TEXT NOT NULL, SourceTitle TEXT NOT NULL, Quality TEXT NOT NULL, Date DATETIME NOT NULL, PublishedDate DATETIME, Protocol INTEGER, Indexer TEXT, Message TEXT, TorrentInfoHash TEXT, Languages TEXT NOT NULL, IndexerFlags INTEGER NOT NULL DEFAULT 0);
CREATE TABLE History (Id INTEGER PRIMARY KEY AUTOINCREMENT, SeriesId INTEGER NOT NULL, EpisodeId INTEGER NOT NULL DEFAULT 0, SourceTitle TEXT NOT NULL, Date DATETIME NOT NULL, Quality TEXT NOT NULL, Data TEXT NOT NULL, EventType INTEGER, DownloadId TEXT, Languages TEXT NOT NULL);
`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		_ = db.Close()
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = db.Close()
		return err
	}

	tvRoot := filepath.Join(cfg.MediaDir, "tv")
	if _, err := tx.ExecContext(ctx, `INSERT INTO RootFolders (Id, Path) VALUES (1, ?)`, tvRoot); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	for i, lbl := range []string{"tv-4k", "hdr", "ongoing", "anime"} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO Tags (Id, Label) VALUES (?, ?)`, i+1, lbl); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO NamingConfig (Id, RenameEpisodes, ReplaceIllegalCharacters, ColonReplacementFormat, CustomColonReplacementFormat, MultiEpisodeStyle, StandardEpisodeFormat, DailyEpisodeFormat, AnimeEpisodeFormat, SeriesFolderFormat, SeasonFolderFormat, SpecialsFolderFormat)
		 VALUES (1, 1, 1, 4, '', 4, ?, ?, ?, ?, ?, ?)`,
		`{Series TitleYear} - S{season:00}E{episode:00} - {Episode CleanTitle} {[Custom Formats]}{[Quality Full]}`,
		`{Series TitleYear} - {Air-Date} - {Episode CleanTitle} {[Quality Full]}`,
		`{Series TitleYear} - S{season:00}E{episode:00} - {absolute:000} - {Episode CleanTitle}`,
		`{Series TitleYear}`,
		`Season {season:00}`,
		`Specials`,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	// 25 Sonarr Custom Formats.
	formatItemsTV := make([]map[string]any, 0, len(sonarrTrashCFs))
	for i, cf := range sonarrTrashCFs {
		cfID := i + 1
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO CustomFormats (Id, Name, Specifications, IncludeCustomFormatWhenRenaming) VALUES (?, ?, ?, 1)`,
			cfID, cf.Name, buildCFSpecsJSON(cf.Name, cf.Pattern),
		); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
		formatItemsTV = append(formatItemsTV, map[string]any{"format": cfID, "score": cf.Score})
	}

	tvItems1080 := mustJSON([]map[string]any{
		{"quality": 3, "items": []any{}, "allowed": true},
		{"quality": 15, "items": []any{}, "allowed": true},
		{"quality": 7, "items": []any{}, "allowed": true},
	})
	tvItems2160 := mustJSON([]map[string]any{
		{"quality": 3, "items": []any{}, "allowed": true},
		{"quality": 18, "items": []any{}, "allowed": true},
		{"quality": 17, "items": []any{}, "allowed": true},
		{"quality": 19, "items": []any{}, "allowed": true},
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO QualityProfiles (Id, Name, Cutoff, Items, Language, FormatItems, UpgradeAllowed, MinFormatScore, CutoffFormatScore, MinUpgradeFormatScore)
		 VALUES (1, 'WEB-1080p', 3, ?, 1, ?, 1, 0, 10000, 1),
		        (2, 'WEB-2160p', 18, ?, 1, ?, 1, 0, 10000, 1),
		        (3, 'HD-1080p', 3, ?, 1, '[]', 1, 0, 0, 1)`,
		tvItems1080, mustJSON(formatItemsTV),
		tvItems2160, mustJSON(formatItemsTV),
		tvItems1080,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	// 50 series with 20 episodes each = 1,000 episodes (TVDB IDs 800001..800050 so Severance 371980 can be added fresh).
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	stmtSeries, err := tx.PrepareContext(ctx,
		`INSERT INTO Series (Id, TvdbId, ImdbId, TmdbId, Title, TitleSlug, CleanTitle, SortTitle, Status, Overview, AirTime, Monitored, QualityProfileId, SeasonFolder, SeriesType, Network, Path, RootFolderPath, Year, FirstAired, Runtime, Images, Genres, Tags, Added, Ratings, Certification, UseSceneNumbering, OriginalLanguage, Seasons)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, '21:00', 1, ?, 1, 0, 'QA Network', ?, ?, ?, ?, 45, ?, '["Drama","Thriller"]', '[1]', ?, '{"votes":5000,"value":8.1}', 'TV-MA', 0, 1, '[{"seasonNumber":1,"monitored":true},{"seasonNumber":2,"monitored":true}]')`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}
	stmtEp, err := tx.PrepareContext(ctx,
		`INSERT INTO Episodes (Id, SeriesId, TvdbId, EpisodeFileId, SeasonNumber, EpisodeNumber, Title, Overview, AirDate, AirDateUtc, Runtime, Monitored)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 45, 1)`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}
	stmtEpFile, err := tx.PrepareContext(ctx,
		`INSERT INTO EpisodeFiles (Id, SeriesId, SeasonNumber, RelativePath, Size, DateAdded, OriginalFilePath, SceneName, ReleaseGroup, Quality, Languages, IndexerFlags)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'NTb', ?, '[1]', 0)`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	epQuality := `{"quality":18,"revision":{"version":1,"real":0,"isRepack":false}}`
	const seriesCount = 50
	const epsPerSeries = 20
	epID := 0
	epFileID := 0
	for sIdx := 1; sIdx <= seriesCount; sIdx++ {
		tvdbID := 800000 + sIdx
		imdbID := fmt.Sprintf("tt%07d", tvdbID)
		year := 2018 + (sIdx % 8)
		title := fmt.Sprintf("Archive Series %02d", sIdx)
		slug := fmt.Sprintf("archive-series-%02d", sIdx)
		clean := fmt.Sprintf("archiveseries%02d", sIdx)
		posterURL := cfg.PosterURL(fmt.Sprintf("series-%d", tvdbID))
		images := mustJSON([]map[string]string{{"coverType": "poster", "url": posterURL, "remoteUrl": posterURL}})
		seriesPath := filepath.Join(tvRoot, fmt.Sprintf("%s (%d)", title, year))
		added := baseTime.Add(time.Duration(sIdx) * time.Hour).Format(time.RFC3339)
		firstAired := fmt.Sprintf("%d-01-10T00:00:00Z", year)

		if _, err := stmtSeries.ExecContext(ctx,
			sIdx, tvdbID, imdbID, tvdbID, title, slug, clean, strings.ToLower(title),
			fmt.Sprintf("Archive series fixture #%d.", sIdx), 1+(sIdx%2),
			seriesPath, tvRoot, year, firstAired, images, added,
		); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}

		for season := 1; season <= 2; season++ {
			for epNum := 1; epNum <= 10; epNum++ {
				epID++
				fileID := 0
				if season == 1 {
					epFileID++
					fileID = epFileID
				}
				airDate := fmt.Sprintf("%d-%02d-%02d", year+season-1, (epNum%12)+1, (epNum%27)+1)
				epTitle := fmt.Sprintf("Chapter %d.%02d", season, epNum)
				if _, err := stmtEp.ExecContext(ctx,
					epID, sIdx, tvdbID*100+season*20+epNum, fileID, season, epNum,
					epTitle, fmt.Sprintf("Episode %d of season %d.", epNum, season),
					airDate, airDate+"T02:00:00Z",
				); err != nil {
					_ = tx.Rollback()
					_ = db.Close()
					return err
				}
				if fileID > 0 {
					scene := fmt.Sprintf("Archive.Series.%02d.S%02dE%02d.2160p.ATVP.WEB-DL.DDP5.1.H.265-NTb", sIdx, season, epNum)
					relPath := filepath.Join(fmt.Sprintf("Season %02d", season), fmt.Sprintf("%s (%d) - S%02dE%02d - %s [ATVP][WEBDL-2160p].mkv", title, year, season, epNum, epTitle))
					origPath := filepath.Join(cfg.MediaDir, "downloads", "usenet", "complete", "tv-sonarr", scene, scene+".mkv")
					if _, err := stmtEpFile.ExecContext(ctx,
						fileID, sIdx, season, relPath, int64(2_200_000_000+epID*100_000),
						added, origPath, scene, epQuality,
					); err != nil {
						_ = tx.Rollback()
						_ = db.Close()
						return err
					}
					*missing = append(*missing, filepath.Join(seriesPath, relPath))
				}
			}
		}
	}
	_ = stmtSeries.Close()
	_ = stmtEp.Close()
	_ = stmtEpFile.Close()

	// 2,000 Sonarr history rows across the 50 series & 1,000 episodes.
	stmtHist, err := tx.PrepareContext(ctx,
		`INSERT INTO History (Id, SeriesId, EpisodeId, SourceTitle, Date, Quality, Data, EventType, DownloadId, Languages)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '[1]')`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}
	sonarrEvents := []int{1, 3, 1, 3, 6, 4, 5, 3}
	totalEps := seriesCount * epsPerSeries
	for i := 1; i <= 2000; i++ {
		eID := ((i - 1) % totalEps) + 1
		sID := ((eID - 1) / epsPerSeries) + 1
		evType := sonarrEvents[(i-1)%len(sonarrEvents)]
		srcTitle := fmt.Sprintf("Archive.Series.%02d.S01E%02d.2160p.ATVP.WEB-DL.H.265-NTb", sID, ((eID-1)%10)+1)
		dt := baseTime.Add(time.Duration(i) * 15 * time.Minute).Format(time.RFC3339)
		dlID := fmt.Sprintf("sonarr-hist-dl-%04d", i)
		if _, err := stmtHist.ExecContext(ctx,
			i, sID, eID, srcTitle, dt, epQuality,
			`{"indexer":"Sandbox Newznab","downloadClient":"SABnzbd"}`, evType, dlID,
		); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
	}
	_ = stmtHist.Close()

	// Download clients pointing to sandbox's live local ports.
	sabSettings := mustJSON(map[string]any{
		"host":       "127.0.0.1",
		"port":       cfg.SABPort,
		"useSsl":     false,
		"apiKey":     "qa-sab-key",
		"tvCategory": "tv-sonarr",
	})
	qbitSettings := mustJSON(map[string]any{
		"host":       "127.0.0.1",
		"port":       cfg.QBitPort,
		"useSsl":     false,
		"username":   "admin",
		"password":   "adminadmin",
		"tvCategory": "tv-sonarr",
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO DownloadClients (Id, Enable, Name, Implementation, Settings, ConfigContract, Priority, RemoveCompletedDownloads, RemoveFailedDownloads, Tags)
		 VALUES (1, 1, 'SABnzbd', 'Sabnzbd', ?, 'SabnzbdSettings', 1, 1, 1, '[]'),
		        (2, 1, 'qBittorrent', 'QBittorrent', ?, 'QBittorrentSettings', 2, 1, 1, '[]')`,
		sabSettings, qbitSettings,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	// Newznab indexer pointing to sandbox's live local port.
	idxSettings := mustJSON(map[string]any{
		"baseUrl":    cfg.IndexerURL,
		"apiPath":    "/api",
		"apiKey":     "qa-idx-key",
		"categories": []int{5000, 5030, 5040, 5045},
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, EnableRss, EnableAutomaticSearch, EnableInteractiveSearch, Priority, Tags)
		 VALUES (1, 'Sandbox Newznab', 'Newznab', ?, 'NewznabSettings', 1, 1, 1, 25, '[]')`,
		idxSettings,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	// Colliding "Chaski" webhook pointing to <chaskiUrl>/hooks/sonarr.
	chaskiSettings := mustJSON(map[string]any{
		"url":    cfg.ChaskiURL + "/hooks/sonarr",
		"method": 1,
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO Notifications (Id, Name, OnGrab, OnDownload, Settings, Implementation, ConfigContract, OnUpgrade, Tags, OnRename, OnSeriesAdd, OnHealthIssue, IncludeHealthWarnings)
		 VALUES (1, 'Chaski', 1, 1, ?, 'Webhook', 'WebhookSettings', 1, '[]', 1, 1, 1, 0)`,
		chaskiSettings,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	if err := tx.Commit(); err != nil {
		_ = db.Close()
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}

	configXML := `<Config><ApiKey>sonarrqa0123456789abcdef01234567</ApiKey><Port>8989</Port><UrlBase></UrlBase></Config>`
	return writeBackupZip(zipPath, map[string][]byte{
		"sonarr.db":  mustReadFileBytes(dbPath),
		"config.xml": []byte(configXML),
	})
}

func generateProwlarrBackup(ctx context.Context, cfg BackupConfig, zipPath string) error {
	tmpDir, err := os.MkdirTemp("", "qa-prowlarr-db-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	dbPath := filepath.Join(tmpDir, "prowlarr.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}

	ddl := `
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE Indexers (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, Enable INTEGER NOT NULL, Priority INTEGER NOT NULL DEFAULT 25, Tags TEXT);
CREATE TABLE IndexerProxies (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT, ConfigContract TEXT, Tags TEXT);
CREATE TABLE DownloadClients (Id INTEGER PRIMARY KEY AUTOINCREMENT, Enable INTEGER NOT NULL, Name TEXT NOT NULL, Implementation TEXT NOT NULL, Settings TEXT NOT NULL, ConfigContract TEXT NOT NULL, Priority INTEGER NOT NULL DEFAULT 1, Tags TEXT);
CREATE TABLE Notifications (Id INTEGER PRIMARY KEY AUTOINCREMENT, Name TEXT NOT NULL, OnGrab INTEGER NOT NULL, OnHealthIssue INTEGER NOT NULL, OnHealthRestored INTEGER NOT NULL DEFAULT 0, OnApplicationUpdate INTEGER NOT NULL DEFAULT 0, IncludeHealthWarnings INTEGER NOT NULL, Settings TEXT NOT NULL, Implementation TEXT NOT NULL, ConfigContract TEXT, Tags TEXT);
`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		_ = db.Close()
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = db.Close()
		return err
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO Tags (Id, Label) VALUES (1, 'usenet'), (2, 'torrent'), (3, '4k')`); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	newznabSettings := mustJSON(map[string]any{
		"baseUrl":    cfg.IndexerURL,
		"apiPath":    "/api",
		"apiKey":     "qa-idx-key",
		"categories": []int{2000, 2040, 2045, 5000, 5040, 5045},
	})
	torznabSettings := mustJSON(map[string]any{
		"baseUrl":        cfg.IndexerURL + "/torznab",
		"apiPath":        "/api",
		"apiKey":         "qa-idx-key",
		"categories":     []int{2000, 2040, 2045, 5000, 5040, 5045},
		"minimumSeeders": 1,
		"seedCriteria":   map[string]any{"seedRatio": 1.0, "seedTime": 60},
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, Enable, Priority, Tags)
		 VALUES (1, 'Sandbox Newznab', 'Newznab', ?, 'NewznabSettings', 1, 15, '[1,3]'),
		        (2, 'Sandbox Torznab', 'Torznab', ?, 'TorznabSettings', 1, 20, '[2,3]')`,
		newznabSettings, torznabSettings,
	); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}

	if err := tx.Commit(); err != nil {
		_ = db.Close()
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}

	configXML := `<Config><ApiKey>prowlarr0123456789abcdef01234567</ApiKey><Port>9696</Port><UrlBase></UrlBase></Config>`
	return writeBackupZip(zipPath, map[string][]byte{
		"prowlarr.db": mustReadFileBytes(dbPath),
		"config.xml":  []byte(configXML),
	})
}

func writeBackupZip(zipPath string, entries map[string][]byte) error {
	f, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	for name, data := range entries {
		w, cerr := zw.Create(name)
		if cerr != nil {
			_ = zw.Close()
			_ = f.Close()
			return cerr
		}
		if _, werr := w.Write(data); werr != nil {
			_ = zw.Close()
			_ = f.Close()
			return werr
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func mustReadFileBytes(p string) []byte {
	data, err := os.ReadFile(p)
	if err != nil {
		panic(fmt.Sprintf("read %q: %v", p, err))
	}
	return data
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal json: %v", err))
	}
	return string(b)
}
