package importer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
)

var errPlanned = errors.New("planned")

type sidecarFixture struct {
	t    *testing.T
	env  *tvTestEnv
	dl   string
	name string
}

// newSidecarFixture puts one episode video and its English subtitle in a
// download of their own.
func newSidecarFixture(t *testing.T, name string) *sidecarFixture {
	t.Helper()
	requireFFmpeg(t)
	return sidecarFixtureIn(t, setupTVTestEnv(t), name)
}

func sidecarFixtureIn(t *testing.T, env *tvTestEnv, name string) *sidecarFixture {
	t.Helper()
	f := &sidecarFixture{t: t, env: env, dl: filepath.Join(env.downloadDir, name), name: name}
	generateTestVideo(t, f.video(), 2, env.now.Add(-time.Minute))
	f.write(f.subtitle(), "english")
	return f
}

func (f *sidecarFixture) video() string    { return filepath.Join(f.dl, f.name+".mkv") }
func (f *sidecarFixture) subtitle() string { return filepath.Join(f.dl, f.name+".en.srt") }

func (f *sidecarFixture) write(path, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	old := f.env.now.Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sidecarFixture) request(mode importer.TransferMode) importer.ImportEpisodeRequest {
	return importer.ImportEpisodeRequest{
		Series: f.env.series, Episodes: f.env.episodes, SourcePath: f.dl, DownloadID: f.name, SceneName: f.name,
		Mode: mode, CanMoveFiles: mode == importer.TransferModeMove, Naming: testTVNamingConfig(),
	}
}

// plan returns where the import would install the video and its subtitle,
// without changing anything.
func (f *sidecarFixture) plan(imp *importer.Importer, req importer.ImportEpisodeRequest) (video, subtitle string) {
	f.t.Helper()
	req.ValidateCandidates = func(c []importer.EpisodeCandidateAssessment) error {
		if len(c) == 1 && len(c[0].Sidecars) == 1 {
			video, subtitle = c[0].DestinationPath, c[0].Sidecars[0].Destination
		}
		return errPlanned
	}
	if _, err := imp.ImportEpisodeDownload(context.Background(), req); !errors.Is(err, errPlanned) || subtitle == "" {
		f.t.Fatalf("plan: %v", err)
	}
	return video, subtitle
}

func link(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, dst); err != nil {
		t.Fatal(err)
	}
}

func TestEpisodeNameLeavesRoomForItsSubtitle(t *testing.T) {
	f := newSidecarFixture(t, "Severance.S01E01.1080p.WEB-DL.x264-LONG")
	f.env.episodes[0].Title = strings.Repeat("Long Title ", 40)
	res, err := newTVTestImporter(f.env).ImportEpisodeDownload(context.Background(), f.request(importer.TransferModeHardlink))
	if err != nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 1 {
		t.Fatalf("import = %+v, %v; want the video and its subtitle", res, err)
	}
	video, sub := res.ImportedFiles[0].DestinationPath, res.ImportedFiles[0].ExtraFiles[0]
	if len(filepath.Base(sub)) > 255 || sub != strings.TrimSuffix(video, ".mkv")+".en.srt" {
		t.Fatalf("subtitle %q does not share the video's name %q within 255 bytes", filepath.Base(sub), filepath.Base(video))
	}
	if got, err := os.ReadFile(sub); err != nil || string(got) != "english" {
		t.Fatalf("installed subtitle = %q, %v", got, err)
	}
}

