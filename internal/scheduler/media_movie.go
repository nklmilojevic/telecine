package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// importUnfinished does not veto failure handling for movie jobs.
func (a *movieAdapter) importUnfinished(context.Context, sqlc.DownloadJob) (bool, error) {
	return false, nil
}

// retryLater queues a search for a failed job's movie, once per poll.
func (a *movieAdapter) retryLater(job sqlc.DownloadJob) {
	if !job.MovieID.Valid {
		return
	}
	if _, seen := a.seenFailed[job.MovieID.Int64]; seen {
		return
	}
	if a.seenFailed == nil {
		a.seenFailed = make(map[int64]struct{})
	}
	a.seenFailed[job.MovieID.Int64] = struct{}{}
	a.failedIDs = append(a.failedIDs, job.MovieID.Int64)
}

// retry searches again for the movies whose downloads failed in this poll.
func (a *movieAdapter) retry(ctx context.Context) (int, []error) {
	if len(a.failedIDs) == 0 {
		return 0, nil
	}
	// A search that could not check one movie still grabs for the others:
	// its count stands beside its error.
	grabbed, err := a.s.SearchMovies(ctx, a.failedIDs, false)
	if err != nil {
		return grabbed, []error{err}
	}
	return grabbed, nil
}

func (a *movieAdapter) completedHandling() bool {
	return a.settings.mediaManagement.EnableCompletedDownloadHandling
}

// importable blocks a job with no movie, or whose movie is gone.
func (a *movieAdapter) importable(_ context.Context, job sqlc.DownloadJob, item download.DownloadItem) (string, string) {
	if !job.MovieID.Valid {
		return "Unknown movie", fmt.Sprintf("Could not match %q to any movie in library", item.Title)
	}
	if _, exists := a.movieByID[job.MovieID.Int64]; !exists {
		return "Movie missing", fmt.Sprintf("Movie ID %d no longer exists", job.MovieID.Int64)
	}
	return "", ""
}

// importDownload imports a completed movie download. The importer commits
// the job imported with the movie's new catalog row.
func (a *movieAdapter) importDownload(ctx context.Context, p *clientPoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, importOutcome, error) {
	movie := a.movieByID[job.MovieID.Int64]
	sourceTitle := releaseTitle(job, item)
	existingFile, hadExistingFile := a.movieFiles[movie.ID]
	// A download Telecine did not grab (an old torrent still seeding, say)
	// replaces a movie's file only as an upgrade. The importer asks once it
	// knows the download is not already imported and which video it holds.
	var checkReplacement func(context.Context, domain.MovieFile) error
	if hadExistingFile && job.Origin != string(domain.DownloadJobOriginGrab) {
		checkReplacement = func(ctx context.Context, candidate domain.MovieFile) error {
			return a.s.checkCompletedMovieUpgrade(ctx, movie, existingFile, sourceTitle, candidate.Quality, jobQuality(job), a.settings.mediaManagement)
		}
	}
	td := trackedFromJob(queueJob{DownloadJob: job}, liveProgress{}, false)
	impRes, impErr := a.imp.ImportDownload(ctx, importer.ImportRequest{
		DownloadID: item.DownloadID, DownloadClientID: p.cfg.ID, Host: p.clientHost, Title: sourceTitle,
		SourcePath: item.OutputPath, AllowedDownloadDirs: p.allowedDirs, MovieID: movie.ID, Protocol: item.Protocol,
		CanMoveFiles: item.CanMoveFiles, Indexer: job.Indexer, TrackedDownload: &td, JobID: job.ID,
		CheckReplacement: checkReplacement, CheckPlacement: a.placementSpace,
	})
	job, err := a.s.store.ReadQueries().GetDownloadJob(ctx, job.ID)
	if err != nil {
		return job, importOutcome{}, err
	}
	// The importer found the download already in the library: a committed
	// placement of this content, by an earlier job or before jobs existed.
	if impErr == nil && impRes != nil && impRes.AlreadyImported && domain.DownloadJobState(job.State) == domain.DownloadJobImporting {
		if impRes.MovieFile.ID <= 0 || impRes.MovieFile.MovieID != movie.ID || !impRes.Transfer.AlreadyPresent {
			impErr = errors.New("no committed import proven for this movie download")
		} else if job, err = jobs.TransitionDurable(ctx, a.s.store, job.ID, domain.DownloadJobImportCommitted, "", now); err != nil {
			return job, importOutcome{}, err
		}
	}
	if impRes != nil && impRes.MovieFile.ID > 0 && !impRes.AlreadyImported {
		a.announceImport(ctx, p.cfg, movie, impRes.MovieFile, hadExistingFile, item, now)
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		out := importOutcome{committedErr: impErr}
		if impRes != nil && impRes.TrackedDownload != nil {
			// The importer's own word for unfinished cleanup is the job's
			// importCleanupUnfinished, which goes when the cleanup does.
			for _, m := range impRes.TrackedDownload.StatusMessages {
				if m.Title != importer.PostCommitCleanupFailed {
					out.kept = append(out.kept, m)
				}
			}
		}
		return job, out, nil
	}
	if impErr == nil {
		impErr = errors.New("no committed import proven for this movie download")
	}
	var refused replacementRefused
	if errors.As(impErr, &refused) {
		return job, importOutcome{err: impErr, title: refused.title}, nil
	}
	// Short of room, the import waits for it, as a TV import does.
	if errors.Is(impErr, ErrInsufficientDiskSpace) {
		return job, importOutcome{err: impErr, title: "Import blocked"}, nil
	}
	return job, importOutcome{err: impErr, title: "Import failed"}, nil
}

