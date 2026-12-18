package importer

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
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
	// download wrote another subtitle at the same name. The original's
	// inode stays allocated under another name, so the new file cannot
	// reuse it.
	if err := os.Rename(source, source+".elsewhere"); err != nil {
		t.Fatal(err)
	}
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

// A moved source the old code never parked, edited in place since, is
// still the original file: its changed bytes are not in the library, so
// the cleanup stays pending and reported rather than dropped.
func TestStartupKeepsALegacySourceRemovalWhoseSourceWasEditedInPlace(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	e.catalogEpisode(video)
	subtitle := e.write(season+"Severance - S01E01.en.srt", "english")
	source := e.write("downloads/S/episode.en.srt", "english")
	a := e.action(pendingCleanupKindSource, source, subtitle)
	a.IsSidecar = true
	f, err := os.OpenFile(source, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(", edited"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	key := seriesPendingCleanupKey(1)
	e.save(key, a)
	e.keptUnchanged(e.startup(""), key, subtitle, source)
	if got, err := os.ReadFile(source); err != nil || string(got) != "english, edited" {
		t.Fatalf("the edited source holds %q, %v", got, err)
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

// legacyStagedReplacement records a scheduler subtitle replacement that
// moved the old subtitle aside and staged the new one, in move mode: the
// replacement and its paired source removal. It returns the subtitle's
// path, the backup, the stage, the download source and the list's key.
func (e *legacyEnv) legacyStagedReplacement() (dest, backup, stage, source, key string) {
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	dest = filepath.Join(e.dir, season+"Severance - S01E01.de.srt")
	backup = e.write(season+"Severance - S01E01.de.srt"+BackupFileSuffix, "alt")
	stage = e.write(season+"Severance - S01E01.de.srt.telecine.sidecar-stage", "neu")
	source = e.write("downloads/S/episode.de.srt", "neu")
	replaced := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, backup, dest, *e.identity(backup))
	replaced.KeepIdentity = e.identity(stage)
	replaced.IsSidecar, replaced.SidecarStagePath, replaced.BoundVideo = true, stage, bound
	moved := newPendingCleanupAction(pendingCleanupKindSource, "dl", 1, nil, source, dest, *e.identity(source))
	moved.KeepIdentity = e.identity(stage)
	moved.IsSidecar, moved.SidecarStagePath, moved.BoundVideo = true, stage, bound
	key = seriesPendingCleanupKey(1)
	e.save(key, replaced, moved)
	return dest, backup, stage, source, key
}

// The paired source removal of a move-mode replacement names the incoming
// subtitle, so it never stands in for the old subtitle's backup: with the
// backup changed, the stage is not published.
func TestStartupDoesNotPublishAStageOnTheProofOfItsSourceRemoval(t *testing.T) {
	e := newLegacyEnv(t)
	dest, backup, stage, source, key := e.legacyStagedReplacement()
	if err := os.WriteFile(backup, []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.startup("")
	e.keptUnchanged(r, key, backup, stage, source)
	if exists(t, dest) {
		t.Fatal("startup published the stage without the old subtitle's backup proven")
	}
}

// A stage restored with the recorded bytes but as another file is not the
// staged subtitle: it is not published.
func TestStartupDoesNotPublishAStageThatIsAnotherFile(t *testing.T) {
	e := newLegacyEnv(t)
	dest, backup, stage, source, key := e.legacyStagedReplacement()
	// The recorded stage stays alive aside, so its inode cannot be reused,
	// and the new file at its path matches it in all but inode.
	info, err := os.Stat(stage)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stage, stage+".aside"); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(strings.TrimPrefix(filepath.Dir(stage), e.dir+string(filepath.Separator)), filepath.Base(stage)), "neu")
	if err := os.Chtimes(stage, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	r := e.startup("")
	e.keptUnchanged(r, key, backup, stage, source)
	if exists(t, dest) {
		t.Fatal("startup published a stage that is not the one recorded")
	}
}

// A completed replacement whose leftover stage holds other bytes keeps its
// list, and the report names the stage.
func TestStartupReportsALeftoverStageItCannotVerify(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	installed := e.write(season+"Severance - S01E01.fr.srt", "nouveau")
	backup := e.write(season+"Severance - S01E01.fr.srt"+BackupFileSuffix, "ancien")
	stage := e.write(season+"Severance - S01E01.fr.srt.telecine.sidecar-stage", "nouveau")
	promoted := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, backup, installed, *e.identity(backup))
	promoted.KeepIdentity = e.identity(installed)
	promoted.IsSidecar, promoted.SidecarStagePath, promoted.BoundVideo = true, stage, bound
	key := seriesPendingCleanupKey(1)
	e.save(key, promoted)
	if err := os.WriteFile(stage, []byte("something else"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.startup("")
	e.keptUnchanged(r, key, installed, backup, stage)
	if !strings.Contains(r.Problems[0].Reason, filepath.Base(stage)) {
		t.Fatalf("problems = %+v; want the stage named", r.Problems)
	}
}

// legacyReplacementBeforeBackup records a move-mode scheduler subtitle
// replacement that staged the new subtitle and stopped before moving the
// old one aside: the old subtitle is still at its path.
func (e *legacyEnv) legacyReplacementBeforeBackup() (dest, backup, stage, source, key string) {
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	dest = e.write(season+"Severance - S01E01.de.srt", "alt")
	backup = filepath.Join(e.dir, season+"Severance - S01E01.de.srt"+BackupFileSuffix)
	stage = e.write(season+"Severance - S01E01.de.srt.telecine.sidecar-stage", "neu")
	source = e.write("downloads/S/episode.de.srt", "neu")
	replaced := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, backup, dest, *e.identity(dest))
	replaced.KeepIdentity = e.identity(stage)
	replaced.IsSidecar, replaced.SidecarStagePath, replaced.BoundVideo = true, stage, bound
	moved := newPendingCleanupAction(pendingCleanupKindSource, "dl", 1, nil, source, dest, *e.identity(source))
	moved.KeepIdentity = e.identity(stage)
	moved.IsSidecar, moved.SidecarStagePath, moved.BoundVideo = true, stage, bound
	key = seriesPendingCleanupKey(1)
	e.save(key, replaced, moved)
	return dest, backup, stage, source, key
}

// A replacement that stopped before it moved the old subtitle aside is
// rolled back: the old subtitle stays, the download keeps the new one, and
// the stage, a copy of the download's subtitle, goes.
func TestStartupRollsBackALegacySubtitleReplacementThatNeverBegan(t *testing.T) {
	e := newLegacyEnv(t)
	dest, _, stage, source, key := e.legacyReplacementBeforeBackup()
	e.finished(e.startup(""), key, []string{stage}, dest, source)
	if got, err := os.ReadFile(dest); err != nil || string(got) != "alt" {
		t.Fatalf("subtitle = %q, %v; want the old one kept", got, err)
	}
	if got, err := os.ReadFile(source); err != nil || string(got) != "neu" {
		t.Fatalf("download subtitle = %q, %v", got, err)
	}
}

// A replacement that moved the old subtitle aside and stopped before
// staging the new one gets the old subtitle back.
func TestStartupRestoresTheOldSubtitleOfALegacyReplacementThatStoppedAfterItsBackup(t *testing.T) {
	e := newLegacyEnv(t)
	dest, backup, stage, source, key := e.legacyReplacementBeforeBackup()
	if err := os.Rename(dest, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stage); err != nil {
		t.Fatal(err)
	}
	e.finished(e.startup(""), key, []string{backup}, dest, source)
	if got, err := os.ReadFile(dest); err != nil || string(got) != "alt" {
		t.Fatalf("subtitle = %q, %v; want the old one restored", got, err)
	}
}

// A kept subtitle cleanup whose replacement already cleared its stage still
// needs the video it was recorded for, so that video is reported bound.
func TestAKeptSubtitleCleanupWithoutAStageStillBindsItsVideo(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	installed := e.write(season+"Severance - S01E01.fr.srt", "nouveau")
	backup := e.write(season+"Severance - S01E01.fr.srt"+BackupFileSuffix, "ancien")
	promoted := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, backup, installed, *e.identity(backup))
	promoted.KeepIdentity = e.identity(installed)
	promoted.IsSidecar, promoted.BoundVideo = true, bound
	e.save(seriesPendingCleanupKey(1), promoted)
	for fileID, want := range map[int64]bool{bound.FileID: true, bound.FileID + 1: false} {
		got, err := EpisodeFileBoundToKeptCleanup(e.ctx, e.st, 1, fileID)
		if err != nil || got != want {
			t.Fatalf("file %d bound = %v, %v; want %v", fileID, got, err, want)
		}
	}
}

// Restoring the previous subtitle from its backup does not release the
// download while the new subtitle is still in it uninstalled, and neither
// report promises it does.
func TestRestoringALegacySubtitleBackupDoesNotReleaseItsDownload(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	source := e.write("downloads/S/episode.en.srt", "new english")
	dest := filepath.Join(e.dir, season+"Severance - S01E01.en.srt")
	backup := e.write(season+"Severance - S01E01.en.srt"+BackupFileSuffix, "old english")
	payload, err := json.Marshal([]map[string]string{{"sourcePath": source, "destPath": dest, "moveSourceSha256": "abc"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.WriteQueries().UpsertMetadataCache(e.ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey: "tv:pending_sidecars:1:1:SEV", PayloadJson: string(payload), FetchedAt: time.Now().Format(time.RFC3339), ExpiresAt: "9999-12-31T23:59:59Z",
	}); err != nil {
		t.Fatal(err)
	}
	first := e.startup("")
	if len(first.Problems) != 1 || !strings.Contains(first.Problems[0].Reason, "restores it, but the download stays in its client until") || !strings.Contains(first.Problems[0].Reason, source) {
		t.Fatalf("problems = %+v; want restoring and releasing told apart", first.Problems)
	}
	// The user restores the previous subtitle as told.
	if err := os.Rename(backup, dest); err != nil {
		t.Fatal(err)
	}
	second := e.startup("")
	if len(second.Problems) != 1 || !strings.Contains(second.Problems[0].Reason, "stays in its client") {
		t.Fatalf("problems = %+v; want the download still held for the new subtitle", second.Problems)
	}
	if pending, err := LegacySubtitleTransfersPending(e.ctx, e.st, 1, "SEV"); err != nil || !pending {
		t.Fatalf("pending = %v, %v; the new subtitle is still uninstalled", pending, err)
	}
}

// A move-mode replacement's stage is published, and then its paired source
// removal converts with it: the download's subtitle goes, the list clears.
func TestStartupPublishesTheStageOfAMoveModeReplacementAndRemovesItsSource(t *testing.T) {
	e := newLegacyEnv(t)
	dest, backup, stage, source, key := e.legacyStagedReplacement()
	e.finished(e.startup(""), key, []string{backup, stage, source}, dest)
	if got, err := os.ReadFile(dest); err != nil || string(got) != "neu" {
		t.Fatalf("subtitle = %q, %v; want the staged one installed", got, err)
	}
}

// With the video the replacement was recorded for changed, the stage is not
// published and the list is kept.
func TestStartupDoesNotPublishAStageWhoseVideoChanged(t *testing.T) {
	e := newLegacyEnv(t)
	dest, backup, stage, source, key := e.legacyStagedReplacement()
	e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "another episode")
	r := e.startup("")
	e.keptUnchanged(r, key, backup, stage, source)
	if exists(t, dest) {
		t.Fatal("startup published a stage for a video that changed")
	}
	for path, want := range map[string]string{stage: "neu", backup: "alt"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%q = %q, %v; want %q", path, got, err, want)
		}
	}
	if pending, err := SeriesCleanupPending(e.ctx, e.st, 1); err != nil || !pending {
		t.Fatalf("pending = %v, %v; want the list kept", pending, err)
	}
}

// A held source that an interrupted restoration linked back to its public
// name is removed under both names; the keeper stays.
func TestStartupRemovesAHeldSourceRestoredUnderBothNames(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("tv/Severance/Season 1/Severance - S01E01.mkv", "episode")
	e.catalogEpisode(keeper)
	source := e.write("downloads/S/episode.mkv", "episode")
	a := e.action(pendingCleanupKindSource, source, keeper)
	hold := a.sourceHoldPath(source)
	if err := os.MkdirAll(filepath.Dir(hold), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, hold); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(hold, source); err != nil {
		t.Fatal(err)
	}
	key := seriesPendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(""), key, []string{hold, source}, keeper)
	if got, err := os.ReadFile(keeper); err != nil || string(got) != "episode" {
		t.Fatalf("keeper = %q, %v", got, err)
	}
}

// A v0.3.0 replacement that published its stage through the hard-link
// fallback and stopped before unlinking the stage: the stage and the
// installed subtitle are one file. Startup removes the stage name and keeps
// the installed bytes.
func TestStartupFinishesAReleasedHardLinkedSubtitlePromotion(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	backup := e.write(season+"Severance - S01E01.fr.srt"+BackupFileSuffix, "ancien")
	stage := e.write(season+"Severance - S01E01.fr.srt.telecine.sidecar-stage", "nouveau")
	stageID := e.identity(stage)
	installed := filepath.Join(e.dir, season+"Severance - S01E01.fr.srt")
	if err := os.Link(stage, installed); err != nil {
		t.Fatal(err)
	}
	promoted := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, backup, installed, *e.identity(backup))
	promoted.KeepIdentity = stageID
	promoted.IsSidecar, promoted.SidecarStagePath, promoted.BoundVideo = true, stage, bound
	key := seriesPendingCleanupKey(1)
	e.save(key, promoted)
	e.finished(e.startup(""), key, []string{backup, stage}, installed, video)
	if got, err := os.ReadFile(installed); err != nil || string(got) != "nouveau" {
		t.Fatalf("installed subtitle = %q, %v", got, err)
	}
}

