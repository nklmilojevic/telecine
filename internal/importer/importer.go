package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

var (
	// ErrMovieNotFound indicates the target movie ID does not exist in SQLite.
	ErrMovieNotFound = errors.New("movie not found")
	// ErrInvalidConfiguration indicates missing root folders or invalid importer setup.
	ErrInvalidConfiguration = errors.New("invalid importer configuration")
)

// Config configures Importer behavior.
type Config struct {
	HardlinkEnabled     bool
	RecycleBinPath      string
	ReadinessAge        time.Duration
	SampleMinDuration   time.Duration
	RootFolders         []string
	AllowedDownloadDirs []string
	RemotePathMappings  []domain.RemotePathMapping
	NamingConfig        organizer.NamingConfig
	CustomFormats       []domain.CustomFormat
	Clock               func() time.Time
	// FS is the filesystem movie imports run on through the file journal;
	// nil is the real one.
	FS fsjournal.FS
	// TransferHooks intercept the file calls of TV imports.
	TransferHooks TransferHooks
}

// DefaultConfig returns production defaults for Importer.
func DefaultConfig() Config {
	return Config{
		HardlinkEnabled:   true,
		ReadinessAge:      DefaultReadinessAge,
		SampleMinDuration: DefaultSampleMinDuration,
		NamingConfig:      organizer.DefaultNamingConfig(),
		Clock:             time.Now,
	}
}

// ImportRequest describes a completed download ready for import.
type ImportRequest struct {
	DownloadID          string
	DownloadClientID    int64
	Host                string
	Title               string
	SourcePath          string
	SourcePathIsLocal   bool // Preserve an already-resolved local scan path without remote path mapping.
	AllowedDownloadDirs []string
	MovieID             int64
	Protocol            domain.Protocol
	Indexer             string
	IndexerFlags        domain.IndexerFlag
	CanMoveFiles        bool
	TransferMode        TransferMode
	TrackedDownload     *domain.TrackedDownload
}

// ImportResult captures the outcome of ImportDownload.
type ImportResult struct {
	MovieFile       domain.MovieFile
	DestinationPath string
	ReplacedFiles   []string
	RecycledFiles   []string
	AlreadyImported bool
	Transfer        TransferResult
	TrackedDownload *domain.TrackedDownload
	// Kept lists files the journal kept because removing or restoring them
	// was not proven safe.
	Kept []fsjournal.Problem
}

// RescanResult captures changes applied by RescanMovie.
type RescanResult struct {
	MovieID int64
	Added   []domain.MovieFile
	Updated []domain.MovieFile
	Removed []int64
	// Kept lists catalog rows the rescan left alone because a pre-journal
	// backup of their file exists; the user decides what to do with it.
	Kept []fsjournal.Problem
}

// Importer drives tracked downloads through validation, probing, crash-safe file transfer,
// transactional SQLite persistence, and library rescans.
type Importer struct {
	store   *store.Store
	prober  mediainfo.Prober
	builder *organizer.Builder
	cfg     Config
}

