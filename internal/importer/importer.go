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
	"syscall"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/jobs"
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
	// FS is the filesystem imports run on through the file journal; nil is
	// the real one.
	FS fsjournal.FS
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
	// JobID is the download job the import is for, 0 for none. Its file
	// operations name it, and its commit moves it to imported.
	JobID int64
	// CheckReplacement, when set, decides whether the download may be
	// placed as the movie's file, given the file the import would catalog.
	// It runs only for a new placement, after the download was not found
	// already imported and before any file changes; its error blocks the
	// import and is returned as is.
	CheckReplacement func(ctx context.Context, candidate domain.MovieFile) error
	// CheckPlacement, when set, decides whether the import may place the
	// video at its destination, given the bytes it would place there and
	// how. It runs only for a placement: after the download was not found
	// already imported, once the destination is known and is not already
	// the video, and before any file changes, with the size the scan found;
	// its error there blocks the import and is returned as is. Every copy,
	// asked for or made because the filesystem cannot link or move, is then
	// checked again, in copy mode with the size the journal recorded,
	// before it starts and after the journal may have prepared the
	// destination: its error there blocks the import, rolls back what was
	// placed, and is returned wrapped, with any rollback error joined.
	CheckPlacement func(ctx context.Context, p Placement) error
}

// Placement is a video an import would place: its source and size, its
// destination, and the transfer the import would use.
type Placement struct {
	Source      string
	Size        int64
	Destination string
	Mode        TransferMode
}

// placementRefused is a CheckPlacement error that stopped a copy.
type placementRefused struct{ err error }

func (e placementRefused) Error() string { return e.err.Error() }
func (e placementRefused) Unwrap() error { return e.err }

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
	// Kept lists the files the journal refused to remove or restore when
	// the rescan finished the movie's interrupted groups, and the catalog
	// rows it left alone because a pre-journal backup of their file exists;
	// the user decides what to do with them.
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
	cfg.RecycleBinPath = AbsUncleaned(strings.TrimSpace(cfg.RecycleBinPath))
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
	// RecycleBinErr is set when a media management setting naming a
	// recycle bin could not be read; legacy cleanup that needs that bin
	// is kept.
	RecycleBinErr error
}

// RecoverAtStartup is the single recovery step serving runs before the
// scheduler starts: it converts cleanup that movie imports left before they
// ran on the file journal, finishes interrupted journal groups (including
// their recycle operations, through the roots each group recorded),
// removes stale temp files from the data directory and every root folder,
// and then settles the subtitle transfers planned before the journal.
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
	bins := imp.recycleBins(ctx)
	r.RecycleBinErr = bins.err()
	// The recycle bin is not swept: files there are the user's. Recovery
	// reaches it through the roots each group recorded.
	converted, err := imp.convertLegacyCleanup(ctx, rootFolders, rootsErr, bins)
	if err == nil {
		var moves fsjournal.Report
		moves, err = imp.convertLegacyMovieMoves(ctx, rootFolders)
		addSettled(&converted, moves)
	}
	if err != nil {
		r.Problems = converted.Problems
		r.RolledBack, r.RolledForward = converted.RolledBack, converted.RolledForward
		return r, err
	}
	// The importer's filesystem: the real one when serving, the machine a
	// test fakes (separate devices, say) otherwise.
	report, err := fsjournal.New(imp.store, imp.fsys(), fsjournal.WithRoots(roots...)).Recover(ctx)
	r.Report = report
	r.RolledBack += converted.RolledBack
	r.RolledForward += converted.RolledForward
	r.Problems = converted.Problems
	r.Problems = append(r.Problems, report.Problems...)
	if err != nil {
		return r, err
	}
	// Only once recovery has rolled back what never committed is a subtitle
	// at a planned transfer's destination known to be installed.
	sidecars, err := imp.convertLegacyPendingSidecars(ctx)
	r.Problems = append(r.Problems, sidecars.Problems...)
	return r, err
}

