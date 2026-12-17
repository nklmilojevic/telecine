package scheduler_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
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

// A grab of the same release for other episodes of the series is not the
// first grab's job: it fails and records nothing, rather than writing
// history for episodes the job's import will never look for.
func TestAGrabOfOtherEpisodesNamedLikeALiveJobFails(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	eps, err := w.st.ReadQueries().ListEpisodesBySeries(w.ctx, w.series.ID)
	if err != nil || len(eps) < 2 {
		t.Fatalf("episodes %v, %v; want two", eps, err)
	}
	series := domain.Series{ID: w.series.ID, Title: w.series.Title, TVDBID: int(w.series.TvdbID)}
	release := goldenRelease("Fallout.S01.1080p.WEB-DL.x264-GRP")
	if _, err := w.svc.GrabEpisodeRelease(w.ctx, series, []domain.Episode{episodeFromRow(eps[0])}, release); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.GrabEpisodeRelease(w.ctx, series, []domain.Episode{episodeFromRow(eps[1])}, release); err == nil {
		t.Fatal("the grab of another episode succeeded with the first grab's job")
	}
	if got := w.rows(`SELECT episode_id FROM history WHERE event_type = 'grabbed'`); len(got) != 1 || fmt.Sprint(got[0]["episode_id"]) != fmt.Sprint(eps[0].ID) {
		t.Fatalf("grabbed history %v, want only episode %d's", got, eps[0].ID)
	}
	// The same episodes, in another order, are the same grab.
	if _, err := w.svc.GrabEpisodeRelease(w.ctx, series, []domain.Episode{episodeFromRow(eps[0])}, release); err != nil {
		t.Fatalf("grabbing the same episode again: %v", err)
	}
	if got := w.rows(`SELECT id FROM download_jobs`); len(got) != 1 {
		t.Fatalf("jobs %v, want one", got)
	}
}

// A release grabbed again after its earlier download was imported, while
// that job is still live, gets a job of its own: the client may have added
// it anew, and the next listing binds the grab's job to the new item, with
// the grab's target, rather than tracking it as a download nothing grabbed.
func TestGrabbingAgainAfterTheImportBindsTheNewItemToTheGrab(t *testing.T) {
	for _, m := range []goldenMedia{goldenMovie, goldenTV} {
		t.Run(m.name, func(t *testing.T) {
			w := newGoldenWorld(t, m)
			title := m.title("1080p.WEB-DL.x264", 1)
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.video(title)
			w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			if err := m.grab(w, title); err != nil {
				t.Fatal(err)
			}
			w.list(w.item(title, download.ItemStatusDownloading, w.at(time.Hour)))
			if _, err := w.svc.RefreshMonitoredDownloads(w.ctx); err != nil {
				t.Fatal(err)
			}
			got := w.rows(`SELECT origin, state, generation <> '' AS bound FROM download_jobs ORDER BY id`)
			if len(got) != 2 || fmt.Sprint(got[1]["origin"]) != "grab" || fmt.Sprint(got[1]["state"]) != "downloading" || fmt.Sprint(got[1]["bound"]) != "1" {
				t.Fatalf("jobs %v, want the second grab's job bound to the new item", got)
			}
		})
	}
}

func episodeFromRow(e sqlc.Episode) domain.Episode {
	return domain.Episode{ID: e.ID, SeriesID: e.SeriesID, SeasonNumber: int(e.SeasonNumber), EpisodeNumber: int(e.EpisodeNumber)}
}

// A scene-numbered release can name episodes of two canonical seasons. A
// grab that lists them in scene order and one that lists them in canonical
// order name the same episodes, so they are the same grab, although the
// grab's season comes from its first episode.
func TestTheSameEpisodesInAnotherOrderAreTheSameGrab(t *testing.T) {
	w := newGoldenWorld(t, goldenTV)
	eps, err := w.st.ReadQueries().ListEpisodesBySeries(w.ctx, w.series.ID)
	if err != nil || len(eps) < 2 {
		t.Fatalf("episodes %v, %v; want two", eps, err)
	}
	series := domain.Series{ID: w.series.ID, Title: w.series.Title, TVDBID: int(w.series.TvdbID)}
	release := goldenRelease("Fallout.S01.1080p.WEB-DL.x264-GRP")
	first, second := episodeFromRow(eps[0]), episodeFromRow(eps[1])
	second.SeasonNumber = first.SeasonNumber + 1
	if _, err := w.svc.GrabEpisodeRelease(w.ctx, series, []domain.Episode{first, second}, release); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.GrabEpisodeRelease(w.ctx, series, []domain.Episode{second, first}, release); err != nil {
		t.Fatalf("grabbing the same episodes in another order: %v", err)
	}
	if got := w.rows(`SELECT id FROM download_jobs`); len(got) != 1 {
		t.Fatalf("jobs %v, want one", got)
	}
}
