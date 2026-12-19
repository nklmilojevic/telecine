package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// requireDir fails unless dir holds exactly want.
func requireDir(t *testing.T, dir string, want ...string) {
	t.Helper()
	if got := dirNames(t, dir); !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", dir, got, want)
	}
}

// A subtitle shared by a video and a same-stem link to another video stays
// with the link when the video is renamed, as the scanner pairs it.
func TestRenameFilesLeavesSubtitlesASameStemLinkedVideoShares(t *testing.T) {
	f := newMovieRenameFixture(t, "cut.mkv")
	elsewhere := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "director's cut.mp4")
	writeFile(t, elsewhere, "another cut")
	if err := os.Symlink(elsewhere, filepath.Join(f.dir, "cut.mp4")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(f.dir, "cut.en.srt"), "english")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	requireDir(t, f.dir, "Arrival (2016).mkv", "cut.en.srt", "cut.mp4")
}

// A same-stem link to the video itself is not another video: renaming the
// video would leave the link dangling and its subtitles with neither, so
// the rename is refused and nothing moves.
func TestRenameFilesRefusesToBreakASameStemLinkToTheVideo(t *testing.T) {
	f := newMovieRenameFixture(t, "cut.mkv")
	if err := os.Symlink("cut.mkv", filepath.Join(f.dir, "cut.mp4")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(f.dir, "cut.en.srt"), "english")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil || n != 0 || !strings.Contains(err.Error(), "which renaming the video would break") {
		t.Fatalf("RenameFiles = %d, %v; want it refused for the link to the video", n, err)
	}
	requireDir(t, f.dir, "cut.en.srt", "cut.mkv", "cut.mp4")
}

// A link to the video is found whatever other same-stem video sorts
// before it: an unrelated cut.avi does not hide cut.mp4's link to cut.mkv.
func TestRenameFilesRefusesToBreakASameStemLinkBehindAnotherVideo(t *testing.T) {
	f := newMovieRenameFixture(t, "cut.mkv")
	writeFile(t, filepath.Join(f.dir, "cut.avi"), "another cut")
	if err := os.Symlink("cut.mkv", filepath.Join(f.dir, "cut.mp4")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(f.dir, "cut.en.srt"), "english")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil || n != 0 || !strings.Contains(err.Error(), "which renaming the video would break") {
		t.Fatalf("RenameFiles = %d, %v; want it refused for the link to the video", n, err)
	}
	requireDir(t, f.dir, "cut.avi", "cut.en.srt", "cut.mkv", "cut.mp4")
}

// A same-stem link to another hard link of the video does not go through
// the video's entry: renaming the video leaves it resolving, and it keeps
// the subtitles it shares, as a link to any other video does.
func TestRenameFilesLeavesASameStemLinkToAnotherHardLinkOfTheVideo(t *testing.T) {
	f := newMovieRenameFixture(t, "cut.mkv")
	other := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "cut-hardlink.mkv")
	if err := os.Link(filepath.Join(f.dir, "cut.mkv"), other); err != nil {
		t.Skipf("hard link: %v", err)
	}
	if err := os.Symlink(other, filepath.Join(f.dir, "cut.mp4")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(f.dir, "cut.en.srt"), "english")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v; want the video renamed", n, err)
	}
	requireDir(t, f.dir, "Arrival (2016).mkv", "cut.en.srt", "cut.mp4")
	if got := readFile(t, filepath.Join(f.dir, "cut.mp4")); got != "movie-bytes" {
		t.Fatalf("the link reads %q, want the video's bytes", got)
	}
}

// A rename that only changes the case of the video's name, in its folder,
// leaves a linked subtitle where it is: the scanner still pairs it with
// the video, as it compares stems lowercased.
func TestRenameFilesLetsACaseOnlyRenameKeepALinkedSubtitle(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival (2016).mkv")
	target := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "shared.en.srt")
	writeFile(t, target, "english")
	if err := os.Symlink(target, filepath.Join(f.dir, "arrival (2016).en.srt")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v; want the case-only rename made", n, err)
	}
	requireDir(t, f.dir, "Arrival (2016).mkv", "arrival (2016).en.srt")
	if got := readFile(t, filepath.Join(f.dir, "arrival (2016).en.srt")); got != "english" {
		t.Fatalf("linked subtitle = %q", got)
	}
}