// New constructs an Importer wired with SQLite store, MediaInfo prober, organizer builder, and config.
func New(st *store.Store, prober mediainfo.Prober, builder *organizer.Builder, cfg Config) *Importer {
	if cfg.ReadinessAge == 0 {
		cfg.ReadinessAge = DefaultReadinessAge
	}
	if cfg.SampleMinDuration == 0 {
		cfg.SampleMinDuration = DefaultSampleMinDuration
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.NamingConfig.MovieFolderFormat == "" && cfg.NamingConfig.StandardMovieFormat == "" {
		cfg.NamingConfig = organizer.DefaultNamingConfig()
	}
	if builder == nil {
		builder = organizer.NewBuilder(cfg.NamingConfig)
	}
	return &Importer{
		store:   st,
		prober:  prober,
		builder: builder,
		cfg:     cfg,
	}
}

// StartupRecovery reports what RecoverAtStartup did.
type StartupRecovery struct {
	fsjournal.Report
	// RootsErr is set when the root folders could not be listed, so temp
	// files in them were not swept.
	RootsErr error
}

// RecoverAtStartup is the single recovery step serving runs before the
// scheduler starts: it converts cleanup that movie imports left before they
// ran on the file journal, finishes interrupted journal groups (including
// their recycle operations, through the roots each group recorded), and
// removes stale temp files from the data directory and every root folder.
// The recycle bin is not swept: files there are the user's. An error
// means the journal could not be recovered and serving must not start.
func RecoverAtStartup(ctx context.Context, imp *Importer, dataDir string) (StartupRecovery, error) {
	var r StartupRecovery
	roots := []string{dataDir}
	rootFolders, rootsErr := imp.effectiveRootFolders(ctx)
	if err := rootsErr; err != nil {
		if errors.Is(err, ErrInvalidConfiguration) {
			rootsErr = nil
		} else {
			r.RootsErr = err
		}
	} else {
		roots = append(roots, rootFolders...)
	}
	bin := strings.TrimSpace(imp.cfg.RecycleBinPath)
	binKnown := true
	if bin == "" {
		var err error
		if bin, err = recycleBinSetting(ctx, imp.store.ReadQueries()); err != nil {
			r.RootsErr = errors.Join(r.RootsErr, err)
			binKnown = false
		}
	}
	// The recycle bin is not swept: files there are the user's. Recovery
	// reaches it through the roots each group recorded.
	converted, err := imp.convertLegacyMovieCleanup(ctx, rootFolders, rootsErr, bin, binKnown)
	if err != nil {
		r.Problems = converted.Problems
		return r, err
	}
	report, err := fsjournal.Recover(ctx, imp.store, roots)
	r.Report = report
	r.Problems = converted.Problems
	r.Problems = append(r.Problems, report.Problems...)
	return r, err
}

// ImportDownload validates, probes and imports a completed download for a
// movie as one file journal group: the new file is placed, the files it
// replaces are retired (into the recycle bin when one is set), and a moved
// source is removed, each removal only after the catalog commit and only
// once the new file is verified.
func (imp *Importer) ImportDownload(ctx context.Context, req ImportRequest) (*ImportResult, error) {
	now := imp.cfg.Clock().UTC()
	td := ensureTrackedDownload(req, now)

	if imp.store == nil || imp.prober == nil {
		return nil, fmt.Errorf("%w: store and prober are required", ErrInvalidConfiguration)
	}
	fail := func(title string, err error) (*ImportResult, error) {
		imp.failTrackedDownload(td, now, title, err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}
	block := func(title string, err error) (*ImportResult, error) {
		imp.blockTrackedDownload(td, now, title, err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}
	if req.MovieID <= 0 {
		return fail("Movie not found", fmt.Errorf("%w: %d", ErrMovieNotFound, req.MovieID))
	}

	lock, err := fsjournal.LockMedia(ctx, imp.store, fsjournal.Movie(req.MovieID))
	if err != nil {
		return fail("Import canceled", err)
	}
	defer lock.Unlock()

	movieRow, err := imp.store.ReadQueries().GetMovie(ctx, req.MovieID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fail("Movie not found", fmt.Errorf("%w: %d", ErrMovieNotFound, req.MovieID))
		}
		return fail("Database read failed", fmt.Errorf("get movie %d: %w", req.MovieID, err))
	}
	movie := movieFromSQLC(movieRow)

	roots, err := imp.effectiveRootFolders(ctx)
	if err != nil {
		return fail("Root folder lookup failed", err)
	}
	movieDir, matchedRoot, err := imp.resolveMovieDestinationDir(movie, roots)
	if err != nil {
		return block("Invalid destination root", err)
	}
	if err := ensureNoSymlinkBelowRoot(roots, imp.movieFolderPath(movie, roots)); err != nil {
		return block("Invalid destination root", err)
	}
	if hasDotDotSegment(req.SourcePath) {
		return block("Path traversal rejected", fmt.Errorf("%w: '..' segment in source path %q", ErrPathTraversal, req.SourcePath))
	}
	mappedSource := req.SourcePath
	if !req.SourcePathIsLocal {
		mappings, err := imp.effectiveMappings(ctx)
		if err != nil {
			return fail("Path mapping lookup failed", err)
		}
		mappedSource = ApplyRemotePathMappings(req.Host, req.SourcePath, mappings)
	}
	allowedDirs := req.AllowedDownloadDirs
	if len(allowedDirs) == 0 {
		allowedDirs = imp.cfg.AllowedDownloadDirs
	}
	resolvedSource, matchedDownloadDir, err := EnsureContainedInAny(allowedDirs, mappedSource)
	if err != nil {
		return block("Source path outside allowed download directories", err)
	}
	if err := ensureNoSymlinkBelowRoot(allowedDirs, mappedSource); err != nil {
		return block("Source path outside allowed download directories", err)
	}

	j := imp.journal(roots, allowedDirs, []string{matchedDownloadDir})
	settled, err := j.Settle(ctx, lock)
	if err != nil {
		return block("Unfinished file operations", err)
	}
	if err := imp.checkLegacyCleanupConverted(ctx, movie.ID); err != nil {
		return block("Unconverted legacy cleanup", err)
	}

	// A download is already imported when a committed group placed the
	// video it holds now, or placed and then removed it, and that file or a
	// verified successor is still in the catalog.
	if done, mf, err := imp.importedFrom(ctx, movie, matchedDownloadDir, resolvedSource, now); errors.Is(err, errUnaccountedBeside) {
		return block("Import blocked", err)
	} else if err != nil {
		return fail("Database read failed", err)
	} else if done != nil {
		res := &ImportResult{
			AlreadyImported: true,
			Transfer:        TransferResult{ModeUsed: imp.selectTransferMode(req), AlreadyPresent: true},
			TrackedDownload: td,
			Kept:            refused(settled.Problems),
			MovieFile:       mf,
			DestinationPath: mf.Path,
		}
		if err := transitionToImported(td, now); err != nil {
			return &ImportResult{TrackedDownload: td}, err
		}
		warnKept(td, res.Kept)
		return res, nil
	}

	if err := transitionToImporting(td, now); err != nil {
		return &ImportResult{TrackedDownload: td}, err
	}

	scan, err := scanDownload(
		ctx,
		imp.prober,
		matchedDownloadDir,
		resolvedSource,
		movie.Runtime,
		imp.cfg.ReadinessAge,
		imp.cfg.SampleMinDuration,
		now,
	)
	candidates := scan.Videos
	if err != nil {
		if errors.Is(err, ErrDownloadNotReady) || errors.Is(err, ErrNoVideoFiles) || errors.Is(err, ErrSampleOnly) || errors.Is(err, ErrPathTraversal) || errors.Is(err, ErrPathOutsideAllowedRoot) {
			return block("Import blocked", err)
		}
		return fail("Scan download failed", err)
	}
	primary := candidates[0]
	// An import made before the journal left no receipt; its hard link in
	// the catalog still proves it.
	if mf, ok, err := imp.catalogedHardLinkOf(ctx, movie.ID, primary.Path); err != nil {
		return fail("Database read failed", err)
	} else if ok {
		if err := transitionToImported(td, now); err != nil {
			return &ImportResult{TrackedDownload: td}, err
		}
		warnKept(td, refused(settled.Problems))
		return &ImportResult{
			AlreadyImported: true,
			Transfer:        TransferResult{ModeUsed: imp.selectTransferMode(req), AlreadyPresent: true},
			TrackedDownload: td,
			Kept:            refused(settled.Problems),
			MovieFile:       mf,
			DestinationPath: mf.Path,
		}, nil
	}

	movieForBuild := movie
	movieForBuild.Path = movieDir
	newMovieFile := imp.buildMovieFileMetadata(movie, req, resolvedSource, primary, now)

	var matchedCFs []domain.CustomFormat
	if len(imp.cfg.CustomFormats) > 0 {
		cfInput := customformat.NewInputFromMovieFile(movieForBuild, newMovieFile)
		if matched, cerr := customformat.Calculate(imp.cfg.CustomFormats, cfInput); cerr == nil {
			matchedCFs = matched
		}
	}

	rawDestPath := imp.builder.BuildFilePath(movieForBuild, newMovieFile, filepath.Ext(primary.Path), matchedCFs)
	if strings.TrimSpace(rawDestPath) == "" || hasDotDotSegment(rawDestPath) {
		return block("Invalid destination path", fmt.Errorf("%w: invalid organized destination path %q", ErrPathTraversal, rawDestPath))
	}
	destPath, err := ensureContainedNonSymlinkLeaf(matchedRoot, rawDestPath)
	if err != nil {
		return block("Destination path escapes root folder", err)
	}
	if err := ensureNoSymlinkBelowRoot([]string{matchedRoot}, rawDestPath); err != nil {
		return block("Destination path escapes root folder", err)
	}
	if _, err := os.Lstat(movieDir); err == nil {
		if _, err := ensureContainedNonSymlinkLeaf(movieDir, destPath); err != nil {
			return block("Destination path escapes movie folder", err)
		}
	}
	relPath, err := filepath.Rel(movieDir, destPath)
	if err != nil {
		return fail("Compute relative path failed", fmt.Errorf("relative path: %w", err))
	}
	newMovieFile.Path = destPath
	newMovieFile.RelativePath = filepath.ToSlash(relPath)

	existingRows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movie.ID)
	if err != nil {
		return fail("Database read failed", fmt.Errorf("list existing movie files: %w", err))
	}
	// A pre-journal backup beside a row's path may be that row's only copy;
	// replacing the row would lose what ties the backup to it (I6).
	for _, row := range existingRows {
		p := storedRowPath(row.Path, row.RelativePath, movieDir)
		if p == "" {
			continue
		}
		backups, err := findRecoveryBackups(p)
		if err != nil {
			return fail("Legacy backup check failed", fmt.Errorf("look for legacy backups of %q: %w", p, err))
		}
		if len(backups) > 0 {
			return block("Pre-journal backup pending", fmt.Errorf("%w: %q is a pre-journal backup of movie file %d (%q); resolve it before importing", ErrLegacyCleanupPending, backups[0].path, row.ID, p))
		}
	}

	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return block("Unfinished file operations", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = g.Close(context.WithoutCancel(ctx))
		}
	}()

	mode := imp.selectTransferMode(req)
	placeMode := fsjournal.PlaceLink
	if mode == TransferModeCopy {
		placeMode = fsjournal.PlaceCopy
	}
	g.Place(primary.Path, destPath, placeMode)
	var recycle []fsjournal.OpOption
	if bin := strings.TrimSpace(imp.cfg.RecycleBinPath); bin != "" && len(existingRows) > 0 {
		// The bin is a configured root; the journal never creates a root,
		// so the bin and the entries that name it are made durable here,
		// before a committed group can depend on them.
		if err := mkdirAllSynced(imp.fsys(), bin); err != nil {
			return fail("Recycle bin unavailable", fmt.Errorf("create recycle bin: %w", err))
		}
		recycle = append(recycle, fsjournal.RecycleTo(bin))
	}
	kept := map[string]struct{}{destPath: {}}
	// orphans are the subtitles of each replaced video. They are removed
	// only once that video's retirement has finished.
	orphans := make(map[string][]string)
	for _, row := range existingRows {
		oldPath, err := storedRowPathChecked(row.Path, row.RelativePath, movieDir)
		if err != nil {
			return block("Prepare replaced file cleanup blocked", fmt.Errorf("refusing to remove old file outside movie folder: %w", err))
		}
		if oldPath == "" {
			continue
		}
		leafOld, err := ensureContainedNonSymlinkLeaf(movieDir, oldPath)
		if err == nil {
			_, err = ensureContainedNonSymlinkLeaf(matchedRoot, leafOld)
		}
		if err != nil {
			return block("Prepare replaced file cleanup blocked", fmt.Errorf("refusing to remove old file outside movie folder: %w", err))
		}
		// A file already gone needs no retirement; its stale row is still
		// replaced at commit.
		if _, err := os.Lstat(leafOld); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return fail("Prepare replaced file cleanup failed", fmt.Errorf("inspect replaced file %q: %w", leafOld, err))
		}
		g.Retire(leafOld, destPath, recycle...)
		if leafOld != destPath && len(recycle) == 0 && !hasCommittedSameDirStem(leafOld, kept, destPath) {
			if subs := orphanedSubtitles(leafOld, destPath); len(subs) > 0 {
				orphans[leafOld] = subs
			}
		}
	}
	if mode == TransferModeMove {
		g.RemoveSource(primary.Path, destPath)
	}
	// The videos the import does not take stay: rejecting a video proves
	// nothing about whether it may go. The group records them, and the
	// job's other files, as it leaves them, so a retry can tell what is left
	// of this job from a file that arrived since.
	for _, path := range besidePrimary(scan) {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			g.Leave(path)
		}
	}

	if err := g.Intend(ctx); err != nil {
		return fail("File transfer failed", err)
	}
	if err := g.Apply(ctx); err != nil {
		return fail("File transfer failed", err)
	}
	verifiedInfo, err := imp.prober.Probe(ctx, destPath)
	if err != nil {
		return fail("Post-transfer verification failed", fmt.Errorf("verify placed file: %w", err))
	}
	newMovieFile.MediaInfo = verifiedInfo
	transfer := TransferResult{ModeUsed: mode}
	for _, p := range g.Placed() {
		if p.Kind == fsjournal.KindPlace && p.Identity.SysID != "" {
			if info, err := os.Lstat(primary.Path); err == nil && !p.Identity.Describes(info) {
				transfer.FallbackCopied = placeMode == fsjournal.PlaceLink
				transfer.ModeUsed = TransferModeCopy
			}
		}
	}

	var created domain.MovieFile
	commit, err := imp.movieImportCommit(ctx, movie, newMovieFile, existingRows, req, primary.Path, destPath, now, &created)
	if err != nil {
		return fail("Database commit failed", err)
	}
	if err := g.Commit(ctx, commit); err != nil {
		return fail("Database commit failed", err)
	}
	committed = true

	report, finishErr := g.Finish(ctx)
	if finishErr == nil {
		finishErr = sourceKept(report.Problems)
	}
	if finishErr == nil {
		var retired []string
		for _, r := range g.Removed() {
			if r.Kind == fsjournal.KindRetire {
				retired = append(retired, r.Path)
			}
		}
		// The import is done; a subtitle that could not be removed is only
		// reported. A crash before this point leaves the subtitles behind.
		subReport, err := imp.removeOrphanedSubtitles(ctx, j, lock, orphans, retired)
		report.Problems = append(report.Problems, subReport.Problems...)
		if err != nil {
			report.Problems = append(report.Problems, fsjournal.Problem{Kind: fsjournal.KindRemove, Path: movieDir, Reason: "subtitles of the replaced file were kept: " + err.Error()})
		}
	}
	res := &ImportResult{
		MovieFile:       created,
		DestinationPath: destPath,
		Transfer:        transfer,
		TrackedDownload: td,
		Kept:            refused(settled.Problems, report.Problems),
	}
	for _, r := range g.Removed() {
		if r.Kind != fsjournal.KindRetire {
			continue
		}
		res.ReplacedFiles = append(res.ReplacedFiles, r.Path)
		if r.RecycledTo != "" {
			res.RecycledFiles = append(res.RecycledFiles, r.RecycledTo)
		}
	}
	if finishErr != nil {
		// The import committed; its unfinished removals are retried by the
		// next import or rescan of this movie and at startup.
		imp.blockTrackedDownload(td, now, "Post-commit cleanup failed", finishErr.Error())
	}
	if finishErr != nil {
		warnKept(td, res.Kept)
		return res, finishErr
	}
	if err := transitionToImported(td, now); err != nil {
		return &ImportResult{TrackedDownload: td}, err
	}
	// The transition clears status messages, so kept files are reported
	// after it.
	warnKept(td, res.Kept)
	return res, nil
}