// The subtitle is copied because it cannot be linked; the video is linked,
// and that is the transfer the import reports.
func TestEpisodeImportReportsTheVideoTransferNotItsSubtitles(t *testing.T) {
	f := newSidecarFixture(t, "Severance.S01E01.1080p.WEB-DL.x264-MODE")
	subtitle := mustEvalPath(t, f.subtitle())
	imp := newTVTestImporter(f.env, func(c *importer.Config) {
		c.FS = hookfs.New(func(op, from, _ string) error {
			if op == "link" && from == subtitle {
				return syscall.EXDEV
			}
			return nil
		})
	})
	res, err := imp.ImportEpisodeDownload(context.Background(), f.request(importer.TransferModeHardlink))
	if err != nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 1 {
		t.Fatalf("import = %+v, %v; want the video and its subtitle", res, err)
	}
	if used := res.ImportedFiles[0].TransferUsed; used != importer.TransferModeHardlink {
		t.Fatalf("transfer used = %q, want hardlink", used)
	}
	if same, err := importer.SameFile(f.video(), res.ImportedFiles[0].DestinationPath); err != nil || !same {
		t.Fatalf("video was not linked: same=%v err=%v", same, err)
	}
	installed := res.ImportedFiles[0].ExtraFiles[0]
	if same, err := importer.SameFile(f.subtitle(), installed); err != nil || same {
		t.Fatalf("subtitle was not copied: same=%v err=%v", same, err)
	}
	if got, err := os.ReadFile(installed); err != nil || string(got) != "english" {
		t.Fatalf("installed subtitle = %q, %v", got, err)
	}
}

func TestMoveLeavesASubtitleAlreadyLinkedIntoTheLibrary(t *testing.T) {
	f := newSidecarFixture(t, "Severance.S01E01.1080p.WEB-DL.x264-ALIAS")
	imp := newTVTestImporter(f.env)
	req := f.request(importer.TransferModeMove)
	_, sub := f.plan(imp, req)
	link(t, f.subtitle(), sub)

	res, err := imp.ImportEpisodeDownload(context.Background(), req)
	if err != nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 1 || res.ImportedFiles[0].ExtraFiles[0] != sub {
		t.Fatalf("import = %+v, %v; want the linked subtitle reported", res, err)
	}
	if same, err := importer.SameFile(f.subtitle(), sub); err != nil || !same {
		t.Fatalf("the already linked subtitle was transferred: same=%v err=%v", same, err)
	}
}

func TestEpisodeAndSubtitleAlreadyLinkedIntoTheLibraryAreCatalogued(t *testing.T) {
	f := newSidecarFixture(t, "Severance.S01E01.1080p.WEB-DL.x264-LINKED")
	imp := newTVTestImporter(f.env)
	req := f.request(importer.TransferModeHardlink)
	video, sub := f.plan(imp, req)
	link(t, f.video(), video)
	link(t, f.subtitle(), sub)

	res, err := imp.ImportEpisodeDownload(context.Background(), req)
	if err != nil || len(res.ImportedFiles) != 1 || res.ImportedFiles[0].DestinationPath != video {
		t.Fatalf("import = %+v, %v; want the linked video catalogued", res, err)
	}
	rows, err := f.env.store.ReadQueries().ListEpisodeFilesBySeries(context.Background(), f.env.series.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("catalogued files = %d, %v", len(rows), err)
	}
	if extras := res.ImportedFiles[0].ExtraFiles; len(extras) != 1 || extras[0] != sub {
		t.Fatalf("subtitles = %q; want the linked %q reported", extras, sub)
	}
	if same, err := importer.SameFile(f.subtitle(), sub); err != nil || !same {
		t.Fatalf("the linked subtitle was replaced: same = %v, %v", same, err)
	}
}

