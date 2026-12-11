package prowlarrimport_test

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
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/prowlarrimport"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	_ "modernc.org/sqlite"
)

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

type syntheticFixture struct {
	dbPath        string
	configXMLPath string
	zipPath       string
	apiKey        string
}

func buildSyntheticProwlarrFixture(t *testing.T) syntheticFixture {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "prowlarr.db")
	configXMLPath := filepath.Join(dir, "config.xml")
	zipPath := filepath.Join(dir, "prowlarr_backup_v1_test.zip")
	const apiKey = "prowlarr00112233445566778899aabb"

	cfgXML := `<Config><ApiKey>` + apiKey + `</ApiKey><Port>9696</Port><UrlBase></UrlBase></Config>`
	if err := os.WriteFile(configXMLPath, []byte(cfgXML), 0o600); err != nil {
		t.Fatalf("write config.xml: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open synthetic prowlarr.db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Prowlarr v1 schema:
	// - Indexers uses Enable (no EnableRss/EnableAutomaticSearch/EnableInteractiveSearch)
	// - DownloadClients omits RemoveCompletedDownloads / RemoveFailedDownloads
	// - Notifications has reduced trigger columns (no OnDownload/OnMovieAdded/etc.)
	ddl := `
CREATE TABLE Tags (Id INTEGER PRIMARY KEY AUTOINCREMENT, Label TEXT NOT NULL);
CREATE TABLE Indexers (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	Name TEXT NOT NULL,
	Implementation TEXT NOT NULL,
	Settings TEXT,
	ConfigContract TEXT,
	Enable INTEGER NOT NULL,
	Priority INTEGER NOT NULL DEFAULT 25,
	Tags TEXT
);
CREATE TABLE IndexerProxies (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	Name TEXT NOT NULL,
	Implementation TEXT NOT NULL,
	Settings TEXT,
	ConfigContract TEXT,
	Tags TEXT
);
CREATE TABLE DownloadClients (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	Enable INTEGER NOT NULL,
	Name TEXT NOT NULL,
	Implementation TEXT NOT NULL,
	Settings TEXT NOT NULL,
	ConfigContract TEXT NOT NULL,
	Priority INTEGER NOT NULL DEFAULT 1,
	Tags TEXT
);
CREATE TABLE Notifications (
	Id INTEGER PRIMARY KEY AUTOINCREMENT,
	Name TEXT NOT NULL,
	OnGrab INTEGER NOT NULL,
	OnHealthIssue INTEGER NOT NULL,
	OnHealthRestored INTEGER NOT NULL DEFAULT 0,
	OnApplicationUpdate INTEGER NOT NULL DEFAULT 0,
	IncludeHealthWarnings INTEGER NOT NULL,
	Settings TEXT NOT NULL,
	Implementation TEXT NOT NULL,
	ConfigContract TEXT,
	Tags TEXT
);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("exec ddl: %v", err)
	}

	stmts := []string{
		`INSERT INTO Tags (Id, Label) VALUES (10, '4K'), (20, 'Private')`,
		`INSERT INTO Indexers (Id, Name, Implementation, Settings, ConfigContract, Enable, Priority, Tags) VALUES
			(1, 'TrackerTorz', 'Torznab', '{"baseUrl":"https://torz.example/api/","apiPath":"/api","apiKey":"torz-secret-key","categories":[2000,2040],"minimumSeeders":5,"seedCriteria":{"seedRatio":2.0,"seedTime":2880}}', 'TorznabSettings', 1, 15, '[10]'),
			(2, 'UsenetObjCats', 'Newznab', '{"baseUrl":"https://nzb.example","apiPath":"/api","apiKey":"nzb-secret-key","categories":[{"id":2000,"name":"Movies"},{"id":5000,"name":"TV"}]}', 'NewznabSettings', 1, 20, '[20]'),
			(3, 'StrCatsDisabled', 'Newznab', '{"baseUrl":"https://strcats.example","apiKey":"str-key","categories":"2000, 2045"}', 'NewznabSettings', 0, 30, '[]'),
			(4, 'CardigannTracker', 'Cardigann', '{"definitionFile":"1337x"}', 'CardigannSettings', 1, 25, '[]')`,
		`INSERT INTO IndexerProxies (Id, Name, Implementation, Settings, ConfigContract, Tags) VALUES
			(1, 'HttpProxy', 'Http', '{"host":"http-proxy.local","port":8888,"username":"u1","password":"p1","requestTimeout":30}', 'HttpProxySettings', '[10]'),
			(2, 'SocksProxy', 'Socks5', '{"host":"socks.local","username":"su","password":"sp"}', 'Socks5ProxySettings', '[20]'),
			(3, 'FlareSolverrURLPort', 'FlareSolverr', '{"host":"http://flaresolverr.local:8192","requestTimeout":60}', 'FlareSolverrSettings', '[10,20]'),
			(4, 'FlareSolverrDefaultPort', 'FlareSolverr', '{"host":"http://flaresolverr2.local","requestTimeout":45}', 'FlareSolverrSettings', '[]'),
			(5, 'UnknownProxy', 'TorProxy', '{"host":"tor.local"}', 'TorProxySettings', '[]')`,
		`INSERT INTO DownloadClients (Id, Enable, Name, Implementation, Settings, ConfigContract, Priority, Tags) VALUES
			(1, 1, 'qBit-Prowlarr', 'QBittorrent', '{"host":"qbit.local","port":8080,"username":"admin","password":"qbit-password","category":"prowlarr"}', 'QBittorrentSettings', 1, '[10]'),
			(2, 1, 'Deluge-Skip', 'Deluge', '{"host":"deluge.local","port":8112}', 'DelugeSettings', 2, '[]')`,
		`INSERT INTO Notifications (Id, Name, OnGrab, OnHealthIssue, OnHealthRestored, OnApplicationUpdate, IncludeHealthWarnings, Settings, Implementation, ConfigContract, Tags) VALUES
			(1, 'Discord-Prowlarr', 1, 1, 1, 0, 1, '{"webHookUrl":"https://discord.com/api/webhooks/1/xyz","username":"Prowlarr"}', 'Discord', 'DiscordSettings', '[20]'),
			(2, 'Pushover-Skip', 1, 0, 0, 0, 0, '{}', 'Pushover', 'PushoverSettings', '[]')`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close synthetic prowlarr.db: %v", err)
	}

	writeZipArchive(t, zipPath, map[string][]byte{
		"prowlarr.db": mustReadFile(t, dbPath),
		"config.xml":  mustReadFile(t, configXMLPath),
	})

	return syntheticFixture{
		dbPath:        dbPath,
		configXMLPath: configXMLPath,
		zipPath:       zipPath,
		apiKey:        apiKey,
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return b
}

func writeZipArchive(t *testing.T, zipPath string, entries map[string][]byte) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip %q: %v", zipPath, err)
	}
	zw := zip.NewWriter(f)
	for name, data := range entries {
		w, cerr := zw.Create(name)
		if cerr != nil {
			t.Fatalf("zip create %q: %v", name, cerr)
		}
		if _, werr := w.Write(data); werr != nil {
			t.Fatalf("zip write %q: %v", name, werr)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
}

func TestReadOnlySQLiteDBAndAllEntities(t *testing.T) {
	fx := buildSyntheticProwlarrFixture(t)

	if err := os.Chmod(fx.dbPath, 0o444); err != nil {
		t.Fatalf("chmod 0444: %v", err)
	}
	beforeHash := sha256File(t, fx.dbPath)

	ctx := context.Background()
	st, dbPath := openTempStore(t)
	cfgPath := filepath.Join(t.TempDir(), "telecine.yaml")

	// Seed a host setting so we verify PreserveAPIKey updates it alongside TargetConfigPath.
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "host",
		ValueJson: `{"port":7878,"apiKey":"old-key"}`,
		UpdatedAt: "2025-01-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("seed host setting: %v", err)
	}

	rep, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		FromDB:           fx.dbPath,
		ConfigXML:        fx.configXMLPath,
		TargetDB:         dbPath,
		TargetConfigPath: cfgPath,
		PreserveAPIKey:   true,
	})
	if err != nil {
		t.Fatalf("Run sqlite import: %v", err)
	}

	if sha256File(t, fx.dbPath) != beforeHash {
		t.Fatalf("prowlarr.db hash changed after read-only import")
	}
	for _, sidecar := range []string{fx.dbPath + "-wal", fx.dbPath + "-shm", fx.dbPath + "-journal"} {
		if _, serr := os.Stat(sidecar); !os.IsNotExist(serr) {
			t.Fatalf("unexpected sqlite sidecar %s created", sidecar)
		}
	}

	if rep.Source != "sqlite_db" || !rep.APIKeyPreserved || rep.ExtractedAPIKey != fx.apiKey {
		t.Fatalf("unexpected source/apiKey report: %+v", rep)
	}
	if rep.Counts.Tags.Created != 2 || rep.Counts.Indexers.Created != 3 ||
		rep.Counts.IndexerProxies.Created != 4 || rep.Counts.DownloadClients.Created != 1 ||
		rep.Counts.Notifications.Created != 1 {
		t.Fatalf("unexpected created counts: %+v", rep.Counts)
	}

	// Verify Cardigann + unsupported proxy/client/notification recorded in SkippedProviders.
	if len(rep.SkippedProviders) != 4 {
		t.Fatalf("expected 4 skipped providers, got %+v", rep.SkippedProviders)
	}
	var foundCardigann bool
	for _, sp := range rep.SkippedProviders {
		if sp.Name == "CardigannTracker" && sp.Implementation == "Cardigann" && strings.Contains(sp.Reason, "Cardigann") {
			foundCardigann = true
		}
	}
	if !foundCardigann {
		t.Fatalf("expected CardigannTracker in SkippedProviders, got %+v", rep.SkippedProviders)
	}

	// Verify Tags preserved IDs on empty table.
	tag10, err := st.ReadQueries().GetTag(ctx, 10)
	if err != nil || tag10.Label != "4K" {
		t.Fatalf("expected tag id=10 '4K', got %+v, err=%v", tag10, err)
	}

	// Verify Indexers: Enable=1/0, categories formats ([]int, []object, CSV), Torznab seedCriteria.
	idxs, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(idxs) != 3 {
		t.Fatalf("expected 3 indexers, got %d (err=%v)", len(idxs), err)
	}
	byIdxName := make(map[string]sqlc.Indexer, len(idxs))
	for _, ix := range idxs {
		byIdxName[ix.Name] = ix
	}
	if ix := byIdxName["TrackerTorz"]; ix.Enabled != 1 || ix.EnableRss != 1 || ix.EnableAutomaticSearch != 1 || ix.EnableInteractiveSearch != 1 {
		t.Fatalf("expected TrackerTorz all enabled flags=1, got %+v", ix)
	} else {
		ts, uerr := domain.UnmarshalIndexerSettings(domain.IndexerKindTorznab, []byte(ix.SettingsJson))
		if uerr != nil {
			t.Fatalf("unmarshal torznab settings: %v", uerr)
		}
		torz, ok := ts.(domain.TorznabSettings)
		if !ok || !slices.Equal(torz.Categories, []int{2000, 2040}) || torz.MinimumSeeders != 5 || torz.SeedRatio == nil || *torz.SeedRatio != 2.0 {
			t.Fatalf("unexpected torznab settings: %+v", ts)
		}
	}
	if ix := byIdxName["UsenetObjCats"]; ix.Enabled != 1 {
		t.Fatalf("expected UsenetObjCats enabled, got %+v", ix)
	} else {
		ns, uerr := domain.UnmarshalIndexerSettings(domain.IndexerKindNewznab, []byte(ix.SettingsJson))
		if uerr != nil {
			t.Fatalf("unmarshal newznab settings: %v", uerr)
		}
		nn, ok := ns.(domain.NewznabSettings)
		if !ok || !slices.Equal(nn.Categories, []int{2000, 5000}) {
			t.Fatalf("unexpected object categories parsed: %+v", nn.Categories)
		}
	}
	if ix := byIdxName["StrCatsDisabled"]; ix.Enabled != 0 || ix.EnableRss != 0 || ix.EnableAutomaticSearch != 0 || ix.EnableInteractiveSearch != 0 {
		t.Fatalf("expected StrCatsDisabled all disabled, got %+v", ix)
	} else {
		ns, uerr := domain.UnmarshalIndexerSettings(domain.IndexerKindNewznab, []byte(ix.SettingsJson))
		if uerr != nil {
			t.Fatalf("unmarshal csv newznab settings: %v", uerr)
		}
		nn, ok := ns.(domain.NewznabSettings)
		if !ok || !slices.Equal(nn.Categories, []int{2000, 2045}) {
			t.Fatalf("unexpected CSV categories parsed: %+v", nn.Categories)
		}
	}

	// Verify IndexerProxies unmarshal cleanly into domain.IndexerProxyConfig and pass .Validate().
	proxies, err := st.ReadQueries().ListIndexerProxies(ctx)
	if err != nil || len(proxies) != 4 {
		t.Fatalf("expected 4 indexer proxies, got %d (err=%v)", len(proxies), err)
	}
	proxyByName := make(map[string]domain.IndexerProxyConfig, len(proxies))
	for _, row := range proxies {
		var p domain.IndexerProxyConfig
		if uerr := json.Unmarshal([]byte(row.SettingsJson), &p); uerr != nil {
			t.Fatalf("unmarshal proxy %q settings_json: %v", row.Name, uerr)
		}
		p.ID = row.ID
		p.Kind = domain.IndexerProxyKind(row.Kind)
		p.Name = row.Name
		if verr := p.Validate(); verr != nil {
			t.Fatalf("proxy %q failed Validate(): %v", row.Name, verr)
		}
		proxyByName[row.Name] = p
	}
	if p := proxyByName["HttpProxy"]; p.Kind != domain.IndexerProxyKindHTTP || p.Port != 8888 || p.Username != "u1" || p.Password != "p1" || p.RequestTimeout != 30 {
		t.Fatalf("unexpected HttpProxy: %+v", p)
	}
	if p := proxyByName["SocksProxy"]; p.Kind != domain.IndexerProxyKindSOCKS5 || p.Port != 1080 {
		t.Fatalf("unexpected SocksProxy (expected default port 1080): %+v", p)
	}
	if p := proxyByName["FlareSolverrURLPort"]; p.Kind != domain.IndexerProxyKindFlareSolverr || p.Port != 8192 || p.RequestTimeout != 60 {
		t.Fatalf("unexpected FlareSolverrURLPort (expected port 8192 from URL): %+v", p)
	}
	if p := proxyByName["FlareSolverrDefaultPort"]; p.Kind != domain.IndexerProxyKindFlareSolverr || p.Port != 8191 {
		t.Fatalf("unexpected FlareSolverrDefaultPort (expected default 8191): %+v", p)
	}

	// Verify DownloadClient defaults missing RemoveCompleted/FailedDownloads to true.
	dcs, err := st.ReadQueries().ListDownloadClients(ctx)
	if err != nil || len(dcs) != 1 || dcs[0].RemoveCompletedDownloads != 1 || dcs[0].RemoveFailedDownloads != 1 {
		t.Fatalf("unexpected download clients: %+v (err=%v)", dcs, err)
	}

	// Verify Notification triggers parsed cleanly with reduced columns.
	notifs, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(notifs) != 1 || notifs[0].Enabled != 1 {
		t.Fatalf("unexpected notifications: %+v (err=%v)", notifs, err)
	}
	var trig domain.NotificationTriggers
	if err := json.Unmarshal([]byte(notifs[0].TriggersJson), &trig); err != nil {
		t.Fatalf("unmarshal notification triggers: %v", err)
	}
	if !trig.OnGrab || !trig.OnHealthIssue || !trig.OnHealthRestored || !trig.IncludeHealthWarnings || trig.OnDownload {
		t.Fatalf("unexpected notification triggers: %+v", trig)
	}

	// Verify PreserveAPIKey updated both config file and host setting.
	loadedCfg, err := config.Load(cfgPath)
	if err != nil || loadedCfg.APIKey != fx.apiKey {
		t.Fatalf("expected preserved API key %q in %s, got %q (err=%v)", fx.apiKey, cfgPath, loadedCfg.APIKey, err)
	}
	hostRow, err := st.ReadQueries().GetSetting(ctx, "host")
	if err != nil || !strings.Contains(hostRow.ValueJson, fx.apiKey) {
		t.Fatalf("expected host setting updated with preserved API key, got %+v (err=%v)", hostRow, err)
	}

	// Verify FormatReportText.
	txt := prowlarrimport.FormatReportText(*rep)
	for _, want := range []string{"Prowlarr import complete", "API key: preserved", "CardigannTracker", "Indexer proxies:"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("expected %q in report text:\n%s", want, txt)
		}
	}
}

func TestZipDetectionAndZipSlipGuard(t *testing.T) {
	fx := buildSyntheticProwlarrFixture(t)
	ctx := context.Background()

	// Copy zip to a filename without .zip extension to test magic-byte detection via FromDB.
	noExtZip := filepath.Join(t.TempDir(), "prowlarr-backup-archive")
	if err := os.WriteFile(noExtZip, mustReadFile(t, fx.zipPath), 0o600); err != nil {
		t.Fatalf("write magic-byte zip: %v", err)
	}

	st, _ := openTempStore(t)
	rep, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		FromDB:      noExtZip,
		TargetStore: st,
	})
	if err != nil {
		t.Fatalf("Run magic-byte zip via FromDB: %v", err)
	}
	if rep.Source != "backup_zip" || rep.Counts.Indexers.Created != 3 || rep.ExtractedAPIKey != fx.apiKey {
		t.Fatalf("unexpected zip auto-detect report: %+v", rep)
	}

	// Test Zip-slip traversal rejection.
	for _, badName := range []string{"../evil.db", "sub/../../evil.xml", "/etc/passwd", `dir\prowlarr.db`} {
		badZip := filepath.Join(t.TempDir(), "bad.zip")
		writeZipArchive(t, badZip, map[string][]byte{
			badName:       []byte("bad"),
			"prowlarr.db": mustReadFile(t, fx.dbPath),
		})
		if _, zerr := prowlarrimport.ReadBackupZip(ctx, badZip, ""); zerr == nil {
			t.Fatalf("expected zip-slip error for entry %q, got nil", badName)
		}
	}
}

func TestIdempotencyAndCoexistenceWithRadarrSonarrData(t *testing.T) {
	fx := buildSyntheticProwlarrFixture(t)
	ctx := context.Background()
	st, dbPath := openTempStore(t)

	// Pre-seed Radarr/Sonarr data and conflicting provider names.
	w := st.WriteQueries()
	if _, err := w.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path: "/media/movies", Accessible: 1, CreatedAt: "2025-01-01T00:00:00Z", UpdatedAt: "2025-01-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("seed root folder: %v", err)
	}
	qp, err := w.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD-1080p", UpgradeAllowed: 1, Cutoff: 7, ItemsJson: "[]", LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("seed quality profile: %v", err)
	}
	if _, err := w.CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 603, Title: "The Matrix", Year: 1999, Status: "released", MinimumAvailability: "released",
		Monitored: 1, Path: "/media/movies/The Matrix (1999)", RootFolderPath: "/media/movies",
		QualityProfileID: qp.ID, OriginalLanguageID: 1, AddedAt: "2025-01-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("seed movie: %v", err)
	}
	ser, err := w.CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID: 81189, Title: "Breaking Bad", Year: 2008, Status: "ended", SeriesType: "standard",
		Monitored: 1, SeasonFolder: 1, Path: "/media/tv/Breaking Bad", RootFolderPath: "/media/tv",
		QualityProfileID: qp.ID, OriginalLanguageID: 1, AddedAt: "2025-01-01T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("seed series: %v", err)
	}
	if _, err := w.CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID: ser.ID, TvdbID: 349232, SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", Monitored: 1,
	}); err != nil {
		t.Fatalf("seed episode: %v", err)
	}

	// Lowercase existing tag '4k' must deduplicate with Prowlarr's '4K'.
	existingTag, err := w.CreateTag(ctx, "4k")
	if err != nil {
		t.Fatalf("seed tag: %v", err)
	}

	collisionTags := fmt.Sprintf("[%d]", existingTag.ID)

	// Existing Radarr indexer with same name as Prowlarr's 'TrackerTorz' but different baseURL -> must NOT clobber!
	if _, err := w.CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind: string(domain.IndexerKindNewznab), Name: "TrackerTorz", Enabled: 1, EnableRss: 1,
		EnableAutomaticSearch: 1, EnableInteractiveSearch: 1, Priority: 10,
		SettingsJson: `{"baseUrl":"https://radarr-existing.example","apiPath":"/api","apiKey":"keep-radarr-key","categories":[2000]}`,
		TagsJson:     collisionTags,
	}); err != nil {
		t.Fatalf("seed colliding indexer: %v", err)
	}

	// The colliding proxy serves the stored Radarr indexer, but must not replace
	// either non-colliding source indexer's effective proxy.
	if _, err := w.CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind: string(domain.IndexerProxyKindSOCKS5), Name: "HttpProxy",
		SettingsJson: `{"host":"existing-socks","port":1080}`, TagsJson: collisionTags,
	}); err != nil {
		t.Fatalf("seed colliding proxy: %v", err)
	}

	// Run 1.
	rep1, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		BackupZip: fx.zipPath,
		TargetDB:  dbPath,
	})
	if err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if rep1.Counts.Tags.Unchanged != 1 || rep1.Counts.Tags.Created != 1 {
		t.Fatalf("expected 1 tag unchanged + 1 created, got %+v", rep1.Counts.Tags)
	}
	if rep1.Counts.Indexers.Skipped != 1 || rep1.Counts.Indexers.Created != 2 {
		t.Fatalf("expected 1 colliding indexer skipped + 2 created, got %+v", rep1.Counts.Indexers)
	}
	if rep1.Counts.IndexerProxies.Skipped != 1 || rep1.Counts.IndexerProxies.Created != 3 {
		t.Fatalf("expected 1 colliding proxy skipped + 3 created, got %+v", rep1.Counts.IndexerProxies)
	}
	if len(rep1.Warnings) < 2 {
		t.Fatalf("expected collision warnings, got %+v", rep1.Warnings)
	}

	// Verify colliding Radarr indexer & proxy were NOT clobbered.
	idxs, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil {
		t.Fatalf("ListIndexers: %v", err)
	}
	if len(idxs) != 3 {
		t.Fatalf("expected the stored indexer and both route-compatible imports, got %d rows", len(idxs))
	}
	for _, ix := range idxs {
		if ix.Name == "TrackerTorz" && !strings.Contains(ix.SettingsJson, "radarr-existing.example") {
			t.Fatalf("existing Radarr indexer was clobbered: %+v", ix)
		}
		if ix.Name == "UsenetObjCats" {
			// Verify tag remapped to new tag ID (not existing '4k' id=1).
			if ix.TagsJson == "[]" {
				t.Fatalf("expected UsenetObjCats tag remapped, got []")
			}
		}
	}
	if proxy, gerr := st.ReadQueries().GetIndexerProxyByName(ctx, "HttpProxy"); gerr != nil || proxy.Kind != "socks5" {
		t.Fatalf("existing HttpProxy was clobbered: %+v (err=%v)", proxy, gerr)
	}
	if p2, gerr := st.ReadQueries().GetIndexerProxyByName(ctx, "FlareSolverrURLPort"); gerr != nil || !strings.Contains(p2.TagsJson, "1") {
		t.Fatalf("expected FlareSolverrURLPort mapped to existing tag %d, got %+v (err=%v)", existingTag.ID, p2, gerr)
	}

	// Verify Radarr/Sonarr library tables untouched.
	if movies, merr := st.ReadQueries().ListMovies(ctx); merr != nil || len(movies) != 1 || movies[0].TmdbID != 603 {
		t.Fatalf("movies mutated: %+v (err=%v)", movies, merr)
	}
	if series, serr := st.ReadQueries().ListSeries(ctx); serr != nil || len(series) != 1 || series[0].TvdbID != 81189 {
		t.Fatalf("series mutated: %+v (err=%v)", series, serr)
	}
	if eps, eerr := st.ReadQueries().ListEpisodesBySeries(ctx, ser.ID); eerr != nil || len(eps) != 1 {
		t.Fatalf("episodes mutated: %+v (err=%v)", eps, eerr)
	}

	// Run 2: completely idempotent (0 created, 0 updated).
	rep2, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		BackupZip: fx.zipPath,
		TargetDB:  dbPath,
	})
	if err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	for _, pair := range []struct {
		name string
		c    prowlarrimport.EntityCounts
	}{
		{"tags", rep2.Counts.Tags},
		{"indexers", rep2.Counts.Indexers},
		{"indexerProxies", rep2.Counts.IndexerProxies},
		{"downloadClients", rep2.Counts.DownloadClients},
		{"notifications", rep2.Counts.Notifications},
	} {
		if pair.c.Created != 0 || pair.c.Updated != 0 || pair.c.Unchanged+pair.c.Skipped != pair.c.Total {
			t.Fatalf("2nd run %s not idempotent: %+v", pair.name, pair.c)
		}
	}
}

func TestLiveAPIMaskedSecretsPreservationAndDryRun(t *testing.T) {
	const testKey = "live-prowlarr-secret-key-999"
	hostStatus := http.StatusNotFound

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/tag":
			_, _ = w.Write([]byte(`[{"id":5,"label":"seedbox"}]`))
		case "/api/v1/indexer":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"LiveTorz","implementation":"Torznab","configContract":"TorznabSettings","enable":true,"priority":25,"tags":[5],"fields":[{"name":"baseUrl","value":"http://prowlarr:9696/1/"},{"name":"apiKey","value":"********"}]},
				{"id":2,"name":"SkipCardigann","implementation":"Cardigann","configContract":"CardigannSettings","enable":true,"priority":25,"tags":[],"fields":[]}
			]`))
		case "/api/v1/indexerproxy":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"LiveSocks","implementation":"Socks5","configContract":"Socks5ProxySettings","tags":[5],"fields":[{"name":"host","value":"proxy.internal"},{"name":"port","value":1080},{"name":"username","value":"alice"},{"name":"password","value":"********"}]}
			]`))
		case "/api/v1/downloadclient":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"LiveQBit","implementation":"QBittorrent","configContract":"QBittorrentSettings","enable":true,"priority":1,"tags":[],"fields":[{"name":"host","value":"qbit"},{"name":"port","value":8080},{"name":"password","value":"********"}]}
			]`))
		case "/api/v1/notification":
			_, _ = w.Write([]byte(`[
				{"id":1,"name":"LivePlex","implementation":"PlexServer","configContract":"PlexServerSettings","onGrab":true,"onHealthIssue":true,"tags":[],"fields":[{"name":"host","value":"plex"},{"name":"port","value":32400},{"name":"authToken","value":"********"}]}
			]`))
		case "/api/v1/config/host":
			if hostStatus == http.StatusNotFound {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"apiKey":"` + testKey + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	redactor := config.NewRedactor(testKey)

	// 1. DryRun against non-existent TargetDB (uses temp DB and cleans up).
	nonExistentDB := filepath.Join(t.TempDir(), "does-not-exist", "telecine.db")
	dryRep, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		FromURL:          srv.URL,
		FromAPIKey:       testKey,
		TargetDB:         nonExistentDB,
		TargetConfigPath: filepath.Join(t.TempDir(), "config.yaml"),
		PreserveAPIKey:   true,
		DryRun:           true,
		HTTPClient:       srv.Client(),
		Redactor:         redactor,
	})
	if err != nil {
		t.Fatalf("DryRun Run: %v", err)
	}
	if !dryRep.DryRun || dryRep.APIKeyPreserved {
		t.Fatalf("unexpected DryRun flags: %+v", dryRep)
	}
	if _, statErr := os.Stat(nonExistentDB); !os.IsNotExist(statErr) {
		t.Fatalf("DryRun created non-existent TargetDB at %s", nonExistentDB)
	}
	if dryRep.Counts.Indexers.Created != 1 || dryRep.Counts.IndexerProxies.Created != 1 ||
		dryRep.Counts.DownloadClients.Created != 1 || dryRep.Counts.Notifications.Created != 1 {
		t.Fatalf("unexpected DryRun counts: %+v", dryRep.Counts)
	}
	if len(dryRep.MaskedSecretFields) != 4 {
		t.Fatalf("expected 4 masked secret providers, got %+v", dryRep.MaskedSecretFields)
	}
	if len(dryRep.Warnings) < 4 {
		t.Fatalf("expected warnings for masked secret fields, got %+v", dryRep.Warnings)
	}

	// 2. Real import into empty DB: masked secrets must be scrubbed to "" (never "********").
	st, dbPath := openTempStore(t)
	hostStatus = http.StatusOK
	rep1, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		FromURL:    srv.URL,
		FromAPIKey: testKey,
		TargetDB:   dbPath,
		HTTPClient: srv.Client(),
		Redactor:   redactor,
	})
	if err != nil {
		t.Fatalf("Live Run 1: %v", err)
	}
	if rep1.Source != "live_api" || len(rep1.SkippedProviders) != 1 {
		t.Fatalf("unexpected live report: %+v", rep1)
	}

	idxs, _ := st.ReadQueries().ListIndexers(ctx)
	if len(idxs) != 1 || strings.Contains(idxs[0].SettingsJson, "********") {
		t.Fatalf("expected masked indexer secret scrubbed on create, got %+v", idxs)
	}
	proxies, _ := st.ReadQueries().ListIndexerProxies(ctx)
	if len(proxies) != 1 || strings.Contains(proxies[0].SettingsJson, "********") {
		t.Fatalf("expected masked proxy password scrubbed on create, got %+v", proxies)
	}
	dcs, _ := st.ReadQueries().ListDownloadClients(ctx)
	if len(dcs) != 1 || strings.Contains(dcs[0].SettingsJson, "********") {
		t.Fatalf("expected masked download client password scrubbed on create, got %+v", dcs)
	}
	notifs, _ := st.ReadQueries().ListNotifications(ctx)
	if len(notifs) != 1 || strings.Contains(notifs[0].SettingsJson, "********") {
		t.Fatalf("expected masked notification authToken scrubbed on create, got %+v", notifs)
	}

	// 3. Seed real secrets into existing DB rows, then re-run live import returning "********":
	// Existing real secrets MUST be preserved (never overwritten with "********" or "")!
	existingIdxSettings, err := domain.UnmarshalIndexerSettings(domain.IndexerKindTorznab, []byte(idxs[0].SettingsJson))
	if err != nil {
		t.Fatalf("unmarshal existing indexer settings: %v", err)
	}
	torzSettings, ok := existingIdxSettings.(domain.TorznabSettings)
	if !ok {
		t.Fatalf("expected TorznabSettings, got %T", existingIdxSettings)
	}
	torzSettings.APIKey = "real-idx-secret"
	torzJSON, err := json.Marshal(torzSettings)
	if err != nil {
		t.Fatalf("marshal seeded indexer settings: %v", err)
	}
	if _, err := st.WriteQueries().UpdateIndexer(ctx, sqlc.UpdateIndexerParams{
		ID: idxs[0].ID, Kind: idxs[0].Kind, Name: idxs[0].Name, Enabled: 1, EnableRss: 1,
		EnableAutomaticSearch: 1, EnableInteractiveSearch: 1, Priority: 25,
		SettingsJson: string(torzJSON),
		TagsJson:     idxs[0].TagsJson,
	}); err != nil {
		t.Fatalf("seed real indexer secret: %v", err)
	}
	if _, err := st.WriteQueries().UpdateIndexerProxy(ctx, sqlc.UpdateIndexerProxyParams{
		ID: proxies[0].ID, Kind: proxies[0].Kind, Name: proxies[0].Name,
		SettingsJson: `{"host":"proxy.internal","port":1080,"username":"alice","password":"real-proxy-password","requestTimeout":0}`,
		TagsJson:     proxies[0].TagsJson,
	}); err != nil {
		t.Fatalf("seed real proxy password: %v", err)
	}
	if _, err := st.WriteQueries().UpdateDownloadClient(ctx, sqlc.UpdateDownloadClientParams{
		ID: dcs[0].ID, Kind: dcs[0].Kind, Name: dcs[0].Name, Enabled: 1, Priority: 1,
		RemoveCompletedDownloads: 1, RemoveFailedDownloads: 1,
		SettingsJson: `{"host":"qbit","port":8080,"useSsl":false,"password":"real-qbit-password","category":"prowlarr","recentPriority":0,"olderPriority":0,"initialState":0,"sequentialOrder":false,"firstAndLast":false,"contentLayout":0}`,
		TagsJson:     dcs[0].TagsJson,
	}); err != nil {
		t.Fatalf("seed real dc password: %v", err)
	}
	if _, err := st.WriteQueries().UpdateNotification(ctx, sqlc.UpdateNotificationParams{
		ID: notifs[0].ID, Kind: notifs[0].Kind, Name: notifs[0].Name, Enabled: 1,
		TriggersJson: notifs[0].TriggersJson,
		SettingsJson: `{"host":"plex","port":32400,"useSsl":false,"authToken":"real-plex-token","updateLibrary":true}`,
		TagsJson:     notifs[0].TagsJson,
	}); err != nil {
		t.Fatalf("seed real notification token: %v", err)
	}

	rep2, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		FromURL:    srv.URL,
		FromAPIKey: testKey,
		TargetDB:   dbPath,
		HTTPClient: srv.Client(),
		Redactor:   redactor,
	})
	if err != nil {
		t.Fatalf("Live Run 2: %v", err)
	}
	if rep2.Counts.Indexers.Unchanged != 1 || rep2.Counts.IndexerProxies.Unchanged != 1 ||
		rep2.Counts.DownloadClients.Unchanged != 1 || rep2.Counts.Notifications.Unchanged != 1 {
		t.Fatalf("expected all existing real-secret records unchanged, got %+v", rep2.Counts)
	}

	if gotIdx, _ := st.ReadQueries().GetIndexer(ctx, idxs[0].ID); !strings.Contains(gotIdx.SettingsJson, "real-idx-secret") {
		t.Fatalf("real indexer secret lost: %+v", gotIdx)
	}
	if gotProxy, _ := st.ReadQueries().GetIndexerProxy(ctx, proxies[0].ID); !strings.Contains(gotProxy.SettingsJson, "real-proxy-password") {
		t.Fatalf("real proxy password lost: %+v", gotProxy)
	}
	if gotDC, _ := st.ReadQueries().GetDownloadClient(ctx, dcs[0].ID); !strings.Contains(gotDC.SettingsJson, "real-qbit-password") {
		t.Fatalf("real download client password lost: %+v", gotDC)
	}
	if gotNotif, _ := st.ReadQueries().GetNotification(ctx, notifs[0].ID); !strings.Contains(gotNotif.SettingsJson, "real-plex-token") {
		t.Fatalf("real notification token lost: %+v", gotNotif)
	}

	// 4. Verify Redactor scrubs API key from error output on unauthorized failure.
	_, badErr := prowlarrimport.Run(ctx, prowlarrimport.Options{
		FromURL:    srv.URL,
		FromAPIKey: "wrong-secret-api-key",
		TargetDB:   dbPath,
		DryRun:     true,
		HTTPClient: srv.Client(),
		Redactor:   config.NewRedactor("wrong-secret-api-key"),
	})
	if badErr == nil {
		t.Fatalf("expected 401 error")
	}
	if strings.Contains(badErr.Error(), "wrong-secret-api-key") {
		t.Fatalf("expected API key redacted from error, got: %v", badErr)
	}
}