// sourceKept returns an error when the journal kept a source it was to
// remove: the file there is not the one imported, so the download is not
// done and the client must not delete it.
func sourceKept(problems []fsjournal.Problem) error {
	for _, p := range problems {
		if p.Kind == fsjournal.KindRemoveSource && !p.Retry {
			return fmt.Errorf("download kept: %s", p)
		}
	}
	return nil
}

func warnKept(td *domain.TrackedDownload, kept []fsjournal.Problem) {
	for _, p := range kept {
		td.Warn("File kept", p.String())
	}
}

// orphanedSubtitles lists the subtitle files of the replaced video that
// the replacement at dest will not own. Only regular files are listed; a
// symlinked subtitle is left alone.
func orphanedSubtitles(replaced, dest string) []string {
	destStem := strings.TrimSuffix(filepath.Base(dest), filepath.Ext(dest))
	oldStem := strings.TrimSuffix(filepath.Base(replaced), filepath.Ext(replaced))
	var out []string
	for _, sub := range subtitle.ScanVideoSubtitles(replaced, nil, subtitle.Settings{}) {
		if sub.Embedded || sub.Path == "" {
			continue
		}
		if info, err := os.Lstat(sub.Path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		// The replacement does not exist yet, so the scan cannot see that a
		// longer name of it owns this subtitle.
		subStem := strings.TrimSuffix(filepath.Base(sub.Path), filepath.Ext(sub.Path))
		// Lengths are compared case-folded, as the scanner compares stems.
		if filepath.Dir(sub.Path) == filepath.Dir(dest) && len(strings.ToLower(destStem)) > len(strings.ToLower(oldStem)) && ownsSidecar(destStem, subStem) {
			continue
		}
		out = append(out, sub.Path)
	}
	return out
}

// ownsSidecar reports whether a sidecar named subStem belongs to a video
// named videoStem: the same name, or that name followed by a dot.
func ownsSidecar(videoStem, subStem string) bool {
	v, s := strings.ToLower(videoStem), strings.ToLower(subStem)
	return s == v || strings.HasPrefix(s, v+".")
}

// removeOrphanedSubtitles removes, in a group of its own, the subtitles of
// each replaced video whose retirement finished. Subtitles of a video the
// journal kept stay with it.
func (imp *Importer) removeOrphanedSubtitles(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, orphans map[string][]string, retired []string) (fsjournal.Report, error) {
	var subs []string
	for _, video := range retired {
		for _, sub := range orphans[video] {
			if info, err := os.Lstat(sub); err == nil && info.Mode().IsRegular() {
				subs = append(subs, sub)
			}
		}
	}
	if len(subs) == 0 {
		return fsjournal.Report{}, nil
	}
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return fsjournal.Report{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = g.Close(context.WithoutCancel(ctx))
		}
	}()
	for _, sub := range subs {
		g.Remove(sub)
	}
	if err := g.Intend(ctx); err != nil {
		return fsjournal.Report{}, err
	}
	if err := g.Apply(ctx); err != nil {
		return fsjournal.Report{}, err
	}
	if err := g.Commit(ctx, nil); err != nil {
		return fsjournal.Report{}, err
	}
	committed = true
	return g.Finish(ctx)
}

// refused lists the problems for files the journal kept; a step it will
// retry is not a kept file.
func refused(reports ...[]fsjournal.Problem) []fsjournal.Problem {
	var out []fsjournal.Problem
	for _, problems := range reports {
		for _, p := range problems {
			if !p.Retry {
				out = append(out, p)
			}
		}
	}
	return out
}

// importedFrom returns the committed placement the download at source
// already went through, and the catalog entry that still holds its file. The
// download's current primary video must be the file that placement took, as
// it is now; when every other file there is not one that placement's
// group left, unchanged, the download holds files no import accounts for
// and importedFrom fails with errUnaccountedBeside. With no video taken, a placement whose group removed the
// source counts only when every file still there is one that group left,
// unchanged: the client may delete the download whole. The placed file must
// still be in the catalog, at its own path or renamed, or have been replaced
// by a committed successor that is; otherwise the download is imported again.
// errUnaccountedBeside reports a download whose video was imported but
// that holds files beside it the import did not leave.
var errUnaccountedBeside = errors.New("download holds files beside an imported video that its import did not leave")

func (imp *Importer) importedFrom(ctx context.Context, movie domain.Movie, downloadDir, source string, now time.Time) (*fsjournal.ImportedSource, domain.MovieFile, error) {
	movieID := movie.ID
	placed, err := fsjournal.ImportedSources(ctx, imp.store.ReadQueries(), fsjournal.Movie(movieID))
	if err != nil {
		return nil, domain.MovieFile{}, fmt.Errorf("list committed imports: %w", err)
	}
	if len(placed) == 0 {
		return nil, domain.MovieFile{}, nil
	}
	source = filepath.Clean(source)
	primary, primaryInfo, left, settled, err := imp.currentPrimaryVideo(ctx, movie, downloadDir, source, now)
	if err != nil || !settled {
		return nil, domain.MovieFile{}, err
	}
	var done *fsjournal.ImportedSource
	for i := len(placed) - 1; i >= 0 && done == nil; i-- {
		p := placed[i]
		if primary != "" {
			if p.Src == primary && p.SrcID.Describes(primaryInfo) {
				ok, err := stillPlacedContent(ctx, p, primary, primaryInfo)
				if err != nil {
					return nil, domain.MovieFile{}, err
				}
				if !ok {
					continue
				}
				if ok, err := leftByGroup(ctx, p, left); err != nil {
					return nil, domain.MovieFile{}, err
				} else if !ok {
					return nil, domain.MovieFile{}, fmt.Errorf("%w: %q", errUnaccountedBeside, primary)
				}
				done = &p
			}
			continue
		}
		if !p.Removed || (p.Src != source && !isWithinDir(source, p.Src)) {
			continue
		}
		if ok, err := leftByGroup(ctx, p, left); err != nil || !ok {
			if err != nil {
				return nil, domain.MovieFile{}, err
			}
			continue
		}
		switch _, err := os.Lstat(p.Src); {
		case errors.Is(err, fs.ErrNotExist):
			done = &p
		case err != nil:
			return nil, domain.MovieFile{}, fmt.Errorf("inspect imported source %q: %w", p.Src, err)
		}
	}
	if done == nil {
		return nil, domain.MovieFile{}, nil
	}
	rows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return nil, domain.MovieFile{}, err
	}
	for _, row := range rows {
		info, err := os.Lstat(row.Path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, domain.MovieFile{}, fmt.Errorf("inspect library file %q: %w", row.Path, err)
		}
		if !done.DstID.Describes(info) && !slices.ContainsFunc(done.Successors, func(id fsjournal.Identity) bool { return id.Describes(info) }) {
			continue
		}
		mf, err := movieFileFromSQLC(row)
		if err != nil {
			return nil, domain.MovieFile{}, err
		}
		return done, mf, nil
	}
	return nil, domain.MovieFile{}, nil
}