// An upgrade to a longer name keeps a subtitle already named for it unless
// the download brings its own, which then replaces it.
func TestEpisodeUpgradeToALongerNameReplacesTheSubtitleAlreadyNamedForIt(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	imp := newTVTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = "" })
	short := testTVNamingConfig()
	short.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00}"
	first := filepath.Join(env.downloadDir, "first", "Severance.S01E01.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, first, 2, env.now.Add(-time.Minute))
	res, err := importEpisode(t, env.store, imp, ctx, importer.ImportEpisodeRequest{
		Series: env.series, Episodes: env.episodes, SourcePath: filepath.Dir(first), DownloadID: "first",
		SceneName: "Severance.S01E01.720p.WEB-DL.x264-OLD", Mode: importer.TransferModeCopy, Naming: short,
	})
	if err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("first import = %+v, %v", res, err)
	}
	oldVideo := res.ImportedFiles[0].DestinationPath

	f := sidecarFixtureIn(t, env, "Severance.S01E01.1080p.WEB-DL.x264-EXT")
	f.write(f.subtitle(), "new english")
	req := f.request(importer.TransferModeCopy)
	req.Naming = short
	req.Naming.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00}.Extended"
	_, sub := f.plan(imp, req)
	if !strings.HasPrefix(filepath.Base(sub), strings.TrimSuffix(filepath.Base(oldVideo), ".mkv")+".") {
		t.Fatalf("fixture: %q is not named after %q", sub, oldVideo)
	}
	f.write(sub, "old english")
	// A subtitle in another language named for the longer name has no
	// replacement in the download, so it stays.
	french := strings.TrimSuffix(sub, ".en.srt") + ".fr.srt"
	f.write(french, "ancien")

	res, err = importEpisode(t, env.store, imp, ctx, req)
	if err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("upgrade = %+v, %v", res, err)
	}
	if got, err := os.ReadFile(sub); err != nil || string(got) != "new english" {
		t.Fatalf("subtitle after upgrade = %q, %v", got, err)
	}
	if got, err := os.ReadFile(french); err != nil || string(got) != "ancien" {
		t.Fatalf("subtitle with no replacement after upgrade = %q, %v", got, err)
	}
	if _, err := os.Lstat(oldVideo); !os.IsNotExist(err) {
		t.Fatalf("replaced video kept: %v", err)
	}
}

// With a second video that matches no episode, an unnamed subtitle cannot
// be told to belong to the episode, so it stays in the download.
func TestUnnamedSubtitleBesideAnUnmatchedVideoStaysInTheDownload(t *testing.T) {
	requireFFmpeg(t)
	env := setupTVTestEnv(t)
	f := &sidecarFixture{t: t, env: env, dl: filepath.Join(env.downloadDir, "pair"), name: "Severance.S01E01.1080p.WEB-DL.x264-PAIR"}
	generateTestVideo(t, f.video(), 2, env.now.Add(-time.Minute))
	generateTestVideo(t, filepath.Join(f.dl, "Behind.The.Scenes.1080p.mkv"), 3, env.now.Add(-time.Minute))
	unnamed := filepath.Join(f.dl, "english.srt")
	f.write(unnamed, "english")
	req := f.request(importer.TransferModeHardlink)
	req.SceneName = ""
	res, err := newTVTestImporter(env).ImportEpisodeDownload(context.Background(), req)
	if err != nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 0 {
		t.Fatalf("import = %+v, %v; want only the episode, without the subtitle", res, err)
	}
	if got, err := os.ReadFile(unnamed); err != nil || string(got) != "english" {
		t.Fatalf("unnamed subtitle in the download = %q, %v", got, err)
	}
}

// A subtitle a released version moved aside before installing its
// replacement is reported by a rescan, and left where it is.
func TestRescanReportsASubtitleBackupWhoseSubtitleIsMissing(t *testing.T) {
	f := newSidecarFixture(t, "Severance.S01E01.1080p.WEB-DL.x264-BAK")
	imp := newTVTestImporter(f.env)
	res, err := imp.ImportEpisodeDownload(context.Background(), f.request(importer.TransferModeCopy))
	if err != nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 1 {
		t.Fatalf("import = %+v, %v", res, err)
	}
	sub := res.ImportedFiles[0].ExtraFiles[0]
	backup := sub + importer.BackupFileSuffix
	if err := os.Rename(sub, backup); err != nil {
		t.Fatal(err)
	}
	rescan, err := imp.RescanSeries(context.Background(), f.env.series)
	if err != nil {
		t.Fatal(err)
	}
	if len(rescan.Kept) != 1 || filepath.Base(rescan.Kept[0].Path) != filepath.Base(backup) || !strings.Contains(rescan.Kept[0].Reason, filepath.Base(sub)) {
		t.Fatalf("kept = %+v, want the subtitle backup", rescan.Kept)
	}
	if got, err := os.ReadFile(backup); err != nil || string(got) != "english" {
		t.Fatalf("backup after rescan = %q, %v", got, err)
	}
	if _, err := os.Lstat(sub); !os.IsNotExist(err) {
		t.Fatalf("rescan restored the subtitle: %v", err)
	}
}