func TestRealProwlarrBackupZipImport(t *testing.T) {
	zipPath := strings.TrimSpace(os.Getenv("TELECINE_REAL_PROWLARR_BACKUP_ZIP"))
	if zipPath == "" {
		t.Skip("set TELECINE_REAL_PROWLARR_BACKUP_ZIP to run against a real Prowlarr backup archive")
	}

	ctx := context.Background()
	targetDB := filepath.Join(t.TempDir(), "telecine.db")

	rep1, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		BackupZip: zipPath,
		TargetDB:  targetDB,
	})
	if err != nil {
		t.Fatalf("1st Run failed: %v", err)
	}
	t.Logf("1st Run report:\n%s", prowlarrimport.FormatReportText(*rep1))

	rep2, err := prowlarrimport.Run(ctx, prowlarrimport.Options{
		BackupZip: zipPath,
		TargetDB:  targetDB,
	})
	if err != nil {
		t.Fatalf("2nd Run (idempotency) failed: %v", err)
	}
	t.Logf("2nd Run report:\n%s", prowlarrimport.FormatReportText(*rep2))

	if rep2.Counts.Indexers.Created != 0 || rep2.Counts.IndexerProxies.Created != 0 || rep2.Counts.Tags.Created != 0 {
		t.Fatalf("expected 0 duplicates on 2nd run, got %+v", rep2.Counts)
	}
}

