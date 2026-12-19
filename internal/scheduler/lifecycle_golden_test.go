package scheduler_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// The lifecycle goldens record everything a download's life shows outside
// the scheduler, for a movie and for a series, step by step: the queue, the
// jobs, blocklist and history rows, what the client was asked to do, the
// notifications, the live events, the searches and the files. They
// characterise today's behaviour, including its known drift between movie
// and TV, so a change that only moves code can show it changed none of it.
// Regenerate with
//
//	go test ./internal/scheduler -run TestLifecycleGoldens -update-lifecycle

var updateLifecycle = flag.Bool("update-lifecycle", false, "rewrite testdata/lifecycle from this run")

// goldenMedia is what a scenario does differently for a movie and a series.
type goldenMedia struct {
	name     string
	category string
	seed     func(w *goldenWorld)
	// title is a release of the target in the given quality; TV releases
	// are of the given episode.
	title func(quality string, episode int) string
	// unknown is a release of nothing in the library.
	unknown string
	grab    func(w *goldenWorld, title string) error
	remove  func(w *goldenWorld, id string, fromClient, blocklist, skipRedownload bool) error
	// deleteTarget deletes the movie or the series from the library.
	deleteTarget func(w *goldenWorld)
	// second adds a second movie or series, after the first in every
	// order, with a video already in its folder.
	second func(w *goldenWorld)
	// legacyKey is the pre-journal cleanup record of the first target.
	legacyKey func(w *goldenWorld) string
	// libraryVideo puts an uncatalogued video in the first target's folder.
	libraryVideo func(w *goldenWorld)
	rescan       func(w *goldenWorld) (int, error)
}

var goldenMovie = goldenMedia{
	name: "movie", category: "movies",
	seed: func(w *goldenWorld) {
		_, movie := seedTestProfileAndMovie(w.t, w.st, filepath.Join(w.base, "movies"), "Dune", 2021, 438631, "tt1160419")
		w.movie = movie
	},
	title:   func(quality string, _ int) string { return "Dune.2021." + quality + "-GRP" },
	unknown: "Nonexistent.Film.2020.1080p.WEB-DL.x264-GRP",
	grab: func(w *goldenWorld, title string) error {
		_, err := w.svc.GrabRelease(w.ctx, domain.Movie{ID: w.movie.ID, Title: w.movie.Title, Year: int(w.movie.Year)}, goldenRelease(title))
		return err
	},
	remove: func(w *goldenWorld, id string, fromClient, blocklist, skipRedownload bool) error {
		return w.svc.RemoveTrackedDownload(w.ctx, scheduler.QueueItemID(w.clientID, id), fromClient, blocklist, skipRedownload)
	},
	deleteTarget: func(w *goldenWorld) { w.exec(`DELETE FROM movies WHERE id = ?`, w.movie.ID) },
	second: func(w *goldenWorld) {
		dir := filepath.Join(w.base, "movies", "Zodiac (2007)")
		w.exec(`INSERT INTO movies (tmdb_id, imdb_id, title, original_title, sort_title, clean_title, year, status,
			minimum_availability, monitored, path, root_folder_path, quality_profile_id, original_language_id,
			genres_json, ratings_json, images_json, added_at)
			SELECT 1949, 'tt0443706', 'Zodiac', 'Zodiac', 'zodiac', 'zodiac', 2007, status, minimum_availability, 1, ?,
			root_folder_path, quality_profile_id, original_language_id, '[]', '{}', '[]', added_at FROM movies WHERE id = ?`, dir, w.movie.ID)
		seedFakeVideoFile(w.t, filepath.Join(dir, "Zodiac.2007.1080p.WEB-DL.x264-GRP.mkv"), "zodiac", w.time().Add(-time.Minute))
	},
	legacyKey: func(w *goldenWorld) string { return fmt.Sprintf("importer:pending_cleanup:movie:%d", w.movie.ID) },
	libraryVideo: func(w *goldenWorld) {
		seedFakeVideoFile(w.t, filepath.Join(w.movie.Path, "Dune.2021.1080p.WEB-DL.x264-GRP.mkv"), "dune", w.time().Add(-time.Minute))
	},
	rescan: func(w *goldenWorld) (int, error) { return w.svc.RescanMovies(w.ctx, nil) },
}