// placementSpace refuses a placement that would leave the destination's
// filesystem with less than the configured reserve. The job stays blocked
// until there is room.
func (a *movieAdapter) placementSpace(ctx context.Context, p importer.Placement) error {
	return a.s.moviePlacementSpace(a.settings.mediaManagement)(ctx, p)
}

// moviePlacementSpace is the movie importer's CheckPlacement under mm: it
// refuses a placement that would leave the destination's filesystem with
// less than the import reserve. The bytes a copy places there count
// against it, a link on the same filesystem places none.
func (s *Service) moviePlacementSpace(mm decision.MediaManagementConfig) func(context.Context, importer.Placement) error {
	return func(_ context.Context, p importer.Placement) error {
		return s.checkMoviePlacementSpace(mm, p)
	}
}

func (s *Service) checkMoviePlacementSpace(mm decision.MediaManagementConfig, p importer.Placement) error {
	if mm.SkipFreeSpaceCheckWhenImporting {
		return nil
	}
	if mm.MinimumFreeSpaceWhenImporting > math.MaxInt64/(1024*1024) {
		return fmt.Errorf("%w: movie import reserve %d MiB exceeds the supported range", ErrInsufficientDiskSpace, mm.MinimumFreeSpaceWhenImporting)
	}
	reserve := max(mm.MinimumFreeSpaceWhenImporting, 0) * 1024 * 1024
	probe, _, err := resolveExistingPath(p.Destination)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInsufficientDiskSpace, err)
	}
	avail, err := s.measureAvailableSpaceForPath(probe)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInsufficientDiskSpace, err)
	}
	var placed int64
	if p.Mode == importer.TransferModeCopy {
		placed = max(p.Size, 0)
	} else if same, serr := s.isSameFilesystem(p.Source, probe); serr != nil || !same {
		// A link or move across filesystems is a copy.
		placed = max(p.Size, 0)
	}
	if avail < reserve || placed > avail-reserve {
		return fmt.Errorf("%w: %d bytes free at %q; the import places %d and keeps a reserve of %d",
			ErrInsufficientDiskSpace, avail, p.Destination, placed, reserve)
	}
	return nil
}

