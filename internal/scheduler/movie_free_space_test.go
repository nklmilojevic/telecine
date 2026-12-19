package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

// A movie search does not grab a release the movie's folder has no room
// for, and grabs it once there is room.
func TestAMovieSearchRejectsAReleaseTheDiskHasNoRoomFor(t *testing.T) {
	ctx := context.Background()
	free := int64(1 << 30)
	_, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return free, nil }))
	if grabbed, err := svc.SearchMovies(ctx, []int64{movie.ID}, false); err != nil || grabbed != 0 {
		t.Fatalf("search with 1 GiB free = %d, %v; want nothing grabbed", grabbed, err)
	}
	if added := client.snapshotAdded(); len(added) != 0 {
		t.Fatalf("grabbed %v without room for it", added)
	}
	free = 1 << 40
	if grabbed, err := svc.SearchMovies(ctx, []int64{movie.ID}, false); err != nil || grabbed != 1 {
		t.Fatalf("search with room = %d, %v; want the release grabbed", grabbed, err)
	}
}

// A movie import that would copy more than the disk holds beside the
// configured reserve (100 MiB by default) is blocked and kept, as a TV
// import is; with room for the selected video and the reserve it imports,
// though the client reports a larger download.
func TestAMovieImportWaitsForRoomOnTheDisk(t *testing.T) {
	w := newGoldenWorld(t, goldenMovie)
	const reserve, videoSize = int64(100 << 20), int64(4096)
	free := reserve + videoSize/2
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: w.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return w.client, nil },
		RootFolders: []string{filepath.Join(w.base, "movies")}, AllowedDownloadDirs: []string{w.dl}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: w.time,
	}, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return free, nil }),
		scheduler.WithSameFilesystemProvider(func(string, string) (bool, error) { return false, nil }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	video := filepath.Join(w.dl, title, title+".mkv")
	seedFakeVideoFile(t, video, strings.Repeat("v", int(videoSize)), w.time().Add(-time.Minute))
	item := w.item(title, download.ItemStatusCompleted, w.at(0))
	if item.TotalSize <= reserve+videoSize {
		t.Fatalf("the client's download size %d must exceed the room given", item.TotalSize)
	}
	w.list(item)
	if res, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Blocked != 1 {
		t.Fatalf("poll with room for the reserve but not the video = %+v, %v; want the import blocked", res, err)
	}
	if state, msgs := jobOf(t, w, title); state != "import_blocked" || !strings.Contains(msgs, "insufficient disk space") ||
		!strings.Contains(msgs, `"title":"Import blocked"`) {
		t.Fatalf("job = %s %s, want blocked for disk space", state, msgs)
	}
	if rows := w.rows(`SELECT id FROM movie_files`); len(rows) != 0 {
		t.Fatalf("movie files = %v, want none", rows)
	}
	if _, err := os.Stat(video); err != nil {
		t.Fatalf("download video: %v", err)
	}
	free = reserve + 2*videoSize
	if res, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
		t.Fatalf("poll with room for the video and the reserve = %+v, %v; want it imported", res, err)
	}
}

// A scan of a path the user names copies under the same reserve as a
// monitored download: without room for the copy beside the configured
// reserve it places nothing and leaves the source, and with room it
// imports.
func TestAMovieScanOfAPathWaitsForRoomForItsCopy(t *testing.T) {
	const reserve = int64(200 << 20)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	content := "video of " + title
	free := reserve + int64(len(content))/2
	w, svc := movieSpaceWorld(t, func(string) int64 { return free }, map[string]any{
		"mediamanagement": map[string]any{"minimumFreeSpaceWhenImporting": reserve >> 20},
	})
	w.video(title)
	video := filepath.Join(w.dl, title, title+".mkv")
	if n, err := svc.DownloadedMoviesScan(w.ctx, filepath.Join(w.dl, title), 0, "copy"); n != 0 || !errors.Is(err, scheduler.ErrInsufficientDiskSpace) {
		t.Fatalf("scan with room for the reserve but not the copy = %d, %v; want it refused for disk space", n, err)
	}
	if rows := w.rows(`SELECT id FROM movie_files`); len(rows) != 0 {
		t.Fatalf("movie files = %v, want none", rows)
	}
	if got, err := os.ReadFile(video); err != nil || string(got) != content {
		t.Fatalf("source video = %q, %v; want it untouched", got, err)
	}
	free = reserve + 2*int64(len(content))
	if n, err := svc.DownloadedMoviesScan(w.ctx, filepath.Join(w.dl, title), 0, "copy"); n != 1 || err != nil {
		t.Fatalf("scan with room = %d, %v; want it imported", n, err)
	}
}

