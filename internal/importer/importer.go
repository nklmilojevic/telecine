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
	TransferHooks       TransferHooks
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
}

// RescanResult captures changes applied by RescanMovie.
type RescanResult struct {
	MovieID int64
	Added   []domain.MovieFile
	Updated []domain.MovieFile
	Removed []int64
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
// scheduler starts: it converts cleanup that movie imports left outside the
// file journal, finishes interrupted journal groups, and removes stale temp
// files from the data directory and every root folder. An error means the
// journal could not be recovered and serving must not start.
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

// ImportDownload validates, probes, transfers, and commits a completed download for a movie.
func (imp *Importer) ImportDownload(ctx context.Context, req ImportRequest) (*ImportResult, error) {
	now := imp.cfg.Clock().UTC()
	td := ensureTrackedDownload(req, now)

	if imp.store == nil || imp.prober == nil {
		return nil, fmt.Errorf("%w: store and prober are required", ErrInvalidConfiguration)
	}

	if req.MovieID <= 0 {
		imp.failTrackedDownload(td, now, "Movie not found", fmt.Sprintf("movie %d not found", req.MovieID))
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("%w: %d", ErrMovieNotFound, req.MovieID)
	}
	lock, lockErr := fsjournal.LockMedia(ctx, imp.store, fsjournal.Movie(req.MovieID))
	if lockErr != nil {
		imp.failTrackedDownload(td, now, "Import canceled", lockErr.Error())
		return &ImportResult{TrackedDownload: td}, lockErr
	}
	defer lock.Unlock()

	movieRow, err := imp.store.ReadQueries().GetMovie(ctx, req.MovieID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			imp.failTrackedDownload(td, now, "Movie not found", fmt.Sprintf("movie %d not found", req.MovieID))
			return &ImportResult{TrackedDownload: td}, fmt.Errorf("%w: %d", ErrMovieNotFound, req.MovieID)
		}
		imp.failTrackedDownload(td, now, "Database read failed", err.Error())
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("get movie %d: %w", req.MovieID, err)
	}
	movie := movieFromSQLC(movieRow)

	// Check DownloadID idempotency before modifying disk or state, while retrying any
	// unfinished post-commit cleanup (recovery backups, replaced files, moved source) so
	// post-commit cleanup failures remain actionable across retries.
	if strings.TrimSpace(req.DownloadID) != "" {
		existingFiles, ferr := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movie.ID)
		if ferr != nil {
			imp.failTrackedDownload(td, now, "Database read failed", ferr.Error())
			return &ImportResult{TrackedDownload: td}, fmt.Errorf("list movie files: %w", ferr)
		}
		historyRows, herr := imp.store.ReadQueries().ListHistoryByDownloadID(ctx, req.DownloadID)
		if herr != nil {
			imp.failTrackedDownload(td, now, "Database read failed", herr.Error())
			return &ImportResult{TrackedDownload: td}, fmt.Errorf("list history by download id: %w", herr)
		}
		hasOtherClient := historyHasOtherClientOwnership(historyRows, req.DownloadClientID)
		var matchedHistory *sqlc.History
		for i := range historyRows {
			h := &historyRows[i]
			if h.EventType == string(domain.HistoryEventImported) && h.MovieID.Valid && h.MovieID.Int64 == movie.ID &&
				historyRowMatchesClient(h.DataJson, req.DownloadClientID, hasOtherClient) {
				matchedHistory = h
				break
			}
		}
		if matchedHistory != nil {
			res := &ImportResult{
				AlreadyImported: true,
				TrackedDownload: td,
			}
			if len(existingFiles) > 0 {
				mf, convErr := movieFileFromSQLC(existingFiles[len(existingFiles)-1])
				if convErr == nil {
					res.MovieFile = mf
					res.DestinationPath = mf.Path
				}
			}
			replaced, recycled, cleanupErr := imp.reconcilePostCommitCleanupOnRetry(ctx, req, movie, existingFiles)
			res.ReplacedFiles = replaced
			res.RecycledFiles = recycled
			if cleanupErr != nil {
				imp.blockTrackedDownload(td, now, "Post-commit cleanup failed", cleanupErr.Error())
				return res, cleanupErr
			}
			if err := transitionToImported(td, now); err != nil {
				return &ImportResult{TrackedDownload: td}, err
			}
			return res, nil
		}
	}

	if err := transitionToImporting(td, now); err != nil {
		return &ImportResult{TrackedDownload: td}, err
	}

	roots, err := imp.effectiveRootFolders(ctx)
	if err != nil {
		imp.failTrackedDownload(td, now, "Root folder lookup failed", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}

	movieDir, matchedRoot, err := imp.resolveMovieDestinationDir(movie, roots)
	if err != nil {
		imp.blockTrackedDownload(td, now, "Invalid destination root", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}

	if hasDotDotSegment(req.SourcePath) {
		err := fmt.Errorf("%w: '..' segment in source path %q", ErrPathTraversal, req.SourcePath)
		imp.blockTrackedDownload(td, now, "Path traversal rejected", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}

	mappedSource := req.SourcePath
	if !req.SourcePathIsLocal {
		mappings, err := imp.effectiveMappings(ctx)
		if err != nil {
			imp.failTrackedDownload(td, now, "Path mapping lookup failed", err.Error())
			return &ImportResult{TrackedDownload: td}, err
		}
		mappedSource = ApplyRemotePathMappings(req.Host, req.SourcePath, mappings)
	}

	allowedDirs := req.AllowedDownloadDirs
	if len(allowedDirs) == 0 {
		allowedDirs = imp.cfg.AllowedDownloadDirs
	}
	resolvedSource, matchedDownloadDir, err := EnsureContainedInAny(allowedDirs, mappedSource)
	if err != nil {
		imp.blockTrackedDownload(td, now, "Source path outside allowed download directories", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}

	// Clean leftover temp files in destination movie directory before attempting import.
	if _, err := CleanupStaleTempFiles(ctx, []string{movieDir}); err != nil {
		imp.failTrackedDownload(td, now, "Cleanup stale temp files failed", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}

	candidates, err := ScanDownloadCandidates(
		ctx,
		imp.prober,
		matchedDownloadDir,
		resolvedSource,
		movie.Runtime,
		imp.cfg.ReadinessAge,
		imp.cfg.SampleMinDuration,
		now,
	)
	if err != nil {
		if strings.TrimSpace(req.DownloadID) == "" && (errors.Is(err, ErrSourceNotFound) || errors.Is(err, ErrNoVideoFiles) || errors.Is(err, ErrSampleOnly)) {
			if manualRes, manualErr, handled := imp.tryReconcileManualMovieCleanup(ctx, req, movie, movieDir, matchedRoot, allowedDirs, resolvedSource, "", td, now); handled {
				return manualRes, manualErr
			}
		}
		if errors.Is(err, ErrDownloadNotReady) || errors.Is(err, ErrNoVideoFiles) || errors.Is(err, ErrSampleOnly) || errors.Is(err, ErrPathTraversal) || errors.Is(err, ErrPathOutsideAllowedRoot) {
			imp.blockTrackedDownload(td, now, "Import blocked", err.Error())
		} else {
			imp.failTrackedDownload(td, now, "Scan download failed", err.Error())
		}
		return &ImportResult{TrackedDownload: td}, err
	}
	primary := candidates[0]

	if strings.TrimSpace(req.DownloadID) == "" {
		if manualRes, manualErr, handled := imp.tryReconcileManualMovieCleanup(ctx, req, movie, movieDir, matchedRoot, allowedDirs, resolvedSource, primary.Path, td, now); handled {
			return manualRes, manualErr
		}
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

	ext := filepath.Ext(primary.Path)
	rawDestPath := imp.builder.BuildFilePath(movieForBuild, newMovieFile, ext, matchedCFs)
	if strings.TrimSpace(rawDestPath) == "" || hasDotDotSegment(rawDestPath) {
		err := fmt.Errorf("%w: invalid organized destination path %q", ErrPathTraversal, rawDestPath)
		imp.blockTrackedDownload(td, now, "Invalid destination path", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}

	// Validate parent containment and reject a symlink at the destination leaf before creating
	// directories or following the leaf symlink during recovery or promotion.
	if _, cerr := ensureContainedNonSymlinkLeaf(matchedRoot, rawDestPath); cerr != nil {
		imp.blockTrackedDownload(td, now, "Destination path escapes root folder", cerr.Error())
		return &ImportResult{TrackedDownload: td}, cerr
	}
	if _, statErr := os.Lstat(movieDir); statErr == nil {
		if _, cerr := ensureContainedNonSymlinkLeaf(movieDir, rawDestPath); cerr != nil {
			imp.blockTrackedDownload(td, now, "Destination path escapes movie folder", cerr.Error())
			return &ImportResult{TrackedDownload: td}, cerr
		}
	}

	if err := os.MkdirAll(filepath.Dir(rawDestPath), 0o750); err != nil {
		imp.failTrackedDownload(td, now, "Create destination directory failed", err.Error())
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("create destination directory: %w", err)
	}

	destPath, err := ensureContainedNonSymlinkLeaf(matchedRoot, rawDestPath)
	if err != nil {
		imp.blockTrackedDownload(td, now, "Destination path escapes root folder", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}
	if _, cerr := ensureContainedNonSymlinkLeaf(movieDir, rawDestPath); cerr != nil {
		imp.blockTrackedDownload(td, now, "Destination path escapes movie folder", cerr.Error())
		return &ImportResult{TrackedDownload: td}, cerr
	}

	relPath, err := filepath.Rel(movieDir, destPath)
	if err != nil {
		imp.failTrackedDownload(td, now, "Compute relative path failed", err.Error())
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("relative path: %w", err)
	}
	newMovieFile.Path = destPath
	newMovieFile.RelativePath = filepath.ToSlash(relPath)

	existingRows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movie.ID)
	if err != nil {
		imp.failTrackedDownload(td, now, "Database read failed", err.Error())
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("list existing movie files: %w", err)
	}

	pendingCleanup, perr := imp.loadPendingCleanup(ctx, moviePendingCleanupKey(movie.ID))
	if perr != nil {
		imp.failTrackedDownload(td, now, "Pending cleanup lookup failed", perr.Error())
		return &ImportResult{TrackedDownload: td}, perr
	}

	// Reconcile any recovery backups left by a prior interrupted same-path upgrade
	// before checking SameFile or staging a new upgrade.
	backupScanner := newRecoveryBackupScanner()
	for _, row := range existingRows {
		rowPath := storedRowPath(row.Path, row.RelativePath, movieDir)
		if rowPath == "" {
			continue
		}
		leafOld, cerr := resolveContainedLeaf(movieDir, rowPath)
		if cerr != nil {
			continue
		}
		if _, cerr := resolveContainedLeaf(matchedRoot, leafOld); cerr != nil {
			continue
		}
		if _, rerr := imp.reconcileInterruptedBackupWithScanner(ctx, backupScanner, leafOld, row.ID, matchedRoot, pendingCleanup); rerr != nil {
			imp.failTrackedDownload(td, now, "Backup reconciliation failed", rerr.Error())
			return &ImportResult{TrackedDownload: td}, rerr
		}
	}

	// Same-inode idempotency: if dest already shares inode + size with source and DB already has it, converge cleanly.
	sameInode, sameErr := SameFile(primary.Path, destPath)
	if sameErr != nil {
		imp.failTrackedDownload(td, now, "File stat failed", sameErr.Error())
		return &ImportResult{TrackedDownload: td}, sameErr
	}
	if sameInode {
		for _, row := range existingRows {
			if filepath.Clean(row.Path) == filepath.Clean(destPath) {
				mf, convErr := movieFileFromSQLC(row)
				if convErr != nil {
					return &ImportResult{TrackedDownload: td}, convErr
				}
				if err := transitionToImported(td, now); err != nil {
					return &ImportResult{TrackedDownload: td}, err
				}
				return &ImportResult{
					MovieFile:       mf,
					DestinationPath: destPath,
					AlreadyImported: true,
					Transfer:        TransferResult{ModeUsed: imp.selectTransferMode(req), AlreadyPresent: true},
					TrackedDownload: td,
				}, nil
			}
		}
	}

	if len(existingRows) > 0 && len(pendingCleanup) > 0 {
		err := fmt.Errorf("retry pending import cleanup before replacing the retained movie %d", movie.ID)
		imp.blockTrackedDownload(td, now, "Pending import cleanup", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}

	mode := imp.selectTransferMode(req)
	replacedRow, hasSameDest := findMovieRowAtPath(existingRows, movieDir, destPath)
	sameDestPathAsOld := hasSameDest && !sameInode

	needsSourceIdentity := mode == TransferModeMove || len(existingRows) > 0
	preTransferSrcID, srcIDErr := captureTransferIdentity(ctx, primary.Path, needsSourceIdentity)
	if srcIDErr != nil {
		imp.failTrackedDownload(td, now, "Inspect source file failed", srcIDErr.Error())
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("inspect source file %q: %w", primary.Path, srcIDErr)
	}

	var (
		transferRes  TransferResult
		stagedTmp    string
		backupTmp    string
		placedNew    bool
		verifiedInfo *domain.MediaInfo
	)

	renameFn := imp.cfg.TransferHooks.renameFn()
	if sameDestPathAsOld {
		// Destination filename collides with an existing file we are upgrading.
		// Stage to temp, verify, back up old destPath, and promote stagedTmp into place
		// before committing the DB transaction so disk and DB cannot diverge if disposal fails.
		stagedTmp = tempPathForDest(destPath)
		transferModeForStage := mode
		if transferModeForStage == TransferModeMove {
			transferModeForStage = TransferModeCopy
		}
		transferRes, err = TransferFile(ctx, primary.Path, stagedTmp, transferModeForStage, imp.cfg.TransferHooks)
		if err != nil {
			imp.failTrackedDownload(td, now, "File transfer failed", err.Error())
			return &ImportResult{TrackedDownload: td}, err
		}
		verifiedInfo, err = imp.prober.Probe(ctx, stagedTmp)
		if err != nil {
			_ = os.Remove(stagedTmp)
			imp.failTrackedDownload(td, now, "Post-transfer verification failed", err.Error())
			return &ImportResult{TrackedDownload: td}, fmt.Errorf("verify placed file: %w", err)
		}

		destInfo, statErr := os.Lstat(destPath)
		if statErr == nil {
			if destInfo.Mode()&os.ModeSymlink != 0 {
				_ = os.Remove(stagedTmp)
				err := fmt.Errorf("%w: refusing to back up symlink destination %q", ErrPathTraversal, destPath)
				imp.failTrackedDownload(td, now, "Backup replaced file failed", err.Error())
				return &ImportResult{TrackedDownload: td}, err
			}
			if !destInfo.Mode().IsRegular() {
				_ = os.Remove(stagedTmp)
				err := fmt.Errorf("refusing to back up non-regular destination %q (mode %s)", destPath, destInfo.Mode())
				imp.failTrackedDownload(td, now, "Backup replaced file failed", err.Error())
				return &ImportResult{TrackedDownload: td}, err
			}
			existingBackups, berr := findRecoveryBackups(destPath)
			if berr != nil {
				_ = os.Remove(stagedTmp)
				imp.failTrackedDownload(td, now, "Backup replaced file failed", berr.Error())
				return &ImportResult{TrackedDownload: td}, berr
			}
			if len(existingBackups) > 0 {
				_ = os.Remove(stagedTmp)
				err := fmt.Errorf("refusing to overwrite existing recovery backup %q for %q", existingBackups[0].path, destPath)
				imp.failTrackedDownload(td, now, "Backup replaced file failed", err.Error())
				return &ImportResult{TrackedDownload: td}, err
			}
			candBackup := backupPathForDestRow(destPath, replacedRow.ID)
			if err := renameFn(destPath, candBackup); err != nil {
				_ = os.Remove(stagedTmp)
				imp.failTrackedDownload(td, now, "Backup replaced file failed", err.Error())
				return &ImportResult{TrackedDownload: td}, fmt.Errorf("backup replaced file: %w", err)
			}
			backupTmp = candBackup
		} else if !errors.Is(statErr, os.ErrNotExist) {
			_ = os.Remove(stagedTmp)
			imp.failTrackedDownload(td, now, "Backup replaced file failed", statErr.Error())
			return &ImportResult{TrackedDownload: td}, fmt.Errorf("lstat destination %q: %w", destPath, statErr)
		}
		if err := renameFn(stagedTmp, destPath); err != nil {
			promoteErr := fmt.Errorf("promote staged upgrade file %q -> %q: %w", stagedTmp, destPath, err)
			if backupTmp != "" {
				if restoreErr := renameFn(backupTmp, destPath); restoreErr != nil {
					promoteErr = errors.Join(promoteErr, fmt.Errorf("restore backup %q to %q: %w", backupTmp, destPath, restoreErr))
				}
			}
			_ = os.Remove(stagedTmp)
			imp.failTrackedDownload(td, now, "Promote staged upgrade failed", promoteErr.Error())
			return &ImportResult{TrackedDownload: td}, promoteErr
		}
	} else {
		transferRes, err = TransferFile(ctx, primary.Path, destPath, mode, imp.cfg.TransferHooks)
		if err != nil {
			imp.failTrackedDownload(td, now, "File transfer failed", err.Error())
			return &ImportResult{TrackedDownload: td}, err
		}
		placedNew = !transferRes.AlreadyPresent

		verifiedInfo, err = imp.prober.Probe(ctx, destPath)
		if err != nil {
			if placedNew {
				imp.rollbackPlacedFile(destPath, primary.Path, transferRes)
			}
			imp.failTrackedDownload(td, now, "Post-transfer verification failed", err.Error())
			return &ImportResult{TrackedDownload: td}, fmt.Errorf("verify placed file: %w", err)
		}
	}
	newMovieFile.MediaInfo = verifiedInfo

	needsSourceCleanup := mode == TransferModeMove && (sameDestPathAsOld || transferRes.FallbackCopied)
	var pendingActions []pendingCleanupAction
	var replacedActions []pendingCleanupAction
	var replacedPrepErr error
	var sourceAction pendingCleanupAction
	hasSourceAction := false
	var backupAction pendingCleanupAction
	hasBackupAction := false
	var sourceIdentity *fileIdentity
	if needsSourceIdentity {
		sourceIdentity = &preTransferSrcID
	}
	var destID fileIdentity
	if needsSourceCleanup {
		sourceAction = newPendingCleanupAction(pendingCleanupKindSource, req.DownloadID, req.DownloadClientID, nil, primary.Path, destPath, preTransferSrcID)
		sourceAction.KeepIdentity = &destID
		sourceAction.SourcePath = filepath.Clean(primary.Path)
		sourceAction.SourceIdentity = sourceIdentity
		pendingActions = append(pendingActions, sourceAction)
		hasSourceAction = true
	}
	if backupTmp != "" {
		bakID, berr := captureFileIdentity(ctx, backupTmp)
		if berr != nil {
			if !errors.Is(berr, os.ErrNotExist) {
				replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("inspect backup file %q: %w", backupTmp, berr))
			}
		} else {
			backupAction = newPendingCleanupAction(pendingCleanupKindReplaced, req.DownloadID, req.DownloadClientID, nil, backupTmp, destPath, bakID)
			backupAction.KeepIdentity = &destID
			backupAction.SourcePath = filepath.Clean(primary.Path)
			backupAction.SourceIdentity = sourceIdentity
			pendingActions = append(pendingActions, backupAction)
			hasBackupAction = true
		}
	}
	destClean := filepath.Clean(destPath)
	for _, oldRow := range existingRows {
		oldPath, perr := storedRowPathChecked(oldRow.Path, oldRow.RelativePath, movieDir)
		if perr != nil {
			replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("refusing to remove old file outside movie folder: %w", perr))
			continue
		}
		if oldPath == "" {
			continue
		}
		leafOld, cerr := ensureContainedNonSymlinkLeaf(movieDir, oldPath)
		if cerr != nil {
			replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("refusing to remove old file outside movie folder: %w", cerr))
			continue
		}
		if _, cerr := ensureContainedNonSymlinkLeaf(matchedRoot, leafOld); cerr != nil {
			replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("refusing to remove old file outside root folder: %w", cerr))
			continue
		}
		if filepath.Clean(leafOld) == destClean {
			continue
		}
		oldID, oerr := captureFileIdentity(ctx, leafOld)
		if errors.Is(oerr, os.ErrNotExist) {
			continue
		}
		if oerr != nil {
			replacedPrepErr = errors.Join(replacedPrepErr, fmt.Errorf("inspect replaced file %q: %w", leafOld, oerr))
			continue
		}
		act := newPendingCleanupAction(pendingCleanupKindReplaced, req.DownloadID, req.DownloadClientID, nil, leafOld, destPath, oldID)
		act.KeepIdentity = &destID
		act.SourcePath = filepath.Clean(primary.Path)
		act.SourceIdentity = sourceIdentity
		pendingActions = append(pendingActions, act)
		replacedActions = append(replacedActions, act)
	}
	if replacedPrepErr != nil {
		if sameDestPathAsOld {
			if restoreErr := imp.rollbackSamePathUpgrade(destPath, backupTmp); restoreErr != nil {
				replacedPrepErr = errors.Join(replacedPrepErr, restoreErr)
			}
		} else if placedNew {
			imp.rollbackPlacedFile(destPath, primary.Path, transferRes)
		}
		if errors.Is(replacedPrepErr, ErrPathTraversal) || errors.Is(replacedPrepErr, ErrPathOutsideAllowedRoot) {
			imp.blockTrackedDownload(td, now, "Prepare replaced file cleanup blocked", replacedPrepErr.Error())
		} else {
			imp.failTrackedDownload(td, now, "Prepare replaced file cleanup failed", replacedPrepErr.Error())
		}
		return &ImportResult{TrackedDownload: td}, replacedPrepErr
	}

	destID, destIDErr := captureTransferIdentity(ctx, destPath, len(pendingActions) > 0)
	if destIDErr == nil && needsSourceCleanup {
		destIDErr = verifyMoveCopyContents(preTransferSrcID, destID, destPath)
	}
	if destIDErr != nil {
		if sameDestPathAsOld {
			if restoreErr := imp.rollbackSamePathUpgrade(destPath, backupTmp); restoreErr != nil {
				destIDErr = errors.Join(destIDErr, restoreErr)
			}
		} else if placedNew {
			imp.rollbackPlacedFile(destPath, primary.Path, transferRes)
		}
		imp.failTrackedDownload(td, now, "Inspect destination file failed", destIDErr.Error())
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("inspect destination file %q: %w", destPath, destIDErr)
	}

	createdFile, err := imp.commitImportTx(ctx, movie, newMovieFile, existingRows, req, primary.Path, destPath, pendingActions, now)
	if err != nil {
		if sameDestPathAsOld {
			if restoreErr := imp.rollbackSamePathUpgrade(destPath, backupTmp); restoreErr != nil {
				err = errors.Join(err, restoreErr)
			}
		} else if placedNew {
			imp.rollbackPlacedFile(destPath, primary.Path, transferRes)
		}
		imp.failTrackedDownload(td, now, "Database commit failed", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}

	retireIDs := make(map[string]struct{}, len(pendingActions))
	committedClean := map[string]struct{}{destClean: {}}
	var sourceCleanupErr error
	if hasSourceAction {
		retire, _, _, aerr := imp.executePendingCleanupAction(ctx, sourceAction, movieDir, matchedRoot, allowedDirs, committedClean)
		if aerr != nil {
			sourceCleanupErr = aerr
		}
		if retire {
			retireIDs[sourceAction.ID] = struct{}{}
		}
	}

	var replacedFiles []string
	var recycledFiles []string
	var rerr error
	for _, act := range replacedActions {
		retire, removedPath, recycledPath, aerr := imp.executePendingCleanupAction(ctx, act, movieDir, matchedRoot, allowedDirs, committedClean)
		if aerr != nil {
			rerr = errors.Join(rerr, aerr)
		}
		if removedPath != "" {
			replacedFiles = append(replacedFiles, removedPath)
		}
		if recycledPath != "" {
			recycledFiles = append(recycledFiles, recycledPath)
		}
		if retire {
			retireIDs[act.ID] = struct{}{}
		}
	}

	var backupErr error
	if hasBackupAction {
		retire, removedPath, recycledPath, berr := imp.executePendingCleanupAction(ctx, backupAction, movieDir, matchedRoot, allowedDirs, committedClean)
		backupErr = berr
		if retire {
			retireIDs[backupAction.ID] = struct{}{}
		}
		if recycledPath != "" {
			recycledFiles = append(recycledFiles, recycledPath)
		}
		if removedPath != "" {
			replacedFiles = append(replacedFiles, destPath)
		}
	}

	retireErr := imp.updatePendingCleanup(ctx, moviePendingCleanupKey(movie.ID), retireIDs, nil, now)

	if cleanupErr := errors.Join(rerr, backupErr, sourceCleanupErr, retireErr); cleanupErr != nil {
		// DB transaction already committed and destPath already holds the promoted file;
		// block the tracked download with an actionable error without deleting destPath so
		// retries re-attempt pending cleanup until it succeeds.
		imp.blockTrackedDownload(td, now, "Post-commit cleanup failed", cleanupErr.Error())
		return &ImportResult{
			MovieFile:       createdFile,
			DestinationPath: destPath,
			ReplacedFiles:   replacedFiles,
			RecycledFiles:   recycledFiles,
			Transfer:        transferRes,
			TrackedDownload: td,
		}, cleanupErr
	}

	if err := transitionToImported(td, now); err != nil {
		return &ImportResult{TrackedDownload: td}, err
	}

	return &ImportResult{
		MovieFile:       createdFile,
		DestinationPath: destPath,
		ReplacedFiles:   replacedFiles,
		RecycledFiles:   recycledFiles,
		Transfer:        transferRes,
		TrackedDownload: td,
	}, nil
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
	lock, lockErr := fsjournal.LockMedia(ctx, imp.store, fsjournal.Movie(movieID))
	if lockErr != nil {
		return nil, lockErr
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
	movieDir, matchedRoot, err := imp.resolveMovieDestinationDir(movie, roots)
	if err != nil {
		return nil, err
	}

	existingRows, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return nil, fmt.Errorf("list movie files: %w", err)
	}

	pendingCleanup, err := imp.loadPendingCleanup(ctx, moviePendingCleanupKey(movieID))
	if err != nil {
		return nil, err
	}

	// Reconcile any recovery backups left by a prior interrupted same-path upgrade
	// before taking the disk snapshot or mutating committed DB metadata.
	backupScanner := newRecoveryBackupScanner()
	for _, row := range existingRows {
		rowPath := storedRowPath(row.Path, row.RelativePath, movieDir)
		if rowPath == "" {
			continue
		}
		leafOld, cerr := resolveContainedLeaf(movieDir, rowPath)
		if cerr != nil {
			continue
		}
		if _, cerr := resolveContainedLeaf(matchedRoot, leafOld); cerr != nil {
			continue
		}
		if _, rerr := imp.reconcileInterruptedBackupWithScanner(ctx, backupScanner, leafOld, row.ID, matchedRoot, pendingCleanup); rerr != nil {
			return nil, rerr
		}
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
				return nil
			}
			if strings.HasSuffix(d.Name(), TempFileSuffix) || strings.HasSuffix(d.Name(), BackupFileSuffix) || !IsVideoFile(resolved) {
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

	for _, row := range existingRows {
		existingPath := storedRowPath(row.Path, row.RelativePath, movieDir)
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
		pending, err := isPendingDisposalForPath(ctx, pendingCleanup, diskPath)
		if err != nil {
			return nil, fmt.Errorf("verify pending movie disposal %q: %w", diskPath, err)
		}
		if pending {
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

func (imp *Importer) resolveMovieDestinationDir(movie domain.Movie, roots []string) (movieDir string, matchedRoot string, err error) {
	candidatePath := strings.TrimSpace(movie.Path)
	if candidatePath == "" {
		baseRoot := strings.TrimSpace(movie.RootFolderPath)
		if baseRoot == "" && len(roots) > 0 {
			baseRoot = roots[0]
		}
		folder := imp.builder.BuildFolderName(movie)
		if folder == "" {
			return "", "", fmt.Errorf("%w: cannot build movie folder for movie %d", ErrInvalidConfiguration, movie.ID)
		}
		candidatePath = filepath.Join(baseRoot, folder)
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

func (imp *Importer) commitImportTx(
	ctx context.Context,
	movie domain.Movie,
	newFile domain.MovieFile,
	existingRows []sqlc.MovieFile,
	req ImportRequest,
	sourceFilePath string,
	destPath string,
	pendingActions []pendingCleanupAction,
	now time.Time,
) (domain.MovieFile, error) {
	var created domain.MovieFile

	createParams, err := createMovieFileParams(newFile)
	if err != nil {
		return domain.MovieFile{}, err
	}

	qualJSON := createParams.QualityJson
	langsJSON := createParams.LanguagesJson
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
		return domain.MovieFile{}, fmt.Errorf("marshal history data: %w", err)
	}

	// The journaled cleanup actions authorize disposing of the old file and
	// the moved source, so they must survive a crash before either happens.
	withTx := imp.store.WithTx
	if len(pendingActions) > 0 {
		withTx = imp.store.WithDurableTx
	}
	err = withTx(ctx, func(q *sqlc.Queries) error {
		row, cerr := q.CreateMovieFile(ctx, createParams)
		if cerr != nil {
			return fmt.Errorf("insert movie_files row: %w", cerr)
		}
		for _, oldRow := range existingRows {
			if derr := q.DeleteMovieFile(ctx, oldRow.ID); derr != nil {
				return fmt.Errorf("delete superseded movie_files row %d: %w", oldRow.ID, derr)
			}
		}
		_, herr := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			MovieID:       sql.NullInt64{Int64: movie.ID, Valid: true},
			SourceTitle:   sourceTitle,
			QualityJson:   qualJSON,
			LanguagesJson: langsJSON,
			EventType:     string(domain.HistoryEventImported),
			DownloadID:    req.DownloadID,
			DataJson:      string(dataBytes),
			Date:          now.UTC().Format(time.RFC3339Nano),
		})
		if herr != nil {
			return fmt.Errorf("insert imported history event: %w", herr)
		}
		if err := appendPendingCleanupTx(ctx, q, moviePendingCleanupKey(movie.ID), pendingActions, now); err != nil {
			return err
		}

		mf, convErr := movieFileFromSQLC(row)
		if convErr != nil {
			return convErr
		}
		created = mf
		return nil
	})
	if err != nil {
		return domain.MovieFile{}, err
	}
	return created, nil
}

func (imp *Importer) reconcilePostCommitCleanupOnRetry(
	ctx context.Context,
	req ImportRequest,
	movie domain.Movie,
	existingFiles []sqlc.MovieFile,
) (replaced []string, recycled []string, err error) {
	allPending, perr := imp.loadPendingCleanup(ctx, moviePendingCleanupKey(movie.ID))
	if perr != nil {
		return nil, nil, perr
	}
	var pendingForDownload []pendingCleanupAction
	for _, act := range allPending {
		if act.matchesDownload(req.DownloadID, req.DownloadClientID) {
			pendingForDownload = append(pendingForDownload, act)
		}
	}

	roots, rootErr := imp.effectiveRootFolders(ctx)
	var movieDir, matchedRoot string
	var dirErr error
	if rootErr == nil {
		movieDir, matchedRoot, dirErr = imp.resolveMovieDestinationDir(movie, roots)
	} else {
		dirErr = rootErr
	}

	if dirErr != nil {
		if len(existingFiles) > 0 || len(pendingForDownload) > 0 {
			return nil, nil, dirErr
		}
		return nil, nil, nil
	}

	allowedDirs := req.AllowedDownloadDirs
	if len(allowedDirs) == 0 {
		allowedDirs = imp.cfg.AllowedDownloadDirs
	}

	return imp.reconcileMoviePendingActions(ctx, movie.ID, movieDir, matchedRoot, allowedDirs, existingFiles, pendingForDownload, allPending)
}

func (imp *Importer) reconcileMoviePendingActions(
	ctx context.Context,
	movieID int64,
	movieDir string,
	matchedRoot string,
	allowedDirs []string,
	existingFiles []sqlc.MovieFile,
	actions []pendingCleanupAction,
	allPending []pendingCleanupAction,
) (replaced []string, recycled []string, err error) {
	var errs []error

	committedCleanPaths := make(map[string]struct{}, len(existingFiles))
	backupScanner := newRecoveryBackupScanner()
	for _, row := range existingFiles {
		rowPath := storedRowPath(row.Path, row.RelativePath, movieDir)
		if rowPath == "" {
			continue
		}
		leafOld, cerr := resolveContainedLeaf(movieDir, rowPath)
		if cerr != nil {
			continue
		}
		if _, cerr := resolveContainedLeaf(matchedRoot, leafOld); cerr != nil {
			continue
		}
		committedCleanPaths[filepath.Clean(leafOld)] = struct{}{}
		recycledPath, rerr := imp.reconcileInterruptedBackupWithScanner(ctx, backupScanner, leafOld, row.ID, matchedRoot, allPending)
		if rerr != nil {
			errs = append(errs, rerr)
			continue
		}
		if recycledPath != "" {
			recycled = append(recycled, recycledPath)
			replaced = append(replaced, leafOld)
		}
	}

	retireIDs := make(map[string]struct{}, len(actions))
	for _, act := range actions {
		retire, repPath, recPath, aerr := imp.executePendingCleanupAction(
			ctx,
			act,
			movieDir,
			matchedRoot,
			allowedDirs,
			committedCleanPaths,
		)
		if aerr != nil {
			errs = append(errs, aerr)
			continue
		}
		if retire {
			retireIDs[act.ID] = struct{}{}
		}
		if repPath != "" {
			replaced = append(replaced, repPath)
		}
		if recPath != "" {
			recycled = append(recycled, recPath)
		}
	}

	if uerr := imp.updatePendingCleanup(ctx, moviePendingCleanupKey(movieID), retireIDs, nil, imp.cfg.Clock().UTC()); uerr != nil {
		errs = append(errs, uerr)
	}

	return replaced, recycled, errors.Join(errs...)
}

func (imp *Importer) tryReconcileManualMovieCleanup(
	ctx context.Context,
	req ImportRequest,
	movie domain.Movie,
	movieDir string,
	matchedRoot string,
	allowedDirs []string,
	resolvedSource string,
	candidatePath string,
	td *domain.TrackedDownload,
	now time.Time,
) (*ImportResult, error, bool) {
	allPending, perr := imp.loadPendingCleanup(ctx, moviePendingCleanupKey(movie.ID))
	if perr != nil {
		imp.failTrackedDownload(td, now, "Pending cleanup lookup failed", perr.Error())
		return &ImportResult{TrackedDownload: td}, perr, true
	}
	var manualPending []pendingCleanupAction
	for _, act := range allPending {
		if act.matchesDownload(req.DownloadID, req.DownloadClientID) {
			manualPending = append(manualPending, act)
		}
	}
	if len(manualPending) == 0 {
		return nil, nil, false
	}

	existingFiles, ferr := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, movie.ID)
	if ferr != nil {
		imp.failTrackedDownload(td, now, "Database read failed", ferr.Error())
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("list movie files: %w", ferr), true
	}
	committedCleanPaths := make(map[string]struct{}, len(existingFiles))
	committedByClean := make(map[string]sqlc.MovieFile, len(existingFiles))
	for _, row := range existingFiles {
		rowPath := storedRowPath(row.Path, row.RelativePath, movieDir)
		if rowPath == "" {
			continue
		}
		leafOld, cerr := resolveContainedLeaf(movieDir, rowPath)
		if cerr != nil {
			continue
		}
		if _, cerr := resolveContainedLeaf(matchedRoot, leafOld); cerr != nil {
			continue
		}
		cleanLeaf := filepath.Clean(leafOld)
		committedCleanPaths[cleanLeaf] = struct{}{}
		committedByClean[cleanLeaf] = row
	}
	var matchedActions []pendingCleanupAction
	var retainedErr error
	if candidatePath != "" {
		candClean := filepath.Clean(candidatePath)
		candInfo, lerr := os.Lstat(candClean)
		if lerr != nil {
			if !errors.Is(lerr, os.ErrNotExist) {
				return nil, fmt.Errorf("inspect manual candidate %q: %w", candClean, lerr), true
			}
		} else {
			retireIDs := make(map[string]struct{})
			for _, act := range manualPending {
				if strings.TrimSpace(act.SourcePath) == "" || filepath.Clean(act.SourcePath) != candClean {
					continue
				}
				if act.SourceIdentity == nil {
					continue
				}
				srcMatched, merr := act.SourceIdentity.matchesFile(ctx, candClean, candInfo)
				if err := ctx.Err(); err != nil {
					return &ImportResult{TrackedDownload: td}, err, true
				}
				if merr != nil || !srcMatched {
					if merr == nil && act.Kind == pendingCleanupKindSource {
						retire, _, _, err := imp.executePendingCleanupAction(ctx, act, movieDir, matchedRoot, allowedDirs, committedCleanPaths)
						if err != nil {
							imp.blockTrackedDownload(td, now, "Post-commit cleanup failed", err.Error())
							return &ImportResult{TrackedDownload: td}, err, true
						}
						if retire {
							retireIDs[act.ID] = struct{}{}
						}
					}
					continue
				}
				if strings.TrimSpace(act.KeepPath) == "" || !isCommittedLibraryPath(act.KeepPath, committedCleanPaths) {
					continue
				}
				matchedActions = append(matchedActions, act)
			}
			if err := imp.updatePendingCleanup(ctx, moviePendingCleanupKey(movie.ID), retireIDs, nil, now); err != nil {
				return &ImportResult{TrackedDownload: td}, err, true
			}
		}
	} else {
		srcClean := filepath.Clean(resolvedSource)
		for _, act := range manualPending {
			if act.Kind != pendingCleanupKindReplaced && act.Kind != pendingCleanupKindSource {
				continue
			}
			if strings.TrimSpace(act.SourcePath) == "" {
				continue
			}
			actSrcClean := filepath.Clean(act.SourcePath)
			if actSrcClean != srcClean && !isWithinDir(srcClean, actSrcClean) {
				continue
			}
			if act.Kind == pendingCleanupKindSource {
				if _, err := os.Lstat(actSrcClean); !errors.Is(err, os.ErrNotExist) {
					continue
				}
			}
			matchedActions = append(matchedActions, act)
			if _, _, err := verifyRetainedCopy(ctx, act, "reconcile manual movie cleanup for", act.Path, movieDir, matchedRoot, committedCleanPaths); err != nil {
				retainedErr = err
				break
			}
		}
	}

	if len(matchedActions) == 0 {
		return nil, nil, false
	}

	res := &ImportResult{
		AlreadyImported: true,
		TrackedDownload: td,
	}
	if keepLeaf, err := resolveContainedLeaf(movieDir, matchedActions[0].KeepPath); err == nil {
		if row, ok := committedByClean[filepath.Clean(keepLeaf)]; ok {
			if mf, convErr := movieFileFromSQLC(row); convErr == nil {
				res.MovieFile = mf
				res.DestinationPath = mf.Path
			}
		}
	}
	if res.MovieFile.ID == 0 && len(existingFiles) > 0 {
		if mf, convErr := movieFileFromSQLC(existingFiles[len(existingFiles)-1]); convErr == nil {
			res.MovieFile = mf
			res.DestinationPath = mf.Path
		}
	}

	if retainedErr != nil {
		imp.blockTrackedDownload(td, now, "Post-commit cleanup failed", retainedErr.Error())
		return res, retainedErr, true
	}
	replaced, recycled, cleanupErr := imp.reconcileMoviePendingActions(ctx, movie.ID, movieDir, matchedRoot, allowedDirs, existingFiles, matchedActions, allPending)
	res.ReplacedFiles = replaced
	res.RecycledFiles = recycled
	if cleanupErr != nil {
		imp.blockTrackedDownload(td, now, "Post-commit cleanup failed", cleanupErr.Error())
		return res, cleanupErr, true
	}
	if err := transitionToImported(td, now); err != nil {
		return &ImportResult{TrackedDownload: td}, err, true
	}
	return res, nil, true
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

func findMovieRowAtPath(rows []sqlc.MovieFile, movieDir, targetPath string) (sqlc.MovieFile, bool) {
	cleaned := filepath.Clean(targetPath)
	for _, r := range rows {
		rowPath := storedRowPath(r.Path, r.RelativePath, movieDir)
		if rowPath == "" {
			continue
		}
		if filepath.Clean(rowPath) == cleaned {
			return r, true
		}
		if resolved, err := resolvePathParentKeepingLeaf(rowPath); err == nil && filepath.Clean(resolved) == cleaned {
			return r, true
		}
	}
	return sqlc.MovieFile{}, false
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