// On a filesystem that ignores case, a rename that only changes the case
// of the video's name leaves a same-stem link to the video resolving: it
// is made, and the video's subtitles go with it.
func TestRenameFilesLetsACaseOnlyRenameKeepASameStemLinkToTheVideo(t *testing.T) {
	f := newMovieRenameFixture(t, "arrival (2016).mkv")
	if _, err := os.Lstat(filepath.Join(f.dir, "ARRIVAL (2016).mkv")); err != nil {
		t.Skip("needs a filesystem that ignores case")
	}
	if err := os.Symlink("arrival (2016).mkv", filepath.Join(f.dir, "arrival (2016).mp4")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(f.dir, "arrival (2016).en.srt"), "english")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v; want the case-only rename made", n, err)
	}
	requireDir(t, f.dir, "Arrival (2016).en.srt", "Arrival (2016).mkv", "arrival (2016).mp4")
	if got := readFile(t, filepath.Join(f.dir, "arrival (2016).mp4")); got != "movie-bytes" {
		t.Fatalf("the link reads %q, want the video's bytes", got)
	}
}

// On a filesystem that ignores case, a catalogued path spelled differently
// from the file on disk is the same video, not a second one sharing its
// subtitles: they move with it.
func TestRenameFilesCarriesSubtitlesOfAVideoCataloguedInAnotherCase(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "Cut.mkv")
	if _, err := os.Lstat(filepath.Join(f.dir, "cut.mkv")); err != nil {
		t.Skip("needs a filesystem that ignores case")
	}
	writeFile(t, filepath.Join(f.dir, "Cut.en.srt"), "english")
	if _, err := f.st.WriterDB().ExecContext(ctx, `UPDATE movie_files SET path = ?, relative_path = 'cut.mkv' WHERE id = ?`, filepath.Join(f.dir, "cut.mkv"), f.fileID); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.RenameFiles(ctx, f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	requireDir(t, f.dir, "Arrival (2016).en.srt", "Arrival (2016).mkv")
}

// A subtitle the video owns that is a link cannot be renamed with it: the
// rename is refused and nothing moves.
func TestRenameFilesRefusesToLeaveALinkedSubtitleBehind(t *testing.T) {
	f := newMovieRenameFixture(t, "old.mkv")
	target := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "shared.en.srt")
	writeFile(t, target, "english")
	if err := os.Symlink(target, filepath.Join(f.dir, "old.en.srt")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles left a linked subtitle under the old name without an error")
	}
	requireDir(t, f.dir, "old.en.srt", "old.mkv")
	if got := readFile(t, target); got != "english" {
		t.Fatalf("link target = %q", got)
	}
}

// A VobSub index that belongs exactly to a subtitle of another video stays
// with it, though it matches a moving subtitle when case is folded.
func TestRenameFilesLeavesAVobSubIndexWithItsExactSubtitle(t *testing.T) {
	f := newMovieRenameFixture(t, "old.mkv")
	writeFile(t, filepath.Join(f.dir, "old.s.sub"), "moving track")
	writeFile(t, filepath.Join(f.dir, "old.ſ.sub"), "the other video's track")
	if names := dirNames(t, f.dir); len(names) != 3 {
		t.Skip("needs a filesystem that tells ſ from s")
	}
	writeFile(t, filepath.Join(f.dir, "old.ſ.mkv"), "another video")
	writeFile(t, filepath.Join(f.dir, "old.ſ.idx"), "the other video's index")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	if got := readFile(t, filepath.Join(f.dir, "old.ſ.idx")); got != "the other video's index" {
		t.Fatalf("the other video's index = %q", got)
	}
	if got := readFile(t, filepath.Join(f.dir, "Arrival (2016).s.sub")); got != "moving track" {
		t.Fatalf("moved track = %q", got)
	}
}

// A VobSub whose index is a link is not renamed without it: the rename is
// refused and nothing moves.
func TestRenameFilesRefusesToSplitAVobSubFromItsLinkedIndex(t *testing.T) {
	f := newMovieRenameFixture(t, "old.mkv")
	writeFile(t, filepath.Join(f.dir, "old.en.sub"), "track")
	target := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "index.idx")
	writeFile(t, target, "index")
	if err := os.Symlink(target, filepath.Join(f.dir, "old.en.idx")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles moved a VobSub without its linked index")
	}
	requireDir(t, f.dir, "old.en.idx", "old.en.sub", "old.mkv")
}

// A new name whose stem extends another video's does not take that video's
// subtitle, even when the renamed video brings none.
func TestRenameFilesRefusesANameThatTakesAnotherVideosSubtitle(t *testing.T) {
	f := newMovieRenameFixtureWithFormat(t, "old.mkv", "{Movie Title}.{Release Year}")
	writeFile(t, filepath.Join(f.dir, "Arrival.mkv"), "another video")
	writeFile(t, filepath.Join(f.dir, "Arrival.2016.en.srt"), "its subtitle")

	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles gave another video's subtitle to the renamed one")
	}
	requireDir(t, f.dir, "Arrival.2016.en.srt", "Arrival.mkv", "old.mkv")
}