// movieSpaceWorld is a golden movie world whose service measures free(path)
// and sees every download on another filesystem, after settings are
// stored with values.
func movieSpaceWorld(t *testing.T, free func(path string) int64, settings map[string]any) (*goldenWorld, *scheduler.Service) {
	t.Helper()
	w := newGoldenWorld(t, goldenMovie)
	for key, v := range settings {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		w.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, ?, 't')
			ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, key, string(raw))
	}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: w.st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return w.client, nil },
		RootFolders: []string{filepath.Join(w.base, "movies")}, AllowedDownloadDirs: []string{w.dl}, Prober: &stubSchedulerProber{},
		ReadinessAge: 5 * time.Second, Clock: w.time,
	}, scheduler.WithFreeSpaceProvider(func(p string) (int64, error) { return free(p), nil }),
		scheduler.WithSameFilesystemProvider(func(string, string) (bool, error) { return false, nil }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	return w, svc
}

// A download whose import is already in the library places nothing: a
// disk without room does not block recognising it.
func TestAnAlreadyImportedMovieDownloadIsRecognisedWithoutRoom(t *testing.T) {
	free := int64(1 << 40)
	w, svc := movieSpaceWorld(t, func(string) int64 { return free }, nil)
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if res, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
		t.Fatalf("first poll = %+v, %v; want it imported", res, err)
	}
	// The import outlives its job, as a manual import does.
	w.exec(`DELETE FROM download_jobs`)
	free = 0
	if _, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil {
		t.Fatal(err)
	}
	if state, msgs := jobOf(t, w, title); state != "imported" {
		t.Fatalf("job = %s %s, want imported as already in the library", state, msgs)
	}
}

// The room that counts is on the filesystem the file is placed on: a
// naming format that puts the file in a folder mounted apart from the
// movie's folder is measured there.
func TestAMovieImportMeasuresTheFolderItsNamingPlacesTheFileIn(t *testing.T) {
	naming := organizer.DefaultNamingConfig()
	naming.RenameMovies = true
	naming.StandardMovieFormat = "Extras/{Movie CleanTitle} ({Release Year})"
	var w *goldenWorld
	w, svc := movieSpaceWorld(t, func(p string) int64 {
		if strings.HasSuffix(p, string(filepath.Separator)+"Extras") {
			return 1 << 40
		}
		return 0
	}, map[string]any{"naming": naming})
	if err := os.MkdirAll(filepath.Join(w.movie.Path, "Extras"), 0o755); err != nil {
		t.Fatal(err)
	}
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	w.video(title)
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if res, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Imported != 1 {
		state, msgs := jobOf(t, w, title)
		t.Fatalf("poll = %+v, %v (job %s %s); want it imported into the roomy folder", res, err, state, msgs)
	}
	if rows := w.rows(`SELECT relative_path FROM movie_files`); len(rows) != 1 || !strings.HasPrefix(fmt.Sprint(rows[0]["relative_path"]), "Extras/") {
		t.Fatalf("movie files = %v, want the file under Extras", rows)
	}
}