func (a *movieAdapter) announceImport(ctx context.Context, cfg domain.DownloadClientConfig, movie domain.Movie, mf domain.MovieFile, upgrade bool, item download.DownloadItem, now time.Time) {
	mCopy, mfCopy := movie, mf
	mCopy.MovieFileID = &mfCopy.ID
	a.movieFiles[movie.ID] = mfCopy
	a.movieByID[movie.ID] = mCopy
	evType := notify.EventDownload
	if upgrade {
		evType = notify.EventUpgrade
	}
	a.s.dispatchNotification(ctx, notify.Event{
		Type: evType, InstanceName: a.s.instanceName, ApplicationURL: a.s.applicationURL,
		Movie: &mCopy, MovieFile: &mfCopy, DownloadClient: cfg.Name, DownloadID: item.DownloadID,
		IsUpgrade: upgrade, Timestamp: now,
	})
	a.s.publishEvent(EventMovieFile, EventActionCreated, mfCopy)
	a.s.triggerMovieImported(movie.ID)
}

func (a *movieAdapter) owns(job sqlc.DownloadJob) bool { return job.MovieID.Valid }

// loaded: a movie deleted since the import fails its proof instead.
func (a *movieAdapter) loaded(sqlc.DownloadJob) bool { return true }

// settle runs the removals the import left to retry, as the next import
// of the movie would, from the journal's own record of them whatever the
// client lists now. Then it proves the download as the client lists it now
// is what the committed import took, with nothing arrived beside it since,
// and that the import still stands: that proof is the removal's. Cleanup
// is unfinished only while the movie's file operations or pre-journal
// cleanup are: a file that arrived beside the import, or a source removal
// recovery refused, keeps the download, not the import from finishing.
func (a *movieAdapter) settle(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem) (cleanup, removal, err error) {
	if a.imp == nil {
		none := errors.New("no importer to prove the download imported")
		return none, none, nil
	}
	if settled := a.imp.SettleMovie(ctx, lock, p.allowedDirs); settled != nil {
		return settled, settled, nil
	}
	unfinished, err := importer.MovieCleanupUnfinished(ctx, a.s.store, job.MovieID.Int64)
	if err != nil {
		return nil, nil, err
	}
	removal = a.imp.ProveMovieDownload(ctx, lock, importer.ImportRequest{
		Host: p.clientHost, SourcePath: item.OutputPath, AllowedDownloadDirs: p.allowedDirs, MovieID: job.MovieID.Int64,
	})
	if removal == nil {
		removal = a.s.proveMovieImport(ctx, job)
	}
	if unfinished {
		cleanup = removal
		if cleanup == nil {
			cleanup = errors.New("file operations of this movie are unfinished")
		}
	}
	return cleanup, removal, nil
}

// proveRemoval: settle proved the movie download whole.
func (a *movieAdapter) proveRemoval(context.Context, *clientPoll, *fsjournal.MediaLock, sqlc.DownloadJob, download.DownloadItem) error {
	return nil
}

// proveWhole: settle proved the movie download whole.
func (a *movieAdapter) proveWhole(context.Context, *clientPoll, *fsjournal.MediaLock, sqlc.DownloadJob, download.DownloadItem) error {
	return nil
}

// proveMovieImport checks, under the movie's lock, that the import of an
// imported job still stands: the movie has a catalogued file on disk with
// its recorded size, and no file operation, refused source removal or
// pre-journal cleanup of the movie is unfinished.
func (s *Service) proveMovieImport(ctx context.Context, job sqlc.DownloadJob) error {
	movieID := job.MovieID.Int64
	pending, err := importer.MovieCleanupPending(ctx, s.store, movieID)
	if err != nil {
		return err
	}
	if pending {
		return errors.New("file operations of this movie are unfinished")
	}
	movie, err := s.store.ReadQueries().GetMovie(ctx, movieID)
	if err != nil {
		return fmt.Errorf("read movie %d: %w", movieID, err)
	}
	rows, err := s.store.ReadQueries().ListMovieFilesByMovie(ctx, movieID)
	if err != nil {
		return fmt.Errorf("list movie %d files: %w", movieID, err)
	}
	for _, row := range rows {
		path := row.Path
		if path == "" {
			path = filepath.Join(movie.Path, filepath.FromSlash(row.RelativePath))
		}
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == row.Size {
			return nil
		}
	}
	return errors.New("the movie has no imported file on disk")
}