// ImportDownload validates, probes and imports a completed download for a
// movie as one file journal group: the new file is placed, the files it
// replaces are retired (into the recycle bin when one is set), and a moved
// source is removed, each removal only after the catalog commit and only
// once the new file is verified.
func (imp *Importer) ImportDownload(ctx context.Context, req ImportRequest) (result *ImportResult, retErr error) {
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

	roots, seriesRoots, err := imp.movieRootFolders(ctx)
	if err != nil {
		return fail("Root folder lookup failed", err)
	}
	movieDir, matchedRoot, err := imp.resolveMovieDestinationDir(movie, roots, seriesRoots)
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
		return block("Unfinished file operations", settleFailed(settled, err))
	}
	if err := imp.checkLegacyCleanupConverted(ctx, fsjournal.Movie(movie.ID)); err != nil {
		return block("Unconverted legacy cleanup", err)
	}

	// A download is already imported when a committed group placed the
	// video it holds now, or placed and then removed it, and that file or a
	// verified successor is still in the catalog.
	// One scan serves both the receipt check and the import.
	scan, scanErr := imp.scanMovieDownload(ctx, movie, matchedDownloadDir, resolvedSource, now)
	if done, mf, err := imp.importedFrom(ctx, movie.ID, resolvedSource, scan, scanErr); errors.Is(err, errUnaccountedBeside) {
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

	candidates := scan.Videos
	if err := scanErr; err != nil {
		if errors.Is(err, ErrDownloadNotReady) || errors.Is(err, ErrNoVideoFiles) || errors.Is(err, ErrSampleOnly) || errors.Is(err, ErrPathTraversal) || errors.Is(err, ErrPathOutsideAllowedRoot) {
			return block("Import blocked", err)
		}
		return fail("Scan download failed", err)
	}
	primary := candidates[0]
	existingRows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movie.ID)
	if err != nil {
		return fail("Database read failed", fmt.Errorf("list existing movie files: %w", err))
	}
	// A pre-journal backup beside a row's path may be that row's only copy:
	// replacing the row would lose what ties the backup to it, and a hard
	// link at the row's path may be an uncommitted replacement, not the
	// row's file (I6).
	backupsOf := make(recoveryBackups)
	for _, row := range existingRows {
		p := storedRowPath(row.Path, row.RelativePath, movieDir)
		if p == "" {
			continue
		}
		backups, err := backupsOf.of(p)
		if err != nil {
			return fail("Legacy backup check failed", fmt.Errorf("look for legacy backups of %q: %w", p, err))
		}
		if len(backups) > 0 {
			return block("Pre-journal backup pending", fmt.Errorf("%w: %q is a pre-journal backup of movie file %d (%q); resolve it before importing", ErrLegacyCleanupPending, backups[0].path, row.ID, p))
		}
	}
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
	if req.CheckReplacement != nil {
		if err := req.CheckReplacement(ctx, newMovieFile); err != nil {
			return block("Import blocked", err)
		}
	}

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
	// Naming may put the file below the movie's folder in a root registered
	// for series: the file itself is classified, as its folder was.
	if _, _, err := EnsureContainedInMovieRoots(roots, seriesRoots, destPath); err != nil {
		return block("Invalid destination root", err)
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

	mode := imp.selectTransferMode(req)
	// A destination that already is the download's file, linked there by
	// hand, is adopted: the group never placed it, so no rollback removes
	// it, and only the catalog changes for it. A copy is asked for to keep
	// the library apart from the download, so copy mode adopts nothing.
	adopted := false
	if mode != TransferModeCopy {
		if dinfo, err := os.Lstat(destPath); err == nil && dinfo.Mode().IsRegular() {
			if sinfo, err := os.Lstat(primary.Path); err == nil && os.SameFile(sinfo, dinfo) {
				adopted = true
			}
		}
	}
	if !adopted && req.CheckPlacement != nil {
		if err := req.CheckPlacement(ctx, Placement{Source: primary.Path, Size: primary.Size, Destination: destPath, Mode: mode}); err != nil {
			return block("Import blocked", err)
		}
	}

	g, err := j.Begin(ctx, lock, req.JobID)
	if err != nil {
		return block("Unfinished file operations", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		// What the rollback kept, or left to retry, is reported now: a
		// refused step is closed, so no later settle reports it again.
		report, closeErr := g.Close(context.WithoutCancel(ctx))
		kept := refused(report.Problems)
		if result != nil {
			result.Kept = append(result.Kept, kept...)
		}
		warnKept(td, kept)
		if closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("roll back the import: %w", closeErr))
		}
		// A failed job persists only its error, so what the rollback kept
		// is named there too.
		for _, p := range kept {
			retErr = errors.Join(retErr, fmt.Errorf("the rollback kept %s", p))
		}
	}()

	placeMode := fsjournal.PlaceLink
	if mode == TransferModeCopy {
		placeMode = fsjournal.PlaceCopy
	}
	ops := 0
	if !adopted {
		var placeOpts []fsjournal.OpOption
		if req.CheckPlacement != nil {
			// A copy, asked for or made because the filesystem cannot
			// link, places the whole video: it is checked as one before it
			// starts, at the size the journal recorded and will copy.
			placeOpts = append(placeOpts, fsjournal.BeforeCopy(func(ctx context.Context, size int64) error {
				if err := req.CheckPlacement(ctx, Placement{Source: primary.Path, Size: size, Destination: destPath, Mode: TransferModeCopy}); err != nil {
					return placementRefused{err}
				}
				return nil
			}))
		}
		g.Place(primary.Path, destPath, placeMode, placeOpts...)
		ops++
	}
	var recycle []fsjournal.OpOption
	if bin := strings.TrimSpace(imp.cfg.RecycleBinPath); bin != "" && len(existingRows) > 0 {
		// The bin is a configured root; the journal never creates a root,
		// so the bin and the entries that name it are made durable here,
		// before a committed group can depend on them.
		if err := MkdirAllSynced(imp.fsys(), bin); err != nil {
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
		ops++
		if leafOld != destPath && len(recycle) == 0 && !hasCommittedSameDirStem(leafOld, kept, destPath) {
			if subs := orphanedSubtitles(leafOld, destPath); len(subs) > 0 {
				orphans[leafOld] = subs
			}
		}
	}
	if mode == TransferModeMove {
		g.RemoveSource(primary.Path, destPath)
		ops++
	}
	// The videos the import does not take stay: rejecting a video proves
	// nothing about whether it may go. The group records them, and the
	// job's other files, as it leaves them, so a retry can tell what is left
	// of this job from a file that arrived since.
	// Leaving a file is no operation: an adoption that only leaves files
	// changes nothing on disk, and its files stay unrecorded.
	for _, path := range besidePrimary(scan) {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			g.Leave(path)
		}
	}

	if ops > 0 {
		if err := g.Intend(ctx); err != nil {
			return fail("File transfer failed", err)
		}
		if err := g.Apply(ctx); err != nil {
			if errors.As(err, new(placementRefused)) {
				return block("Import blocked", err)
			}
			return fail("File transfer failed", err)
		}
	}
	verifiedInfo, err := imp.prober.Probe(ctx, destPath)
	if err != nil {
		return fail("Post-transfer verification failed", fmt.Errorf("verify placed file: %w", err))
	}
	newMovieFile.MediaInfo = verifiedInfo
	transfer := TransferResult{ModeUsed: mode, AlreadyPresent: adopted}
	for _, p := range g.Placed() {
		if p.Kind == fsjournal.KindPlace && p.Identity.SysID != "" {
			if info, err := os.Lstat(primary.Path); err == nil && !p.Identity.Describes(info) {
				transfer.FallbackCopied = placeMode == fsjournal.PlaceLink
				transfer.ModeUsed = TransferModeCopy
			}
		}
	}

	if adopted {
		// Nothing the group did made the adopted link durable: its entry
		// may still be only in memory when the catalog names it.
		if err := syncAdoptedLink(imp.fsys(), primary.Path, destPath); err != nil {
			return fail("File transfer failed", err)
		}
	}

	var created domain.MovieFile
	commit, err := imp.movieImportCommit(ctx, movie, newMovieFile, existingRows, req, primary.Path, destPath, now, &created)
	if err != nil {
		return fail("Database commit failed", err)
	}
	if req.JobID > 0 {
		// The job is imported in the commit that catalogues its file, so no
		// crash leaves an import whose download's removal rests on anything
		// but the job.
		catalogue := commit
		commit = func(q *sqlc.Queries) error {
			if err := catalogue(q); err != nil {
				return err
			}
			_, err := jobs.Transition(ctx, q, req.JobID, domain.DownloadJobImportCommitted, "", now)
			return err
		}
	}
	var report fsjournal.Report
	var finishErr error
	if ops == 0 {
		// Nothing on disk changes: only the catalog does.
		if err := imp.store.WithDurableTx(ctx, commit); err != nil {
			return fail("Database commit failed", err)
		}
		committed = true
		// The group never intended anything; closing it only frees the lock.
		_, _ = g.Close(ctx)
	} else {
		if err := g.Commit(ctx, commit); err != nil {
			return fail("Database commit failed", err)
		}
		committed = true
		report, finishErr = g.Finish(ctx)
	}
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
		imp.blockTrackedDownload(td, now, PostCommitCleanupFailed, finishErr.Error())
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
// named videoStem: the same name, or that name followed by a dot, compared
// with the simple case folding sidecar association uses.
func ownsSidecar(videoStem, subStem string) bool {
	_, ok := TrimCaseFoldStemPrefix(subStem, videoStem)
	return ok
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

// settleFailed is the error of a Settle that failed, with every file it
// refused before it failed: those ops are closed, so no later settle
// reports them again.
func settleFailed(report fsjournal.Report, err error) error {
	errs := []error{err}
	for _, p := range refused(report.Problems) {
		errs = append(errs, fmt.Errorf("kept %s", p))
	}
	return errors.Join(errs...)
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
// by a committed successor that is, holding its recorded bytes while the
// download still holds a copy; otherwise the download is imported again.
// errUnaccountedBeside reports a download whose video was imported but
// that holds files beside it the import did not leave.
var errUnaccountedBeside = errors.New("download holds files beside an imported video that its import did not leave")

func (imp *Importer) importedFrom(ctx context.Context, movieID int64, source string, scan DownloadScanResult, scanErr error) (*fsjournal.ImportedSource, domain.MovieFile, error) {
	placed, err := fsjournal.ImportedSources(ctx, imp.store.ReadQueries(), fsjournal.Movie(movieID))
	if err != nil {
		return nil, domain.MovieFile{}, fmt.Errorf("list committed imports: %w", err)
	}
	// Removal-only receipts prove only a download whose video is gone, so
	// they are read only when they could be used.
	var legacy []fsjournal.ImportedSource
	legacyRead := false
	readLegacy := func() error {
		if legacyRead {
			return nil
		}
		legacyRead = true
		var err error
		if legacy, err = legacyMovedSources(ctx, imp.store.ReadQueries(), movieID); err != nil {
			return fmt.Errorf("list adopted source removals: %w", err)
		}
		return nil
	}
	if len(placed) == 0 {
		if err := readLegacy(); err != nil {
			return nil, domain.MovieFile{}, err
		}
		if len(legacy) == 0 {
			return nil, domain.MovieFile{}, nil
		}
	}
	source = filepath.Clean(source)
	primary, primaryInfo, left, settled, err := currentPrimaryVideo(source, scan, scanErr)
	if err != nil || !settled {
		return nil, domain.MovieFile{}, err
	}
	rows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return nil, domain.MovieFile{}, err
	}
	for i := len(placed) - 1; i >= 0; i-- {
		p := placed[i]
		if primary != "" {
			if p.Src != primary || !p.SrcID.Describes(primaryInfo) {
				continue
			}
			ok, err := stillPlacedContent(ctx, p, primary, primaryInfo)
			if err != nil {
				return nil, domain.MovieFile{}, err
			}
			if !ok {
				continue
			}
			mf, live, err := placedKeeper(ctx, rows, p, primaryInfo)
			if err != nil {
				return nil, domain.MovieFile{}, err
			}
			if ok, err := leftByGroup(ctx, p, left); err != nil {
				return nil, domain.MovieFile{}, err
			} else if !ok {
				if !live {
					// The library lost the file this placement made: the
					// receipt is stale, and a new import may restore it.
					continue
				}
				return nil, domain.MovieFile{}, fmt.Errorf("%w: %q", errUnaccountedBeside, primary)
			}
			if !live {
				return nil, domain.MovieFile{}, nil
			}
			return &p, mf, nil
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
			mf, live, err := placedKeeper(ctx, rows, p, nil)
			if err != nil || !live {
				return nil, domain.MovieFile{}, err
			}
			return &p, mf, nil
		case err != nil:
			return nil, domain.MovieFile{}, fmt.Errorf("inspect imported source %q: %w", p.Src, err)
		}
	}
	// A source removal that placed nothing, as a move made before the
	// journal whose removal startup adopted, or a move that adopted a hard
	// link staged by hand, proves the download only once what is left in
	// it is what the group recorded leaving; an adopted legacy removal
	// recorded nothing, so nothing at all may be left.
	if primary != "" {
		return nil, domain.MovieFile{}, nil
	}
	if err := readLegacy(); err != nil {
		return nil, domain.MovieFile{}, err
	}
	for _, p := range slices.Backward(legacy) {
		if p.Src != source && !isWithinDir(source, p.Src) {
			continue
		}
		if ok, err := leftByGroup(ctx, p, left); err != nil {
			return nil, domain.MovieFile{}, err
		} else if !ok {
			continue
		}
		if _, err := os.Lstat(p.Src); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return nil, domain.MovieFile{}, fmt.Errorf("inspect imported source %q: %w", p.Src, err)
			}
			continue
		}
		mf, live, err := placedKeeper(ctx, rows, p, nil)
		if err != nil {
			return nil, domain.MovieFile{}, err
		}
		if live {
			return &p, mf, nil
		}
	}
	return nil, domain.MovieFile{}, nil
}