// Search and RSS measure the folder the naming format places the file in,
// as the import does: a fixed Extras/ folder mounted apart from the
// movie's folder decides whether a release fits, either way round.
func TestAMovieGrabMeasuresTheFolderItsNamingPlacesTheFileIn(t *testing.T) {
	for _, extrasRoomy := range []bool{true, false} {
		for _, via := range []string{"search", "rss"} {
			t.Run(fmt.Sprintf("%s/extrasRoomy=%v", via, extrasRoomy), func(t *testing.T) {
				ctx := context.Background()
				st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(p string) (int64, error) {
					if strings.HasSuffix(p, string(filepath.Separator)+"Extras") == extrasRoomy {
						return 1 << 40, nil
					}
					return 0, nil
				}))
				naming := organizer.DefaultNamingConfig()
				naming.RenameMovies = true
				naming.StandardMovieFormat = "Extras/{Movie CleanTitle} ({Release Year})"
				raw, err := json.Marshal(naming)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO settings (key, value_json, updated_at) VALUES ('naming', ?, 't')
					ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, string(raw)); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(movie.Path, "Extras"), 0o755); err != nil {
					t.Fatal(err)
				}
				var grabbed int
				if via == "search" {
					grabbed, err = svc.SearchMovies(ctx, []int64{movie.ID}, false)
				} else {
					var res scheduler.RssSyncResult
					res, err = svc.RssSync(ctx)
					grabbed = res.Grabbed
				}
				want := 0
				if extrasRoomy {
					want = 1
				}
				if err != nil || grabbed != want || len(client.snapshotAdded()) != want {
					t.Fatalf("%s = %d, %v (added %v); want %d grabbed", via, grabbed, err, client.snapshotAdded(), want)
				}
			})
		}
	}
}

// A naming folder that depends on the release (its quality, or what the
// file's media info says) is not known at grab time: search and RSS leave
// the room to the import's placement check rather than measuring another
// folder, so a full disk does not refuse the release there.
func TestAMovieGrabDefersToTheImportWhenTheReleaseDecidesTheFolder(t *testing.T) {
	for _, format := range []string{"{Quality Title}/{Movie CleanTitle} ({Release Year})", "{MediaInfo VideoCodec}/{Movie CleanTitle} ({Release Year})",
		"{Custom Formats}/{Movie CleanTitle} ({Release Year})", "{Quality Proper}/{Movie CleanTitle} ({Release Year})"} {
		for _, via := range []string{"search", "rss"} {
			t.Run(fmt.Sprintf("%s/%s", via, format), func(t *testing.T) {
				ctx := context.Background()
				st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return 0, nil }))
				naming := organizer.DefaultNamingConfig()
				naming.RenameMovies = true
				naming.StandardMovieFormat = format
				raw, err := json.Marshal(naming)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO settings (key, value_json, updated_at) VALUES ('naming', ?, 't')
					ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, string(raw)); err != nil {
					t.Fatal(err)
				}
				var grabbed int
				if via == "search" {
					grabbed, err = svc.SearchMovies(ctx, []int64{movie.ID}, false)
				} else {
					var res scheduler.RssSyncResult
					res, err = svc.RssSync(ctx)
					grabbed = res.Grabbed
				}
				if err != nil || grabbed != 1 || len(client.snapshotAdded()) != 1 {
					t.Fatalf("%s = %d, %v (added %v); want the release grabbed for the import to check", via, grabbed, err, client.snapshotAdded())
				}
			})
		}
	}
}

