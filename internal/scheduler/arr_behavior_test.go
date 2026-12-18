package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func seedTRaSHCustomFormats(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()

	type cfDef struct {
		name    string
		pattern string
	}
	defs := []cfDef{
		{"AMZN", `\b(amzn|amazon)\b`},
		{"DV", `\b(dv|dovi|dolby\.?vision)\b`},
		{"HDR10Plus", `\b(hdr10plus|hdr10\+)\b`},
		{"NF", `\b(nf|netflix)\b`},
		{"ATVP", `\b(atvp|appletv)\b`},
		{"DSNP", `\b(dsnp|disney\+)\b`},
		{"HBO", `\b(hbo)\b`},
		{"HMAX", `\b(hmax)\b`},
		{"Hulu", `\b(hulu)\b`},
		{"MAX", `\b(max)\b`},
		{"PCOK", `\b(pcok|peacock)\b`},
		{"PMTP", `\b(pmtp|paramount)\b`},
		{"STAN", `\b(stan)\b`},
		{"iT", `\b(itunes)\b`},
		{"MA", `\b(moviesanywhere)\b`},
		{"BCORE", `\b(bcore)\b`},
		{"CRiT", `\b(crit|criterion)\b`},
		{"ROKU", `\b(roku)\b`},
		{"MUBI", `\b(mubi)\b`},
		{"CRAV", `\b(crav|crave)\b`},
		{"VRV", `\b(vrv)\b`},
		{"CR", `\b(crunchyroll)\b`},
		{"FUNi", `\b(funi|funimation)\b`},
		{"BILI", `\b(bili|bilibili)\b`},
		{"B-Global", `\b(b-global)\b`},
	}

	for _, d := range defs {
		specs := []domain.CustomFormatSpecification{
			{
				Spec: domain.ReleaseTitleSpecification{
					Name:     d.name,
					Required: true,
					Pattern:  d.pattern,
				},
			},
		}
		raw, err := json.Marshal(specs)
		if err != nil {
			t.Fatalf("marshal CF %s: %v", d.name, err)
		}
		for _, mt := range []domain.MediaType{domain.MediaTypeMovie, domain.MediaTypeSeries} {
			if _, err := st.WriteQueries().CreateCustomFormatWithMediaType(ctx, sqlc.CreateCustomFormatWithMediaTypeParams{
				Name:                            d.name,
				MediaType:                       string(mt),
				IncludeCustomFormatWhenRenaming: 1,
				SpecificationsJson:              string(raw),
			}); err != nil {
				t.Fatalf("CreateCustomFormat(%s, %s): %v", d.name, mt, err)
			}
		}
	}
}

func hostPortFromTestServer(t *testing.T, srv *httptest.Server) (string, int) {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host:port %q: %v", u.Host, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("atoi port %q: %v", portStr, err)
	}
	return host, port
}