// catalogedHardLinkOf returns the movie's catalog entry whose file is the
// same inode as the download file at path.
func (imp *Importer) catalogedHardLinkOf(ctx context.Context, movieID int64, path string) (domain.MovieFile, bool, error) {
	srcInfo, err := os.Lstat(path)
	if err != nil {
		return domain.MovieFile{}, false, fmt.Errorf("inspect download file %q: %w", path, err)
	}
	rows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return domain.MovieFile{}, false, err
	}
	for _, row := range rows {
		info, err := os.Lstat(row.Path)
		if err != nil || !info.Mode().IsRegular() || !os.SameFile(srcInfo, info) {
			continue
		}
		mf, err := movieFileFromSQLC(row)
		return mf, err == nil, err
	}
	return domain.MovieFile{}, false, nil
}

// stillPlacedContent reports whether the download file at path still holds
// what the placement p took. A hard link is the library file itself, so its
// metadata is enough; a copy must hash to the digest recorded when it was
// copied, since a client may rewrite a file in place and restore its size
// and mtime. A copy without a recorded digest proves nothing.
func stillPlacedContent(ctx context.Context, p fsjournal.ImportedSource, path string, info fs.FileInfo) (bool, error) {
	if p.DstID.SysID != "" && p.DstID.SysID == p.SrcID.SysID {
		return true, nil
	}
	ok, err := p.DstID.HoldsContent(ctx, path, info)
	if err != nil {
		return false, fmt.Errorf("verify download %q against its import: %w", path, err)
	}
	return ok, nil
}

// currentPrimaryVideo returns the video an import of source would take
// first, chosen as the import chooses it, or "" when source holds no video
// at all. left names every other file there. settled is false while a video
// is still being written.
func (imp *Importer) currentPrimaryVideo(ctx context.Context, movie domain.Movie, downloadDir, source string, now time.Time) (path string, info fs.FileInfo, left []string, settled bool, err error) {
	scan, err := scanDownload(ctx, imp.prober, downloadDir, source, movie.Runtime, imp.cfg.ReadinessAge, imp.cfg.SampleMinDuration, now)
	switch {
	case errors.Is(err, ErrSourceNotFound):
		return "", nil, nil, true, nil
	case errors.Is(err, ErrNoVideoFiles), errors.Is(err, ErrSampleOnly):
		return "", nil, leftFiles(scan), true, nil
	case errors.Is(err, ErrDownloadNotReady):
		return "", nil, nil, false, nil
	case err != nil:
		return "", nil, nil, false, fmt.Errorf("scan download %q: %w", source, err)
	}
	primary := scan.Videos[0].Path
	info, err = os.Lstat(primary)
	if err != nil {
		return "", nil, nil, false, fmt.Errorf("inspect download file %q: %w", primary, err)
	}
	return primary, info, besidePrimary(scan), true, nil
}

// besidePrimary lists what an import of scan leaves beside the video it
// takes: the other videos it accepted and every file leftFiles names.
func besidePrimary(scan DownloadScanResult) []string {
	var others []string
	for _, v := range scan.Videos[min(1, len(scan.Videos)):] {
		others = append(others, v.Path)
	}
	return append(others, leftFiles(scan)...)
}

// leftFiles lists what an import of scan takes nothing from: the videos
// it rejected, the files it does not take for videos and those it passed
// over.
func leftFiles(scan DownloadScanResult) []string {
	left := slices.Concat(scan.NonVideoFiles, scan.PassedOver)
	for _, s := range scan.SkippedSamples {
		left = append(left, s.Path)
	}
	return left
}