// failed tells of a movie job that just failed in this poll: a download
// of a known movie needs the user, as a series' does.
func (a *movieAdapter) failed(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, failMsg string, now time.Time) {
	movie, ok := a.movieByID[job.MovieID.Int64]
	if !ok {
		return
	}
	a.s.dispatchNotification(ctx, notify.Event{
		Type: notify.EventManualInteractionRequired, InstanceName: a.s.instanceName, ApplicationURL: a.s.applicationURL,
		Movie: &movie, DownloadClient: cfg.Name, DownloadID: item.DownloadID,
		HealthMessage: failMsg, HealthLevel: "error", Timestamp: now,
	})
}

// redownload searches again for a job's movie.
func (a *movieAdapter) redownload(ctx context.Context, job sqlc.DownloadJob) {
	if movieID := job.MovieID.Int64; movieID > 0 {
		_, _ = a.s.SearchMovies(ctx, []int64{movieID}, true)
	}
}

// recordFailure blocklists a movie job's release and, given hist, records
// the failed download in history, in q's transaction.
func (a *movieAdapter) recordFailure(ctx context.Context, q *sqlc.Queries, job sqlc.DownloadJob, message string, hist *failureHistory, now time.Time) error {
	meta := blocklistMetadataForJob(job)
	qualJSON, err := json.Marshal(meta.quality)
	if err != nil {
		return fmt.Errorf("marshal failed quality: %w", err)
	}
	langJSON, err := json.Marshal(meta.languages)
	if err != nil {
		return fmt.Errorf("marshal failed languages: %w", err)
	}
	if job.MovieID.Valid {
		if _, err := q.CreateBlocklistItem(ctx, sqlc.CreateBlocklistItemParams{
			MovieID: job.MovieID.Int64, SourceTitle: meta.sourceTitle, QualityJson: string(qualJSON),
			LanguagesJson: string(langJSON), Protocol: job.Protocol, Indexer: meta.indexerName,
			TorrentInfohash: meta.infoHash, Message: message, PublishedDate: meta.pubDateNull,
			Date: now.Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("insert blocklist item: %w", err)
		}
	}
	if hist == nil {
		return nil
	}
	dataJSON, err := json.Marshal(map[string]string{
		"message": message, "downloadClient": hist.cfg.Name, "indexer": meta.indexerName,
		"downloadClientId": strconv.FormatInt(hist.cfg.ID, 10),
	})
	if err != nil {
		return fmt.Errorf("marshal failed history data: %w", err)
	}
	if _, err := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
		MovieID: job.MovieID, SourceTitle: meta.sourceTitle, QualityJson: string(qualJSON),
		LanguagesJson: string(langJSON), EventType: string(domain.HistoryEventFailed),
		DownloadID: hist.downloadID, DataJson: string(dataJSON), Date: now.Format(time.RFC3339Nano),
	}); err != nil {
		return fmt.Errorf("insert failed history event: %w", err)
	}
	return nil
}

// movieAdapter decides for a movie download.
type movieAdapter struct {
	s          *Service
	imp        *importer.Importer
	settings   loadedSettings
	movies     []domain.Movie
	movieByID  map[int64]domain.Movie
	movieFiles map[int64]domain.MovieFile
	// the movies whose downloads failed in this poll, to search again
	failedIDs  []int64
	seenFailed map[int64]struct{}
	// lazy adapters (the live refresh) load movies on first prepare.
	lazy, moviesLoaded bool
}