// legacyMovedSources lists the finished source removals of committed
// groups that placed nothing: those startup adopted from cleanup recorded
// before the journal, and moves that adopted a hard link staged by hand.
// Each names the download file, the catalogued keeper it was verified
// against, and the files its group recorded leaving.
func legacyMovedSources(ctx context.Context, q *sqlc.Queries, movieID int64) ([]fsjournal.ImportedSource, error) {
	rows, err := q.ListCommittedFileOpsForMedia(ctx, sqlc.ListCommittedFileOpsForMediaParams{MediaType: string(fsjournal.MediaMovie), MediaID: movieID})
	if err != nil {
		return nil, err
	}
	placing := make(map[string]bool)
	for _, row := range rows {
		if fsjournal.Kind(row.Kind) == fsjournal.KindPlace {
			placing[row.GroupID] = true
		}
	}
	// The files each group recorded leaving, loaded once per group.
	left := make(map[string][]fsjournal.LeftFile)
	leftOf := func(group string) ([]fsjournal.LeftFile, error) {
		if files, ok := left[group]; ok {
			return files, nil
		}
		rows, err := q.ListFileOpLeftovers(ctx, group)
		if err != nil {
			return nil, fmt.Errorf("list files group %s left: %w", group, err)
		}
		files := []fsjournal.LeftFile{}
		for _, l := range rows {
			var id fsjournal.Identity
			if err := json.Unmarshal([]byte(l.Identity), &id); err != nil {
				return nil, fmt.Errorf("file %q group %s left: %w", l.Path, group, err)
			}
			files = append(files, fsjournal.LeftFile{Path: filepath.Clean(l.Path), ID: id})
		}
		left[group] = files
		return files, nil
	}
	var out []fsjournal.ImportedSource
	for _, row := range rows {
		if fsjournal.Kind(row.Kind) != fsjournal.KindRemoveSource || row.Status != "done" || placing[row.GroupID] {
			continue
		}
		var srcID, dstID fsjournal.Identity
		if err := json.Unmarshal([]byte(row.SrcIdentity), &srcID); err != nil {
			return nil, fmt.Errorf("op %d source identity: %w", row.ID, err)
		}
		if err := json.Unmarshal([]byte(row.DstIdentity), &dstID); err != nil {
			return nil, fmt.Errorf("op %d keeper identity: %w", row.ID, err)
		}
		files, err := leftOf(row.GroupID)
		if err != nil {
			return nil, err
		}
		out = append(out, fsjournal.ImportedSource{Src: filepath.Clean(row.Src), Dst: row.Dst, SrcID: srcID, DstID: dstID, Removed: true, Left: slices.Clone(files)})
	}
	return out, nil
}

