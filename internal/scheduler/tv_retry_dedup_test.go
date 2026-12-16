package scheduler_test

import (
	"strconv"
	"strings"
	"testing"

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
			out = append(out, eps[n]["id"].(int64))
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
	if queries := w.indexer.take(); countQueries(queries, "season=1") != 1 {
		t.Fatalf("searches %v, want one season 1 search", queries)
	}
}

// Two releases of the same episode that fail in one poll are both
// recorded, and the episode is searched for once.
func TestTwoFailedReleasesOfOneEpisodeRetryItOnce(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	ep := w.rows(`SELECT id FROM episodes WHERE series_id = ` + strconv.FormatInt(w.series.ID, 10) + ` AND episode_number = 1`)[0]["id"].(int64)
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