// leftByGroup reports whether every path in left is a file the group of p
// recorded as left, still as it was then: the same file, holding the same
// bytes. A video that arrived since, or was rewritten, belongs to no receipt.
func leftByGroup(ctx context.Context, p fsjournal.ImportedSource, left []string) (bool, error) {
	for _, path := range left {
		i := slices.IndexFunc(p.Left, func(l fsjournal.LeftFile) bool { return l.Path == filepath.Clean(path) })
		if i < 0 {
			return false, nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return false, fmt.Errorf("inspect left file %q: %w", path, err)
		}
		if !p.Left[i].ID.Describes(info) {
			return false, nil
		}
		ok, err := p.Left[i].ID.HoldsContent(ctx, path, info)
		if err != nil {
			return false, fmt.Errorf("verify left file %q: %w", path, err)
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func (imp *Importer) fsys() fsjournal.FS {
	if imp.cfg.FS == nil {
		return fsjournal.OS{}
	}
	return imp.cfg.FS
}

// mkdirAllSynced creates dir and its missing ancestors, syncing the parent
// of each one it creates and of dir itself, so the whole path survives a
// crash. Ancestors that exist are walked without following a symlink once
// the nearest existing one is resolved; an existing dir may itself be a
// symlink, which is resolved once.
func mkdirAllSynced(fsys fsjournal.FS, dir string) error {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("%q is not an absolute path", dir)
	}
	var missing []string
	existing := dir
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if filepath.Dir(existing) == existing {
			return fmt.Errorf("no existing ancestor of %q", dir)
		}
		missing = append([]string{filepath.Base(existing)}, missing...)
		existing = filepath.Dir(existing)
	}
	if len(missing) == 0 {
		// The configured directory exists; it may itself be a symlink, as
		// a root may. Make the entry naming its target durable.
		if dir, err := filepath.EvalSymlinks(dir); err != nil {
			return err
		} else if dir == "/" {
			return nil
		} else {
			missing = []string{filepath.Base(dir)}
			existing = filepath.Dir(dir)
		}
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return err
	}
	d, err := fsys.OpenDir(resolved, ".")
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	for _, name := range missing {
		if err := d.Mkdir(name, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := d.Sync(); err != nil {
			return fmt.Errorf("sync %q: %w", d.Name(), err)
		}
		next, err := d.OpenDir(name)
		if err != nil {
			return err
		}
		_ = d.Close()
		d = next
	}
	return nil
}

// journal returns a file journal over the importer's filesystem that may
// change files under roots and the recycle bin.
func (imp *Importer) journal(roots ...[]string) *fsjournal.Journal {
	fsys := imp.fsys()
	var all []string
	for _, r := range roots {
		all = append(all, r...)
	}
	if bin := strings.TrimSpace(imp.cfg.RecycleBinPath); bin != "" {
		all = append(all, bin)
	}
	return fsjournal.New(imp.store, fsys, fsjournal.WithRoots(all...), fsjournal.WithClock(imp.cfg.Clock))
}

// RescanMovie reconciles a movie's directory on disk with SQLite movie_files,
// discovering new video files, lazily probing missing MediaInfo, and removing vanished DB entries.
func (imp *Importer) RescanMovie(ctx context.Context, movieID int64) (*RescanResult, error) {
	if imp.store == nil || imp.prober == nil {
		return nil, fmt.Errorf("%w: store and prober are required", ErrInvalidConfiguration)
	}
	if movieID <= 0 {
		return nil, fmt.Errorf("%w: %d", ErrMovieNotFound, movieID)
	}
	lock, err := fsjournal.LockMedia(ctx, imp.store, fsjournal.Movie(movieID))
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	now := imp.cfg.Clock().UTC()

	movieRow, err := imp.store.ReadQueries().GetMovie(ctx, movieID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %d", ErrMovieNotFound, movieID)
		}
		return nil, fmt.Errorf("get movie %d: %w", movieID, err)
	}
	movie := movieFromSQLC(movieRow)

	roots, err := imp.effectiveRootFolders(ctx)
	if err != nil {
		return nil, err
	}
	movieDir, _, err := imp.resolveMovieDestinationDir(movie, roots)
	if err != nil {
		return nil, err
	}

	existingRows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return nil, fmt.Errorf("list movie files: %w", err)
	}

	// Finish any interrupted import first, so no half-applied group is
	// mistaken for library content.
	if _, err := imp.journal(roots).Settle(ctx, lock); err != nil {
		return nil, err
	}
	if err := imp.checkLegacyCleanupConverted(ctx, movieID); err != nil {
		return nil, err
	}

	diskFiles := make(map[string]os.FileInfo)
	if _, statErr := os.Stat(movieDir); statErr == nil {
		walkErr := filepath.WalkDir(movieDir, func(entryPath string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			resolved, cerr := EnsureContained(movieDir, entryPath)
			if cerr != nil {
				return cerr
			}
			if d.IsDir() {
				if fsjournal.IsHoldDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), fsjournal.TempFileSuffix) || !IsVideoFile(resolved) {
				return nil
			}
			info, serr := os.Stat(resolved)
			if serr != nil {
				return serr
			}
			diskFiles[filepath.Clean(resolved)] = info
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("stat movie dir %q: %w", movieDir, statErr)
	}

	seenDisk := make(map[string]bool)
	var toDelete []int64
	var toUpdate []domain.MovieFile
	var toCreate []domain.MovieFile
	var kept []fsjournal.Problem

	for _, row := range existingRows {
		existingPath := storedRowPath(row.Path, row.RelativePath, movieDir)
		// A pre-journal backup beside the row's path means an old import
		// stopped half way: the row's file may be the backup, and the file
		// at the name an uncommitted replacement. Neither is touched, nor is
		// the row; the user is told (I6).
		if existingPath != "" {
			backups, berr := findRecoveryBackups(existingPath)
			if berr != nil {
				return nil, fmt.Errorf("look for legacy backups of %q: %w", existingPath, berr)
			}
			if len(backups) > 0 {
				if resolved, err := EnsureContained(movieDir, existingPath); err == nil {
					seenDisk[filepath.Clean(resolved)] = true
				}
				for _, b := range backups {
					kept = append(kept, fsjournal.Problem{Path: b.path, Reason: fmt.Sprintf("pre-journal backup of %q (movie file %d); left for the user", existingPath, row.ID)})
				}
				continue
			}
		}
		var info os.FileInfo
		var onDisk bool
		var resolvedExisting string
		if existingPath != "" {
			if resolved, cerr := EnsureContained(movieDir, existingPath); cerr == nil {
				resolvedExisting = resolved
				info, onDisk = diskFiles[filepath.Clean(resolvedExisting)]
				if onDisk {
					seenDisk[filepath.Clean(resolvedExisting)] = true
				}
			}
		}

		if !onDisk {
			toDelete = append(toDelete, row.ID)
			continue
		}

		mf, convErr := movieFileFromSQLC(row)
		if convErr != nil {
			return nil, convErr
		}
		needsProbe := mf.MediaInfo == nil ||
			!row.MediaInfoJson.Valid ||
			strings.TrimSpace(row.MediaInfoJson.String) == "" ||
			mf.MediaInfo.SchemaRevision < mediainfo.CurrentSchemaRevision
		if needsProbe || mf.Size != info.Size() {
			mi, perr := imp.prober.Probe(ctx, resolvedExisting)
			if perr != nil {
				return nil, fmt.Errorf("probe existing movie file %q: %w", resolvedExisting, perr)
			}
			mf.MediaInfo = mi
			mf.Size = info.Size()
			mf.Path = resolvedExisting
			if rel, rerr := filepath.Rel(movieDir, resolvedExisting); rerr == nil {
				mf.RelativePath = filepath.ToSlash(rel)
			}
			toUpdate = append(toUpdate, mf)
		}
	}

	for diskPath, info := range diskFiles {
		if seenDisk[diskPath] {
			continue
		}
		mi, perr := imp.prober.Probe(ctx, diskPath)
		if perr != nil {
			return nil, fmt.Errorf("probe discovered movie file %q: %w", diskPath, perr)
		}
		rel, rerr := filepath.Rel(movieDir, diskPath)
		if rerr != nil {
			return nil, rerr
		}
		mf := parseMetadataForFile(movie.ID, diskPath, rel, info.Size(), mi, now)
		toCreate = append(toCreate, mf)
	}

	result := &RescanResult{
		MovieID: movieID,
		Removed: append([]int64(nil), toDelete...),
		Kept:    kept,
	}

	if len(toDelete) == 0 && len(toUpdate) == 0 && len(toCreate) == 0 {
		return result, nil
	}

	err = imp.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range toDelete {
			if derr := q.DeleteMovieFile(ctx, id); derr != nil {
				return fmt.Errorf("delete vanished movie file %d: %w", id, derr)
			}
		}
		for _, mf := range toUpdate {
			params, perr := updateMovieFileParams(mf)
			if perr != nil {
				return perr
			}
			updated, uerr := q.UpdateMovieFile(ctx, params)
			if uerr != nil {
				return fmt.Errorf("update movie file %d: %w", mf.ID, uerr)
			}
			umf, convErr := movieFileFromSQLC(updated)
			if convErr != nil {
				return convErr
			}
			result.Updated = append(result.Updated, umf)
		}
		for _, mf := range toCreate {
			params, perr := createMovieFileParams(mf)
			if perr != nil {
				return perr
			}
			created, cerr := q.CreateMovieFile(ctx, params)
			if cerr != nil {
				return fmt.Errorf("create discovered movie file %q: %w", mf.Path, cerr)
			}
			cmf, convErr := movieFileFromSQLC(created)
			if convErr != nil {
				return convErr
			}
			result.Added = append(result.Added, cmf)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (imp *Importer) selectTransferMode(req ImportRequest) TransferMode {
	if req.TransferMode != "" {
		return req.TransferMode
	}
	if req.Protocol == domain.ProtocolUsenet && req.CanMoveFiles {
		return TransferModeMove
	}
	if imp.cfg.HardlinkEnabled && req.Protocol != domain.ProtocolUsenet {
		return TransferModeHardlink
	}
	if req.CanMoveFiles {
		return TransferModeMove
	}
	return TransferModeCopy
}

func (imp *Importer) effectiveRootFolders(ctx context.Context) ([]string, error) {
	rows, err := imp.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	seen := make(map[string]struct{})
	var roots []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		cleaned := filepath.Clean(p)
		if _, dup := seen[cleaned]; dup {
			return
		}
		seen[cleaned] = struct{}{}
		roots = append(roots, cleaned)
	}
	for _, r := range rows {
		add(r.Path)
	}
	for _, p := range imp.cfg.RootFolders {
		add(p)
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("%w: no root folders configured", ErrInvalidConfiguration)
	}
	return roots, nil
}

func (imp *Importer) effectiveMappings(ctx context.Context) ([]domain.RemotePathMapping, error) {
	rows, err := imp.store.ReadQueries().ListRemotePathMappings(ctx)
	if err != nil {
		return nil, fmt.Errorf("list remote path mappings: %w", err)
	}
	out := make([]domain.RemotePathMapping, 0, len(rows)+len(imp.cfg.RemotePathMappings))
	for _, r := range rows {
		out = append(out, domain.RemotePathMapping{
			ID:         r.ID,
			Host:       r.Host,
			RemotePath: r.RemotePath,
			LocalPath:  r.LocalPath,
		})
	}
	out = append(out, imp.cfg.RemotePathMappings...)
	return out, nil
}

// movieFolderPath returns the movie's folder as configured, before any
// symlink is resolved; "" when none can be built.
func (imp *Importer) movieFolderPath(movie domain.Movie, roots []string) string {
	if p := strings.TrimSpace(movie.Path); p != "" {
		return p
	}
	baseRoot := strings.TrimSpace(movie.RootFolderPath)
	if baseRoot == "" && len(roots) > 0 {
		baseRoot = roots[0]
	}
	folder := imp.builder.BuildFolderName(movie)
	if folder == "" {
		return ""
	}
	return filepath.Join(baseRoot, folder)
}

func (imp *Importer) resolveMovieDestinationDir(movie domain.Movie, roots []string) (movieDir string, matchedRoot string, err error) {
	candidatePath := imp.movieFolderPath(movie, roots)
	if candidatePath == "" {
		return "", "", fmt.Errorf("%w: cannot build movie folder for movie %d", ErrInvalidConfiguration, movie.ID)
	}

	if hasDotDotSegment(candidatePath) {
		return "", "", fmt.Errorf("%w: movie path %q", ErrPathTraversal, candidatePath)
	}

	resolvedDir, matchedRoot, err := EnsureContainedInAny(roots, candidatePath)
	if err != nil {
		return "", "", err
	}
	return resolvedDir, matchedRoot, nil
}

func (imp *Importer) buildMovieFileMetadata(
	movie domain.Movie,
	req ImportRequest,
	resolvedSource string,
	cand VideoCandidate,
	now time.Time,
) domain.MovieFile {
	titleParsed := parser.ParseMovieTitle(req.Title)
	fileParsed := parser.ParseMoviePath(cand.Path)

	quality := domain.QualityModel{Quality: domain.QualityUnknown}
	var langs []domain.Language
	var releaseGroup, edition string

	if titleParsed != nil {
		quality = titleParsed.Quality
		langs = titleParsed.Languages
		releaseGroup = titleParsed.ReleaseGroup
		edition = titleParsed.Edition
	}
	if fileParsed != nil {
		if quality.Quality.ID == domain.QualityUnknown.ID {
			quality = fileParsed.Quality
		}
		if len(langs) == 0 {
			langs = fileParsed.Languages
		}
		if releaseGroup == "" {
			releaseGroup = fileParsed.ReleaseGroup
		}
		if edition == "" {
			edition = fileParsed.Edition
		}
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}

	sceneName := strings.TrimSpace(req.Title)
	if sceneName == "" {
		sceneName = strings.TrimSuffix(filepath.Base(cand.Path), filepath.Ext(cand.Path))
	}

	origPath := filepath.Base(cand.Path)
	if resolvedSource != cand.Path {
		if rel, err := filepath.Rel(resolvedSource, cand.Path); err == nil {
			origPath = filepath.ToSlash(rel)
		}
	}

	return domain.MovieFile{
		MovieID:          movie.ID,
		Size:             cand.Size,
		DateAdded:        now,
		OriginalFilePath: origPath,
		SceneName:        sceneName,
		ReleaseGroup:     releaseGroup,
		Edition:          edition,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     req.IndexerFlags,
		MediaInfo:        cand.MediaInfo,
	}
}

func parseMetadataForFile(movieID int64, diskPath, relPath string, size int64, mi *domain.MediaInfo, now time.Time) domain.MovieFile {
	parsed := parser.ParseMoviePath(diskPath)
	quality := domain.QualityModel{Quality: domain.QualityUnknown}
	langs := []domain.Language{domain.LanguageUnknown}
	var releaseGroup, edition string
	if parsed != nil {
		quality = parsed.Quality
		if len(parsed.Languages) > 0 {
			langs = parsed.Languages
		}
		releaseGroup = parsed.ReleaseGroup
		edition = parsed.Edition
	}
	return domain.MovieFile{
		MovieID:      movieID,
		RelativePath: filepath.ToSlash(relPath),
		Path:         diskPath,
		Size:         size,
		DateAdded:    now,
		SceneName:    strings.TrimSuffix(filepath.Base(diskPath), filepath.Ext(diskPath)),
		ReleaseGroup: releaseGroup,
		Edition:      edition,
		Quality:      quality,
		Languages:    langs,
		MediaInfo:    mi,
	}
}

// movieImportCommit returns the catalog writes of an import, which the
// journal runs in its commit transaction: the new movie_files row replaces
// every existing one, and an imported history event is recorded.
func (imp *Importer) movieImportCommit(
	ctx context.Context,
	movie domain.Movie,
	newFile domain.MovieFile,
	existingRows []sqlc.MovieFile,
	req ImportRequest,
	sourceFilePath string,
	destPath string,
	now time.Time,
	created *domain.MovieFile,
) (func(q *sqlc.Queries) error, error) {
	createParams, err := createMovieFileParams(newFile)
	if err != nil {
		return nil, err
	}
	sourceTitle := strings.TrimSpace(req.Title)
	if sourceTitle == "" {
		sourceTitle = newFile.SceneName
	}
	dataMap := map[string]string{
		"droppedPath":  sourceFilePath,
		"importedPath": destPath,
	}
	if req.DownloadClientID > 0 {
		dataMap["downloadClientId"] = strconv.FormatInt(req.DownloadClientID, 10)
	}
	dataBytes, err := json.Marshal(dataMap)
	if err != nil {
		return nil, fmt.Errorf("marshal history data: %w", err)
	}
	return func(q *sqlc.Queries) error {
		row, err := q.CreateMovieFile(ctx, createParams)
		if err != nil {
			return fmt.Errorf("insert movie_files row: %w", err)
		}
		for _, oldRow := range existingRows {
			if err := q.DeleteMovieFile(ctx, oldRow.ID); err != nil {
				return fmt.Errorf("delete superseded movie_files row %d: %w", oldRow.ID, err)
			}
		}
		if _, err := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			MovieID:       sql.NullInt64{Int64: movie.ID, Valid: true},
			SourceTitle:   sourceTitle,
			QualityJson:   createParams.QualityJson,
			LanguagesJson: createParams.LanguagesJson,
			EventType:     string(domain.HistoryEventImported),
			DownloadID:    req.DownloadID,
			DataJson:      string(dataBytes),
			Date:          now.UTC().Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("insert imported history event: %w", err)
		}
		mf, err := movieFileFromSQLC(row)
		if err != nil {
			return err
		}
		*created = mf
		return nil
	}, nil
}

func (imp *Importer) rollbackPlacedFile(destPath, srcPath string, res TransferResult) {
	if res.ModeUsed == TransferModeMove && !res.FallbackCopied {
		_ = imp.cfg.TransferHooks.renameFn()(destPath, srcPath)
		return
	}
	_ = os.Remove(destPath)
}

func (imp *Importer) rollbackSamePathUpgrade(destPath, backupTmp string) error {
	if backupTmp == "" {
		if err := os.Remove(destPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove promoted file %q: %w", destPath, err)
		}
		return nil
	}
	renameFn := imp.cfg.TransferHooks.renameFn()
	if err := renameFn(backupTmp, destPath); err != nil {
		return fmt.Errorf("restore backup %q to %q: %w", backupTmp, destPath, err)
	}
	return nil
}

// reconcileInterruptedBackupWithScanner reconciles a leftover recovery backup against committed DB row
// identity before another upgrade or rescan touches destPath, reusing a per-directory backup index.
// It restores missing or uncommitted originals and disposes backups only when the committed DB row
// has superseded the backed-up row ID and the backup is not tracked by a pendingCleanupKindReplaced
// action (which requires KeepIdentity verification via verifyRetainedCopy).
func (imp *Importer) reconcileInterruptedBackupWithScanner(
	ctx context.Context,
	scanner *recoveryBackupScanner,
	destPath string,
	committedRowID int64,
	matchedRoot string,
	pendingActions []pendingCleanupAction,
) (string, error) {
	backups, err := scanner.find(destPath)
	if err != nil {
		return "", err
	}
	return imp.reconcileInterruptedBackupMatches(ctx, destPath, committedRowID, matchedRoot, backups, pendingActions)
}

func (imp *Importer) reconcileInterruptedBackupMatches(
	ctx context.Context,
	destPath string,
	committedRowID int64,
	matchedRoot string,
	backups []recoveryBackup,
	pendingActions []pendingCleanupAction,
) (string, error) {
	if len(backups) == 0 {
		return "", nil
	}
	if len(backups) > 1 {
		paths := make([]string, 0, len(backups))
		for _, b := range backups {
			paths = append(paths, b.path)
		}
		return "", fmt.Errorf("multiple recovery backups found for %q: %v", destPath, paths)
	}

	cand := backups[0]
	backupInfo, berr := os.Lstat(cand.path)
	if errors.Is(berr, os.ErrNotExist) {
		return "", nil
	}
	if berr != nil {
		return "", fmt.Errorf("lstat recovery backup %q: %w", cand.path, berr)
	}
	if backupInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: recovery backup %q must not be a symlink", ErrPathTraversal, cand.path)
	}
	if !backupInfo.Mode().IsRegular() {
		return "", fmt.Errorf("recovery backup %q is not a regular file (mode %s)", cand.path, backupInfo.Mode())
	}

	trackedPending := hasPendingReplacedActionForPath(pendingActions, cand.path)
	if !trackedPending {
		// A backup the journal refused to retire is kept for the user; its
		// row ID proves nothing about whether it may go.
		kept, err := imp.store.ReadQueries().CountRefusedRemovalsOfPath(ctx, filepath.Clean(cand.path))
		if err != nil {
			return "", fmt.Errorf("look up journal refusals of recovery backup %q: %w", cand.path, err)
		}
		trackedPending = kept > 0
	}

	renameFn := imp.cfg.TransferHooks.renameFn()
	destInfo, derr := os.Lstat(destPath)
	if errors.Is(derr, os.ErrNotExist) {
		if trackedPending || (cand.hasRowID && cand.rowID != committedRowID) {
			return "", fmt.Errorf("cannot restore recovery backup %q (row %d) over missing committed destination %q (row %d)", cand.path, cand.rowID, destPath, committedRowID)
		}
		if err := renameFn(cand.path, destPath); err != nil {
			return "", fmt.Errorf("restore interrupted backup %q to %q: %w", cand.path, destPath, err)
		}
		return "", nil
	}
	if derr != nil {
		return "", fmt.Errorf("lstat destination %q during backup reconciliation: %w", destPath, derr)
	}
	if destInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: destination %q must not be a symlink during backup reconciliation", ErrPathTraversal, destPath)
	}
	if !destInfo.Mode().IsRegular() {
		return "", fmt.Errorf("destination %q is not a regular file during backup reconciliation (mode %s)", destPath, destInfo.Mode())
	}

	if !cand.hasRowID {
		return "", fmt.Errorf("cannot safely reconcile untagged recovery backup %q for %q without row identity", cand.path, destPath)
	}
	if cand.rowID == committedRowID {
		if trackedPending {
			return "", nil
		}
		if err := renameFn(cand.path, destPath); err != nil {
			return "", fmt.Errorf("restore committed backup %q over uncommitted %q: %w", cand.path, destPath, err)
		}
		return "", nil
	}
	if committedRowID > cand.rowID {
		if trackedPending {
			// Tracked by pendingCleanupKindReplaced: defer disposal to executePendingCleanupAction
			// so KeepIdentity is verified via verifyRetainedCopy before deleting or recycling.
			return "", nil
		}
		return imp.disposeBackedUpFile(ctx, cand.path, destPath, matchedRoot)
	}

	return "", fmt.Errorf("cannot safely reconcile recovery backup %q (row %d) for %q against committed row %d", cand.path, cand.rowID, destPath, committedRowID)
}