// With renaming off, a release whose name fits with the video's extension
// but not with a subtitle's longer one is still imported under its own name;
// the subtitle, which cannot share that name, stays in the download and is
// reported.
func TestUnrenamedLongReleaseImportsAndKeepsASubtitleItsNameCannotHold(t *testing.T) {
	requireFFmpeg(t)
	env := setupTVTestEnv(t)
	stem := "Severance.S01E01.1080p.WEB-DL.x264-" + strings.Repeat("L", 250-len("Severance.S01E01.1080p.WEB-DL.x264-"))
	f := &sidecarFixture{t: t, env: env, dl: filepath.Join(env.downloadDir, "long"), name: stem}
	generateTestVideo(t, f.video(), 2, env.now.Add(-time.Minute))
	subtitle := filepath.Join(f.dl, "Severance.S01E01.en.srt")
	f.write(subtitle, "english")
	req := f.request(importer.TransferModeCopy)
	req.SceneName = ""
	req.Naming.RenameEpisodes = false

	res, err := newTVTestImporter(env).ImportEpisodeDownload(context.Background(), req)
	if err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("import = %+v, %v; want the video", res, err)
	}
	if got := filepath.Base(res.ImportedFiles[0].DestinationPath); got != stem+".mkv" {
		t.Fatalf("video installed as %q, want its own name", got)
	}
	if extras := res.ImportedFiles[0].ExtraFiles; len(extras) != 0 {
		t.Fatalf("subtitle installed as %q", extras)
	}
	if len(res.Unplaced) != 1 || filepath.Base(res.Unplaced[0].Path) != filepath.Base(subtitle) || len(res.SkippedFiles) != 0 {
		t.Fatalf("unplaced = %+v, skipped = %+v; want the subtitle reported as unplaced", res.Unplaced, res.SkippedFiles)
	}
	if got, err := os.ReadFile(subtitle); err != nil || string(got) != "english" {
		t.Fatalf("subtitle in the download = %q, %v", got, err)
	}
}

// A rescan finishes an interrupted import first; a subtitle source removal
// it then refuses, because the installed subtitle is gone, is in the
// rescan's report, and the source stays in the download.
func TestRescanReportsASubtitleSourceRemovalItRefusesToFinish(t *testing.T) {
	f := newSidecarFixture(t, "Severance.S01E01.1080p.WEB-DL.x264-RETRY")
	source := mustEvalPath(t, f.subtitle())
	failed := false
	imp := newTVTestImporter(f.env, func(c *importer.Config) {
		c.FS = hookfs.New(func(op, from, _ string) error {
			if from == source && !failed && (op == "rename" || op == "remove") {
				failed = true
				return syscall.EIO
			}
			return nil
		})
	})
	res, err := imp.ImportEpisodeDownload(context.Background(), f.request(importer.TransferModeMove))
	if !failed {
		t.Fatalf("the subtitle source removal was never attempted: %+v, %v", res, err)
	}
	installed := filepath.Join(mustEvalPath(t, f.env.series.Path), "Season 01")
	subs, gerr := filepath.Glob(filepath.Join(installed, "*.en.srt"))
	if gerr != nil || len(subs) != 1 {
		t.Fatalf("installed subtitles = %v, %v", subs, gerr)
	}
	if err := os.Remove(subs[0]); err != nil {
		t.Fatal(err)
	}

	rescan, err := newTVTestImporter(f.env).RescanSeries(context.Background(), f.env.series)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(rescan.Kept, func(p fsjournal.Problem) bool { return p.Path == source }) {
		t.Fatalf("kept = %+v, want the refused subtitle source", rescan.Kept)
	}
	if got, err := os.ReadFile(source); err != nil || string(got) != "english" {
		t.Fatalf("subtitle source = %q, %v", got, err)
	}
}