// A movie with no stored folder is measured where the import puts it: in
// the folder naming builds below its root, or below the first movie root
// when it has no root either, and in the file's fixed subfolder there.
func TestAMovieGrabMeasuresTheFolderTheImportBuildsForAMovieWithoutAPath(t *testing.T) {
	for _, noRoot := range []bool{false, true} {
		for _, via := range []string{"search", "rss"} {
			t.Run(fmt.Sprintf("%s/noRoot=%v", via, noRoot), func(t *testing.T) {
				ctx := context.Background()
				st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(p string) (int64, error) {
					if filepath.Base(p) == "Extras" {
						return 1 << 40, nil
					}
					return 0, nil
				}))
				if err := os.MkdirAll(filepath.Join(movie.Path, "Extras"), 0o750); err != nil {
					t.Fatal(err)
				}
				root := movie.RootFolderPath
				if noRoot {
					root = ""
				}
				if _, err := st.WriterDB().ExecContext(ctx, `UPDATE movies SET path = '', root_folder_path = ? WHERE id = ?`, root, movie.ID); err != nil {
					t.Fatal(err)
				}
				naming := organizer.DefaultNamingConfig()
				naming.RenameMovies = true
				naming.MovieFolderFormat = filepath.Base(movie.Path)
				naming.StandardMovieFormat = "Extras/{Movie CleanTitle}"
				raw, err := json.Marshal(naming)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO settings (key, value_json, updated_at) VALUES ('naming', ?, 't')
					ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, string(raw)); err != nil {
					t.Fatal(err)
				}
				var grabbed int
				if via == "search" {
					grabbed, err = svc.SearchMovies(ctx, []int64{movie.ID}, false)
				} else {
					var res scheduler.RssSyncResult
					res, err = svc.RssSync(ctx)
					grabbed, err = res.Grabbed, errors.Join(err, joinedErr(res.GrabErrors))
				}
				if err != nil || grabbed != 1 || len(client.snapshotAdded()) != 1 {
					t.Fatalf("%s = %d, %v (added %v); want the release grabbed, measured in Extras", via, grabbed, err, client.snapshotAdded())
				}
			})
		}
	}
}

func joinedErr(msgs []string) error {
	if len(msgs) == 0 {
		return nil
	}
	return errors.New(strings.Join(msgs, "; "))
}

// A reserve near the largest size the setting allows is compared without
// overflowing: a copy that does not fit beside it is blocked, however much
// is free.
func TestAMovieImportReserveNearTheLimitDoesNotOverflow(t *testing.T) {
	const mib = int64(1 << 20)
	w, svc := movieSpaceWorld(t, func(string) int64 { return math.MaxInt64 },
		map[string]any{"mediamanagement": map[string]any{"minimumFreeSpaceWhenImporting": math.MaxInt64 / mib}})
	title := goldenMovie.title("1080p.WEB-DL.x264", 1)
	seedFakeVideoFile(t, filepath.Join(w.dl, title, title+".mkv"), strings.Repeat("v", int(2*mib)), w.time().Add(-time.Minute))
	w.list(w.item(title, download.ItemStatusCompleted, w.at(0)))
	if res, err := svc.RefreshMonitoredDownloads(w.ctx); err != nil || res.Blocked != 1 {
		t.Fatalf("poll = %+v, %v; want the import blocked", res, err)
	}
	if state, msgs := jobOf(t, w, title); state != "import_blocked" || !strings.Contains(msgs, "insufficient disk space") {
		t.Fatalf("job = %s %s, want blocked for disk space", state, msgs)
	}
}

// A reserve too large to count in bytes is refused by search and RSS as
// the importer refuses it, rather than wrapping to a negative reserve that
// approves any release.
func TestAMovieGrabRefusesAReserveBeyondTheByteRange(t *testing.T) {
	ctx := context.Background()
	st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return math.MaxInt64, nil }))
	if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO settings (key, value_json, updated_at) VALUES ('mediamanagement', ?, 't')
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, fmt.Sprintf(`{"minimumFreeSpaceWhenImporting": %d}`, int64(1)<<43)); err != nil {
		t.Fatal(err)
	}
	if grabbed, err := svc.SearchMovies(ctx, []int64{movie.ID}, false); grabbed != 0 || !errors.Is(err, scheduler.ErrInsufficientDiskSpace) || !strings.Contains(err.Error(), movie.Title) {
		t.Fatalf("search = %d, %v; want no grab and the reserve refused for %s", grabbed, err, movie.Title)
	}
	if res, err := svc.RssSync(ctx); err != nil || res.Grabbed != 0 ||
		!strings.Contains(strings.Join(res.GrabErrors, "; "), "exceeds the supported range") ||
		!strings.Contains(strings.Join(res.GrabErrors, "; "), movie.Title) {
		t.Fatalf("RSS = %+v, %v; want no grab and the reserve refused for %s", res, err, movie.Title)
	}
	if added := client.snapshotAdded(); len(added) != 0 {
		t.Fatalf("grabbed %v under a reserve beyond the byte range", added)
	}
}

