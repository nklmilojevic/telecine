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
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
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

// CleanupStartupTempFiles removes leftover *.telecine.tmp files from all configured root folders.
func (imp *Importer) CleanupStartupTempFiles(ctx context.Context) ([]string, error) {
	roots, err := imp.effectiveRootFolders(ctx)
	if err != nil {
		return nil, err
	}
	return CleanupStaleTempFiles(ctx, roots)
}

// ImportDownload validates, probes, transfers, and commits a completed download for a movie.
func (imp *Importer) ImportDownload(ctx context.Context, req ImportRequest) (*ImportResult, error) {
	now := imp.cfg.Clock().UTC()
	td := ensureTrackedDownload(req, now)

	if imp.store == nil || imp.prober == nil {
		return nil, fmt.Errorf("%w: store and prober are required", ErrInvalidConfiguration)
	}

	if req.MovieID > 0 {
		unlock, lockErr := imp.lockMovie(ctx, req.MovieID)
		if lockErr != nil {
			imp.failTrackedDownload(td, now, "Import canceled", lockErr.Error())
			return &ImportResult{TrackedDownload: td}, lockErr
		}
		defer unlock()
	}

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

	// Check DownloadID idempotency before modifying disk or state.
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
		for _, h := range historyRows {
			if h.EventType == string(domain.HistoryEventImported) && h.MovieID.Valid && h.MovieID.Int64 == movie.ID {
				if err := transitionToImported(td, now); err != nil {
					return &ImportResult{TrackedDownload: td}, err
				}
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
				return res, nil
			}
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

	mappings, err := imp.effectiveMappings(ctx)
	if err != nil {
		imp.failTrackedDownload(td, now, "Path mapping lookup failed", err.Error())
		return &ImportResult{TrackedDownload: td}, err
	}
	mappedSource := ApplyRemotePathMappings(req.Host, req.SourcePath, mappings)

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
		if errors.Is(err, ErrDownloadNotReady) || errors.Is(err, ErrNoVideoFiles) || errors.Is(err, ErrSampleOnly) || errors.Is(err, ErrPathTraversal) || errors.Is(err, ErrPathOutsideAllowedRoot) {
			imp.blockTrackedDownload(td, now, "Import blocked", err.Error())
		} else {
			imp.failTrackedDownload(td, now, "Scan download failed", err.Error())
		}
		return &ImportResult{TrackedDownload: td}, err
	}
	primary := candidates[0]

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

	if err := os.MkdirAll(filepath.Dir(rawDestPath), 0o750); err != nil {
		imp.failTrackedDownload(td, now, "Create destination directory failed", err.Error())
		return &ImportResult{TrackedDownload: td}, fmt.Errorf("create destination directory: %w", err)
	}

	destPath, err := EnsureContained(matchedRoot, rawDestPath)
	if err != nil {
		imp.blockTrackedDownload(td, now, "Destination path escapes root folder", err.Error())
		return &ImportResult{TrackedDownload: td}, err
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

	// Reconcile any recovery backups left by a prior interrupted same-path upgrade
	// before checking SameFile or staging a new upgrade.
	for _, row := range existingRows {
		rowPath := strings.TrimSpace(row.Path)
		if rowPath == "" && row.RelativePath != "" {
			rowPath = filepath.Join(movieDir, filepath.FromSlash(row.RelativePath))
		}
		if rowPath == "" {
			continue
		}
		resolvedOld, cerr := EnsureContained(matchedRoot, rowPath)
		if cerr != nil {
			continue
		}
		if rerr := imp.reconcileInterruptedBackup(ctx, resolvedOld, row.Size, matchedRoot); rerr != nil {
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

	mode := imp.selectTransferMode(req)
	sameDestPathAsOld := existingContainsPath(existingRows, destPath) && !sameInode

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

		if _, statErr := os.Stat(destPath); statErr == nil {
			candBackup := backupPathForDest(destPath)
			if _, berr := os.Lstat(candBackup); berr == nil {
				_ = os.Remove(stagedTmp)
				err := fmt.Errorf("refusing to overwrite existing recovery backup %q for %q", candBackup, destPath)
				imp.failTrackedDownload(td, now, "Backup replaced file failed", err.Error())
				return &ImportResult{TrackedDownload: td}, err
			} else if !errors.Is(berr, os.ErrNotExist) {
				_ = os.Remove(stagedTmp)
				imp.failTrackedDownload(td, now, "Backup replaced file failed", berr.Error())
				return &ImportResult{TrackedDownload: td}, fmt.Errorf("stat recovery backup %q: %w", candBackup, berr)
			}
			if err := renameFn(destPath, candBackup); err != nil {
				_ = os.Remove(stagedTmp)
				imp.failTrackedDownload(td, now, "Backup replaced file failed", err.Error())
				return &ImportResult{TrackedDownload: td}, fmt.Errorf("backup replaced file: %w", err)
			}
			backupTmp = candBackup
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

	createdFile, err := imp.commitImportTx(ctx, movie, newMovieFile, existingRows, req, primary.Path, destPath, now)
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

	var sourceCleanupErr error
	if mode == TransferModeMove && (sameDestPathAsOld || transferRes.FallbackCopied) {
		if rmErr := os.Remove(primary.Path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			sourceCleanupErr = fmt.Errorf("remove moved source file %q: %w", primary.Path, rmErr)
		}
	}

	var replacedFiles []string
	var recycledFiles []string

	recycled, removed, rerr := imp.disposeReplacedFiles(ctx, existingRows, destPath, movieDir, matchedRoot)
	replacedFiles = append(replacedFiles, removed...)
	recycledFiles = append(recycledFiles, recycled...)

	var backupErr error
	if backupTmp != "" {
		recycledPath, berr := imp.disposeBackedUpFile(ctx, backupTmp, destPath, matchedRoot)
		if berr != nil {
			backupErr = berr
		} else {
			if recycledPath != "" {
				recycledFiles = append(recycledFiles, recycledPath)
			}
			replacedFiles = append(replacedFiles, destPath)
		}
	}

	if cleanupErr := errors.Join(rerr, backupErr, sourceCleanupErr); cleanupErr != nil {
		// DB transaction already committed and destPath already holds the promoted file;
		// report post-commit cleanup/disposal errors explicitly without deleting destPath.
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
	if movieID > 0 {
		unlock, lockErr := imp.lockMovie(ctx, movieID)
		if lockErr != nil {
			return nil, lockErr
		}
		defer unlock()
	}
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

	// Reconcile any recovery backups left by a prior interrupted same-path upgrade
	// before taking the disk snapshot or mutating committed DB metadata.
	for _, row := range existingRows {
		rowPath := strings.TrimSpace(row.Path)
		if rowPath == "" && row.RelativePath != "" {
			rowPath = filepath.Join(movieDir, filepath.FromSlash(row.RelativePath))
		}
		if rowPath == "" {
			continue
		}
		resolvedOld, cerr := EnsureContained(movieDir, rowPath)
		if cerr != nil {
			continue
		}
		if _, cerr := EnsureContained(matchedRoot, resolvedOld); cerr != nil {
			continue
		}
		if rerr := imp.reconcileInterruptedBackup(ctx, resolvedOld, row.Size, matchedRoot); rerr != nil {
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
		existingPath := filepath.Clean(row.Path)
		if existingPath == "" || existingPath == "." {
			existingPath = filepath.Clean(filepath.Join(movieDir, filepath.FromSlash(row.RelativePath)))
		}
		resolvedExisting, cerr := EnsureContained(movieDir, existingPath)
		var info os.FileInfo
		var onDisk bool
		if cerr == nil {
			info, onDisk = diskFiles[filepath.Clean(resolvedExisting)]
			if onDisk {
				seenDisk[filepath.Clean(resolvedExisting)] = true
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
	dataBytes, err := json.Marshal(dataMap)
	if err != nil {
		return domain.MovieFile{}, fmt.Errorf("marshal history data: %w", err)
	}

	err = imp.store.WithTx(ctx, func(q *sqlc.Queries) error {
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

// reconcileInterruptedBackup reconciles a leftover recovery backup against committed DB state
// before another upgrade touches destPath. It restores missing or uncommitted originals and
// disposes backups only when destPath is provably the committed file.
func (imp *Importer) reconcileInterruptedBackup(ctx context.Context, destPath string, committedSize int64, matchedRoot string) error {
	backupPath := backupPathForDest(destPath)
	backupInfo, berr := os.Lstat(backupPath)
	if errors.Is(berr, os.ErrNotExist) {
		return nil
	}
	if berr != nil {
		return fmt.Errorf("lstat recovery backup %q: %w", backupPath, berr)
	}
	if backupInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: recovery backup %q must not be a symlink", ErrPathTraversal, backupPath)
	}
	if !backupInfo.Mode().IsRegular() {
		return fmt.Errorf("recovery backup %q is not a regular file (mode %s)", backupPath, backupInfo.Mode())
	}

	renameFn := imp.cfg.TransferHooks.renameFn()
	destInfo, derr := os.Stat(destPath)
	if errors.Is(derr, os.ErrNotExist) {
		if err := renameFn(backupPath, destPath); err != nil {
			return fmt.Errorf("restore interrupted backup %q to %q: %w", backupPath, destPath, err)
		}
		return nil
	}
	if derr != nil {
		return fmt.Errorf("stat destination %q during backup reconciliation: %w", destPath, derr)
	}

	if committedSize >= 0 {
		destMatches := destInfo.Size() == committedSize
		backupMatches := backupInfo.Size() == committedSize
		switch {
		case backupMatches && !destMatches:
			if err := renameFn(backupPath, destPath); err != nil {
				return fmt.Errorf("restore committed backup %q over uncommitted %q: %w", backupPath, destPath, err)
			}
			return nil
		case destMatches && !backupMatches:
			_, err := imp.disposeBackedUpFile(ctx, backupPath, destPath, matchedRoot)
			return err
		}
	}

	return fmt.Errorf("cannot safely reconcile recovery backup %q for %q against committed size %d", backupPath, destPath, committedSize)
}

func (imp *Importer) disposeBackedUpFile(ctx context.Context, backupPath, logicalOrigPath, matchedRoot string) (string, error) {
	if strings.TrimSpace(imp.cfg.RecycleBinPath) != "" {
		return moveFileToRecycleBin(ctx, backupPath, logicalOrigPath, matchedRoot, imp.cfg.RecycleBinPath, imp.cfg.TransferHooks)
	}
	if err := os.Remove(backupPath); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("remove replaced backup file %q: %w", backupPath, err)
	}
	return "", nil
}

func (imp *Importer) disposeReplacedFiles(
	ctx context.Context,
	existingRows []sqlc.MovieFile,
	keepDestPath string,
	movieDir string,
	matchedRoot string,
) (recycled []string, removed []string, err error) {
	keepClean := ""
	if keepDestPath != "" {
		keepClean = filepath.Clean(keepDestPath)
	}

	for _, oldRow := range existingRows {
		oldPath := strings.TrimSpace(oldRow.Path)
		if oldPath == "" && oldRow.RelativePath != "" {
			oldPath = filepath.Join(movieDir, filepath.FromSlash(oldRow.RelativePath))
		}
		if oldPath == "" {
			continue
		}
		resolvedOld, cerr := EnsureContained(matchedRoot, oldPath)
		if cerr != nil {
			return recycled, removed, fmt.Errorf("refusing to remove old file outside root folder: %w", cerr)
		}
		if keepClean != "" && filepath.Clean(resolvedOld) == keepClean {
			continue
		}
		if _, statErr := os.Stat(resolvedOld); os.IsNotExist(statErr) {
			continue
		}

		if strings.TrimSpace(imp.cfg.RecycleBinPath) != "" {
			recycledPath, rerr := moveToRecycleBin(ctx, resolvedOld, matchedRoot, imp.cfg.RecycleBinPath, imp.cfg.TransferHooks)
			if rerr != nil {
				return recycled, removed, rerr
			}
			recycled = append(recycled, recycledPath)
		} else {
			if rerr := os.Remove(resolvedOld); rerr != nil && !os.IsNotExist(rerr) {
				return recycled, removed, fmt.Errorf("remove replaced file %q: %w", resolvedOld, rerr)
			}
			oldStem := strings.TrimSuffix(filepath.Base(resolvedOld), filepath.Ext(resolvedOld))
			keepStem := strings.TrimSuffix(filepath.Base(keepClean), filepath.Ext(keepClean))
			if keepClean == "" || !strings.EqualFold(oldStem, keepStem) {
				subtitle.CleanupOrphanSidecars(resolvedOld)
			}
		}
		removed = append(removed, resolvedOld)
	}
	return recycled, removed, nil
}

func moveToRecycleBin(ctx context.Context, filePath, rootFolder, recycleBinDir string, hooks TransferHooks) (string, error) {
	return moveFileToRecycleBin(ctx, filePath, filePath, rootFolder, recycleBinDir, hooks)
}

func moveFileToRecycleBin(ctx context.Context, srcPath, logicalOrigPath, rootFolder, recycleBinDir string, hooks TransferHooks) (string, error) {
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
		recycleDest = fmt.Sprintf("%s.%d%s", stem, time.Now().UTC().UnixNano(), ext)
	}

	transferRes, err := TransferFile(ctx, srcPath, recycleDest, TransferModeMove, hooks)
	if err != nil {
		return "", fmt.Errorf("move %q to recycle bin: %w", srcPath, err)
	}
	if transferRes.FallbackCopied {
		if err := os.Remove(srcPath); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("remove %q after cross-device recycle copy: %w", srcPath, err)
		}
	}
	return recycleDest, nil
}

func existingContainsPath(rows []sqlc.MovieFile, targetPath string) bool {
	cleaned := filepath.Clean(targetPath)
	for _, r := range rows {
		if filepath.Clean(r.Path) == cleaned {
			return true
		}
	}
	return false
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
