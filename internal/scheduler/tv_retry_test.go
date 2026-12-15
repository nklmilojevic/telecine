package scheduler_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/download"
)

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