// A link to the video under another name owns the subtitles of its own
// stem: a rename that would leave it dangling and give its subtitle to
// the renamed video is refused.
func TestRenameFilesRefusesToTakeTheSubtitleOfALinkToTheVideo(t *testing.T) {
	f := newMovieRenameFixtureWithFormat(t, "old.mkv", "{Movie Title}.{Release Year}")
	if err := os.Symlink("old.mkv", filepath.Join(f.dir, "Arrival.mkv")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(f.dir, "Arrival.2016.en.srt"), "its subtitle")

	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles gave the link's subtitle to the renamed video")
	}
	requireDir(t, f.dir, "Arrival.2016.en.srt", "Arrival.mkv", "old.mkv")
}

// A moved subtitle is not given a name a same-stem video already beside the
// new name would share.
func TestRenameFilesRefusesASubtitleNameASameStemVideoWouldShare(t *testing.T) {
	f := newMovieRenameFixture(t, "old.mkv")
	writeFile(t, filepath.Join(f.dir, "old.en.srt"), "english")
	writeFile(t, filepath.Join(f.dir, "Arrival (2016).mp4"), "another cut")

	if _, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err == nil {
		t.Fatal("RenameFiles gave the subtitle a name another cut shares")
	}
	requireDir(t, f.dir, "Arrival (2016).mp4", "old.en.srt", "old.mkv")
}

// A destination folder whose subtitles cannot be listed stops the rename
// before anything moves.
func TestRenameSeriesStopsWhenTheNewFolderCannotBeListed(t *testing.T) {
	ctx := context.Background()
	f := newSeriesRenameFixture(t)
	setSeasonFolderFormat(t, f, "Season {season:00}")
	newDir := filepath.Join(filepath.Dir(f.dir), "Season 01")
	if err := os.Mkdir(newDir, 0o333); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(newDir, 0o755) })
	if _, err := os.ReadDir(newDir); err == nil {
		t.Skip("the test user can list a folder it may not read")
	}
	if _, err := f.svc.RenameSeries(ctx, []int64{f.seriesID}, nil); err == nil || !strings.Contains(err.Error(), "check whose subtitles are there") {
		t.Fatalf("RenameSeries = %v; want it stopped by the failed listing of the new folder", err)
	}
	requireDir(t, f.dir, "severance - s01e01.en.srt", "severance - s01e01.mkv")
}

// When a subtitle rename fails after the video moved and moving the video
// back fails too, the error says the rollback is pending.
func TestRenameFilesReportsARollbackThatCouldNotFinish(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "old.mkv")
	writeFile(t, filepath.Join(f.dir, "old.en.srt"), "english")
	cfg := importer.DefaultConfig()
	cfg.FS = hookfs.New(func(op, from, to string) error {
		if op == "rename" && (filepath.Base(from) == "old.en.srt" || filepath.Base(to) == "old.mkv") {
			return &os.LinkError{Op: op, Old: from, New: to, Err: os.ErrPermission}
		}
		return nil
	})
	root := filepath.Dir(f.dir)
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: f.st, RootFolders: []string{root}, Prober: &stubSchedulerProber{},
		Importer: importer.New(f.st, &stubSchedulerProber{}, organizer.NewBuilder(organizer.DefaultNamingConfig()), cfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RenameFiles(ctx, f.movieID, nil)
	if !errors.Is(err, fsjournal.ErrPending) {
		t.Fatalf("RenameFiles = %v; want the pending rollback reported", err)
	}
	if got := f.cataloguedPath(t); got != filepath.Join(f.dir, "old.mkv") {
		t.Fatalf("catalogued path = %q", got)
	}
}

// A committed import that kept a download file it was to delete, because
// the file was replaced, does not stop a later rename: the catalog already
// names every library file. The replacement stays.
func TestRenameFilesProceedsPastAKeptDownloadFile(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "old.mkv")
	dl := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "downloads")
	src := filepath.Join(dl, "Arrival.2016.mkv")
	seedFakeVideoFile(t, src, "download", time.Now().Add(-time.Hour))
	lock, err := fsjournal.LockMedia(ctx, f.st, fsjournal.Movie(f.movieID))
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(f.st, fsjournal.OS{}, fsjournal.WithRoots(filepath.Dir(f.dir), dl)).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(f.dir, "old.extra.mkv")
	g.Place(src, extra, fsjournal.PlaceCopy)
	g.RemoveSource(src, extra)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	writeFile(t, src, "a replacement download")

	if n, err := f.svc.RenameFiles(ctx, f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v; want the rename to proceed", n, err)
	}
	if got := readFile(t, src); got != "a replacement download" {
		t.Fatalf("replacement download = %q", got)
	}
	if got := f.cataloguedPath(t); got != filepath.Join(f.dir, "Arrival (2016).mkv") {
		t.Fatalf("catalogued path = %q", got)
	}
}