// The stage of a replacement that never began goes only while the download
// still holds its bytes: a download subtitle that changes between the
// conversion and its replay keeps the stage.
func TestStartupKeepsARolledBackStageWhoseDownloadCopyChangedBeforeReplay(t *testing.T) {
	e := newLegacyEnv(t)
	dest, _, stage, source, key := e.legacyReplacementBeforeBackup()
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}})
	if _, err := imp.convertLegacyCleanup(e.ctx, []string{e.movies, e.tv}, nil, recycleBins{}); err != nil {
		t.Fatal(err)
	}
	if !e.keyGone(key) || !exists(t, stage) {
		t.Fatal("want the list adopted and the stage not yet removed")
	}
	if err := os.WriteFile(source, []byte("geändert"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.startup("")
	if got, err := os.ReadFile(stage); err != nil || string(got) != "neu" {
		t.Fatalf("stage = %q, %v; want it kept once the download no longer holds its bytes", got, err)
	}
	if len(r.Problems) == 0 {
		t.Fatal("want the kept stage reported")
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "alt" {
		t.Fatalf("subtitle = %q, %v; want the old one kept", got, err)
	}
}

// recycledOnce checks that dir holds one entry, with content.
func recycledOnce(t *testing.T, dir, content string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("recycled entries in %q = %v, %v; want one", dir, entries, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, entries[0].Name())); err != nil || string(b) != content {
		t.Fatalf("recycled %q = %q, %v", entries[0].Name(), b, err)
	}
}

// An existing, writable bin below a parent the service may search but not
// read takes a legacy retirement: nothing is created in that parent.
func TestStartupRecyclesIntoAnExistingBinBelowASearchOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	parent := filepath.Join(e.dir, "private")
	bin := filepath.Join(parent, "recycle")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o750) })
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(bin), key, []string{old}, keeper)
	recycledOnce(t, filepath.Join(bin, "Arrival (2016)"), "old release")
}

