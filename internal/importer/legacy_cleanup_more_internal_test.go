package importer

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// A moved subtitle the old code removed, whose name a later download reused,
// leaves nothing to clean up: the list is converted and the new file stays.
func TestStartupRetiresALegacySourceRemovalWhoseNameALaterDownloadReused(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	e.catalogEpisode(video)
	subtitle := e.write(season+"Severance - S01E01.en.srt", "english")
	source := e.write("downloads/S/episode.en.srt", "english")
	a := e.action(pendingCleanupKindSource, source, subtitle)
	a.IsSidecar = true
	// The old code unlinked the moved subtitle and removed its hold; a new
	// download wrote another subtitle at the same name.
	if err := os.WriteFile(source, []byte("a newer english"), 0o644); err != nil {
		t.Fatal(err)
	}
	key := seriesPendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(""), key, nil, subtitle, source)
	if got, err := os.ReadFile(source); err != nil || string(got) != "a newer english" {
		t.Fatalf("the reused name holds %q, %v", got, err)
	}
}

// A stage publication startup rolls back while converting legacy cleanup is
// counted in the startup report, though recovery never sees it.
func TestStartupCountsTheStagePublicationItRolledBackDuringConversion(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	current := filepath.Join(e.dir, season+"Severance - S01E01.de.srt")
	aside := e.write(season+"Severance - S01E01.de.srt"+BackupFileSuffix, "alt")
	staged := e.write(season+"Severance - S01E01.de.srt.telecine.sidecar-stage", "neu")
	a := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, aside, current, *e.identity(aside))
	a.KeepIdentity = e.identity(staged)
	a.IsSidecar, a.SidecarStagePath, a.BoundVideo = true, staged, bound
	key := seriesPendingCleanupKey(1)
	e.save(key, a)

	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Series(1))
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.tv)).Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Rename(staged, current)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()

	r := e.startup("")
	e.finished(r, key, []string{aside, staged}, video, current)
	if r.RolledBack != 1 {
		t.Fatalf("startup report = %+v; want the interrupted publication counted as rolled back", r)
	}
}

// A bin an earlier startup created but could not sync the parent of is
// synced when startup finds it.
func TestCreateDirSyncedSyncsTheParentOfABinItFindsCreated(t *testing.T) {
	parent := t.TempDir()
	bin := filepath.Join(parent, "recycle")
	saved := syncDir
	t.Cleanup(func() { syncDir = saved })
	failing := errors.New("sync failed")
	syncDir = func(string) error { return failing }
	if err := createDirSynced(bin); !errors.Is(err, failing) {
		t.Fatalf("first run = %v, want the sync failure", err)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("the bin was not created: %v", err)
	}
	var synced []string
	syncDir = func(dir string) error {
		synced = append(synced, dir)
		return saved(dir)
	}
	if err := createDirSynced(bin); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(synced, parent) {
		t.Fatalf("synced %q; want the bin's parent %q synced on the retry", synced, parent)
	}
}

// An unrelated hold the service may search but not read beside a replaced
// file that is already gone does not keep the list.
func TestStartupIsNotStoppedByAnUnrelatedUnreadableHold(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	a := e.action(pendingCleanupKindReplaced, old, keeper)
	stray := filepath.Join(filepath.Dir(old), fsjournal.HoldDirPrefix+"0123456789abcdef")
	if err := os.Mkdir(stray, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stray, "other.mkv"), []byte("someone's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stray, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stray, 0o700) })
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(""), key, nil, keeper, stray)
}

// A dangling symlink where a recycle target's directory would be keeps the
// list: replay could not recycle through it.
func TestStartupKeepsALegacyRetirementWhoseBinDirectoryIsADanglingSymlink(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	if err := os.Symlink(filepath.Join(e.dir, "nowhere"), filepath.Join(e.bin, "Arrival (2016)")); err != nil {
		t.Fatal(err)
	}
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	r := e.startup(e.bin)
	if len(r.Problems) != 1 || r.Problems[0].Path != key {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if e.keyGone(key) || !exists(t, old) {
		t.Fatal("startup converted a retirement it could not recycle")
	}
	if ops, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(ops) != 0 {
		t.Fatalf("open ops = %v, %v; want none", ops, err)
	}
}

// A bin startup cannot write to, as on a read-only mount, keeps a legacy
// retirement that would recycle into it.
func TestStartupKeepsALegacyRetirementIntoABinItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any directory")
	}
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	if err := os.Chmod(e.bin, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.bin, 0o750) })
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	r := e.startup(e.bin)
	if len(r.Problems) != 1 || r.Problems[0].Path != key {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if e.keyGone(key) || !exists(t, old) {
		t.Fatal("startup converted a retirement into a bin it cannot write")
	}
}

// A bin entry an open group will recycle into is taken for a legacy
// retirement whose target differs from it only in case: on a
// case-insensitive bin they are one entry.
func TestStartupReservesABinEntryThatDiffersOnlyInCase(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	other := filepath.Join(e.dir, "other")
	otherKeeper := e.write("other/Arrival (2016)/Arrival (2016).mkv", "other new")
	otherOld := e.write("other/Arrival (2016)/arrival (2016) sd.mkv", "other old")
	j := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(other, e.bin))
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Movie(2))
	if err != nil {
		t.Fatal(err)
	}
	g, err := j.Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Retire(otherOld, otherKeeper, fsjournal.RecycleTo(e.bin))
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(e.bin), key, []string{old}, keeper, otherKeeper)
	recycledAs(t, filepath.Join(e.bin, "Arrival (2016)", "Arrival (2016) SD.*.mkv"), "old release")
}