var goldenTV = goldenMedia{
	name: "tv", category: "tv",
	seed: func(w *goldenWorld) {
		_, series, _ := seedTestSeriesAndEpisodes(w.t, w.st, filepath.Join(w.base, "tv"), "Fallout", 424823, 1, 2)
		w.series = series
	},
	title: func(quality string, episode int) string {
		if episode == 0 {
			episode = 1
		}
		return fmt.Sprintf("Fallout.S01E%02d.%s-GRP", episode, quality)
	},
	unknown: "Nonexistent.Show.S01E01.1080p.WEB-DL.x264-GRP",
	grab: func(w *goldenWorld, title string) error {
		_, err := w.svc.GrabEpisodeRelease(w.ctx, domain.Series{ID: w.series.ID, Title: w.series.Title, TVDBID: int(w.series.TvdbID)}, nil, goldenRelease(title))
		return err
	},
	remove: func(w *goldenWorld, id string, fromClient, blocklist, skipRedownload bool) error {
		return w.svc.RemoveTVQueueItem(w.ctx, scheduler.QueueItemID(w.clientID, id), fromClient, blocklist, skipRedownload)
	},
	deleteTarget: func(w *goldenWorld) { w.exec(`DELETE FROM series WHERE id = ?`, w.series.ID) },
	second: func(w *goldenWorld) {
		dir := filepath.Join(w.base, "tv", "Yellowjackets")
		w.exec(`INSERT INTO series (tvdb_id, title, original_title, sort_title, clean_title, title_slug, year, runtime, status,
			series_type, monitored, season_folder, path, root_folder_path, quality_profile_id, original_language_id,
			genres_json, ratings_json, images_json, added_at)
			SELECT 399731, 'Yellowjackets', 'Yellowjackets', 'yellowjackets', 'yellowjackets', 'yellowjackets', 2021, runtime,
			status, series_type, 1, 1, ?, root_folder_path, quality_profile_id, original_language_id, '[]', '{}', '[]', added_at
			FROM series WHERE id = ?`, dir, w.series.ID)
		w.exec(`INSERT INTO seasons (series_id, season_number, monitored) SELECT id, 1, 1 FROM series WHERE tvdb_id = 399731`)
		w.exec(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, runtime, monitored)
			SELECT id, 399731001, 1, 1, 'Pilot', '2021-11-14', 55, 1 FROM series WHERE tvdb_id = 399731`)
		seedFakeVideoFile(w.t, filepath.Join(dir, "Season 1", "Yellowjackets.S01E01.1080p.WEB-DL.x264-GRP.mkv"), "yellowjackets", w.time().Add(-time.Minute))
	},
	legacyKey: func(w *goldenWorld) string { return fmt.Sprintf("importer:pending_cleanup:series:%d", w.series.ID) },
	libraryVideo: func(w *goldenWorld) {
		seedFakeVideoFile(w.t, filepath.Join(w.series.Path, "Season 1", "Fallout.S01E01.1080p.WEB-DL.x264-GRP.mkv"), "fallout", w.time().Add(-time.Minute))
	},
	rescan: func(w *goldenWorld) (int, error) { return w.svc.RescanSeries(w.ctx, nil) },
}

func goldenRelease(title string) domain.ReleaseInfo {
	return domain.ReleaseInfo{
		Title: title, GUID: "guid-" + title, Indexer: "Golden", Protocol: domain.ProtocolTorrent, Size: 1 << 30,
		MagnetURL: "magnet:?xt=urn:btih:" + goldenHash(title) + "&dn=" + title,
	}
}

// goldenFeedItem is a release of title as the golden indexer offers it,
// for the world's movie or series.
func goldenFeedItem(w *goldenWorld, title string) string {
	return torznabItemXML(title, "guid-"+title, "magnet:?xt=urn:btih:"+goldenHash(title)+"&amp;dn="+title,
		1<<30, goldenHash(title), int(w.movie.TmdbID), 50)
}

// goldenHash is a release's info hash, which the mock client returns as
// its download ID.
func goldenHash(title string) string {
	sum := sha1.Sum([]byte(title))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// goldenNotifier records every notification the service dispatches.
type goldenNotifier struct {
	cfg    domain.NotificationConfig
	mu     sync.Mutex
	events []map[string]any
}

func (n *goldenNotifier) Config() domain.NotificationConfig { return n.cfg }
func (n *goldenNotifier) Test(context.Context) error        { return nil }
func (n *goldenNotifier) Notify(_ context.Context, ev notify.Event) error {
	rec := map[string]any{"type": string(ev.Type)}
	if ev.Movie != nil {
		rec["movie"] = ev.Movie.Title
	}
	if ev.Series != nil {
		rec["series"] = ev.Series.Title
	}
	if len(ev.Episodes) > 0 {
		ids := make([]int64, 0, len(ev.Episodes))
		for _, ep := range ev.Episodes {
			ids = append(ids, ep.ID)
		}
		rec["episodes"] = ids
	}
	if ev.Release != nil {
		rec["release"] = ev.Release.Title
	}
	if ev.MovieFile != nil {
		rec["file"] = ev.MovieFile.RelativePath
	}
	if ev.EpisodeFile != nil {
		rec["file"] = ev.EpisodeFile.RelativePath
	}
	for k, v := range map[string]string{"client": ev.DownloadClient, "downloadId": ev.DownloadID, "health": ev.HealthLevel, "message": ev.HealthMessage} {
		if v != "" {
			rec[k] = v
		}
	}
	if ev.IsUpgrade {
		rec["upgrade"] = true
	}
	n.mu.Lock()
	n.events = append(n.events, rec)
	n.mu.Unlock()
	return nil
}

func (n *goldenNotifier) take() []map[string]any {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.events
	n.events = nil
	return out
}

// goldenIndexer is a Torznab indexer that records the searches made of it
// and returns the releases it was told to offer.
type goldenIndexer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	queries []string
	// items are the releases every search returns; none by default.
	items []string
}

// offer makes every later search return these releases.
func (ix *goldenIndexer) offer(items ...string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.items = items
}

func newGoldenIndexer(t *testing.T) *goldenIndexer {
	t.Helper()
	ix := &goldenIndexer{}
	ix.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var parts []string
		for _, k := range []string{"t", "q", "cat", "season", "ep", "tvdbid", "imdbid", "tmdbid"} {
			if v := q.Get(k); v != "" {
				parts = append(parts, k+"="+v)
			}
		}
		ix.mu.Lock()
		ix.queries = append(ix.queries, strings.Join(parts, " "))
		items := ix.items
		ix.mu.Unlock()
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, buildTorznabFeedXML(items...))
	}))
	t.Cleanup(ix.srv.Close)
	return ix
}

func (ix *goldenIndexer) take() []string {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	out := ix.queries
	ix.queries = nil
	slices.Sort(out)
	return out
}

// goldenClient is the mock client that also records whether each removal
// asked the client to delete the downloaded data.
type goldenClient struct {
	*mockDownloadClient
	mu       sync.Mutex
	removals []goldenRemoval
	// listed, when set, runs each time the poll lists the client's items.
	listed func()
	// addedID, when set, is the ID the client names every grab by.
	addedID string
}

func (c *goldenClient) Add(ctx context.Context, req download.AddRequest) (string, error) {
	id, err := c.mockDownloadClient.Add(ctx, req)
	if err == nil && c.addedID != "" {
		id = c.addedID
	}
	return id, err
}

type goldenRemoval struct {
	ID         string `json:"id"`
	DeleteData bool   `json:"deleteData"`
}

func (c *goldenClient) RemoveItem(ctx context.Context, downloadID string, deleteData bool) error {
	c.mu.Lock()
	c.removals = append(c.removals, goldenRemoval{ID: downloadID, DeleteData: deleteData})
	c.mu.Unlock()
	return c.mockDownloadClient.RemoveItem(ctx, downloadID, deleteData)
}

func (c *goldenClient) GetItems(ctx context.Context) ([]download.DownloadItem, error) {
	if c.listed != nil {
		c.listed()
	}
	return c.mockDownloadClient.GetItems(ctx)
}

func (c *goldenClient) snapshotRemovals() []goldenRemoval {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]goldenRemoval(nil), c.removals...)
}

// goldenWorld is one scenario's service, client and recorders.
type goldenWorld struct {
	// wrap, when set, is the client the service is given in place of the
	// recording one, which it wraps.
	wrap     func(*goldenClient) download.Client
	t        *testing.T
	ctx      context.Context
	m        goldenMedia
	base, dl string
	st       *store.Store
	svc      *scheduler.Service
	client   *goldenClient
	clientID int64
	movie    sqlc.Movie
	series   sqlc.Series
	clock    sync.Mutex
	now      time.Time
	events   <-chan scheduler.Event
	notes    *goldenNotifier
	indexer  *goldenIndexer
	steps    []map[string]any
	// sampleMin is the importer's sample threshold from the next start;
	// zero is the default.
	sampleMin time.Duration
	// probing, when set, runs as each file is probed, before its result.
	probing func(path string)
}

// goldenProber is stubSchedulerProber, with the world's probing hook.
type goldenProber struct{ w *goldenWorld }

func (p goldenProber) Probe(ctx context.Context, path string) (*domain.MediaInfo, error) {
	if p.w.probing != nil {
		p.w.probing(path)
	}
	return (&stubSchedulerProber{}).Probe(ctx, path)
}

func newGoldenWorld(t *testing.T, m goldenMedia) *goldenWorld {
	t.Helper()
	w := &goldenWorld{t: t, ctx: context.Background(), m: m, base: t.TempDir(), now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	w.dl = filepath.Join(w.base, "downloads")
	w.st = openTestStore(t, w.base)
	m.seed(w)
	row := seedMockDownloadClientRow(t, w.st, "qbit")
	w.clientID = row.ID
	w.client = &goldenClient{mockDownloadClient: &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true}}}
	w.indexer = newGoldenIndexer(t)
	seedTorznabIndexer(t, w.st, "Golden", w.indexer.srv.URL, 10)
	triggers, err := json.Marshal(domain.NotificationTriggers{
		OnGrab: true, OnDownload: true, OnUpgrade: true, OnRename: true, OnHealthIssue: true, OnManualInteractionRequired: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.WriteQueries().CreateNotification(w.ctx, sqlc.CreateNotificationParams{
		Kind: string(domain.NotificationKindWebhook), Name: "golden", Enabled: 1, TriggersJson: string(triggers),
		SettingsJson: `{"url":"http://127.0.0.1:1/unused","method":"POST"}`, TagsJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	w.notes = &goldenNotifier{}
	w.start()
	return w
}

// start runs a scheduler service on the world's store, client and
// recorders, as a fresh process does: nothing it knew in memory before.
func (w *goldenWorld) start() {
	w.t.Helper()
	roots := []string{filepath.Join(w.base, "movies"), filepath.Join(w.base, "tv")}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: w.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) {
			if w.wrap != nil {
				return w.wrap(w.client), nil
			}
			return w.client, nil
		},
		NotifierFactory: func(cfg domain.NotificationConfig) (notify.Notifier, error) {
			w.notes.mu.Lock()
			w.notes.cfg = cfg
			w.notes.mu.Unlock()
			return w.notes, nil
		},
		RootFolders: roots, AllowedDownloadDirs: []string{w.dl}, Prober: goldenProber{w},
		ReadinessAge: 5 * time.Second, Clock: w.time, SampleMinDuration: w.sampleMin,
	}, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(svc.Stop)
	events, cancel := svc.EventBus().Subscribe(4096)
	w.t.Cleanup(cancel)
	w.svc, w.events = svc, events
}

// restart stops the service and starts a fresh one, as a restart of
// Telecine does.
func (w *goldenWorld) restart() {
	w.t.Helper()
	w.svc.Stop()
	w.start()
}

// time is the service's clock; each step moves it a minute on.
func (w *goldenWorld) time() time.Time {
	w.clock.Lock()
	defer w.clock.Unlock()
	return w.now
}

func (w *goldenWorld) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.st.WriterDB().ExecContext(w.ctx, query, args...); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
}

// removals turns completed- and failed-download removal on or off.
func (w *goldenWorld) removals(completed, failed bool) {
	w.exec(`UPDATE download_clients SET remove_completed_downloads = ?, remove_failed_downloads = ? WHERE id = ?`, completed, failed, w.clientID)
}

// video writes a release's video into its download folder.
func (w *goldenWorld) video(title string) {
	seedFakeVideoFile(w.t, filepath.Join(w.dl, title, title+".mkv"), "video of "+title, w.time().Add(-time.Minute))
}

// item is a release as the client lists it, added at added (nil: the
// client names no generation).
func (w *goldenWorld) item(title string, status download.ItemStatus, added *time.Time) download.DownloadItem {
	it := download.DownloadItem{
		DownloadID: goldenHash(title), Title: title, OutputPath: filepath.Join(w.dl, title), Category: w.m.category,
		Protocol: domain.ProtocolTorrent, Status: status, TotalSize: 1 << 30, AddedAt: added,
	}
	switch status {
	case download.ItemStatusCompleted:
		it.CanBeRemoved = true
	case download.ItemStatusDownloading:
		it.RemainingSize = 1 << 29
	case download.ItemStatusFailed:
		it.Message = "tracker error"
	}
	return it
}

func (w *goldenWorld) at(d time.Duration) *time.Time {
	t := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC).Add(d)
	return &t
}

func (w *goldenWorld) list(items ...download.DownloadItem) { w.client.setItems(items...) }

// step runs one action and records what it returned and what the world
// looks like after it.
func (w *goldenWorld) step(label string, action func() (any, error)) {
	w.t.Helper()
	w.clock.Lock()
	w.now = w.now.Add(time.Minute)
	w.clock.Unlock()
	rec := map[string]any{"step": label}
	result, err := action()
	if result != nil {
		rec["result"] = result
	}
	if err != nil {
		rec["error"] = err.Error()
	}
	w.snapshot(rec)
	w.steps = append(w.steps, rec)
}

func (w *goldenWorld) poll() {
	w.t.Helper()
	w.step("poll", func() (any, error) { return w.svc.RefreshMonitoredDownloads(w.ctx) })
}

func (w *goldenWorld) refresh() {
	w.t.Helper()
	w.step("refresh", func() (any, error) { w.svc.RefreshActiveDownloadsIfStale(w.ctx, 0); return nil, nil })
}

func (w *goldenWorld) snapshot(rec map[string]any) {
	w.t.Helper()
	if w.m.name == "movie" {
		rec["queue"] = w.svc.TrackedDownloads()
	} else {
		rec["queue"] = w.svc.ListTVQueue()
	}
	rec["jobs"] = w.rows(`SELECT id, download_id, generation, origin, media_type, movie_id, series_id, episode_ids, season_number,
		release_title, protocol, indexer, quality_json, size, output_path, grab_json, state, removal,
		plan_json <> '{}' AS planned, status_messages, added_at FROM download_jobs ORDER BY id`)
	rec["blocklist"] = w.rows(`SELECT movie_id, source_title, quality_json, protocol, indexer, torrent_infohash, message FROM blocklist ORDER BY id`)
	rec["seriesBlocklist"] = w.rows(`SELECT series_id, episode_ids_json, source_title, quality_json, protocol, indexer, torrent_infohash, message FROM series_blocklist ORDER BY id`)
	rec["history"] = w.rows(`SELECT movie_id, series_id, episode_id, event_type, source_title, quality_json, download_id, data_json FROM history ORDER BY id`)
	rec["client"] = map[string]any{"added": addedTitles(w.client.snapshotAdded()), "removed": w.client.snapshotRemovals(), "marked": w.client.snapshotMarked()}
	rec["notifications"] = w.notes.take()
	rec["events"] = w.takeEvents()
	rec["searches"] = w.indexer.take()
	rec["catalog"] = w.rows(`SELECT 'movie' AS kind, movie_id AS owner, relative_path FROM movie_files
		UNION ALL SELECT 'episode', series_id, relative_path FROM episode_files ORDER BY kind, owner, relative_path`)
	rec["files"] = w.files()
}

// addedTitles are the client's add requests: title, category and the
// magnet or URL sent, without which the client adds nothing.
func addedTitles(reqs []download.AddRequest) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.Title+" ["+r.Category+"] "+r.DownloadURL)
	}
	return out
}

func (w *goldenWorld) rows(query string) []map[string]any {
	w.t.Helper()
	rows, err := w.st.ReaderDB().QueryContext(w.ctx, query)
	if err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		w.t.Fatal(err)
	}
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			w.t.Fatal(err)
		}
		row := make(map[string]any, len(cols))
		for i, c := range cols {
			v := vals[i]
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			if s, ok := v.(string); ok && json.Valid([]byte(s)) && (strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[")) {
				v = json.RawMessage(s)
			}
			row[c] = v
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		w.t.Fatal(err)
	}
	return out
}

// goldenEvent is a live event as subscribers receive it: its type, action
// and the stable fields of its resource.
type goldenEvent struct {
	Event    string `json:"event"`
	Resource any    `json:"resource,omitempty"`
}

// goldenResourceFields are the fields of an event's resource the trace
// keeps: what names the queue entries or the file, not what the seed or
// the clock varies.
var goldenResourceFields = []string{"queueId", "id", "title", "state", "status", "statusMessages", "movieId", "seriesId", "episodeIds", "relativePath"}

// goldenResource keeps the stable fields of a resource, or of each entry of
// a list resource.
func goldenResource(v any) any {
	switch r := v.(type) {
	case []any:
		out := make([]any, 0, len(r))
		for _, e := range r {
			out = append(out, goldenResource(e))
		}
		return out
	case map[string]any:
		out := make(map[string]any)
		for _, k := range goldenResourceFields {
			if f, ok := r[k]; ok {
				out[k] = f
			}
		}
		if ef, ok := r["episodeFile"].(map[string]any); ok {
			out["episodeFile"] = goldenResource(ef)
		}
		return out
	}
	return v
}

// goldenTypedResource keeps what names the file, media and episodes of
// the import and rescan results, whose fields carry no JSON names; nil for
// any other resource.
func goldenTypedResource(v any) any {
	episodeFile := func(ef domain.EpisodeFile) map[string]any {
		return map[string]any{"id": ef.ID, "seriesId": ef.SeriesID, "relativePath": ef.RelativePath}
	}
	movieFiles := func(files []domain.MovieFile) []map[string]any {
		out := []map[string]any{}
		for _, f := range files {
			out = append(out, map[string]any{"id": f.ID, "relativePath": f.RelativePath})
		}
		return out
	}
	switch r := v.(type) {
	case importer.ImportedEpisodeFile:
		ids := []int64{}
		for _, ep := range r.Episodes {
			ids = append(ids, ep.ID)
		}
		return map[string]any{"episodeFile": episodeFile(r.EpisodeFile), "episodeIds": ids}
	case *importer.RescanResult:
		removed := append([]int64{}, r.Removed...)
		return map[string]any{"movieId": r.MovieID, "added": movieFiles(r.Added), "updated": movieFiles(r.Updated), "removed": removed}
	case *importer.RescanSeriesResult:
		return map[string]any{"seriesId": r.SeriesID, "added": r.Added, "removed": r.Removed, "updated": r.Updated}
	}
	return nil
}

func (w *goldenWorld) takeEvents() []goldenEvent {
	var out []goldenEvent
	for {
		select {
		case ev := <-w.events:
			ge := goldenEvent{Event: string(ev.Type) + "/" + string(ev.Action)}
			if r := goldenTypedResource(ev.Resource); r != nil {
				ge.Resource = r
			} else if ev.Resource != nil {
				raw, err := json.Marshal(ev.Resource)
				if err != nil {
					w.t.Fatal(err)
				}
				var v any
				if err := json.Unmarshal(raw, &v); err != nil {
					w.t.Fatal(err)
				}
				ge.Resource = goldenResource(v)
			}
			out = append(out, ge)
		default:
			return out
		}
	}
}

// files lists every file under the library roots and the download folder.
func (w *goldenWorld) files() []string {
	w.t.Helper()
	var out []string
	for _, dir := range []string{"movies", "tv", "downloads"} {
		root := filepath.Join(w.base, dir)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if !d.IsDir() {
				rel, _ := filepath.Rel(w.base, p)
				out = append(out, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			w.t.Fatal(err)
		}
	}
	slices.Sort(out)
	return out
}

// golden compares the scenario's trace with its golden file.
func (w *goldenWorld) golden(name string) {
	w.t.Helper()
	raw, err := json.MarshalIndent(w.steps, "", "  ")
	if err != nil {
		w.t.Fatal(err)
	}
	got := raw
	// The resolved root goes first: on macOS the raw /var/... root is a
	// suffix of the resolved /private/var/... one and would leave /private.
	for _, base := range []string{mustEvalSymlinks(w.t, w.base), w.base} {
		got = bytes.ReplaceAll(got, []byte(base), []byte("$BASE"))
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "lifecycle", w.m.name, name+".json")
	if *updateLifecycle {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			w.t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			w.t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatalf("read %s (regenerate with -update-lifecycle): %v", path, err)
	}
	if !bytes.Equal(got, want) {
		gl, wl := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
		for i := 0; i < len(gl) || i < len(wl); i++ {
			var g, l string
			if i < len(gl) {
				g = gl[i]
			}
			if i < len(wl) {
				l = wl[i]
			}
			if g != l {
				w.t.Fatalf("%s differs from this run at line %d:\n want %s\n  got %s", path, i+1, l, g)
			}
		}
	}
}

func mustEvalSymlinks(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// goldenScenarios are the lives every media goes through.
var goldenScenarios = []struct {
	name string
	run  func(w *goldenWorld)
}{
	{"grab-import-remove", func(w *goldenWorld) {
		w.removals(true, false)
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
		w.refresh()
		w.poll()
		w.video(title)
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.poll()
	}},
	{"external-import-removal-off", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.video(title)
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.poll()
	}},
	{"unknown-generation-kept", func(w *goldenWorld) {
		w.removals(true, false)
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.video(title)
		w.list(w.item(title, download.ItemStatusCompleted, nil))
		w.poll()
		w.poll()
	}},
	{"unknown-target", func(w *goldenWorld) {
		w.video(w.m.unknown)
		it := w.item(w.m.unknown, download.ItemStatusCompleted, w.at(0))
		it.DownloadID = goldenHash(w.m.unknown)
		w.list(it)
		w.poll()
	}},
	{"target-deleted", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.step("delete target", func() (any, error) { w.m.deleteTarget(w); return nil, nil })
		w.video(title)
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.poll()
	}},
	{"not-an-upgrade", func(w *goldenWorld) {
		w.removals(true, false)
		better, worse := w.m.title("1080p.BluRay.x264", 1), w.m.title("1080p.WEB-DL.x264", 1)
		w.video(better)
		w.list(w.item(better, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.video(worse)
		w.list(w.item(worse, download.ItemStatusCompleted, w.at(time.Minute)))
		w.poll()
	}},
	{"import-reset-then-not-an-upgrade", func(w *goldenWorld) {
		// An import a crash cut short meets an upgrade rejection on the
		// next poll (golden G-import-reset).
		w.removals(true, false)
		better, worse := w.m.title("1080p.BluRay.x264", 1), w.m.title("1080p.WEB-DL.x264", 1)
		w.video(better)
		w.list(w.item(better, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.list(w.item(worse, download.ItemStatusDownloading, w.at(time.Minute)))
		w.poll()
		w.step("crash mid-import", func() (any, error) {
			w.exec(`UPDATE download_jobs SET state = 'importing' WHERE download_id = ?`, goldenHash(worse))
			return nil, nil
		})
		w.video(worse)
		w.list(w.item(worse, download.ItemStatusCompleted, w.at(time.Minute)))
		w.poll()
	}},
	{"import-reset-then-import", func(w *goldenWorld) {
		// A job persisted as importing, as a crash during an import leaves
		// it, is seeded directly (no import ran) before a scheduler restart
		// on the same store: the first poll after it starts the import
		// again and imports once. Crashes during the import's file and
		// journal writes are internal/crashtest's.
		w.removals(true, false)
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
		w.poll()
		w.video(title)
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.step("seed interrupted job", func() (any, error) {
			w.exec(`UPDATE download_jobs SET state = 'importing' WHERE download_id = ?`, goldenHash(title))
			return nil, nil
		})
		w.step("restart", func() (any, error) { w.restart(); return nil, nil })
		w.poll()
	}},
	{"import-error-then-retry", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		if err := os.MkdirAll(filepath.Join(w.dl, title), 0o755); err != nil {
			w.t.Fatal(err)
		}
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.video(title)
		w.poll()
	}},
	{"blocked-then-client-resumed", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		if err := os.MkdirAll(filepath.Join(w.dl, title), 0o755); err != nil {
			w.t.Fatal(err)
		}
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
		w.poll()
	}},
	{"cleanup-unfinished-settled", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.video(title)
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.step("cleanup left unfinished", func() (any, error) {
			w.exec(`UPDATE download_jobs SET status_messages = '[{"title":"Import cleanup unfinished","messages":["interrupted"]}]' WHERE download_id = ?`, goldenHash(title))
			return nil, nil
		})
		w.poll()
	}},
	{"proof-lost-after-restart", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.video(title)
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.removals(true, false)
		w.step("crash after authorise", func() (any, error) {
			w.exec(`UPDATE download_jobs SET state = 'removal_authorised', removal = 'import' WHERE download_id = ?`, goldenHash(title))
			return nil, nil
		})
		moved := w.item(title, download.ItemStatusCompleted, w.at(0))
		moved.OutputPath = filepath.Join(w.dl, "elsewhere")
		w.list(moved)
		w.step("restart", func() (any, error) { w.restart(); return nil, nil })
		w.poll()
	}},
	{"failed-kept", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.list(w.item(title, download.ItemStatusFailed, w.at(0)))
		w.poll()
		// The same failed item again: no second failure, history row,
		// notification or search.
		w.poll()
	}},
	{"failed-removed", func(w *goldenWorld) {
		w.removals(false, true)
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.list(w.item(title, download.ItemStatusFailed, w.at(0)))
		w.poll()
	}},
	{"failed-listed-without-protocol", func(w *goldenWorld) {
		// The client lists a grabbed torrent's failure without naming
		// its protocol (D6): what the blocklist records.
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		it := w.item(title, download.ItemStatusFailed, w.at(0))
		it.Protocol = ""
		w.list(it)
		w.poll()
	}},
	{"failed-after-import-kept", func(w *goldenWorld) {
		w.removals(false, true)
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.video(title)
		w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
		w.poll()
		w.list(w.item(title, download.ItemStatusFailed, w.at(time.Hour)))
		w.poll()
	}},
	{"two-failures-one-poll", func(w *goldenWorld) {
		// Two failed downloads of one movie, or of two episodes of one
		// series, in the same poll: which retries run (D1).
		first, second := w.m.title("1080p.WEB-DL.x264", 1), w.m.title("1080p.BluRay.x264", 2)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, first) })
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, second) })
		w.list(w.item(first, download.ItemStatusFailed, w.at(0)), w.item(second, download.ItemStatusFailed, w.at(time.Minute)))
		w.poll()
	}},
	{"two-imports-one-poll", func(w *goldenWorld) {
		// Two completed downloads of one movie, or of two episodes of one
		// series, in the same poll: the second import sees what the first
		// committed.
		w.removals(true, false)
		first, second := w.m.title("1080p.WEB-DL.x264", 1), w.m.title("1080p.BluRay.x264", 2)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, first) })
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, second) })
		w.video(first)
		w.video(second)
		w.list(w.item(first, download.ItemStatusCompleted, w.at(0)), w.item(second, download.ItemStatusCompleted, w.at(time.Minute)))
		w.poll()
		w.poll()
	}},
	{"user-remove-blocklist-redownload", func(w *goldenWorld) {
		title := w.m.title("1080p.BluRay.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
		w.poll()
		// The replacement search finds the blocklisted release and another
		// the profile ranks lower: only the other is grabbed.
		alternative := w.m.title("1080p.WEB-DL.x264", 1)
		w.indexer.offer(goldenFeedItem(w, title), goldenFeedItem(w, alternative))
		w.step("remove from queue and client, blocklist", func() (any, error) {
			return nil, w.m.remove(w, goldenHash(title), true, true, false)
		})
		w.poll()
	}},
	{"user-remove-ignore", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
		w.poll()
		w.step("remove from queue only", func() (any, error) {
			return nil, w.m.remove(w, goldenHash(title), false, false, true)
		})
		w.poll()
	}},
	{"rescan-with-legacy-cleanup", func(w *goldenWorld) {
		// A rescan of every movie or series meets one with a pre-journal
		// cleanup still pending (D3). Its folder holds a video the rescan
		// must not catalogue.
		w.m.second(w)
		w.m.libraryVideo(w)
		w.step("legacy cleanup pending", func() (any, error) {
			w.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '[]', 't')`, w.m.legacyKey(w))
			return nil, nil
		})
		w.step("rescan all", func() (any, error) { return w.m.rescan(w) })
	}},
	{"vanish-twice", func(w *goldenWorld) {
		title := w.m.title("1080p.WEB-DL.x264", 1)
		w.step("grab", func() (any, error) { return nil, w.m.grab(w, title) })
		w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
		w.poll()
		w.list()
		w.poll()
		w.poll()
	}},
}