func setSeasonFolderFormat(t *testing.T, f seriesRenameFixture, format string) {
	t.Helper()
	naming := domain.TVNamingConfig{
		RenameEpisodes:        true,
		StandardEpisodeFormat: "{Series Title} - S{season:00}E{episode:00}",
		SeasonFolderFormat:    format,
		SeriesFolderFormat:    "{Series Title}",
	}
	raw, err := json.Marshal(naming)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WriteQueries().UpsertSetting(context.Background(), sqlc.UpsertSettingParams{Key: "tv_naming", ValueJson: string(raw)}); err != nil {
		t.Fatal(err)
	}
}

// Stems pair as the scanner pairs them, lowercased: a linked video whose
// stem differs only by a letter that case folding (but not lowercasing)
// equates does not share the renamed video's subtitle, which moves with it.
func TestRenameFilesComparesSiblingStemsAsTheScannerDoes(t *testing.T) {
	f := newMovieRenameFixture(t, "cut.s.mkv")
	elsewhere := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "other.mp4")
	writeFile(t, elsewhere, "another video")
	if err := os.Symlink(elsewhere, filepath.Join(f.dir, "cut.ſ.mp4")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(f.dir, "cut.s.en.srt"), "english")

	if n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil); err != nil || n != 1 {
		t.Fatalf("RenameFiles = %d, %v", n, err)
	}
	requireDir(t, f.dir, "Arrival (2016).en.srt", "Arrival (2016).mkv", "cut.ſ.mp4")
}

// A rename into another folder that already holds a hard link of the video
// under its old name leaves that link a video of its own: the new name may
// not take a subtitle there from it.
func TestRenameFilesIntoAnotherFolderDoesNotTakeAHardLinksSubtitle(t *testing.T) {
	f := newMovieRenameFixtureWithFormat(t, "old.mkv", "Cuts/old.extended")
	cuts := filepath.Join(f.dir, "Cuts")
	if err := os.MkdirAll(cuts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(f.dir, "old.mkv"), filepath.Join(cuts, "old.mkv")); err != nil {
		t.Skipf("hard link: %v", err)
	}
	writeFile(t, filepath.Join(cuts, "old.extended.en.srt"), "the link's subtitle")

	n, err := f.svc.RenameFiles(context.Background(), f.movieID, nil)
	if err == nil || n != 0 || !errors.Is(err, fsjournal.ErrDestinationExists) {
		t.Fatalf("RenameFiles = %d, %v; want it refused for the link's subtitle", n, err)
	}
	requireDir(t, cuts, "old.extended.en.srt", "old.mkv")
	if _, err := os.Stat(filepath.Join(f.dir, "old.mkv")); err != nil {
		t.Fatalf("the video moved: %v", err)
	}
}

// A replacement that never committed stashed the catalogued video in its
// hold, and its rollback left that stash open (the restore failed for a
// retry). Another file has since taken the video's path, so the restore is
// refused and the video stays in the hold. The rename fails, saying where
// the video was kept, and does not rename the file that took the path.
func TestRenameFilesReportsAVideoARollbackKeptInItsHold(t *testing.T) {
	ctx := context.Background()
	f := newMovieRenameFixture(t, "old.mkv")
	video := filepath.Join(f.dir, "old.mkv")
	dl := filepath.Join(filepath.Dir(filepath.Dir(f.dir)), "downloads")
	src := filepath.Join(dl, "Arrival.2016.mkv")
	seedFakeVideoFile(t, src, "replacement", time.Now().Add(-time.Hour))
	var failRestore atomic.Bool
	fsys := hookfs.New(func(op, from, to string) error {
		if (op == "rename" || op == "link") && to == video && failRestore.Load() {
			return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EIO}
		}
		return nil
	})
	lock, err := fsjournal.LockMedia(ctx, f.st, fsjournal.Movie(f.movieID))
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(f.st, fsys, fsjournal.WithRoots(filepath.Dir(f.dir), dl)).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(src, video, fsjournal.PlaceCopy)
	g.Retire(video, video)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	failRestore.Store(true)
	if _, err := g.Close(ctx); err == nil {
		t.Fatal("close = nil, want the failed restore left for a retry")
	}
	lock.Unlock()
	writeFile(t, video, "another file")

	if _, err := f.svc.RenameFiles(ctx, f.movieID, nil); err == nil || !strings.Contains(err.Error(), "kept at") {
		t.Fatalf("RenameFiles = %v, want the video kept in its hold reported", err)
	}
	if got := readFile(t, video); got != "another file" {
		t.Fatalf("%s = %q, want the file that took the path left there", video, got)
	}
	if got := f.cataloguedPath(t); got != video {
		t.Fatalf("catalogued path = %q, want it unchanged", got)
	}
}