// The backup of a video a released version tagged with its catalog row is
// not a subtitle backup: a rescan does not advise renaming it to its tagged
// name.
func TestRescanDoesNotTakeARowTaggedVideoBackupForASubtitle(t *testing.T) {
	f := newSidecarFixture(t, "Severance.S01E01.1080p.WEB-DL.x264-TAG")
	imp := newTVTestImporter(f.env)
	res, err := imp.ImportEpisodeDownload(context.Background(), f.request(importer.TransferModeCopy))
	if err != nil || len(res.ImportedFiles) != 1 {
		t.Fatalf("import = %+v, %v", res, err)
	}
	video := res.ImportedFiles[0].DestinationPath
	tagged := filepath.Join(filepath.Dir(video), "Severance - S01E01 - Older.mkv.id42"+importer.BackupFileSuffix)
	f.write(tagged, "older video")
	rescan, err := imp.RescanSeries(context.Background(), f.env.series)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rescan.Kept {
		if filepath.Base(p.Path) == filepath.Base(tagged) {
			t.Fatalf("kept = %+v; the tagged video backup was taken for a subtitle", p)
		}
	}
	if got, err := os.ReadFile(tagged); err != nil || string(got) != "older video" {
		t.Fatalf("tagged backup = %q, %v", got, err)
	}
}

// On a filesystem that refuses hard links, a move that replaces an episode
// and its subtitle copies them instead, installs the new subtitle, and
// leaves neither the source subtitle nor a hold in the download.
func TestEpisodeMoveReplacementWithoutHardLinksCopiesTheSubtitle(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	env := setupTVTestEnv(t)
	// A name without the quality puts both subtitles at one path, so the
	// new one replaces the old one there.
	samePath := func(req importer.ImportEpisodeRequest) importer.ImportEpisodeRequest {
		req.Naming.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00} - {Episode Title}"
		return req
	}
	old := sidecarFixtureIn(t, env, "Severance.S01E01.720p.WEB-DL.x264-OLD")
	old.write(old.subtitle(), "old english")
	first, err := importEpisode(t, env.store, newTVTestImporter(env), ctx, samePath(old.request(importer.TransferModeCopy)))
	if err != nil || len(first.ImportedFiles) != 1 || len(first.ImportedFiles[0].ExtraFiles) != 1 {
		t.Fatalf("first import = %+v, %v", first, err)
	}

	f := sidecarFixtureIn(t, env, "Severance.S01E01.1080p.WEB-DL.x264-NEW")
	f.write(f.subtitle(), "new english")
	imp := newTVTestImporter(env, func(c *importer.Config) {
		c.FS = hookfs.New(func(op, from, to string) error {
			if op == "link" {
				return &os.LinkError{Op: op, Old: from, New: to, Err: syscall.EOPNOTSUPP}
			}
			return nil
		})
	})
	res, err := importEpisode(t, env.store, imp, ctx, samePath(f.request(importer.TransferModeMove)))
	if err != nil || len(res.ImportedFiles) != 1 || len(res.ImportedFiles[0].ExtraFiles) != 1 {
		t.Fatalf("replacement = %+v, %v; want the episode and its subtitle", res, err)
	}
	if res.ImportedFiles[0].ExtraFiles[0] != first.ImportedFiles[0].ExtraFiles[0] {
		t.Fatalf("subtitle installed at %q; want it to replace the old one at %q", res.ImportedFiles[0].ExtraFiles[0], first.ImportedFiles[0].ExtraFiles[0])
	}
	if got, err := os.ReadFile(res.ImportedFiles[0].ExtraFiles[0]); err != nil || string(got) != "new english" {
		t.Fatalf("installed subtitle = %q, %v", got, err)
	}
	if _, err := os.Lstat(f.subtitle()); !os.IsNotExist(err) {
		t.Fatalf("the moved subtitle is still in the download: %v", err)
	}
	if holds, _ := filepath.Glob(filepath.Join(mustEvalPath(t, f.dl), fsjournal.HoldDirPrefix+"*")); len(holds) != 0 {
		t.Fatalf("holds left in the download: %v", holds)
	}
}
