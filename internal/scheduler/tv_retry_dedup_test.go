package scheduler_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
)

// failTVJobs creates a grabbed TV job per release, targeting the given
// episodes of season 1, and lists every release as failed.
func failTVJobs(t *testing.T, w *goldenWorld, releases map[string][]int64) {
	t.Helper()
	var items []download.DownloadItem
	season := 1
	for title, eps := range releases {
		if _, err := jobs.Create(w.ctx, w.st.WriteQueries(), jobs.New{
			ClientID: w.clientID, DownloadID: goldenHash(title), Origin: domain.DownloadJobOriginGrab,
			MediaType: domain.MediaTypeSeries, SeriesID: w.series.ID, EpisodeIDs: eps, SeasonNumber: &season,
			ReleaseTitle: title, Protocol: domain.ProtocolTorrent, State: domain.DownloadJobGrabbed, AddedAt: w.time(),
		}, w.time()); err != nil {
			t.Fatal(err)
		}
		items = append(items, w.item(title, download.ItemStatusFailed, w.at(0)))
	}
	w.list(items...)
}

// rowInt is an integer column of a row read by goldenWorld.rows.
func rowInt(t *testing.T, row map[string]any, col string) int64 {
	t.Helper()
	v, ok := row[col].(int64)
	if !ok {
		t.Fatalf("column %s of %v is not an integer", col, row)
	}
	return v
}

func countQueries(queries []string, part string) int {
	n := 0
	for _, q := range queries {
		if strings.Contains(q, part) {
			n++
		}
	}
	return n
}

// Two packs covering different episodes of one season retry that season
// once: the retry searches the season, not the packs' episode lists.
func TestTwoFailedPacksOfOneSeasonRetryTheSeasonOnce(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	w.exec(`INSERT INTO episodes (series_id, tvdb_id, season_number, episode_number, title, air_date, runtime, monitored)
		VALUES (?, 424823003, 1, 3, 'Three', '2024-04-10', 60, 1)`, w.series.ID)
	eps := w.rows(`SELECT id FROM episodes WHERE series_id = ` + strconv.FormatInt(w.series.ID, 10) + ` ORDER BY episode_number`)
	ids := func(i ...int) []int64 {
		var out []int64
		for _, n := range i {
			out = append(out, rowInt(t, eps[n], "id"))
		}
		return out
	}
	failTVJobs(t, w, map[string][]int64{
		"Fallout.S01E01-E02.1080p.WEB-DL.x264-GRP": ids(0, 1),
		"Fallout.S01E02-E03.1080p.WEB-DL.x264-GRP": ids(1, 2),
	})
	res, err := w.svc.RefreshMonitoredDownloads(w.ctx)
	if err != nil || res.Failed != 2 {
		t.Fatalf("poll = %+v, %v; want both failed", res, err)
	}
	// One search, of the whole season: of the series and season 1, and of
	// no episode.
	queries := w.indexer.take()
	if len(queries) != 1 {
		t.Fatalf("searches %v, want one season 1 search", queries)
	}
	fields := strings.Fields(queries[0])
	for _, want := range []string{"t=tvsearch", "tvdbid=424823", "season=1"} {
		if !slices.Contains(fields, want) {
			t.Fatalf("search %q lacks %s, want a season 1 search of the series", queries[0], want)
		}
	}
	if slices.ContainsFunc(fields, func(f string) bool { return strings.HasPrefix(f, "ep=") }) {
		t.Fatalf("search %q names an episode, want the whole season", queries[0])
	}
}