func (imp *Importer) disposeBackedUpFile(ctx context.Context, backupPath, logicalOrigPath, matchedRoot string) (string, error) {
	if strings.TrimSpace(imp.cfg.RecycleBinPath) != "" {
		return moveFileToRecycleBin(ctx, backupPath, logicalOrigPath, matchedRoot, imp.cfg.RecycleBinPath, imp.cfg.TransferHooks)
	}
	if err := imp.cfg.TransferHooks.removeFn()(backupPath); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("remove replaced backup file %q: %w", backupPath, err)
	}
	return "", nil
}

func historyRowClientID(dataJSON string) (int64, bool) {
	if strings.TrimSpace(dataJSON) == "" {
		return 0, false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(dataJSON), &m); err != nil {
		return 0, false
	}
	raw, ok := m["downloadClientId"]
	if !ok || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case string:
		id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || id <= 0 {
			return 0, false
		}
		return id, true
	case float64:
		if v > 0 && v == float64(int64(v)) {
			return int64(v), true
		}
	}
	return 0, false
}

func historyHasOtherClientOwnership(rows []sqlc.History, clientID int64) bool {
	if clientID <= 0 {
		return false
	}
	for _, h := range rows {
		if rowCID, ok := historyRowClientID(h.DataJson); ok && rowCID != clientID {
			return true
		}
	}
	return false
}