// RSS does not grab a release the movie's folder has no room for, and
// grabs it once there is room.
func TestRSSRejectsAMovieReleaseTheDiskHasNoRoomFor(t *testing.T) {
	ctx := context.Background()
	free := int64(1 << 30)
	_, svc, client, _, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return free, nil }))
	if res, err := svc.RssSync(ctx); err != nil || res.Grabbed != 0 || res.ReleasesEvaluated == 0 {
		t.Fatalf("RSS with 1 GiB free = %+v, %v; want the release evaluated and not grabbed", res, err)
	}
	if added := client.snapshotAdded(); len(added) != 0 {
		t.Fatalf("grabbed %v without room for it", added)
	}
	free = 1 << 40
	if res, err := svc.RssSync(ctx); err != nil || res.Grabbed != 1 {
		t.Fatalf("RSS with room = %+v, %v; want the release grabbed", res, err)
	}
}

// An RSS sync that could not measure a movie folder's free space says so
// in its command result, beside its counts.
func TestRSSCommandReportsAMovieFolderItCouldNotMeasure(t *testing.T) {
	st, svc, _, _, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(string) (int64, error) {
		return 0, errors.New("statfs: input/output error")
	}))
	final := runCommand(t, st, svc, scheduler.EnqueueCommandRequest{Name: scheduler.CommandRssSync})
	if final.Status != domain.CommandStatusCompleted || !strings.Contains(final.Message, "grabbed 0") ||
		!strings.Contains(final.Message, "input/output error") {
		t.Fatalf("RSS command = %s %q %q; want the counts and the failed measurement", final.Status, final.Message, final.Exception)
	}
}