func TestReadSQLiteDBSeesUncheckpointedWALWrites(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "prowlarr.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open prowlarr.db: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`
		PRAGMA journal_mode=WAL;
		PRAGMA wal_autocheckpoint=0;
		CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL);
		INSERT INTO Tags (Id, Label) VALUES (1, 'checkpointed');
		PRAGMA wal_checkpoint(TRUNCATE);
		INSERT INTO Tags (Id, Label) VALUES (2, 'wal-only-tag');
	`); err != nil {
		t.Fatalf("seed wal db: %v", err)
	}

	walInfo, err := os.Stat(dbPath + "-wal")
	if err != nil {
		t.Fatalf("stat wal file: %v", err)
	}
	if walInfo.Size() == 0 {
		t.Fatalf("expected non-empty -wal file for regression test")
	}

	snap, err := prowlarrimport.ReadSQLiteDB(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("ReadSQLiteDB with active WAL: %v", err)
	}

	var labels []string
	for _, tag := range snap.Tags {
		labels = append(labels, tag.Label)
	}
	if !slices.Contains(labels, "checkpointed") || !slices.Contains(labels, "wal-only-tag") {
		t.Fatalf("expected both checkpointed and WAL-only tags, got %v", labels)
	}
}

func TestReadSQLiteDBOfflineWALWithoutSHMOnReadOnlyAndWritableDirs(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	srcDB := filepath.Join(srcDir, "prowlarr.db")

	db, err := sql.Open("sqlite", srcDB)
	if err != nil {
		t.Fatalf("open prowlarr.db: %v", err)
	}
	if _, err := db.Exec(`
		PRAGMA journal_mode=WAL;
		PRAGMA wal_autocheckpoint=0;
		CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL);
		INSERT INTO Tags (Id, Label) VALUES (1, 'checkpointed');
		PRAGMA wal_checkpoint(TRUNCATE);
		INSERT INTO Tags (Id, Label) VALUES (2, 'wal-only-tag');
	`); err != nil {
		_ = db.Close()
		t.Fatalf("seed wal db: %v", err)
	}

	// Copy only the main DB and -wal (no -shm) while the uncheckpointed WAL exists,
	// simulating an offline copy from a stopped Prowlarr or snapshot.
	dbBytes, err := os.ReadFile(srcDB)
	if err != nil {
		_ = db.Close()
		t.Fatalf("read src db: %v", err)
	}
	walBytes, err := os.ReadFile(srcDB + "-wal")
	if err != nil || len(walBytes) == 0 {
		_ = db.Close()
		t.Fatalf("read non-empty src -wal: len=%d err=%v", len(walBytes), err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close src db: %v", err)
	}

	t.Run("read-only mount directory without -shm", func(t *testing.T) {
		roDir := filepath.Join(t.TempDir(), "ro-mount")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatalf("mkdir roDir: %v", err)
		}
		roDB := filepath.Join(roDir, "prowlarr.db")
		if err := os.WriteFile(roDB, dbBytes, 0o444); err != nil {
			t.Fatalf("write ro db: %v", err)
		}
		if err := os.WriteFile(roDB+"-wal", walBytes, 0o444); err != nil {
			t.Fatalf("write ro wal: %v", err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatalf("chmod roDir 0555: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(roDir, 0o755)
			_ = os.Chmod(roDB, 0o644)
			_ = os.Chmod(roDB+"-wal", 0o644)
		})

		if probe, err := os.OpenFile(roDB, os.O_RDWR, 0); err == nil {
			_ = probe.Close()
			t.Skip("environment permits opening read-only DB for writing")
		}
		if _, err := prowlarrimport.ReadSQLiteDB(ctx, roDB, ""); err == nil || !strings.Contains(err.Error(), "private writable directory") {
			t.Fatalf("expected actionable error for read-only offline WAL staging, got %v", err)
		}
		if _, err := os.Stat(roDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("read-only source received an unexpected -shm sidecar: %v", err)
		}
	})

	t.Run("writable source directory receives no -shm sidecar", func(t *testing.T) {
		wDir := t.TempDir()
		wDB := filepath.Join(wDir, "prowlarr.db")
		if err := os.WriteFile(wDB, dbBytes, 0o644); err != nil {
			t.Fatalf("write wDB: %v", err)
		}
		if err := os.WriteFile(wDB+"-wal", walBytes, 0o644); err != nil {
			t.Fatalf("write wWAL: %v", err)
		}

		snap, err := prowlarrimport.ReadSQLiteDB(ctx, wDB, "")
		if err != nil {
			t.Fatalf("ReadSQLiteDB on writable offline WAL copy failed: %v", err)
		}
		var labels []string
		for _, tag := range snap.Tags {
			labels = append(labels, tag.Label)
		}
		if !slices.Contains(labels, "checkpointed") || !slices.Contains(labels, "wal-only-tag") {
			t.Fatalf("expected both checkpointed and WAL-only tags, got %v", labels)
		}
		if _, err := os.Stat(wDB + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("ReadSQLiteDB created unexpected -shm sidecar in source directory")
		}
	})
}

func TestWebhookNilHeaderFieldsDoNotBecomeLiteralNil(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "prowlarr.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open prowlarr.db: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE Notifications (
			Id INTEGER PRIMARY KEY,
			Name TEXT NOT NULL,
			Implementation TEXT NOT NULL,
			Settings TEXT NOT NULL,
			ConfigContract TEXT NOT NULL,
			OnGrab INTEGER NOT NULL DEFAULT 1,
			OnHealthIssue INTEGER NOT NULL DEFAULT 0,
			OnHealthRestored INTEGER NOT NULL DEFAULT 0,
			OnApplicationUpdate INTEGER NOT NULL DEFAULT 0,
			IncludeHealthWarnings INTEGER NOT NULL DEFAULT 0,
			Tags TEXT NOT NULL DEFAULT '[]'
		);
		INSERT INTO Notifications (Id, Name, Implementation, Settings, ConfigContract, OnGrab)
		VALUES (1, 'NilHeadersHook', 'Webhook', '{"url":"http://hooks.local/test","method":1,"headers":[{"key":null,"value":"skip-me"},{"value":"missing-key"},{"key":"X-Null-Val","value":null},{"key":"X-Missing-Val"},{"key":"X-Real","value":"ok"}]}', 'WebhookSettings', 1);
	`); err != nil {
		t.Fatalf("seed notifications: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	snap, err := prowlarrimport.ReadSQLiteDB(ctx, dbPath, "")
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
		t.Fatalf("unexpected webhook headers:\ngot:  %+v\nwant: %+v", ws.Headers, want)
	}
}