func historyRowMatchesClient(dataJSON string, clientID int64, hasOtherClientOwnership bool) bool {
	if clientID <= 0 {
		return true
	}
	if rowCID, ok := historyRowClientID(dataJSON); ok {
		return rowCID == clientID
	}
	return !hasOtherClientOwnership
}

func moveFileToRecycleBin(ctx context.Context, srcPath, logicalOrigPath, rootFolder, recycleBinDir string, hooks TransferHooks) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	srcInfo, err := os.Lstat(srcPath)
	if err != nil {
		return "", fmt.Errorf("inspect recycle source %q: %w", srcPath, err)
	}
	if !srcInfo.Mode().IsRegular() {
		return "", fmt.Errorf("recycle source %q is not a regular file (mode %s)", srcPath, srcInfo.Mode())
	}
	if err := os.MkdirAll(recycleBinDir, 0o750); err != nil {
		return "", fmt.Errorf("create recycle bin dir %q: %w", recycleBinDir, err)
	}
	realRoot, err := resolveBaseDir(rootFolder)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(realRoot, logicalOrigPath)
	if err != nil {
		return "", fmt.Errorf("compute recycle bin relative path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q is outside %q", ErrPathOutsideAllowedRoot, logicalOrigPath, realRoot)
	}

	rawRecycleDest := filepath.Join(recycleBinDir, rel)
	recycleDest, err := EnsureContained(recycleBinDir, rawRecycleDest)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(recycleDest), 0o750); err != nil {
		return "", fmt.Errorf("create recycle bin subdir: %w", err)
	}

	// If an earlier copy exists in recycle bin at the exact path, suffix with timestamp.
	if _, serr := os.Lstat(recycleDest); serr == nil {
		ext := filepath.Ext(recycleDest)
		stem := strings.TrimSuffix(recycleDest, ext)
		recycleDest = suffixedPathForDest(stem, fmt.Sprintf(".%d%s", time.Now().UTC().UnixNano(), ext))
	}

	var srcIdentity fileIdentity
	transferHooks := hooks
	rename := hooks.renameFn()
	transferHooks.Rename = func(from, to string) error {
		if from != srcPath {
			return rename(from, to)
		}
		if err := verifyFileSnapshot(srcPath, srcInfo); err != nil {
			return fmt.Errorf("recheck recycle source %q: %w", srcPath, err)
		}
		err := rename(from, to)
		if isEXDEV(err) {
			var identityErr error
			srcIdentity, identityErr = captureFileIdentityFromSnapshot(ctx, srcPath, srcInfo)
			if identityErr != nil {
				return fmt.Errorf("inspect cross-device recycle source %q: %w", srcPath, identityErr)
			}
		}
		return err
	}
	transferRes, err := TransferFile(ctx, srcPath, recycleDest, TransferModeMove, transferHooks)
	if err != nil {
		return "", fmt.Errorf("move %q to recycle bin: %w", srcPath, err)
	}
	if transferRes.FallbackCopied {
		destInfo, derr := os.Lstat(recycleDest)
		if derr != nil {
			return "", fmt.Errorf("verify recycle copy %q before removing %q: %w", recycleDest, srcPath, derr)
		}
		if !destInfo.Mode().IsRegular() {
			return "", fmt.Errorf("verify recycle copy %q before removing %q: non-regular mode %s", recycleDest, srcPath, destInfo.Mode())
		}
		destHash, derr := computeFileContentHash(ctx, recycleDest, destInfo)
		if derr != nil {
			return "", fmt.Errorf("verify recycle copy %q before removing %q: %w", recycleDest, srcPath, derr)
		}
		if destHash != srcIdentity.ContentHash {
			return "", fmt.Errorf("verify recycle copy %q before removing %q: contents differ from the original", recycleDest, srcPath)
		}
		srcInfo, serr := os.Lstat(srcPath)
		if errors.Is(serr, os.ErrNotExist) {
			return recycleDest, nil
		}
		if serr != nil {
			// Preserve recycleDest because we cannot confirm srcPath still holds the original file.
			return "", fmt.Errorf("lstat recycle source %q after copy (preserved recycle copy %q): %w", srcPath, recycleDest, serr)
		}
		matched, merr := srcIdentity.matchesFile(ctx, srcPath, srcInfo)
		if merr != nil {
			// Preserve recycleDest because we cannot confirm srcPath still holds the original file.
			return "", fmt.Errorf("verify recycle source %q after copy (preserved recycle copy %q): %w", srcPath, recycleDest, merr)
		}
		if !matched {
			// srcPath was concurrently replaced after being copied; preserve recycleDest as the
			// only surviving copy of the original file and refuse to remove the replacement at srcPath.
			return "", fmt.Errorf("refusing to remove %q after cross-device recycle copy (preserved recycle copy %q): source identity changed", srcPath, recycleDest)
		}
		action := newPendingCleanupAction(pendingCleanupKindSource, "", 0, nil, srcPath, recycleDest, srcIdentity)
		if err := removeVerifiedSource(ctx, action, srcPath, srcInfo, false, recycleDest, destInfo, hooks); err != nil {
			cause := fmt.Errorf("remove %q after cross-device recycle copy: %w", srcPath, err)
			// Roll back the duplicate only when the original is back in place and
			// there is no unresolved held entry. Otherwise preserve the copy.
			if _, holdErr := os.Lstat(action.sourceHoldPath(srcPath)); !errors.Is(holdErr, os.ErrNotExist) {
				return "", fmt.Errorf("preserved recycle copy %q: %w", recycleDest, cause)
			}
			if originalMatches, matchErr := srcIdentity.matchesFile(ctx, srcPath, srcInfo); matchErr == nil && originalMatches {
				copyID := fileIdentity{
					Size: destInfo.Size(), ModTimeUnix: destInfo.ModTime().UnixNano(), ContentHash: destHash,
				}
				rollback := newPendingCleanupAction(pendingCleanupKindSource, "", 0, nil, recycleDest, srcPath, copyID)
				if rollbackErr := removeVerifiedSource(ctx, rollback, recycleDest, destInfo, false, srcPath, srcInfo, TransferHooks{}); rollbackErr != nil {
					return "", errors.Join(cause, fmt.Errorf("roll back recycle copy %q: %w", recycleDest, rollbackErr))
				}
				return "", cause
			}
			return "", fmt.Errorf("preserved recycle copy %q: %w", recycleDest, cause)
		}
	}
	return recycleDest, nil
}

// storedRowPathChecked resolves a DB media file row's stored path verbatim (without trimming
// whitespace from valid filenames), rejecting ".." traversal or absolute relativePath values
// before joining against baseDir.
func storedRowPathChecked(storedPath, relativePath, baseDir string) (string, error) {
	if storedPath != "" && filepath.Clean(storedPath) != "." {
		if hasDotDotSegment(storedPath) {
			return "", fmt.Errorf("%w: '..' segment in stored path %q", ErrPathTraversal, storedPath)
		}
		return storedPath, nil
	}
	if relativePath != "" && filepath.Clean(relativePath) != "." {
		if hasDotDotSegment(relativePath) || filepath.IsAbs(filepath.FromSlash(relativePath)) {
			return "", fmt.Errorf("%w: invalid stored relative path %q", ErrPathTraversal, relativePath)
		}
		return filepath.Join(baseDir, filepath.FromSlash(relativePath)), nil
	}
	return "", nil
}