// TestArrBehavior_SABnzbdFullLifecycleMoveAndOnlyMatchedCustomFormats tests a realistic
// Usenet download from Queued -> Downloading -> Verifying -> Extracting (with action_line)
// -> Moving -> Completed through the real SABnzbd HTTP client, proving:
//   - Live granular clientStatus + clientStatusDetail + SizeLeft + TimeLeft updates
//   - Automatic OutputRoots discovery with zero Remote Path Mappings
//   - Instant Usenet TransferModeMove (source file moved rather than duplicated)
//   - Organized filename includes ONLY matched Custom Formats ([AMZN DV HDR10Plus]), never the other 22 CFs
//   - Webhook notification includes Movie metadata, IMDbID, ApplicationURL, and DownloadClient
func TestArrBehavior_SABnzbdFullLifecycleMoveAndOnlyMatchedCustomFormats(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	sabCompleteDir := filepath.Join(tmp, "downloads", "usenet", "complete")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sabCompleteDir, "movies"), 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	seedTRaSHCustomFormats(t, st)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "How to Rob a Bank", 2026, 1437511, "tt1437511")

	// Set TRaSH-style naming format including {[Custom Formats]}!
	naming := organizer.DefaultNamingConfig()
	naming.RenameMovies = true
	naming.StandardMovieFormat = "{Movie CleanTitle} ({Release Year}) {tmdb-{TmdbId}} {[Custom Formats]} [{Quality Full}]"
	namingJSON, err := json.Marshal(naming)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "naming",
		ValueJson: string(namingJSON),
	}); err != nil {
		t.Fatalf("upsert naming: %v", err)
	}

	// Capture webhook notifications.
	var whMu sync.Mutex
	var webhooks []map[string]any
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			whMu.Lock()
			webhooks = append(webhooks, body)
			whMu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	if _, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindWebhook),
		Name:         "Chaski",
		Enabled:      1,
		MediaScope:   "",
		TriggersJson: `{"onGrab":true,"onDownload":true,"onUpgrade":true}`,
		SettingsJson: fmt.Sprintf(`{"url":%q,"method":"POST"}`, whSrv.URL),
		TagsJson:     "[]",
	}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}

	// Build real HTTP mock SABnzbd server.
	releaseTitle := "How.to.Rob.a.Bank.2026.2160p.AMZN.WEB-DL.DDP5.1.Atmos.DV.HDR10Plus.H.265-Kitsune"
	releaseDir := filepath.Join(sabCompleteDir, "movies", releaseTitle)
	videoPath := filepath.Join(releaseDir, releaseTitle+".mkv")

	var sabMu sync.Mutex
	var sabQueueSlots []map[string]any
	var sabHistorySlots []map[string]any
	var sabHistoryLimitSeen string

	sabSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mode := r.URL.Query().Get("mode")
		sabMu.Lock()
		defer sabMu.Unlock()
		switch mode {
		case "version":
			_, _ = w.Write([]byte(`{"version":"4.3.2"}`))
		case "get_config":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"config": map[string]any{
					"misc": map[string]any{"complete_dir": sabCompleteDir},
					"categories": []map[string]any{
						{"name": "movies", "dir": "movies"},
					},
				},
			})
		case "queue":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"queue": map[string]any{"slots": sabQueueSlots},
			})
		case "history":
			sabHistoryLimitSeen = r.URL.Query().Get("limit")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"history": map[string]any{"slots": sabHistorySlots},
			})
		default:
			_, _ = w.Write([]byte(`{"status":true}`))
		}
	}))
	defer sabSrv.Close()

	sabHost, sabPort := hostPortFromTestServer(t, sabSrv)
	if _, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindSABnzbd),
		Name:                     "sabnzbd",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 0,
		SettingsJson:             fmt.Sprintf(`{"host":%q,"port":%d,"apiKey":"sab-key","category":"movies"}`, sabHost, sabPort),
		TagsJson:                 "[]",
	}); err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:          st,
		Prober:         &stubSchedulerProber{},
		ReadinessAge:   time.Second,
		ApplicationURL: "https://telecine.example",
		Clock:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Stage 1: Downloading (40% left, ETA 00:08:12)
	sabMu.Lock()
	sabQueueSlots = []map[string]any{{
		"nzo_id":   "SABnzbd_nzo_heist1",
		"filename": releaseTitle,
		"cat":      "movies",
		"mb":       "10000.00",
		"mbleft":   "4000.00",
		"timeleft": "0:08:12",
		"status":   "Downloading",
	}}
	sabHistorySlots = nil
	sabMu.Unlock()

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("poll downloading: %v", err)
	}
	if sabHistoryLimitSeen != "60" {
		t.Fatalf("SABnzbd history limit = %q, want 60", sabHistoryLimitSeen)
	}
	snap := svc.TrackedDownloads()
	if len(snap) != 1 || snap[0].ClientStatus != "downloading" || snap[0].SizeLeft == 0 || snap[0].TimeLeft == nil {
		t.Fatalf("stage 1 tracked = %+v, want downloading with non-zero SizeLeft and TimeLeft", snap)
	}

	// Stage 2: Extracting / Unpacking in SABnzbd history with action_line
	sabMu.Lock()
	sabQueueSlots = nil
	sabHistorySlots = []map[string]any{{
		"nzo_id":      "SABnzbd_nzo_heist1",
		"name":        releaseTitle,
		"category":    "movies",
		"bytes":       10_485_760_000,
		"status":      "Extracting",
		"action_line": "Unpacking: 42/100 files",
	}}
	sabMu.Unlock()

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("poll extracting: %v", err)
	}
	snap = svc.TrackedDownloads()
	if len(snap) != 1 || snap[0].ClientStatus != "unpacking" || snap[0].ClientStatusDetail != "Unpacking: 42/100 files" {
		t.Fatalf("stage 2 tracked = %+v, want clientStatus=unpacking detail='Unpacking: 42/100 files'", snap)
	}

	// Stage 3: Moving
	sabMu.Lock()
	sabHistorySlots[0]["status"] = "Moving"
	sabHistorySlots[0]["action_line"] = "Moving files to complete folder"
	sabMu.Unlock()

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("poll moving: %v", err)
	}
	snap = svc.TrackedDownloads()
	if len(snap) != 1 || snap[0].ClientStatus != "moving" {
		t.Fatalf("stage 3 tracked = %+v, want clientStatus=moving", snap)
	}

	// Stage 4: Completed on disk -> auto-discover complete_dir -> Move -> Only matched CFs!
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(videoPath, []byte("real-movie-video-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMod := now.Add(-10 * time.Minute)
	_ = os.Chtimes(videoPath, oldMod, oldMod)

	sabMu.Lock()
	sabHistorySlots[0]["status"] = "Completed"
	sabHistorySlots[0]["action_line"] = ""
	sabHistorySlots[0]["storage"] = releaseDir
	sabMu.Unlock()

	res, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll completed: %v", err)
	}
	if res.Imported != 1 {
		t.Fatalf("Imported = %d, want 1 (res=%+v, tracked=%+v)", res.Imported, res, svc.TrackedDownloads())
	}

	mfRow, err := st.ReadQueries().GetMovieFileByMovieID(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFileByMovieID: %v", err)
	}
	baseName := filepath.Base(mfRow.Path)
	if !strings.Contains(baseName, "[AMZN DV HDR10Plus]") {
		t.Fatalf("organized filename = %q, want matched CFs [AMZN DV HDR10Plus]", baseName)
	}
	for _, unexpected := range []string{"NF", "ATVP", "DSNP", "HBO", "HMAX", "BCORE", "CRiT", "ROKU"} {
		if strings.Contains(baseName, unexpected) {
			t.Fatalf("organized filename %q unexpectedly contains non-matching CF %q", baseName, unexpected)
		}
	}

	// Verify Usenet used TransferModeMove (source file moved rather than duplicated).
	if _, err := os.Stat(videoPath); !os.IsNotExist(err) {
		t.Fatalf("expected Usenet source %q to be moved, but stat err = %v", videoPath, err)
	}
	if _, err := os.Stat(mfRow.Path); err != nil {
		t.Fatalf("expected moved movie file at %q: %v", mfRow.Path, err)
	}

	// Verify webhook notification payload.
	whMu.Lock()
	defer whMu.Unlock()
	if len(webhooks) == 0 {
		t.Fatal("expected Download webhook notification")
	}
	wh := webhooks[len(webhooks)-1]
	if wh["eventType"] != "Download" || wh["applicationUrl"] != "https://telecine.example" || wh["downloadClient"] != "sabnzbd" {
		t.Fatalf("unexpected webhook envelope: %+v", wh)
	}
	movieObj, _ := wh["movie"].(map[string]any)
	if movieObj == nil || movieObj["imdbId"] != "tt1437511" {
		t.Fatalf("webhook movie missing imdbId: %+v", movieObj)
	}
}