// A recycle directory startup may write to but not read cannot be flushed
// by replay, so the retirement into it is kept.
func TestStartupKeepsALegacyRetirementIntoADirectoryItCannotFlush(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	target := filepath.Join(e.bin, "Arrival (2016)")
	if err := os.Mkdir(target, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(target, 0o750) })
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	r := e.startup(e.bin)
	if len(r.Problems) != 1 || r.Problems[0].Path != key {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if e.keyGone(key) || !exists(t, old) {
		t.Fatal("startup converted a retirement into a directory replay cannot flush")
	}
	if n, err := countOpenFileOps(e); err != nil || n != 0 {
		t.Fatalf("open file ops = %d, %v; want none left for serving to stop at", n, err)
	}
}

func countOpenFileOps(e *legacyEnv) (int, error) {
	open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx)
	return len(open), err
}

// A bin named with literal backslashes around two dots is one name on
// Linux and macOS, as imports take it, so startup recycles into it too.
func TestStartupRecyclesIntoABinNamedWithBackslashes(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	bin := filepath.Join(e.dir, `archive\..\recycled`)
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	e.finished(e.startup(bin), key, []string{old}, keeper)
	recycledOnce(t, filepath.Join(bin, "Arrival (2016)"), "old release")
}

// The stage of a replacement that never began is retired against the
// download's copy, and replay flushes that copy's directory. A download
// directory startup may search but not read cannot be flushed, so the list
// is kept and both copies stay.
func TestStartupKeepsARolledBackStageWhoseDownloadDirectoryItCannotFlush(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newLegacyEnv(t)
	dest, _, stage, source, key := e.legacyReplacementBeforeBackup()
	dir := filepath.Dir(source)
	if err := os.Chmod(dir, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v; want the list kept and serving to start", err)
	}
	if len(r.Problems) != 1 || r.Problems[0].Path != key {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if e.keyGone(key) {
		t.Fatal("startup converted a retirement whose keeper's directory replay cannot flush")
	}
	for path, want := range map[string]string{stage: "neu", source: "neu", dest: "alt"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%q = %q, %v; want %q kept", path, got, err, want)
		}
	}
	if n, err := countOpenFileOps(e); err != nil || n != 0 {
		t.Fatalf("open file ops = %d, %v; want none left for serving to stop at", n, err)
	}
}