func (a *movieAdapter) mediaType() domain.MediaType { return domain.MediaTypeMovie }

func (a *movieAdapter) prepare(ctx context.Context, _ string, _ int64) error {
	if !a.lazy || a.moviesLoaded {
		return nil
	}
	movies, err := a.s.loadMoviesForTitleMatching(ctx)
	if err != nil {
		return err
	}
	a.movies, a.moviesLoaded = movies, true
	return nil
}

func (a *movieAdapter) target(title string, d *jobs.Details) {
	if d.MovieID == 0 {
		if m := matchTitleToMovie(title, a.movies); m != nil {
			d.MovieID = m.ID
		}
	}
}

// replacementRefused is why a download Telecine did not grab may not
// replace a movie's file; its job is blocked with this title and message.
type replacementRefused struct{ title, msg string }

func (r replacementRefused) Error() string { return r.msg }

// checkCompletedMovieUpgrade refuses a download that would replace
// existingFile unless it is shown to be an upgrade. candQuality is the
// quality the importer resolved for the video it would place: the release
// title's, else the video file name's; the tracked quality stands in when
// neither names one. A movie whose profile is missing is not judged.
func (s *Service) checkCompletedMovieUpgrade(
	ctx context.Context,
	movie domain.Movie,
	existingFile domain.MovieFile,
	sourceTitle string,
	candQuality domain.QualityModel,
	trackedQuality *domain.QualityModel,
	mm decision.MediaManagementConfig,
) error {
	profiles, err := s.loadQualityProfiles(ctx)
	if err != nil {
		return replacementRefused{"Import blocked", err.Error()}
	}
	profile, ok := profiles[movie.QualityProfileID]
	if !ok {
		return nil
	}
	cfs, _ := s.loadCustomFormats(ctx)

	if candQuality.Quality.ID == domain.QualityUnknown.ID && trackedQuality != nil {
		candQuality = *trackedQuality
	}
	if candQuality.Quality.ID == domain.QualityUnknown.ID {
		return replacementRefused{"Unknown quality", fmt.Sprintf("Not imported over the existing movie file: %s", decision.UpgradeRejectUnknownQuality)}
	}
	if !profileAllowsQuality(profile, candQuality.Quality.ID) {
		return notAnUpgrade(decision.UpgradeRejectBetterQuality)
	}

	var existingCFs, candCFs []domain.CustomFormat
	if len(cfs) > 0 {
		existingInput := customformat.NewInputFromMovieFile(movie, existingFile)
		if m, cerr := customformat.Calculate(cfs, existingInput); cerr == nil {
			existingCFs = m
		}
		parsed := parser.ParseMovieTitle(sourceTitle)
		var parsedVal domain.ParsedMovieInfo
		if parsed != nil {
			parsedVal = *parsed
		}
		parsedVal.Quality = candQuality
		candInput := customformat.NewInputFromRelease(movie, parsedVal, domain.ReleaseInfo{Title: sourceTitle})
		if m, cerr := customformat.Calculate(cfs, candInput); cerr == nil {
			candCFs = m
		}
	}

	if reason := decision.IsUpgradable(profile, existingFile.Quality, existingCFs, candQuality, candCFs, mm.DownloadPropersAndRepacks); reason != decision.UpgradeRejectNone {
		return notAnUpgrade(reason)
	}
	return nil
}

func notAnUpgrade(reason decision.UpgradeRejectReason) replacementRefused {
	return replacementRefused{"Not an upgrade", fmt.Sprintf("Not an upgrade for existing movie file (%s)", reason)}
}

func profileAllowsQuality(profile domain.QualityProfile, qualityID int) bool {
	for _, item := range profile.Items {
		if item.Quality != nil && item.Quality.ID == qualityID {
			return item.Allowed
		}
		for _, sub := range item.Items {
			if sub.Quality != nil && sub.Quality.ID == qualityID {
				return item.Allowed
			}
		}
	}
	return false
}