// One movie folder whose free space cannot be measured does not stop a
// search of several movies: the others are still searched and grabbed,
// and the failure is returned beside the count.
func TestAMovieSearchContinuesPastAFolderItCannotMeasure(t *testing.T) {
	ctx := context.Background()
	st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(p string) (int64, error) {
		if strings.Contains(p, "Zodiac") {
			return 0, errors.New("statfs: input/output error")
		}
		return 1 << 40, nil
	}))
	zodiacDir := filepath.Join(filepath.Dir(movie.Path), "Zodiac (2007)")
	if err := os.MkdirAll(zodiacDir, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := st.WriterDB().ExecContext(ctx, `INSERT INTO movies (tmdb_id, imdb_id, title, original_title, sort_title, clean_title, year, status,
		minimum_availability, monitored, path, root_folder_path, quality_profile_id, original_language_id,
		genres_json, ratings_json, images_json, added_at)
		SELECT 1949, 'tt0443706', 'Zodiac', 'Zodiac', 'zodiac', 'zodiac', 2007, status, minimum_availability, 1, ?,
		root_folder_path, quality_profile_id, original_language_id, '[]', '{}', '[]', added_at FROM movies WHERE id = ?`, zodiacDir, movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	zodiac, _ := res.LastInsertId()
	grabbed, err := svc.SearchMovies(ctx, []int64{zodiac, movie.ID}, false)
	if grabbed != 1 || err == nil || !strings.Contains(err.Error(), "Zodiac") {
		t.Fatalf("search = %d, %v; want Dune grabbed and Zodiac's folder reported", grabbed, err)
	}
	if added := client.snapshotAdded(); len(added) != 1 {
		t.Fatalf("added = %v, want Dune's release", added)
	}
}

// A MoviesSearch command whose batch could not measure one movie's folder
// and grabbed another's release reports both: the grab sent to the client
// and the failed measurement.
func TestAMoviesSearchCommandReportsItsGrabsBesideAFolderItCannotMeasure(t *testing.T) {
	ctx := context.Background()
	st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(p string) (int64, error) {
		if strings.Contains(p, "Zodiac") {
			return 0, errors.New("statfs: input/output error")
		}
		return 1 << 40, nil
	}))
	zodiacDir := filepath.Join(filepath.Dir(movie.Path), "Zodiac (2007)")
	if err := os.MkdirAll(zodiacDir, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := st.WriterDB().ExecContext(ctx, `INSERT INTO movies (tmdb_id, imdb_id, title, original_title, sort_title, clean_title, year, status,
		minimum_availability, monitored, path, root_folder_path, quality_profile_id, original_language_id,
		genres_json, ratings_json, images_json, added_at)
		SELECT 1949, 'tt0443706', 'Zodiac', 'Zodiac', 'zodiac', 'zodiac', 2007, status, minimum_availability, 1, ?,
		root_folder_path, quality_profile_id, original_language_id, '[]', '{}', '[]', added_at FROM movies WHERE id = ?`, zodiacDir, movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	zodiac, _ := res.LastInsertId()
	const deleted = int64(999999)
	final := runCommand(t, st, svc, scheduler.EnqueueCommandRequest{Name: scheduler.CommandMoviesSearch,
		Body: scheduler.MoviesSearchBody{MovieIDs: []int64{zodiac, movie.ID, deleted}}})
	// Zodiac's folder failed before Dune was grabbed: the report names
	// no order between them. The batch stopped at the deleted movie, so it
	// claims no count of movies searched, and keeps Zodiac's failure.
	if final.Status != domain.CommandStatusFailed || !strings.Contains(final.Exception, "grabbed 1 release(s) while processing the search for 3 movie(s)") ||
		strings.Contains(final.Exception, "before an error") || !strings.Contains(final.Exception, "input/output error") ||
		!strings.Contains(final.Exception, fmt.Sprintf("movie %d not found", deleted)) {
		t.Fatalf("MoviesSearch = %s %q %q; want the grab counted beside the failed measurement and the deleted movie", final.Status, final.Message, final.Exception)
	}
	if added := client.snapshotAdded(); len(added) != 1 {
		t.Fatalf("added = %v, want Dune's release", added)
	}
}

// A movie folder that cannot be looked up (here, a path through a file) is
// not measured on an ancestor: nothing is grabbed for it.
func TestAMovieSearchDoesNotMeasureAnAncestorOfAFolderItCannotLookUp(t *testing.T) {
	ctx := context.Background()
	st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return 1 << 40, nil }))
	file := filepath.Join(filepath.Dir(movie.Path), "not-a-folder")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE movies SET path = ? WHERE id = ?`, filepath.Join(file, "Dune (2021)"), movie.ID); err != nil {
		t.Fatal(err)
	}
	if grabbed, err := svc.SearchMovies(ctx, []int64{movie.ID}, false); grabbed != 0 || err == nil {
		t.Fatalf("search = %d, %v; want nothing grabbed and the lookup failure", grabbed, err)
	}
	if added := client.snapshotAdded(); len(added) != 0 {
		t.Fatalf("grabbed %v for a folder it could not measure", added)
	}
}

// A poll that retries two failed movie downloads counts the release its
// retry grabbed for one, even though the other's folder could not be
// measured; the failed measurement is reported beside the count.
func TestAPollCountsItsMovieRetryGrabsBesideAFolderItCannotMeasure(t *testing.T) {
	ctx := context.Background()
	st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(p string) (int64, error) {
		if strings.Contains(p, "Zodiac") {
			return 0, errors.New("statfs: input/output error")
		}
		return 1 << 40, nil
	}))
	zodiacDir := filepath.Join(filepath.Dir(movie.Path), "Zodiac (2007)")
	if err := os.MkdirAll(zodiacDir, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := st.WriterDB().ExecContext(ctx, `INSERT INTO movies (tmdb_id, imdb_id, title, original_title, sort_title, clean_title, year, status,
		minimum_availability, monitored, path, root_folder_path, quality_profile_id, original_language_id,
		genres_json, ratings_json, images_json, added_at)
		SELECT 1949, 'tt0443706', 'Zodiac', 'Zodiac', 'zodiac', 'zodiac', 2007, status, minimum_availability, 1, ?,
		root_folder_path, quality_profile_id, original_language_id, '[]', '{}', '[]', added_at FROM movies WHERE id = ?`, zodiacDir, movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	zodiac, _ := res.LastInsertId()
	added := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	var failed []download.DownloadItem
	for _, g := range []struct {
		movie domain.Movie
		title string
	}{
		{domain.Movie{ID: movie.ID, Title: "Dune", Year: 2021}, "Dune.2021.720p.WEB-DL.x264-OLD"},
		{domain.Movie{ID: zodiac, Title: "Zodiac", Year: 2007}, "Zodiac.2007.720p.WEB-DL.x264-OLD"},
	} {
		if _, err := svc.GrabRelease(ctx, g.movie, goldenRelease(g.title)); err != nil {
			t.Fatalf("grab %s: %v", g.title, err)
		}
		failed = append(failed, download.DownloadItem{DownloadID: goldenHash(g.title), Title: g.title, Protocol: domain.ProtocolTorrent,
			Status: download.ItemStatusFailed, Message: "tracker error", AddedAt: &added})
	}
	client.setItems(failed...)
	poll, err := svc.RefreshMonitoredDownloads(ctx)
	if poll.Failed != 2 || poll.Retried != 1 || err == nil || !strings.Contains(err.Error(), "input/output error") {
		t.Fatalf("poll = %+v, %v; want both failed, Dune's retry counted and Zodiac's folder reported", poll, err)
	}
	if adds := client.snapshotAdded(); len(adds) != 3 {
		t.Fatalf("added = %v, want the two grabs and Dune's retry", addedTitles(adds))
	}
}

// A folder whose release-dependent part renders empty for most releases
// (an HDR token, a custom format named in a filter) still depends on the
// release: an HDR file lands in its HDR subfolder, which may be on another
// volume. Search and RSS leave the room to the import, as for any folder
// the release decides.
func TestAMovieGrabDefersToTheImportWhenAnOptionalReleaseTokenDecidesTheFolder(t *testing.T) {
	for _, format := range []string{"{MediaInfo VideoDynamicRange}/{Movie Title}", "{MediaInfo VideoDynamicRangeType}/{Movie Title}",
		"{Custom Format:HDR}/{Movie CleanTitle} ({Release Year})", "{Movie Title}/_{Quality Real}", "Extras/{Quality Proper}."} {
		for _, via := range []string{"search", "rss"} {
			t.Run(fmt.Sprintf("%s/%s", via, format), func(t *testing.T) {
				ctx := context.Background()
				st, svc, client, movie, _ := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(func(string) (int64, error) { return 0, nil }))
				naming := organizer.DefaultNamingConfig()
				naming.RenameMovies = true
				naming.StandardMovieFormat = format
				raw, err := json.Marshal(naming)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO settings (key, value_json, updated_at) VALUES ('naming', ?, 't')
					ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, string(raw)); err != nil {
					t.Fatal(err)
				}
				var grabbed int
				if via == "search" {
					grabbed, err = svc.SearchMovies(ctx, []int64{movie.ID}, false)
				} else {
					var res scheduler.RssSyncResult
					res, err = svc.RssSync(ctx)
					grabbed = res.Grabbed
				}
				if err != nil || grabbed != 1 || len(client.snapshotAdded()) != 1 {
					t.Fatalf("%s = %d, %v (added %v); want the release grabbed for the import to check", via, grabbed, err, client.snapshotAdded())
				}
			})
		}
	}
}