// A bin with a parent step names one directory through a symlink and
// another once the step is cleaned away, so startup keeps a retirement
// into it and creates neither.
func TestStartupKeepsALegacyRetirementIntoABinWithAParentStep(t *testing.T) {
	e := newLegacyEnv(t)
	keeper := e.write("movies/Arrival (2016)/Arrival (2016).mkv", "new release")
	old := e.write("movies/Arrival (2016)/Arrival (2016) SD.mkv", "old release")
	e.catalog(keeper)
	elsewhere := filepath.Join(e.dir, "elsewhere", "sub")
	if err := os.MkdirAll(elsewhere, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(e.dir, "link")); err != nil {
		t.Fatal(err)
	}
	bin := e.dir + string(filepath.Separator) + "link/../stepped"
	key := moviePendingCleanupKey(1)
	e.save(key, e.action(pendingCleanupKindReplaced, old, keeper))
	r := e.startup(bin)
	if len(r.Problems) != 1 || r.Problems[0].Path != key {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if e.keyGone(key) {
		t.Fatal("startup converted a retirement into a bin with a parent step")
	}
	if got, err := os.ReadFile(old); err != nil || string(got) != "old release" {
		t.Fatalf("replaced file = %q, %v; want it untouched", got, err)
	}
	for _, dir := range []string{filepath.Join(e.dir, "stepped"), filepath.Join(e.dir, "elsewhere", "stepped")} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("%q: %v; want no bin created", dir, err)
		}
	}
	if n, err := countOpenFileOps(e); err != nil || n != 0 {
		t.Fatalf("open file ops = %d, %v; want none", n, err)
	}
}

