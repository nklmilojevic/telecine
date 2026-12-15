package scheduler_test

import (
	"fmt"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// A grab fetched through a known indexer is counted in that indexer's
// grab stats for TV, and not for movies (drift D10, deferred).
func TestOnlyATVGrabCountsInItsIndexersGrabStats(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			ids := w.rows(`SELECT id FROM indexers`)
			if len(ids) != 1 {
				t.Fatalf("indexers = %v", ids)
			}
			title := m.title("1080p.WEB-DL.x264", 1)
			release := goldenRelease(title)
			id, ok := ids[0]["id"].(int64)
			if !ok {
				t.Fatalf("indexer id = %v", ids[0]["id"])
			}
			release.IndexerID = id
			var err error
			if m.name == "tv" {
				_, err = w.svc.GrabEpisodeRelease(w.ctx, domain.Series{ID: w.series.ID, Title: w.series.Title, TVDBID: int(w.series.TvdbID)}, nil, release)
			} else {
				_, err = w.svc.GrabRelease(w.ctx, domain.Movie{ID: w.movie.ID, Title: w.movie.Title, Year: int(w.movie.Year)}, release)
			}
			if err != nil {
				t.Fatal(err)
			}
			got := w.rows(`SELECT event_type, successful FROM indexer_stats WHERE event_type = 'grab'`)
			want := 0
			if m.name == "tv" {
				want = 1
			}
			if len(got) != want || (want == 1 && fmt.Sprint(got[0]["successful"]) != "1") {
				t.Fatalf("grab stats = %v, want %d successful", got, want)
			}
		})
	}
}