// placedKeeper returns the catalog entry among rows whose file is what the
// placement p made, or a committed successor of it. While the download still
// holds its video, described by primaryInfo, a library file that is not that
// same file must still hold the bytes recorded for it: otherwise removing
// the download could delete the last intact copy.
func placedKeeper(ctx context.Context, rows []sqlc.MovieFile, p fsjournal.ImportedSource, primaryInfo fs.FileInfo) (domain.MovieFile, bool, error) {
	for _, row := range rows {
		info, err := os.Lstat(row.Path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return domain.MovieFile{}, false, fmt.Errorf("inspect library file %q: %w", row.Path, err)
		}
		held := p.DstID
		if !held.Describes(info) {
			i := slices.IndexFunc(p.Successors, func(id fsjournal.Identity) bool { return id.Describes(info) })
			if i < 0 {
				continue
			}
			held = p.Successors[i]
		}
		if primaryInfo != nil && held.ContentHash != "" && !os.SameFile(primaryInfo, info) {
			ok, err := held.HoldsContent(ctx, row.Path, info)
			if err != nil {
				return domain.MovieFile{}, false, fmt.Errorf("verify library file %q: %w", row.Path, err)
			}
			if !ok {
				continue
			}
		}
		mf, err := movieFileFromSQLC(row)
		return mf, err == nil, err
	}
	return domain.MovieFile{}, false, nil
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
// first, from scan and scanErr, what scanning it returned, or "" when source
// holds no video at all. left names every other file there. settled is
// false while a video is still being written.
func currentPrimaryVideo(source string, scan DownloadScanResult, err error) (path string, info fs.FileInfo, left []string, settled bool, _ error) {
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

// scanMovieDownload scans the download at source as a movie import does.
func (imp *Importer) scanMovieDownload(ctx context.Context, movie domain.Movie, downloadDir, source string, now time.Time) (DownloadScanResult, error) {
	return scanDownload(ctx, imp.prober, downloadDir, source, movie.Runtime, imp.cfg.ReadinessAge, imp.cfg.SampleMinDuration, now)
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

// MkdirAllSynced creates dir and its missing ancestors and syncs the
// parent of every directory on its path, created now or by an earlier
// attempt whose sync failed, so the whole path survives a crash. An
// existing ancestor the service cannot read, such as a 0711 parent owned by
// someone else, holds no entry it created and is passed. Ancestors that
// exist are walked without following a symlink once the nearest existing
// one is resolved; an existing dir may itself be a symlink, which is
// resolved once.
func MkdirAllSynced(fsys fsjournal.FS, dir string) error {
	if hasNativeParentStep(dir) {
		// Cleaning it away would create directories below the lexical
		// parent, not below the parent of a symlink before it.
		return fmt.Errorf("%q has a parent step", dir)
	}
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
	existed := len(missing) == 0
	if existed {
		// The configured directory exists; it may itself be a symlink, as
		// a root may. Make the entry naming its target durable.
		if dir, err := filepath.EvalSymlinks(dir); err != nil {
			return err
		} else if info, err := os.Stat(dir); err != nil {
			return err
		} else if !info.IsDir() {
			return &fs.PathError{Op: "open", Path: dir, Err: syscall.ENOTDIR}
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
	if err := mkdirMissingSynced(fsys, resolved, missing, existed); err != nil {
		return err
	}
	for p := resolved; filepath.Dir(p) != p; p = filepath.Dir(p) {
		parent := filepath.Dir(p)
		d, err := fsys.OpenDir(parent, ".")
		if errors.Is(err, fs.ErrPermission) {
			continue
		}
		if err != nil {
			return err
		}
		err = d.Sync()
		_ = d.Close()
		if err != nil && !errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("sync %q: %w", parent, err)
		}
	}
	return nil
}

// mkdirMissingSynced creates the missing chain of directories below the
// existing directory resolved, syncing each parent before and after it
// makes an entry in it. existed reports that the chain is only the final
// directory, which was there already.
func mkdirMissingSynced(fsys fsjournal.FS, resolved string, missing []string, existed bool) error {
	d, err := fsys.OpenDir(resolved, ".")
	if errors.Is(err, fs.ErrPermission) && existed {
		// The directory was there already, named by a parent the service
		// may search but not read: nothing here creates an entry in it,
		// as the journal passes such an ancestor when it flushes a path.
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	// A parent opened only for search cannot be flushed, so an entry made
	// in it would not survive a crash: find that out before making one.
	if err := d.Sync(); err != nil {
		if errors.Is(err, fs.ErrPermission) && existed {
			return nil
		}
		return fmt.Errorf("sync %q: %w", d.Name(), err)
	}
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

// AbsUncleaned returns path as an absolute path: a relative one, such as a
// configured recycle bin or a file path the importer stored as given, is
// below the working directory, as imports and deletes have always taken
// it. It is joined without cleaning, so a parent step in it is still
// refused where it is used rather than resolved lexically, which through
// a symlink before it would name another directory. "" stays "".
func AbsUncleaned(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	wd, err := os.Getwd()
	if err != nil {
		return path
	}
	return wd + string(filepath.Separator) + path
}

// journal returns a file journal over the importer's filesystem that may
// change files under roots and the recycle bin.
func (imp *Importer) journal(roots ...[]string) *fsjournal.Journal {
	fsys := imp.fsys()
	var all []string
	for _, r := range roots {
		all = append(all, r...)
	}
	// A bin New could not make absolute is no root; an upgrade refuses it.
	if bin := strings.TrimSpace(imp.cfg.RecycleBinPath); bin != "" && filepath.IsAbs(bin) {
		all = append(all, bin)
	}
	return fsjournal.New(imp.store, fsys, fsjournal.WithRoots(all...), fsjournal.WithClock(imp.cfg.Clock))
}

// Journal returns a file journal over the importer's filesystem for library
// changes made outside an import. It may change files under roots and under
// the configured recycle bin, if any.
func (imp *Importer) Journal(roots ...string) *fsjournal.Journal {
	return imp.journal(roots)
}

// PostCommitCleanupFailed is the title of a tracked download's message
// saying a committed import's removals did not finish.
const PostCommitCleanupFailed = "Post-commit cleanup failed"

// ErrDownloadNotProven means a download is not proven to be what a
// committed import of its movie took, so it may not be removed.
var ErrDownloadNotProven = errors.New("the download is not proven imported")

// ProveMovieDownload proves, for a caller holding the movie's lock, that the
// download at req.SourcePath is what a committed import of req.MovieID took,
// as ImportDownload would find it already imported: the placed video, or
// the moved one gone, with nothing beside it that the import's group did
// not leave there, and its library file still catalogued. It first finishes
// the movie's unfinished file journal groups, as an import does.
func (imp *Importer) ProveMovieDownload(ctx context.Context, lock *fsjournal.MediaLock, req ImportRequest) error {
	if lock.Media() != fsjournal.Movie(req.MovieID) {
		return fmt.Errorf("prove movie %d download under the lock of %s", req.MovieID, lock.Media())
	}
	movieRow, err := imp.store.ReadQueries().GetMovie(ctx, req.MovieID)
	if err != nil {
		return fmt.Errorf("get movie %d: %w", req.MovieID, err)
	}
	movie := movieFromSQLC(movieRow)
	roots, _, err := imp.movieRootFolders(ctx)
	if err != nil {
		return err
	}
	if hasDotDotSegment(req.SourcePath) {
		return fmt.Errorf("%w: '..' segment in source path %q", ErrPathTraversal, req.SourcePath)
	}
	mappedSource := req.SourcePath
	if !req.SourcePathIsLocal {
		mappings, err := imp.effectiveMappings(ctx)
		if err != nil {
			return err
		}
		mappedSource = ApplyRemotePathMappings(req.Host, req.SourcePath, mappings)
	}
	allowedDirs := req.AllowedDownloadDirs
	if len(allowedDirs) == 0 {
		allowedDirs = imp.cfg.AllowedDownloadDirs
	}
	resolvedSource, matchedDownloadDir, err := EnsureContainedInAny(allowedDirs, mappedSource)
	if err != nil {
		return err
	}
	if err := ensureNoSymlinkBelowRoot(allowedDirs, mappedSource); err != nil {
		return err
	}
	if settled, err := imp.journal(roots, allowedDirs, []string{matchedDownloadDir}).Settle(ctx, lock); err != nil {
		return settleFailed(settled, err)
	}
	if err := imp.checkLegacyCleanupConverted(ctx, fsjournal.Movie(movie.ID)); err != nil {
		return err
	}
	scan, scanErr := imp.scanMovieDownload(ctx, movie, matchedDownloadDir, resolvedSource, imp.cfg.Clock().UTC())
	done, _, err := imp.importedFrom(ctx, movie.ID, resolvedSource, scan, scanErr)
	if err != nil {
		return err
	}
	if done == nil {
		if ok, err := imp.downloadIsCataloguedFile(ctx, movie.ID, resolvedSource, scan, scanErr); err != nil {
			return err
		} else if !ok {
			return ErrDownloadNotProven
		}
	}
	return nil
}

// downloadIsCataloguedFile reports whether the download at source holds
// nothing but its video, and that video is the very file the movie
// catalogues, as an import that adopted a hard link staged by hand leaves
// it. Removing the download then only unlinks a second name of the library
// file. The adoption recorded nothing it left, so any other file keeps the
// download.
//
// The catalogued name must lie outside what the client deletes: not the
// download file itself, nor anywhere inside a download folder.
func (imp *Importer) downloadIsCataloguedFile(ctx context.Context, movieID int64, source string, scan DownloadScanResult, scanErr error) (bool, error) {
	source = filepath.Clean(source)
	primary, primaryInfo, left, settled, err := currentPrimaryVideo(source, scan, scanErr)
	if err != nil || !settled || primary == "" || len(left) > 0 {
		return false, err
	}
	sourceInfo, err := os.Stat(source)
	if err != nil {
		return false, fmt.Errorf("inspect download %q: %w", source, err)
	}
	rows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		info, err := os.Lstat(row.Path)
		if err != nil || !info.Mode().IsRegular() || !os.SameFile(primaryInfo, info) {
			continue
		}
		if outside, err := outsideDownload(source, sourceInfo, row.Path); err != nil || outside {
			return outside, err
		}
	}
	return false, nil
}

// outsideDownload reports whether keeper names a directory entry the
// removal of the download at source leaves. For a single file, a keeper in
// another directory is another entry; in the same directory, both names
// must be listed there as distinct entries, since a file system may fold
// case or Unicode normalization and resolve two spellings to one entry.
// For a folder, no directory above keeper may be the folder or any
// directory inside it, so a library folder that aliases one, as a bind
// mount does, counts as inside. Directories are compared by identity.
func outsideDownload(source string, sourceInfo fs.FileInfo, keeper string) (bool, error) {
	return (&downloadScope{source: source, info: sourceInfo}).leaves(keeper)
}

// downloadScope is what removing the download at source deletes, for
// checking several keepers against it: the directories of a folder
// download are listed once, on first use.
type downloadScope struct {
	source string
	info   fs.FileInfo
	inside []fs.FileInfo
	listed bool
}

// leaves reports whether keeper names a directory entry the removal of the
// download leaves, as outsideDownload does.
func (s *downloadScope) leaves(keeper string) (bool, error) {
	source, sourceInfo := s.source, s.info
	parent, err := filepath.EvalSymlinks(filepath.Dir(keeper))
	if err != nil {
		return false, fmt.Errorf("resolve the directory of %q: %w", keeper, err)
	}
	if !sourceInfo.IsDir() {
		srcParent, err := statDir(filepath.Dir(source))
		if err != nil {
			return false, fmt.Errorf("inspect the directory of %q: %w", source, err)
		}
		keeperParent, err := statDir(parent)
		if err != nil {
			return false, fmt.Errorf("inspect the directory of %q: %w", keeper, err)
		}
		if !os.SameFile(srcParent, keeperParent) {
			return true, nil
		}
		srcName, keeperName := filepath.Base(source), filepath.Base(keeper)
		if srcName == keeperName {
			return false, nil
		}
		entries, err := os.ReadDir(parent)
		if err != nil {
			return false, fmt.Errorf("list %q: %w", parent, err)
		}
		listed := func(name string) bool {
			return slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == name })
		}
		return listed(srcName) && listed(keeperName), nil
	}
	if !s.listed {
		var inside []fs.FileInfo
		if err := filepath.WalkDir(source, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			inside = append(inside, info)
			return nil
		}); err != nil {
			return false, fmt.Errorf("list the directories of %q: %w", source, err)
		}
		s.inside, s.listed = inside, true
	}
	inside := s.inside
	for dir := parent; ; dir = filepath.Dir(dir) {
		info, err := statDir(dir)
		if err != nil {
			return false, fmt.Errorf("inspect %q: %w", dir, err)
		}
		if slices.ContainsFunc(inside, func(d fs.FileInfo) bool { return os.SameFile(info, d) }) {
			return false, nil
		}
		if filepath.Dir(dir) == dir {
			return true, nil
		}
	}
}

// statDir inspects a directory, following symbolic links.
var statDir = os.Stat

// hasNativeParentStep reports whether p has a ".." component between native
// separators; a literal backslash is part of a name on Linux and macOS.
func hasNativeParentStep(p string) bool {
	return slices.Contains(strings.Split(p, string(filepath.Separator)), "..")
}

// syncAdoptedLink makes the adopted link at dst durable, its file and the
// directory entry naming it, and checks it is still the download file at
// src once both are on disk.
func syncAdoptedLink(fsys fsjournal.FS, src, dst string) error {
	d, err := fsys.OpenDir(filepath.Dir(dst), ".")
	if err != nil {
		return fmt.Errorf("open the directory of %q: %w", dst, err)
	}
	defer func() { _ = d.Close() }()
	f, err := d.Open(filepath.Base(dst))
	if err != nil {
		return fmt.Errorf("open adopted file %q: %w", dst, err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync adopted file %q: %w", dst, err)
	}
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync %q: %w", d.Name(), err)
	}
	dinfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("inspect adopted file %q: %w", dst, err)
	}
	if now, err := d.Lstat(filepath.Base(dst)); err != nil {
		return fmt.Errorf("inspect adopted file %q: %w", dst, err)
	} else if id := fsys.SysID(dinfo); id == "" || fsys.SysID(now) != id {
		return fmt.Errorf("adopted file %q was replaced while it was synced", dst)
	}
	if sinfo, err := os.Lstat(src); err != nil {
		return fmt.Errorf("inspect download file %q: %w", src, err)
	} else if fsys.SysID(sinfo) != fsys.SysID(dinfo) {
		return fmt.Errorf("%q is no longer the download file %q", dst, src)
	}
	return nil
}

// RescanMovie reconciles a movie's directory on disk with SQLite movie_files,
// discovering new video files, lazily probing missing MediaInfo, and removing vanished DB entries.
func (imp *Importer) RescanMovie(ctx context.Context, movieID int64) (_ *RescanResult, retErr error) {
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

	roots, seriesRoots, err := imp.movieRootFolders(ctx)
	if err != nil {
		return nil, err
	}
	movieDir, _, err := imp.resolveMovieDestinationDir(movie, roots, seriesRoots)
	if err != nil {
		return nil, err
	}

	existingRows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return nil, fmt.Errorf("list movie files: %w", err)
	}

	// Finish any interrupted import first, so no half-applied group is
	// mistaken for library content.
	settled, err := imp.journal(roots).Settle(ctx, lock)
	if err != nil {
		return nil, settleFailed(settled, err)
	}
	// Settling closed what it refused, so no later rescan reports it: a
	// rescan that fails from here on reports it with its failure.
	defer func() {
		if retErr != nil {
			retErr = settleFailed(settled, retErr)
		}
	}()
	if err := imp.checkLegacyCleanupConverted(ctx, fsjournal.Movie(movieID)); err != nil {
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
			// A series root registered inside the movie's folder is not the
			// movie's: its files are neither the movie's nor gone from it.
			if _, _, rerr := EnsureContainedInMovieRoots(roots, seriesRoots, resolved); errors.Is(rerr, ErrPathOutsideAllowedRoot) {
				return nil
			} else if rerr != nil {
				return rerr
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
	kept := refused(settled.Problems)

	backupsOf := make(recoveryBackups)
	for _, row := range existingRows {
		existingPath := storedRowPath(row.Path, row.RelativePath, movieDir)
		// A pre-journal backup beside the row's path means an old import
		// stopped half way: the row's file may be the backup, and the file
		// at the name an uncommitted replacement. Neither is touched, nor is
		// the row; the user is told (I6).
		if existingPath != "" {
			backups, berr := backupsOf.of(existingPath)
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
				// A row of a file in a series root is classified itself, as
				// its file was, not by its spelling: on a filesystem that
				// ignores case it may name the walk's file in another case.
				if _, _, rerr := EnsureContainedInMovieRoots(roots, seriesRoots, resolvedExisting); errors.Is(rerr, ErrPathOutsideAllowedRoot) {
					continue
				}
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

// movieRootFolders returns, from one read, the root folders a movie may
// live in (every registered root but those registered for series, and the
// configured ones) and the roots registered for series, which
// EnsureContainedInMovieRoots keeps movies out of.
func (imp *Importer) movieRootFolders(ctx context.Context) (movie, series []string, err error) {
	rows, err := imp.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list root folders: %w", err)
	}
	movieRows := rows[:0:0]
	for _, r := range rows {
		if !strings.EqualFold(r.MediaType, string(domain.MediaTypeSeries)) {
			movieRows = append(movieRows, r)
		} else if strings.TrimSpace(r.Path) != "" {
			series = append(series, filepath.Clean(strings.TrimSpace(r.Path)))
		}
	}
	movie, err = imp.rootFoldersOf(movieRows)
	if err != nil {
		return nil, nil, err
	}
	return movie, series, nil
}

func (imp *Importer) effectiveRootFolders(ctx context.Context) ([]string, error) {
	rows, err := imp.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	return imp.rootFoldersOf(rows)
}

// rootFoldersOf is rows' paths with the configured root folders.
func (imp *Importer) rootFoldersOf(rows []sqlc.RootFolder) ([]string, error) {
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
	return MovieFolderPath(imp.builder, movie, roots)
}

// MovieFolderPath is the folder an import puts movie's file in: its stored
// path, or else the folder b names below its root folder, or below the
// first of roots, the movie roots, when it has none. It is empty when b
// names no folder.
func MovieFolderPath(b *organizer.Builder, movie domain.Movie, roots []string) string {
	if p := strings.TrimSpace(movie.Path); p != "" {
		return p
	}
	baseRoot := strings.TrimSpace(movie.RootFolderPath)
	if baseRoot == "" && len(roots) > 0 {
		baseRoot = roots[0]
	}
	folder := b.BuildFolderName(movie)
	if folder == "" {
		return ""
	}
	return filepath.Join(baseRoot, folder)
}

func (imp *Importer) resolveMovieDestinationDir(movie domain.Movie, roots, seriesRoots []string) (movieDir string, matchedRoot string, err error) {
	candidatePath := imp.movieFolderPath(movie, roots)
	if candidatePath == "" {
		return "", "", fmt.Errorf("%w: cannot build movie folder for movie %d", ErrInvalidConfiguration, movie.ID)
	}

	if hasDotDotSegment(candidatePath) {
		return "", "", fmt.Errorf("%w: movie path %q", ErrPathTraversal, candidatePath)
	}

	resolvedDir, matchedRoot, err := EnsureContainedInMovieRoots(roots, seriesRoots, candidatePath)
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

func hasCommittedSameDirStem(removedPath string, committedCleanPaths map[string]struct{}, keepPath string) bool {
	removedClean := filepath.Clean(removedPath)
	removedDir := filepath.Clean(filepath.Dir(removedClean))
	removedStem := strings.TrimSuffix(filepath.Base(removedClean), filepath.Ext(removedClean))

	checkCandidate := func(candidate string) bool {
		if strings.TrimSpace(candidate) == "" {
			return false
		}
		candClean := filepath.Clean(candidate)
		if candClean == removedClean {
			return false
		}
		if filepath.Clean(filepath.Dir(candClean)) != removedDir {
			return false
		}
		candStem := strings.TrimSuffix(filepath.Base(candClean), filepath.Ext(candClean))
		return strings.EqualFold(removedStem, candStem)
	}

	if checkCandidate(keepPath) {
		return true
	}
	for committedPath := range committedCleanPaths {
		if checkCandidate(committedPath) {
			return true
		}
	}
	return false
}