// storedRowPath resolves a DB media file row's stored path verbatim (without trimming whitespace
// from valid filenames), falling back to relativePath under baseDir when storedPath is empty or
// cleans to ".". Invalid traversal relative paths return "".
func storedRowPath(storedPath, relativePath, baseDir string) string {
	p, err := storedRowPathChecked(storedPath, relativePath, baseDir)
	if err != nil {
		return ""
	}
	return p
}

func ensureTrackedDownload(req ImportRequest, now time.Time) *domain.TrackedDownload {
	if req.TrackedDownload != nil {
		return req.TrackedDownload
	}
	id := req.DownloadID
	if strings.TrimSpace(id) == "" {
		id = fmt.Sprintf("import-%d", now.UnixNano())
	}
	protocol := req.Protocol
	if !protocol.Valid() {
		protocol = domain.ProtocolUnknown
	}
	td := domain.NewTrackedDownload(id, req.DownloadClientID, req.Title, protocol, now)
	td.OutputPath = req.SourcePath
	if req.MovieID > 0 {
		mid := req.MovieID
		td.MovieID = &mid
	}
	return &td
}

func transitionToImporting(td *domain.TrackedDownload, now time.Time) error {
	if td == nil {
		return nil
	}
	switch td.State {
	case domain.TrackedDownloadStateQueued, domain.TrackedDownloadStateDownloading:
		if err := td.Transition(domain.TrackedDownloadStateImportPending); err != nil {
			return err
		}
		if err := td.Transition(domain.TrackedDownloadStateImporting); err != nil {
			return err
		}
	case domain.TrackedDownloadStateImportPending, domain.TrackedDownloadStateImportBlocked:
		if err := td.Transition(domain.TrackedDownloadStateImporting); err != nil {
			return err
		}
	case domain.TrackedDownloadStateImporting:
		// Already in importing state.
	default:
		return fmt.Errorf("%w: cannot enter importing from %q", domain.ErrInvalidStateTransition, td.State)
	}
	td.UpdatedAt = now.UTC()
	return nil
}

func transitionToImported(td *domain.TrackedDownload, now time.Time) error {
	if td == nil {
		return nil
	}
	switch td.State {
	case domain.TrackedDownloadStateImported:
		td.UpdatedAt = now.UTC()
		return nil
	case domain.TrackedDownloadStateQueued, domain.TrackedDownloadStateDownloading:
		if err := td.Transition(domain.TrackedDownloadStateImportPending); err != nil {
			return err
		}
		if err := td.Transition(domain.TrackedDownloadStateImporting); err != nil {
			return err
		}
	case domain.TrackedDownloadStateImportPending, domain.TrackedDownloadStateImportBlocked:
		if err := td.Transition(domain.TrackedDownloadStateImporting); err != nil {
			return err
		}
	}
	if err := td.Transition(domain.TrackedDownloadStateImported); err != nil {
		return err
	}
	td.UpdatedAt = now.UTC()
	return nil
}

func (imp *Importer) blockTrackedDownload(td *domain.TrackedDownload, now time.Time, title, msg string) {
	if td == nil {
		return
	}
	if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
		_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
	}
	td.Warn(title, msg)
	td.UpdatedAt = now.UTC()
}

func (imp *Importer) failTrackedDownload(td *domain.TrackedDownload, now time.Time, title, msg string) {
	if td == nil {
		return
	}
	if td.State != domain.TrackedDownloadStateFailed && !td.State.IsTerminal() {
		_ = td.Transition(domain.TrackedDownloadStateFailed)
	}
	td.SetError(title, msg)
	td.UpdatedAt = now.UTC()
}

func createMovieFileParams(mf domain.MovieFile) (sqlc.CreateMovieFileParams, error) {
	qualBytes, err := json.Marshal(mf.Quality)
	if err != nil {
		return sqlc.CreateMovieFileParams{}, fmt.Errorf("marshal quality JSON: %w", err)
	}
	langBytes, err := json.Marshal(mf.Languages)
	if err != nil {
		return sqlc.CreateMovieFileParams{}, fmt.Errorf("marshal languages JSON: %w", err)
	}
	var miNull sql.NullString
	if mf.MediaInfo != nil {
		miBytes, err := json.Marshal(mf.MediaInfo)
		if err != nil {
			return sqlc.CreateMovieFileParams{}, fmt.Errorf("marshal media_info JSON: %w", err)
		}
		miNull = sql.NullString{String: string(miBytes), Valid: true}
	}
	return sqlc.CreateMovieFileParams{
		MovieID:          mf.MovieID,
		RelativePath:     mf.RelativePath,
		Path:             mf.Path,
		Size:             mf.Size,
		DateAdded:        mf.DateAdded.UTC().Format(time.RFC3339Nano),
		OriginalFilePath: mf.OriginalFilePath,
		SceneName:        mf.SceneName,
		ReleaseGroup:     mf.ReleaseGroup,
		Edition:          mf.Edition,
		QualityJson:      string(qualBytes),
		LanguagesJson:    string(langBytes),
		IndexerFlags:     int64(mf.IndexerFlags),
		MediaInfoJson:    miNull,
	}, nil
}

func updateMovieFileParams(mf domain.MovieFile) (sqlc.UpdateMovieFileParams, error) {
	qualBytes, err := json.Marshal(mf.Quality)
	if err != nil {
		return sqlc.UpdateMovieFileParams{}, fmt.Errorf("marshal quality JSON: %w", err)
	}
	langBytes, err := json.Marshal(mf.Languages)
	if err != nil {
		return sqlc.UpdateMovieFileParams{}, fmt.Errorf("marshal languages JSON: %w", err)
	}
	var miNull sql.NullString
	if mf.MediaInfo != nil {
		miBytes, err := json.Marshal(mf.MediaInfo)
		if err != nil {
			return sqlc.UpdateMovieFileParams{}, fmt.Errorf("marshal media_info JSON: %w", err)
		}
		miNull = sql.NullString{String: string(miBytes), Valid: true}
	}
	return sqlc.UpdateMovieFileParams{
		RelativePath:     mf.RelativePath,
		Path:             mf.Path,
		Size:             mf.Size,
		OriginalFilePath: mf.OriginalFilePath,
		SceneName:        mf.SceneName,
		ReleaseGroup:     mf.ReleaseGroup,
		Edition:          mf.Edition,
		QualityJson:      string(qualBytes),
		LanguagesJson:    string(langBytes),
		IndexerFlags:     int64(mf.IndexerFlags),
		MediaInfoJson:    miNull,
		ID:               mf.ID,
	}, nil
}

func movieFromSQLC(row sqlc.Movie) domain.Movie {
	var col *domain.Collection
	if row.CollectionTmdbID.Valid {
		col = &domain.Collection{
			TMDBID: int(row.CollectionTmdbID.Int64),
			Title:  row.CollectionTitle,
		}
	}
	return domain.Movie{
		ID:                  row.ID,
		TMDBID:              int(row.TmdbID),
		IMDbID:              row.ImdbID,
		Title:               row.Title,
		OriginalTitle:       row.OriginalTitle,
		SortTitle:           row.SortTitle,
		CleanTitle:          row.CleanTitle,
		Year:                int(row.Year),
		Runtime:             int(row.Runtime),
		Status:              domain.MovieStatus(row.Status),
		MinimumAvailability: domain.MovieStatus(row.MinimumAvailability),
		Monitored:           row.Monitored != 0,
		Path:                row.Path,
		RootFolderPath:      row.RootFolderPath,
		QualityProfileID:    row.QualityProfileID,
		Collection:          col,
	}
}

func movieFileFromSQLC(row sqlc.MovieFile) (domain.MovieFile, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		if err := json.Unmarshal([]byte(row.QualityJson), &quality); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal quality JSON for movie_file %d: %w", row.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(row.LanguagesJson), &langs); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal languages JSON for movie_file %d: %w", row.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if row.MediaInfoJson.Valid && strings.TrimSpace(row.MediaInfoJson.String) != "" {
		var decoded domain.MediaInfo
		if err := json.Unmarshal([]byte(row.MediaInfoJson.String), &decoded); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal media_info JSON for movie_file %d: %w", row.ID, err)
		}
		mi = &decoded
	}
	addedAt, _ := time.Parse(time.RFC3339Nano, row.DateAdded)
	return domain.MovieFile{
		ID:               row.ID,
		MovieID:          row.MovieID,
		RelativePath:     row.RelativePath,
		Path:             row.Path,
		Size:             row.Size,
		DateAdded:        addedAt,
		OriginalFilePath: row.OriginalFilePath,
		SceneName:        row.SceneName,
		ReleaseGroup:     row.ReleaseGroup,
		Edition:          row.Edition,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(row.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}