// A replacement that linked the old subtitle to its backup name and
// stopped before unlinking the original leaves the old subtitle under both
// names: rolling it back drops the backup name, keeping the subtitle.
func TestStartupRollsBackAReplacementThatOnlyLinkedItsBackup(t *testing.T) {
	e := newLegacyEnv(t)
	dest, backup, stage, source, key := e.legacyReplacementBeforeBackup()
	if err := os.Link(dest, backup); err != nil {
		t.Fatal(err)
	}
	e.finished(e.startup(""), key, []string{stage, backup}, dest, source)
	if got, err := os.ReadFile(dest); err != nil || string(got) != "alt" {
		t.Fatalf("subtitle = %q, %v; want the old one kept", got, err)
	}
}

// A file at the backup name that is not the old subtitle installed at its
// path is not known to be the replacement's, so the list is kept.
func TestStartupKeepsARolledBackReplacementWithAnUnknownBackup(t *testing.T) {
	e := newLegacyEnv(t)
	dest, backup, stage, _, key := e.legacyReplacementBeforeBackup()
	if err := os.WriteFile(backup, []byte("alt"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.startup("")
	if len(r.Problems) != 1 || r.Problems[0].Path != key || e.keyGone(key) {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	for _, p := range []string{dest, backup, stage} {
		if !exists(t, p) {
			t.Fatalf("%q was removed", p)
		}
	}
}

// A completed replacement's leftover stage is checked even once the old
// backup is gone: a stage holding other bytes keeps the list, and one
// holding the installed bytes goes.
func TestStartupChecksALeftoverStageOnceTheBackupIsGone(t *testing.T) {
	for _, c := range []struct {
		name, stage string
		kept        bool
	}{{"changed", "something else", true}, {"installed", "nouveau", false}} {
		t.Run(c.name, func(t *testing.T) {
			e := newLegacyEnv(t)
			season := "tv/Severance/Season 1/"
			video := e.write(season+"Severance - S01E01.mkv", "episode")
			bound := e.seedBoundEpisode(video)
			installed := e.write(season+"Severance - S01E01.fr.srt", "nouveau")
			backup := e.write(season+"Severance - S01E01.fr.srt"+BackupFileSuffix, "ancien")
			stage := e.write(season+"Severance - S01E01.fr.srt.telecine.sidecar-stage", "nouveau")
			promoted := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, backup, installed, *e.identity(backup))
			promoted.KeepIdentity = e.identity(installed)
			promoted.IsSidecar, promoted.SidecarStagePath, promoted.BoundVideo = true, stage, bound
			key := seriesPendingCleanupKey(1)
			e.save(key, promoted)
			if err := os.Remove(backup); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stage, []byte(c.stage), 0o644); err != nil {
				t.Fatal(err)
			}
			r := e.startup("")
			if c.kept {
				e.keptUnchanged(r, key, installed, stage)
				if !strings.Contains(r.Problems[0].Reason, filepath.Base(stage)) {
					t.Fatalf("problems = %+v; want the stage named", r.Problems)
				}
				return
			}
			e.finished(r, key, []string{stage}, installed)
		})
	}
}

// Replay parks a rolled-back stage beside it before removing it, so a
// stage in a directory startup cannot write to keeps the list rather than
// leaving a group serving cannot start past.
func TestStartupKeepsARolledBackStageInADirectoryItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any directory")
	}
	e := newLegacyEnv(t)
	dest, _, stage, source, key := e.legacyReplacementBeforeBackup()
	dir := filepath.Dir(stage)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v; want the list kept and serving to start", err)
	}
	if len(r.Problems) != 1 || r.Problems[0].Path != key || e.keyGone(key) {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if !strings.Contains(r.Problems[0].Reason, filepath.Base(stage)) {
		t.Fatalf("problems = %+v; want the stage named", r.Problems)
	}
	for _, p := range []string{dest, stage, source} {
		if !exists(t, p) {
			t.Fatalf("%q was removed", p)
		}
	}
	if n, err := countOpenFileOps(e); err != nil || n != 0 {
		t.Fatalf("open file ops = %d, %v; want none", n, err)
	}
}