// Two releases of the same episode that fail in one poll are both
// recorded, and the episode is searched for once.
func TestTwoFailedReleasesOfOneEpisodeRetryItOnce(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	ep := rowInt(t, w.rows(`SELECT id FROM episodes WHERE series_id = ` + strconv.FormatInt(w.series.ID, 10) + ` AND episode_number = 1`)[0], "id")
	failTVJobs(t, w, map[string][]int64{
		"Fallout.S01E01.1080p.WEB-DL.x264-GRP": {ep},
		"Fallout.S01E01.1080p.BluRay.x264-GRP": {ep},
	})
	res, err := w.svc.RefreshMonitoredDownloads(w.ctx)
	if err != nil || res.Failed != 2 {
		t.Fatalf("poll = %+v, %v; want both failed", res, err)
	}
	if got := w.rows(`SELECT id FROM history WHERE event_type = 'failed'`); len(got) != 2 {
		t.Fatalf("failed history %v, want both failures recorded", got)
	}
	if queries := w.indexer.take(); countQueries(queries, "ep=1") != 1 {
		t.Fatalf("searches %v, want one episode 1 search", queries)
	}
}

// Failures of two series in one poll retry each series: the dedup is per
// search, not one retry per poll.
func TestFailuresOfTwoSeriesInOnePollRetryEach(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	goldenTV.second(w)
	rows := w.rows(`SELECT e.id, e.series_id FROM episodes e WHERE e.season_number = 1 AND e.episode_number = 1 ORDER BY e.series_id`)
	if len(rows) != 2 {
		t.Fatalf("episodes %v, want one per series", rows)
	}
	season := 1
	var items []download.DownloadItem
	for i, title := range []string{"Fallout.S01E01.1080p.WEB-DL.x264-GRP", "Yellowjackets.S01E01.1080p.WEB-DL.x264-GRP"} {
		if _, err := jobs.Create(w.ctx, w.st.WriteQueries(), jobs.New{
			ClientID: w.clientID, DownloadID: goldenHash(title), Origin: domain.DownloadJobOriginGrab,
			MediaType: domain.MediaTypeSeries, SeriesID: rowInt(t, rows[i], "series_id"), EpisodeIDs: []int64{rowInt(t, rows[i], "id")},
			SeasonNumber: &season, ReleaseTitle: title, Protocol: domain.ProtocolTorrent, State: domain.DownloadJobGrabbed, AddedAt: w.time(),
		}, w.time()); err != nil {
			t.Fatal(err)
		}
		items = append(items, w.item(title, download.ItemStatusFailed, w.at(0)))
	}
	w.list(items...)
	res, err := w.svc.RefreshMonitoredDownloads(w.ctx)
	if err != nil || res.Failed != 2 {
		t.Fatalf("poll = %+v, %v; want both failed", res, err)
	}
	queries := w.indexer.take()
	if countQueries(queries, "tvdbid=424823") != 1 || countQueries(queries, "tvdbid=399731") != 1 {
		t.Fatalf("searches %v, want one for each series", queries)
	}
}

// Two completed downloads of one episode in the same poll: the second, a
// lower-quality release nothing grabbed, is judged against the file the
// first just committed, and is blocked as not an upgrade.
func TestTheSecondTVImportOfAPollSeesTheFirst(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	w.removals(true, false)
	better, worse := goldenTV.title("1080p.BluRay.x264", 1), goldenTV.title("1080p.WEB-DL.x264", 1)
	if err := goldenTV.grab(w, better); err != nil {
		t.Fatal(err)
	}
	w.video(better)
	w.video(worse)
	w.list(w.item(better, download.ItemStatusCompleted, w.at(0)), w.item(worse, download.ItemStatusCompleted, w.at(time.Minute)))
	if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	catalog := w.rows(`SELECT relative_path FROM episode_files`)
	if len(catalog) != 1 || !strings.Contains(fmt.Sprint(catalog[0]["relative_path"]), "BluRay") {
		t.Fatalf("catalog %v, want the BluRay file", catalog)
	}
	got := w.rows(`SELECT state, status_messages FROM download_jobs WHERE download_id = '` + goldenHash(worse) + `'`)
	if len(got) != 1 || fmt.Sprint(got[0]["state"]) != "import_blocked" || !strings.Contains(fmt.Sprint(got[0]["status_messages"]), "Not an upgrade") {
		t.Fatalf("the WEB-DL's job %v, want it blocked as not an upgrade", got)
	}
	for _, r := range w.client.snapshotRemovals() {
		if r.ID == goldenHash(worse) {
			t.Fatalf("removed the WEB-DL download %v", r)
		}
	}
}
