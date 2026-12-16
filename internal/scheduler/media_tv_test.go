package scheduler_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
)

// A failed TV download asks for manual interaction naming its episodes,
// records the failure once per episode the grab targeted, and searches
// again for exactly what was grabbed: the episode for one, the season for
// several of one season.
func TestAFailedTVDownloadNotifiesRecordsEachEpisodeAndSearchesForWhatWasGrabbed(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		episodes    int
		search      string
	}{
		{"one episode", "Fallout.S01E01.1080p.WEB-DL.x264-GRP", 1, "t=tvsearch cat=5000,5030,5040 season=1 ep=1 tvdbid=424823"},
		{"two episodes", "Fallout.S01E01E02.1080p.WEB-DL.x264-GRP", 2, "t=tvsearch cat=5000,5030,5040 season=1 tvdbid=424823"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newGoldenWorld(t, goldenTV)
			if err := goldenTV.grab(w, tc.title); err != nil {
				t.Fatal(err)
			}
			w.notes.take()
			w.indexer.take()
			w.list(w.item(tc.title, download.ItemStatusFailed, w.at(time.Minute)))
			res, err := w.svc.RefreshMonitoredDownloads(w.ctx)
			if err != nil || res.Failed != 1 {
				t.Fatalf("poll = %+v, %v; want one failure", res, err)
			}

			var eps []int64
			for _, row := range w.rows(fmt.Sprintf(`SELECT id FROM episodes WHERE series_id = %d ORDER BY id`, w.series.ID))[:tc.episodes] {
				id, ok := row["id"].(int64)
				if !ok {
					t.Fatalf("episode row %v", row)
				}
				eps = append(eps, id)
			}
			notes := w.notes.take()
			var noted []int64
			if len(notes) == 1 {
				noted, _ = notes[0]["episodes"].([]int64)
			}
			if len(notes) != 1 || notes[0]["type"] != "manual_interaction_required" || !slices.Equal(noted, eps) {
				t.Errorf("notifications = %v, want one manual_interaction_required for episodes %v", notes, eps)
			}

			var failed []int64
			for _, row := range w.rows(`SELECT episode_id FROM history WHERE event_type = 'failed' ORDER BY episode_id`) {
				id, ok := row["episode_id"].(int64)
				if !ok {
					t.Fatalf("failed history row %v", row)
				}
				failed = append(failed, id)
			}
			if !slices.Equal(failed, eps) {
				t.Errorf("failed history rows for episodes %v, want one per grabbed episode %v", failed, eps)
			}

			if got := w.indexer.take(); !slices.Equal(got, []string{tc.search}) {
				t.Errorf("searches after the failure = %v, want %q", got, tc.search)
			}
		})
	}
}

// Failed downloads of two episodes of one series in one poll each search
// their own episode again.
func TestFailedEpisodesOfOneSeriesAreEachRetried(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	first, second := goldenTV.title("1080p.WEB-DL.x264", 1), goldenTV.title("1080p.BluRay.x264", 2)
	for _, title := range []string{first, second} {
		if err := goldenTV.grab(w, title); err != nil {
			t.Fatal(err)
		}
	}
	w.indexer.take()
	w.list(w.item(first, download.ItemStatusFailed, w.at(0)), w.item(second, download.ItemStatusFailed, w.at(time.Minute)))
	if res, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Failed != 2 {
		t.Fatalf("poll = %+v, %v; want two failures", res, err)
	}
	searches := w.indexer.take()
	for _, ep := range []string{"ep=1", "ep=2"} {
		if !slices.ContainsFunc(searches, func(q string) bool { return slices.Contains(strings.Fields(q), ep) }) {
			t.Errorf("searches = %q, want one for %s", searches, ep)
		}
	}
}