// Restoring the old subtitle renames its backup back, so both directories
// must be ones replay can flush; a folder startup may search but not read
// keeps the list rather than an open group serving cannot start past.
func TestStartupKeepsARestoreItCannotFlush(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newLegacyEnv(t)
	dest, backup, stage, _, key := e.legacyReplacementBeforeBackup()
	if err := os.Rename(dest, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stage); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(dest)
	if err := os.Chmod(dir, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v; want the list kept and serving to start", err)
	}
	if len(r.Problems) != 1 || r.Problems[0].Path != key || e.keyGone(key) {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if got, err := os.ReadFile(backup); err != nil || string(got) != "alt" {
		t.Fatalf("backup = %q, %v; want it untouched", got, err)
	}
	if n, err := countOpenFileOps(e); err != nil || n != 0 {
		t.Fatalf("open file ops = %d, %v; want none", n, err)
	}
}

// With the replaced file gone and no hold holding its name, there is no
// parked original to prove, so a recycle directory startup cannot list
// beside an unrelated hold stops nothing.
func TestStartupIsNotStoppedByAnUnlistableBinWhenNoOriginalIsParked(t *testing.T) {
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
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	mirrored := filepath.Join(e.bin, "Arrival (2016)")
	if err := os.Mkdir(mirrored, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(mirrored, 0o750) })
	key := moviePendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(e.bin), key, nil, keeper, filepath.Join(stray, "other.mkv"))
}

// Replay parks the linked backup name beside it before removing it, so one
// in a folder startup cannot write to keeps the list rather than leaving
// a group serving cannot start past.
func TestStartupKeepsALinkedBackupInADirectoryItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any directory")
	}
	e := newLegacyEnv(t)
	dest, backup, stage, source, key := e.legacyReplacementBeforeBackup()
	if err := os.Link(dest, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stage); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(backup)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v; want the list kept and serving to start", err)
	}
	if len(r.Problems) != 1 || r.Problems[0].Path != key || e.keyGone(key) {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	for _, p := range []string{dest, backup, source} {
		if !exists(t, p) {
			t.Fatalf("%q was removed", p)
		}
	}
	if n, err := countOpenFileOps(e); err != nil || n != 0 {
		t.Fatalf("open file ops = %d, %v; want none", n, err)
	}
}

