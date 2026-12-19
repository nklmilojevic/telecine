package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A poll reads an external job, a grab adopts it, and the poll then writes
// what the client lists from the row it read: the grab's target, origin and
// details survive, and the listing's own change is recorded beside them.
func TestAPollWriteFromARowReadBeforeAnAdoptionKeepsTheGrab(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cfg := domain.DownloadClientConfig{ID: 1, Kind: domain.DownloadClientKindQBittorrent}
	external := func(id string) sqlc.DownloadJob {
		t.Helper()
		j, err := jobs.Create(ctx, st.WriteQueries(), jobs.New{
			ClientID: 1, DownloadID: id, Origin: domain.DownloadJobOriginExternal, MediaType: domain.MediaTypeMovie,
			ReleaseTitle: "opaque-" + id, OutputPath: "/downloads/" + id, Size: 100, State: domain.DownloadJobDownloading, AddedAt: now,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	adopt := func(j sqlc.DownloadJob) {
		t.Helper()
		_, ok, err := jobs.AdoptGrab(ctx, st.WriteQueries(), j.ID, jobs.New{
			MovieID: 7, ReleaseTitle: "Arrival.2016.1080p.WEB-DL.x264-GRP", Indexer: "idx", QualityJSON: `{"q":1}`, GrabJSON: `{"g":1}`,
		}, now)
		if err != nil || !ok {
			t.Fatalf("adopt job %d: ok=%v err=%v", j.ID, ok, err)
		}
	}
	check := func(id int64, outputPath string, messages int) {
		t.Helper()
		got, err := st.ReadQueries().GetDownloadJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Origin != string(domain.DownloadJobOriginGrab) || got.MovieID.Int64 != 7 || got.Indexer != "idx" ||
			got.ReleaseTitle != "Arrival.2016.1080p.WEB-DL.x264-GRP" || got.QualityJson != `{"q":1}` || got.GrabJson != `{"g":1}` {
			t.Fatalf("job %d lost its grab: %+v", id, got)
		}
		if got.OutputPath != outputPath || len(jobs.DetailsOf(got).Messages) != messages {
			t.Fatalf("job %d: output %q, %d message(s); want %q, %d", id, got.OutputPath, len(jobs.DetailsOf(got).Messages), outputPath, messages)
		}
	}

	read := external("AAA")
	adopt(read)
	item := download.DownloadItem{DownloadID: "AAA", Title: "opaque-AAA", Status: download.ItemStatusDownloading, OutputPath: "/downloads/moved", TotalSize: 100}
	if _, _, err := svc.trackItem(ctx, cfg, item, read, now, nil, func(*jobs.Details) {}); err != nil {
		t.Fatalf("trackItem: %v", err)
	}
	check(read.ID, "/downloads/moved", 0)

	read = external("BBB")
	adopt(read)
	if _, err := svc.setJobMessages(ctx, read, message("Import blocked", "no target"), now); err != nil {
		t.Fatalf("setJobMessages: %v", err)
	}
	check(read.ID, "/downloads/BBB", 1)
}

// A poll reads an external job with no target, a grab adopts it, and the
// poll then fails it from the row it read, the listing's details unchanged:
// the failure is recorded and blocklisted for the grab's movie and release.
func TestAFailureOfAJobAdoptedAfterThePollReadItIsTheGrabs(t *testing.T) {
	ctx := context.Background()
	st := openInternalTestStore(t)
	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cfg := domain.DownloadClientConfig{ID: 1, Name: "qbit", Kind: domain.DownloadClientKindQBittorrent}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", Cutoff: 7, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", OriginalTitle: "Arrival", SortTitle: "arrival", CleanTitle: "arrival", Year: 2016,
		Status: "released", MinimumAvailability: "released", Monitored: 1, QualityProfileID: qp.ID, Path: "/movies/Arrival (2016)",
		RootFolderPath: "/movies", OriginalLanguageID: 1, GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`, AddedAt: now.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	read, err := jobs.Create(ctx, st.WriteQueries(), jobs.New{
		ClientID: 1, DownloadID: "AAA", Origin: domain.DownloadJobOriginExternal, MediaType: domain.MediaTypeMovie,
		ReleaseTitle: "opaque-AAA", OutputPath: "/downloads/AAA", Size: 100, State: domain.DownloadJobDownloading, AddedAt: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	const release = "Arrival.2016.1080p.WEB-DL.x264-GRP"
	if _, ok, err := jobs.AdoptGrab(ctx, st.WriteQueries(), read.ID, jobs.New{
		MovieID: movie.ID, ReleaseTitle: release, Indexer: "idx",
	}, now); err != nil || !ok {
		t.Fatalf("adopt: ok=%v err=%v", ok, err)
	}

	item := download.DownloadItem{DownloadID: "AAA", Title: "opaque-AAA", Status: download.ItemStatusFailed, Message: "broken", OutputPath: "/downloads/AAA", TotalSize: 100}
	failed, err := svc.failJob(ctx, cfg, &movieAdapter{s: svc}, read, item, now)
	if err != nil {
		t.Fatalf("failJob: %v", err)
	}
	if failed.State != string(domain.DownloadJobFailed) || failed.MovieID.Int64 != movie.ID {
		t.Fatalf("job = %+v, want the adopted job failed", failed)
	}
	hist, err := st.ReadQueries().ListHistoryByDownloadID(ctx, "AAA")
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 1 || hist[0].MovieID.Int64 != movie.ID || hist[0].SourceTitle != release || hist[0].EventType != string(domain.HistoryEventFailed) {
		t.Fatalf("history = %+v, want one failure of %s for movie %d", hist, release, movie.ID)
	}
	bl, err := st.ReadQueries().ListBlocklistByMovie(ctx, movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bl) != 1 || bl[0].SourceTitle != release || bl[0].Indexer != "idx" {
		t.Fatalf("blocklist = %+v, want %s from idx", bl, release)
	}
}