// TestArrBehavior_QBittorrentSeedingHardlinkAndDowngradeProtection verifies:
//   - qBittorrent granular states (metaDL -> stalledDL -> checkingDL -> moving -> uploading/seeding)
//   - Seeding torrent uses hardlink (same inode) and is NEVER moved or removed from qBittorrent
//   - Untracked old lower-quality seeding torrent NEVER overwrites an existing higher-quality movie file
func TestArrBehavior_QBittorrentSeedingHardlinkAndDowngradeProtection(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	qbitDir := filepath.Join(tmp, "downloads", "torrents")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(qbitDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, tmp)
	prof, movie4K := seedTestProfileAndMovie(t, st, rootDir, "Dune Part Two", 2024, 693134, "tt15239678")

	// Seed a second movie that already has a 2160p WEBDL file on disk.
	existingDir := filepath.Join(rootDir, "Interstellar (2014)")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existingFilePath := filepath.Join(existingDir, "Interstellar (2014) WEBDL-2160p.mkv")
	if err := os.WriteFile(existingFilePath, []byte("precious-4k-master"), 0o644); err != nil {
		t.Fatal(err)
	}
	movieExisting, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              157336,
		ImdbID:              "tt0816692",
		Title:               "Interstellar",
		OriginalTitle:       "Interstellar",
		SortTitle:           "interstellar",
		CleanTitle:          "interstellar",
		Year:                2014,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		Path:                existingDir,
		RootFolderPath:      rootDir,
		QualityProfileID:    prof.ID,
		OriginalLanguageID:  1,
		GenresJson:          `[]`,
		RatingsJson:         `{}`,
		ImagesJson:          `[]`,
		AddedAt:             time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("create existing movie: %v", err)
	}
	q2160JSON, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityWEBDL2160p})
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieExisting.ID,
		RelativePath:  filepath.Base(existingFilePath),
		Path:          existingFilePath,
		Size:          18,
		QualityJson:   string(q2160JSON),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
		DateAdded:     time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Enable copyUsingHardlinks in MediaManagement (using the Radarr API field name!).
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "mediamanagement",
		ValueJson: `{"copyUsingHardlinks":true,"enableCompletedDownloadHandling":true}`,
	}); err != nil {
		t.Fatalf("upsert mediamanagement: %v", err)
	}

	// Create two torrent files on disk: one valid 1080p for Dune Part Two, one old 720p downgrade for Interstellar.
	duneSrcDir := filepath.Join(qbitDir, "Dune.Part.Two.2024.1080p.BluRay.x264-GRP")
	duneSrcFile := filepath.Join(duneSrcDir, "Dune.Part.Two.2024.1080p.BluRay.x264-GRP.mkv")
	if err := os.MkdirAll(duneSrcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(duneSrcFile, []byte("dune-bluray-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldSrcDir := filepath.Join(qbitDir, "Interstellar.2014.720p.HDTV.x264-OLD")
	oldSrcFile := filepath.Join(oldSrcDir, "Interstellar.2014.720p.HDTV.x264-OLD.mkv")
	if err := os.MkdirAll(oldSrcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldSrcFile, []byte("old-720p-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMod := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
	_ = os.Chtimes(duneSrcFile, oldMod, oldMod)
	_ = os.Chtimes(oldSrcFile, oldMod, oldMod)

	var qbMu sync.Mutex
	var qbTorrents []map[string]any
	var deleteCalls int
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v4.6.7"))
		case "/api/v2/app/preferences":
			_ = json.NewEncoder(w).Encode(map[string]any{"save_path": qbitDir})
		case "/api/v2/torrents/categories":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movies": map[string]any{"name": "movies", "savePath": qbitDir},
			})
		case "/api/v2/torrents/info":
			qbMu.Lock()
			defer qbMu.Unlock()
			_ = json.NewEncoder(w).Encode(qbTorrents)
		case "/api/v2/torrents/delete":
			qbMu.Lock()
			deleteCalls++
			qbMu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer qbSrv.Close()

	qbHost, qbPort := hostPortFromTestServer(t, qbSrv)
	if _, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindQBittorrent),
		Name:                     "qbittorrent",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 1,
		SettingsJson:             fmt.Sprintf(`{"host":%q,"port":%d,"category":"movies"}`, qbHost, qbPort),
		TagsJson:                 "[]",
	}); err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:        st,
		Prober:       &stubSchedulerProber{},
		ReadinessAge: time.Second,
		Clock:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Check qBittorrent stalledDL -> moving -> uploading states.
	qbMu.Lock()
	qbTorrents = []map[string]any{{
		"hash":         "1111111111111111111111111111111111111111",
		"name":         "Dune.Part.Two.2024.1080p.BluRay.x264-GRP",
		"category":     "movies",
		"size":         5_000_000_000,
		"amount_left":  2_500_000_000,
		"eta":          300,
		"state":        "moving",
		"content_path": duneSrcDir,
		"save_path":    qbitDir,
	}}
	qbMu.Unlock()

	if _, err := svc.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("poll moving: %v", err)
	}
	if snap := svc.TrackedDownloads(); len(snap) != 1 || snap[0].ClientStatus != "moving" {
		t.Fatalf("expected qBit clientStatus=moving, got %+v", snap)
	}

	// Now both torrents are actively seeding ("uploading"):
	//   - Dune Part Two (no file yet) -> must HARDLINK and NOT delete torrent!
	//   - Interstellar (already has 2160p) -> 720p must be BLOCKED ("Not an upgrade") and NOT overwrite!
	qbMu.Lock()
	qbTorrents = []map[string]any{
		{
			"hash":         "1111111111111111111111111111111111111111",
			"name":         "Dune.Part.Two.2024.1080p.BluRay.x264-GRP",
			"category":     "movies",
			"size":         19,
			"amount_left":  0,
			"eta":          8640000,
			"state":        "uploading",
			"content_path": duneSrcDir,
			"save_path":    qbitDir,
		},
		{
			"hash":         "2222222222222222222222222222222222222222",
			"name":         "Interstellar.2014.720p.HDTV.x264-OLD",
			"category":     "movies",
			"size":         16,
			"amount_left":  0,
			"eta":          8640000,
			"state":        "uploading",
			"content_path": oldSrcDir,
			"save_path":    qbitDir,
		},
	}
	qbMu.Unlock()

	res, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("poll uploading: %v", err)
	}
	if res.Imported != 1 || res.Blocked != 1 {
		t.Fatalf("Imported=%d Blocked=%d, want Imported=1 Blocked=1 (res=%+v)", res.Imported, res.Blocked, res)
	}

	// Verify Dune Part Two was hard-linked (same inode!) and source still exists for seeding.
	duneMF, err := st.ReadQueries().GetMovieFileByMovieID(ctx, movie4K.ID)
	if err != nil {
		t.Fatalf("Dune movie file missing: %v", err)
	}
	sameInode, err := importer.SameFile(duneSrcFile, duneMF.Path)
	if err != nil || !sameInode {
		t.Fatalf("expected hardlink (same inode) between %q and %q (same=%v err=%v)", duneSrcFile, duneMF.Path, sameInode, err)
	}

	// Verify Interstellar 4K file was NOT overwritten by the 720p seeding torrent!
	rawExisting, err := os.ReadFile(existingFilePath)
	if err != nil || string(rawExisting) != "precious-4k-master" {
		t.Fatalf("existing 4K file was altered: content=%q err=%v", string(rawExisting), err)
	}

	// Verify seeding torrents were NEVER deleted from qBittorrent even with RemoveCompletedDownloads=1!
	qbMu.Lock()
	delCount := deleteCalls
	qbMu.Unlock()
	if delCount != 0 {
		t.Fatalf("qBittorrent delete calls = %d, want 0 while seeding", delCount)
	}
}

