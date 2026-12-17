package scheduler_test

import (
	"fmt"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
)

// A client that names a TV grab like a movie download still waiting for
// its item added nothing for the TV grab: the grab fails and records
// nothing, rather than reporting success with the movie's job.
func TestAGrabNamedLikeAnotherTargetsJobFails(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	title := goldenTV.title("1080p.WEB-DL.x264", 1)
	if _, err := jobs.Create(w.ctx, w.st.WriteQueries(), jobs.New{
		ClientID: w.clientID, DownloadID: goldenHash(title), Origin: domain.DownloadJobOriginGrab, MediaType: domain.MediaTypeMovie,
		ReleaseTitle: "Some.Movie.2021.1080p.WEB-DL.x264-GRP", State: domain.DownloadJobGrabbed, AddedAt: w.time(),
	}, w.time()); err != nil {
		t.Fatal(err)
	}
	if err := goldenTV.grab(w, title); err == nil {
		t.Fatal("the TV grab succeeded with the movie's job")
	}
	if got := w.rows(`SELECT id FROM history WHERE event_type = 'grabbed'`); len(got) != 0 {
		t.Fatalf("grabbed history %v, want none", got)
	}
	if got := w.rows(`SELECT media_type FROM download_jobs`); len(got) != 1 || fmt.Sprint(got[0]["media_type"]) != "movie" {
		t.Fatalf("jobs %v, want only the movie's", got)
	}
}

// Grabbing again a release whose item the client already has, while that
// item's job is live, is that job: no second job waits for an item the
// listing already matches to the first.
func TestGrabbingALiveDownloadAgainIsItsJob(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(title, download.ItemStatusDownloading, w.at(0)))
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
					t.Fatal(err)
				}
			}
			if got := w.rows(`SELECT state FROM download_jobs`); len(got) != 1 || fmt.Sprint(got[0]["state"]) != "downloading" {
				t.Fatalf("jobs %v after grabbing a live download again, want its one job", got)
			}
		})
	}
}