func TestReadSQLiteDBRejectsActiveExclusiveWALWriterWithoutSHM(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "prowlarr-exclusive-wal.db")

	writer, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open exclusive writer: %v", err)
	}
	writer.SetMaxOpenConns(1)
	defer func() { _ = writer.Close() }()

	if _, err := writer.ExecContext(ctx, `
		PRAGMA journal_mode=WAL;
		PRAGMA locking_mode=EXCLUSIVE;
		PRAGMA wal_autocheckpoint=0;
		CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT NOT NULL);
		INSERT INTO Tags (Id, Label) VALUES (1, 'checkpointed');
		PRAGMA wal_checkpoint(TRUNCATE);
		INSERT INTO Tags (Id, Label) VALUES (2, 'exclusive-wal-only');
	`); err != nil {
		t.Fatalf("seed exclusive WAL db: %v", err)
	}

	walInfo, err := os.Stat(dbPath + "-wal")
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("expected non-empty -wal file under exclusive WAL writer (info=%v err=%v)", walInfo, err)
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("expected no -shm file under PRAGMA locking_mode=EXCLUSIVE, got err=%v", err)
	}

	// Missing -shm alone must NOT authorize unlocked staging copies while the writer holds the exclusive lock.
	if _, err := prowlarrimport.ReadSQLiteDB(ctx, dbPath, ""); err == nil {
		t.Fatal("expected ReadSQLiteDB to fail while an exclusive-locking WAL writer is active")
	} else if !strings.Contains(strings.ToLower(err.Error()), "locked") {
		t.Fatalf("expected lock error while exclusive WAL writer is active, got: %v", err)
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("ReadSQLiteDB created unexpected -shm sidecar while exclusive writer was active")
	}

	// Once the exclusive writer closes cleanly, reading succeeds and sees all committed tags.
	if err := writer.Close(); err != nil {
		t.Fatalf("close exclusive writer: %v", err)
	}
	snap, err := prowlarrimport.ReadSQLiteDB(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("ReadSQLiteDB after closing exclusive writer: %v", err)
	}
	var labels []string
	for _, tag := range snap.Tags {
		labels = append(labels, tag.Label)
	}
	if !slices.Contains(labels, "checkpointed") || !slices.Contains(labels, "exclusive-wal-only") {
		t.Fatalf("expected both tags after writer close, got %v", labels)
	}
}