// TestLifecycleGoldens runs every scenario for a movie and a series and
// compares each trace with its golden file.
func TestLifecycleGoldens(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		for _, sc := range goldenScenarios {
			t.Run(m.name+"/"+sc.name, func(t *testing.T) {
				w := newGoldenWorld(t, m)
				sc.run(w)
				w.golden(sc.name)
			})
		}
	}
}

// TestLifecycleGoldenFilesMatchScenarios fails when a scenario loses its
// golden file or a golden file loses its scenario, so dropping an entry
// from goldenScenarios cannot silently stop checking a lifecycle.
func TestLifecycleGoldenFilesMatchScenarios(t *testing.T) {
	var want []string
	for _, sc := range goldenScenarios {
		want = append(want, sc.name+".json")
	}
	slices.Sort(want)
	if dup := len(want) - len(slices.Compact(slices.Clone(want))); dup > 0 {
		t.Fatalf("goldenScenarios has %d duplicate names: %v", dup, want)
	}
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		dir := filepath.Join("testdata", "lifecycle", m.name)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		for _, name := range got {
			if !slices.Contains(want, name) {
				t.Errorf("%s/%s has no scenario in goldenScenarios", dir, name)
			}
		}
		for _, name := range want {
			if !slices.Contains(got, name) {
				t.Errorf("scenario %s has no golden file in %s (regenerate with -update-lifecycle)", name, dir)
			}
		}
	}
}