// Publishing a verified stage renames it into place, so a season folder
// startup may search but not read keeps the list.
func TestStartupKeepsAStagePublicationItCannotFlush(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	e := newLegacyEnv(t)
	dest, backup, stage, _, key := e.legacyStagedReplacement()
	dir := filepath.Dir(stage)
	if err := os.Chmod(dir, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v; want the list kept and serving to start", err)
	}
	if len(r.Problems) != 1 || r.Problems[0].Path != key || e.keyGone(key) {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if exists(t, dest) || !exists(t, backup) || !exists(t, stage) {
		t.Fatal("startup changed a replacement it could not make durable")
	}
	if n, err := countOpenFileOps(e); err != nil || n != 0 {
		t.Fatalf("open file ops = %d, %v; want none", n, err)
	}
}

// Replay parks a completed replacement's leftover stage beside it before
// removing it, so one in a folder startup cannot write to keeps the list,
// with the backup gone as with it there.
func TestStartupKeepsALeftoverStageInADirectoryItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any directory")
	}
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	bound := e.seedBoundEpisode(video)
	installed := e.write(season+"Severance - S01E01.fr.srt", "nouveau")
	backup := e.write(season+"Severance - S01E01.fr.srt"+BackupFileSuffix, "ancien")
	stage := e.write(season+"Severance - S01E01.fr.srt.telecine.sidecar-stage", "nouveau")
	promoted := newPendingCleanupAction(pendingCleanupKindReplaced, "dl", 1, nil, backup, installed, *e.identity(backup))
	promoted.KeepIdentity = e.identity(installed)
	promoted.IsSidecar, promoted.SidecarStagePath, promoted.BoundVideo = true, stage, bound
	key := seriesPendingCleanupKey(1)
	e.save(key, promoted)
	if err := os.Remove(backup); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(stage)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err != nil {
		t.Fatalf("startup: %v; want the list kept and serving to start", err)
	}
	if len(r.Problems) != 1 || r.Problems[0].Path != key || e.keyGone(key) {
		t.Fatalf("problems = %+v; want the list kept", r.Problems)
	}
	if !exists(t, stage) || !exists(t, installed) {
		t.Fatal("startup removed a file it could not retire durably")
	}
	if n, err := countOpenFileOps(e); err != nil || n != 0 {
		t.Fatalf("open file ops = %d, %v; want none", n, err)
	}
}

// A source whose inode matches the recorded one under another device
// number, as after a remount of a filesystem whose device is assigned per
// mount, is not proven to be another file: an edit of it keeps the
// cleanup.
func TestAnEditedSourceUnderANewDeviceNumberIsNotProvenAnotherFile(t *testing.T) {
	e := newLegacyEnv(t)
	source := e.write("downloads/S/episode.en.srt", "english")
	id := *e.identity(source)
	dev, ino, ok := strings.Cut(id.SysID, ":")
	if !ok {
		t.Skipf("no device and inode in %q", id.SysID)
	}
	id.SysID = dev + "1:" + ino
	if err := os.WriteFile(source, []byte("english, edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	found, other, why := sourceHolds(e.ctx, source, id)
	if !found || other || why == "" {
		t.Fatalf("sourceHolds = %v, %v, %q; want the edit kept as not proven another file", found, other, why)
	}
}

// A file at the source's name with the recorded device and inode but other
// bytes may be the original edited or a new file that reused the inode
// number; neither is proven, so the cleanup stays, and the report says how
// to release it. Moving the file away releases it.
func TestALegacySourceWithItsInodeNumberReusedIsKeptUntilItIsMoved(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	e.catalogEpisode(video)
	subtitle := e.write(season+"Severance - S01E01.en.srt", "english")
	source := e.write("downloads/S/episode.en.srt", "english")
	a := e.action(pendingCleanupKindSource, source, subtitle)
	a.IsSidecar = true
	if err := os.WriteFile(source, []byte("a newer english"), 0o644); err != nil {
		t.Fatal(err)
	}
	key := seriesPendingCleanupKey(1)
	e.save(key, a)
	r := e.startup("")
	e.keptUnchanged(r, key, subtitle, source)
	if !strings.Contains(fmt.Sprint(r.Problems), "move or delete it") {
		t.Fatalf("problems = %+v; want them to say how to release the cleanup", r.Problems)
	}

	if err := os.Rename(source, source+".mine"); err != nil {
		t.Fatal(err)
	}
	e.finished(e.startup(""), key, nil, subtitle)
}