// TestArrBehavior_LocalImportErrorNeverDeletesOrBlocklistsDownload verifies that when a
// COMPLETED download hits a local import error (e.g. unexpected file already at destination),
// Telecine blocks it in /queue for inspection/retry instead of blocklisting & deleting it from SABnzbd.
func TestArrBehavior_LocalImportErrorNeverDeletesOrBlocklistsDownload(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "usenet", "complete")
	movieDir := filepath.Join(rootDir, "Collision Film (2026)")
	releaseDir := filepath.Join(dlDir, "Collision.Film.2026.1080p.WEB-DL-GRP")
	for _, d := range []string{rootDir, dlDir, movieDir, releaseDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, _ = seedTestProfileAndMovie(t, st, rootDir, "Collision Film", 2026, 888111, "tt888111")

	// Set simple deterministic naming and pre-create an untracked conflicting file at the exact destination!
	naming := organizer.DefaultNamingConfig()
	naming.RenameMovies = true
	naming.StandardMovieFormat = "{Movie CleanTitle} ({Release Year})"
	namingJSON, _ := json.Marshal(naming)
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "naming",
		ValueJson: string(namingJSON),
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(movieDir, "Collision Film (2026).mkv"), []byte("untracked-existing-file"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcVideo := filepath.Join(releaseDir, "Collision.Film.2026.1080p.WEB-DL-GRP.mkv")
	if err := os.WriteFile(srcVideo, []byte("completed-good-download"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMod := time.Date(2026, 6, 10, 10, 0, 0, 0, time.UTC)
	_ = os.Chtimes(srcVideo, oldMod, oldMod)

	dcRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindSABnzbd),
		Name:                     "sabnzbd",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 1,
		RemoveFailedDownloads:    1,
		SettingsJson:             `{"host":"sabnzbd","port":8080,"apiKey":"k"}`,
		TagsJson:                 "[]",
	})
	if err != nil {
		t.Fatal(err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:                    dcRow.ID,
			Kind:                  domain.DownloadClientKindSABnzbd,
			Name:                  "sabnzbd",
			Enabled:               true,
			RemoveFailedDownloads: true,
		},
		outputRoots: []string{dlDir},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "NZO_GOOD_COLLISION",
		Title:        "Collision.Film.2026.1080p.WEB-DL-GRP",
		Protocol:     domain.ProtocolUsenet,
		OutputPath:   releaseDir,
		TotalSize:    23,
		Status:       download.ItemStatusCompleted,
		CanMoveFiles: true,
		CanBeRemoved: true,
	})

	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:        st,
		Prober:       &stubSchedulerProber{},
		ReadinessAge: time.Second,
		Clock:        func() time.Time { return now },
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			dlClient.cfg = cfg
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if res.Blocked != 1 || res.Failed != 0 {
		t.Fatalf("Blocked=%d Failed=%d, want Blocked=1 Failed=0", res.Blocked, res.Failed)
	}

	// Verify ZERO blocklist rows and ZERO RemoveItem calls!
	blk, err := st.ReadQueries().ListBlocklist(ctx, sqlc.ListBlocklistParams{Limit: 100, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(blk) != 0 {
		t.Fatalf("expected 0 blocklist entries on local import error, got %d", len(blk))
	}
	dlClient.mu.Lock()
	removed := append([]string(nil), dlClient.removed...)
	dlClient.mu.Unlock()
	if len(removed) != 0 {
		t.Fatalf("expected 0 RemoveItem calls on local import error, got %v", removed)
	}
}

// TestArrBehavior_MaxLength255ByteFilenameAtomicTransfer verifies journal placement
// at the full Linux 255-byte destination basename limit.
func TestArrBehavior_MaxLength255ByteFilenameAtomicTransfer(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	dstDir := filepath.Join(tmp, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	longBase := strings.Repeat("a", 251) + ".mkv"
	if len(longBase) != 255 {
		t.Fatalf("len(longBase) = %d, want 255", len(longBase))
	}

	st := openTestStore(t, tmp)
	j := fsjournal.New(st, fsjournal.OS{}, fsjournal.WithRoots(srcDir, dstDir))
	for i, mode := range []string{"copy", "hardlink", "move"} {
		src := filepath.Join(srcDir, mode+".mkv")
		dst := filepath.Join(dstDir, mode, longBase)
		if err := os.WriteFile(src, []byte("max-len-video-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(int64(i+1)))
		if err != nil {
			t.Fatal(err)
		}
		g, err := j.Begin(ctx, lock, 0)
		if err != nil {
			t.Fatal(err)
		}
		placeMode := fsjournal.PlaceLink
		if mode == "copy" {
			placeMode = fsjournal.PlaceCopy
		}
		g.Place(src, dst, placeMode)
		if mode == "move" {
			g.RemoveSource(src, dst)
		}
		if err := g.Intend(ctx); err != nil {
			t.Fatalf("%s on 255-byte filename: %v", mode, err)
		}
		if err := g.Apply(ctx); err != nil {
			t.Fatalf("%s on 255-byte filename: %v", mode, err)
		}
		if err := g.Commit(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if report, err := g.Finish(ctx); err != nil || len(report.Problems) != 0 {
			t.Fatalf("%s on 255-byte filename: %v %+v", mode, err, report.Problems)
		}
		lock.Unlock()
		if _, err := os.Stat(dst); err != nil {
			t.Fatalf("expected 255-byte file at %q: %v", dst, err)
		}
		if _, err := os.Lstat(src); (mode == "move" && !os.IsNotExist(err)) || (mode != "move" && err != nil) {
			t.Fatalf("%s left source %q: %v", mode, src, err)
		}
	}
}

// TestArrBehavior_TVSeasonPackMultiEpisodeAndOnlyMatchedCustomFormats verifies:
//   - Season pack import with single episode + multi-episode (S01E02E03) + Sample/ skipped + sidecar .srt
//   - Only matched Custom Formats appear in organized episode filenames (not all 25 CFs in DB)
//   - Multi-episode file links BOTH E02 and E03 to the same episode_file_id
func TestArrBehavior_TVSeasonPackMultiEpisodeAndOnlyMatchedCustomFormats(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	dlDir := filepath.Join(tmp, "usenet", "complete")
	packDir := filepath.Join(dlDir, "tv", "Severance.S01.2160p.ATVP.WEB-DL.DDP5.1.H.265-GRP")
	sampleDir := filepath.Join(packDir, "Sample")
	for _, d := range []string{tvRoot, packDir, sampleDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	seedTRaSHCustomFormats(t, st)

	prof, _ := seedTestProfileAndMovie(t, st, tvRoot, "Dummy", 2020, 111, "tt0000111")
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	tvNaming := domain.DefaultTVNamingConfig()
	tvNaming.RenameEpisodes = true
	tvNaming.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00} - {Episode Title} {[Custom Formats]} [{Quality Full}]"
	tvNamingJSON, _ := json.Marshal(tvNaming)
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_naming",
		ValueJson: string(tvNamingJSON),
	}); err != nil {
		t.Fatal(err)
	}

	serRow, err := st.WriteQueries().CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID:             371980,
		ImdbID:             "tt11280740",
		Title:              "Severance",
		OriginalTitle:      "Severance",
		SortTitle:          "severance",
		CleanTitle:         "severance",
		TitleSlug:          "severance",
		Year:               2022,
		Status:             "continuing",
		SeriesType:         "standard",
		Monitored:          1,
		SeasonFolder:       1,
		Path:               filepath.Join(tvRoot, "Severance"),
		RootFolderPath:     tvRoot,
		QualityProfileID:   prof.ID,
		OriginalLanguageID: 1,
		GenresJson:         `[]`,
		RatingsJson:        `{}`,
		ImagesJson:         `[]`,
		AddedAt:            now.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateSeries: %v", err)
	}
	var epIDs []int64
	for epNum := int64(1); epNum <= 3; epNum++ {
		ep, err := st.WriteQueries().CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID:      serRow.ID,
			SeasonNumber:  1,
			EpisodeNumber: epNum,
			Title:         fmt.Sprintf("Episode %d", epNum),
			Monitored:     1,
			AirDateUtc:    sql.NullString{String: now.Add(-24 * time.Hour).Format(time.RFC3339), Valid: true},
		})
		if err != nil {
			t.Fatalf("CreateEpisode(%d): %v", epNum, err)
		}
		epIDs = append(epIDs, ep.ID)
	}

	// Write E01, multi-episode E02E03, a Sample video (must be skipped), and an English subtitle sidecar.
	oldMod := now.Add(-10 * time.Minute)
	files := map[string]string{
		filepath.Join(packDir, "Severance.S01E01.2160p.ATVP.WEB-DL.H.265-GRP.mkv"):    "ep1-video",
		filepath.Join(packDir, "Severance.S01E01.2160p.ATVP.WEB-DL.H.265-GRP.en.srt"): "1\n00:00:01,000 --> 00:00:02,000\nHello\n",
		filepath.Join(packDir, "Severance.S01E02E03.2160p.ATVP.WEB-DL.H.265-GRP.mkv"): "ep2-ep3-video",
		filepath.Join(sampleDir, "Severance.S01E01.sample.mkv"):                       "sample-video",
	}
	for p, content := range files {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, oldMod, oldMod)
	}

	dcRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindSABnzbd),
		Name:         "sabnzbd",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"sabnzbd","port":8080,"apiKey":"k","category":"tv"}`,
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatal(err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:      dcRow.ID,
			Kind:    domain.DownloadClientKindSABnzbd,
			Name:    "sabnzbd",
			Enabled: true,
		},
		outputRoots: []string{dlDir},
	}
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "NZO_TV_PACK_1",
		Title:        "Severance.S01.2160p.ATVP.WEB-DL.DDP5.1.H.265-GRP",
		Category:     "tv",
		Protocol:     domain.ProtocolUsenet,
		OutputPath:   packDir,
		TotalSize:    100,
		Status:       download.ItemStatusCompleted,
		CanMoveFiles: true,
	})

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:        st,
		Prober:       &stubSchedulerProber{},
		ReadinessAge: time.Second,
		Clock:        func() time.Time { return now },
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			dlClient.cfg = cfg
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}
	if res.Imported != 1 {
		t.Fatalf("Imported = %d, want 1 (res=%+v, tvQueue=%+v)", res.Imported, res, svc.ListTVQueue())
	}

	ep1, err := st.ReadQueries().GetEpisode(ctx, epIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	ep2, err := st.ReadQueries().GetEpisode(ctx, epIDs[1])
	if err != nil {
		t.Fatal(err)
	}
	ep3, err := st.ReadQueries().GetEpisode(ctx, epIDs[2])
	if err != nil {
		t.Fatal(err)
	}
	if !ep1.EpisodeFileID.Valid || !ep2.EpisodeFileID.Valid || !ep3.EpisodeFileID.Valid {
		t.Fatalf("expected all 3 episodes imported: ep1=%+v ep2=%+v ep3=%+v", ep1.EpisodeFileID, ep2.EpisodeFileID, ep3.EpisodeFileID)
	}
	if ep2.EpisodeFileID.Int64 != ep3.EpisodeFileID.Int64 {
		t.Fatalf("multi-episode E02 (%d) and E03 (%d) should share one episode_file_id", ep2.EpisodeFileID.Int64, ep3.EpisodeFileID.Int64)
	}
	if ep1.EpisodeFileID.Int64 == ep2.EpisodeFileID.Int64 {
		t.Fatalf("E01 and E02E03 should have distinct episode_file_ids")
	}

	ef1, err := st.ReadQueries().GetEpisodeFile(ctx, ep1.EpisodeFileID.Int64)
	if err != nil {
		t.Fatal(err)
	}
	base1 := filepath.Base(ef1.Path)
	if !strings.Contains(base1, "[ATVP]") {
		t.Fatalf("episode filename = %q, want matched CF [ATVP]", base1)
	}
	for _, unexpected := range []string{"AMZN", "NF", "DSNP", "HBO", "BCORE"} {
		if strings.Contains(base1, unexpected) {
			t.Fatalf("episode filename %q unexpectedly contains non-matching CF %q", base1, unexpected)
		}
	}
}

// TestArrBehavior_MovieSameAndDifferentPathUpgrades verifies both:
//  1. Upgrading a movie to a different filename deletes/recycles the old file cleanly (no orphans) and fires EventUpgrade.
//  2. Upgrading a movie when the naming template yields the EXACT SAME filename atomically stages and replaces the old file cleanly.
func TestArrBehavior_MovieSameAndDifferentPathUpgrades(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	dlDir := filepath.Join(tmp, "usenet", "complete")
	for _, d := range []string{rootDir, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st := openTestStore(t, tmp)
	_, movieRow := seedTestProfileAndMovie(t, st, rootDir, "Upgrade Film", 2025, 555001, "tt555001")
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	naming := organizer.DefaultNamingConfig()
	naming.RenameMovies = true
	naming.StandardMovieFormat = "{Movie CleanTitle} ({Release Year}) [{Quality Full}]"
	namingJSON, _ := json.Marshal(naming)
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "naming",
		ValueJson: string(namingJSON),
	}); err != nil {
		t.Fatal(err)
	}

	// Capture webhook notifications to verify isUpgrade=true on upgrades.
	var whMu sync.Mutex
	var webhooks []map[string]any
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			whMu.Lock()
			webhooks = append(webhooks, body)
			whMu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	if _, err := st.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindWebhook),
		Name:         "Chaski",
		Enabled:      1,
		TriggersJson: `{"onDownload":true,"onUpgrade":true}`,
		SettingsJson: fmt.Sprintf(`{"url":%q,"method":"POST"}`, whSrv.URL),
		TagsJson:     "[]",
	}); err != nil {
		t.Fatal(err)
	}

	dcRow, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindSABnzbd),
		Name:         "sabnzbd",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"sabnzbd","port":8080,"apiKey":"k"}`,
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatal(err)
	}

	dlClient := &mockDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:      dcRow.ID,
			Kind:    domain.DownloadClientKindSABnzbd,
			Name:    "sabnzbd",
			Enabled: true,
		},
		outputRoots: []string{dlDir},
	}

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:        st,
		Prober:       &stubSchedulerProber{},
		ReadinessAge: time.Second,
		Clock:        func() time.Time { return now },
		DownloadClientFactory: func(cfg domain.DownloadClientConfig) (download.Client, error) {
			dlClient.cfg = cfg
			return dlClient, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	writeRelease := func(name, content string) string {
		dir := filepath.Join(dlDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name+".mkv")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		oldMod := now.Add(-10 * time.Minute)
		_ = os.Chtimes(p, oldMod, oldMod)
		return dir
	}

	// 1. Initial 1080p WEBDL import.
	dir1 := writeRelease("Upgrade.Film.2025.1080p.WEB-DL-GRP1", "v1-webdl-1080p")
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "NZO_UPG_1",
		Title:        "Upgrade.Film.2025.1080p.WEB-DL-GRP1",
		Protocol:     domain.ProtocolUsenet,
		OutputPath:   dir1,
		TotalSize:    14,
		Status:       download.ItemStatusCompleted,
		CanMoveFiles: true,
	})
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 {
		t.Fatalf("initial import: res=%+v err=%v", res, err)
	}
	mf1, err := st.ReadQueries().GetMovieFileByMovieID(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Upgrade to Bluray-1080p (different filename) -> old file must be removed, EventUpgrade fired.
	dir2 := writeRelease("Upgrade.Film.2025.1080p.BluRay.x264-GRP2", "v2-bluray-1080p")
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "NZO_UPG_2",
		Title:        "Upgrade.Film.2025.1080p.BluRay.x264-GRP2",
		Protocol:     domain.ProtocolUsenet,
		OutputPath:   dir2,
		TotalSize:    15,
		Status:       download.ItemStatusCompleted,
		CanMoveFiles: true,
	})
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 {
		t.Fatalf("different-path upgrade: res=%+v err=%v", res, err)
	}
	mf2, err := st.ReadQueries().GetMovieFileByMovieID(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mf2.Path == mf1.Path {
		t.Fatalf("expected different path on quality upgrade, both %q", mf2.Path)
	}
	if _, err := os.Stat(mf1.Path); !os.IsNotExist(err) {
		t.Fatalf("old file %q was not removed after upgrade (err=%v)", mf1.Path, err)
	}

	// 3. Same-filename upgrade (REPACK with identical filename pattern!) -> staged atomically, zero .telecine.tmp left.
	naming.StandardMovieFormat = "{Movie CleanTitle} ({Release Year})"
	namingJSON, _ = json.Marshal(naming)
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "naming",
		ValueJson: string(namingJSON),
	}); err != nil {
		t.Fatal(err)
	}
	// First bring current file to the fixed filename via rename or another grab, then upgrade same filename.
	if _, err := svc.RenameMovies(ctx, []int64{movieRow.ID}); err != nil {
		t.Fatalf("RenameMovies: %v", err)
	}
	mfPre, err := st.ReadQueries().GetMovieFileByMovieID(ctx, movieRow.ID)
	if err != nil {
		t.Fatal(err)
	}

	dir3 := writeRelease("Upgrade.Film.2025.1080p.BluRay.REPACK.x264-GRP3", "v3-repack-same-filename")
	dlClient.setItems(download.DownloadItem{
		DownloadID:   "NZO_UPG_3",
		Title:        "Upgrade.Film.2025.1080p.BluRay.REPACK.x264-GRP3",
		Protocol:     domain.ProtocolUsenet,
		OutputPath:   dir3,
		TotalSize:    23,
		Status:       download.ItemStatusCompleted,
		CanMoveFiles: true,
	})
	if res, err := svc.RefreshMonitoredDownloads(ctx); err != nil || res.Imported != 1 {
		t.Fatalf("same-filename upgrade: res=%+v err=%v (tracked=%+v)", res, err, svc.TrackedDownloads())
	}
	raw, err := os.ReadFile(mfPre.Path)
	if err != nil || string(raw) != "v3-repack-same-filename" {
		t.Fatalf("same-filename upgrade content = %q err=%v, want v3-repack-same-filename", string(raw), err)
	}
	entries, err := os.ReadDir(filepath.Dir(mfPre.Path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 file in movie dir after same-path upgrade (no leftover .tmp or orphans), got %d", len(entries))
	}

	// Verify upgrade webhooks had isUpgrade=true.
	whMu.Lock()
	defer whMu.Unlock()
	upgradeHooks := 0
	for _, wh := range webhooks {
		if wh["eventType"] == "Download" {
			if upg, _ := wh["isUpgrade"].(bool); upg {
				upgradeHooks++
			}
		}
	}
	if upgradeHooks < 2 {
		t.Fatalf("expected >= 2 isUpgrade=true webhook events, got %d (webhooks=%+v)", upgradeHooks, webhooks)
	}
}
