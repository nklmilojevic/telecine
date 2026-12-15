package scheduler

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// mediaAdapter is what a download's movie or series decides. The loops,
// the job's transitions and the removal are the scheduler's; only these
// choices differ between a movie and a series.
type mediaAdapter interface {
	mediaType() domain.MediaType
	// prepare loads what target needs for an item. The live refresh loads
	// lazily; the full poll has loaded everything and returns nil.
	prepare(ctx context.Context, title string, known jobs.Details) error
	// target fills in what d does not know yet: the movie, or the series,
	// episodes and season, that an item's title names.
	target(title string, d *jobs.Details)

	// completedHandling reports whether completed downloads are imported.
	completedHandling() bool
	// importable says why a completed job cannot be imported now, as a
	// block title and message, or "" when it can.
	importable(ctx context.Context, job sqlc.DownloadJob, item download.DownloadItem) (title, msg string)
	// importDownload imports a job in state importing and reads the job
	// back; the importer commits it imported itself. An error is one the
	// poll reports, with the job left as it is.
	importDownload(ctx context.Context, p *clientPoll, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, importOutcome, error)

	// owns reports whether the job names its movie or series; loaded,
	// whether this poll has it.
	owns(job sqlc.DownloadJob) bool
	loaded(job sqlc.DownloadJob) bool
	// settle runs, under the media lock, what the import left to retry,
	// and returns why its cleanup is unfinished, or nil, as proof. err is
	// a failure the poll reports.
	settle(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem, cleanup bool) (proof, err error)
	// proveRemoval proves, under the media lock and after settle, that the
	// client may delete the item now.
	proveRemoval(ctx context.Context, p *clientPoll, lock *fsjournal.MediaLock, job sqlc.DownloadJob, item download.DownloadItem) error

	// importUnfinished: a client failure is not acted on while true.
	importUnfinished(ctx context.Context, job sqlc.DownloadJob) (bool, error)
	// retryLater queues a search again for what a job that just failed in
	// this poll targeted; retry runs the queued searches once the poll has
	// released its gate.
	retryLater(job sqlc.DownloadJob)
	retry(ctx context.Context) (int, []error)
	// recordFailure blocklists the job's release and, when blocklistOnly
	// is "", records the failure in history, in one transaction.
	recordFailure(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, downloadID, failMsg, blocklistOnly string, now time.Time) error
	// failed is told of a job that just failed in this poll.
	failed(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, failMsg string, now time.Time)
	// redownload searches again after the user blocklisted a queue item.
	redownload(ctx context.Context, job sqlc.DownloadJob)
}

// clientPoll is what one client's turn of the full poll knows.
type clientPoll struct {
	client      download.Client
	cfg         domain.DownloadClientConfig
	clientHost  string
	allowedDirs []string
	res         *DownloadPollResult
}

// importOutcome is what an import left, for the shared bookkeeping.
type importOutcome struct {
	// committedErr: the import committed, and its cleanup did not finish.
	committedErr error
	// keepErr: imported, but the download holds what the import did not
	// take.
	keepErr error
	// err and title: why the job was not imported, and its block title.
	err   error
	title string
	// kept are the job's messages once imported.
	kept []domain.TrackedDownloadStatusMessage
	// announce, when set, runs once the client is told of the import.
	announce func()
}

// importJob imports a completed download: the adapter says whether it can
// be imported and runs the import, and the job is left imported, with its
// cleanup unfinished, or blocked.
func (s *Service) importJob(ctx context.Context, p *clientPoll, a mediaAdapter, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, error) {
	if title, msg := a.importable(ctx, job, item); title != "" {
		p.res.Blocked++
		return s.blockJob(ctx, job, title, msg, now)
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImporting {
		// An import this process did not finish: the journal recovered
		// it. It starts again.
		next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportFailed, "", now)
		if err != nil {
			return job, err
		}
		job = next
	}
	started, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobImportStarted, download.Generation(p.cfg.Kind, item), now)
	if err != nil {
		return job, err
	}
	job, out, err := a.importDownload(ctx, p, started, item, now)
	if err != nil {
		return job, err
	}
	if domain.DownloadJobState(job.State) == domain.DownloadJobImported {
		if out.committedErr != nil {
			// The import committed; its cleanup did not finish. Finishing
			// the job retries it and counts the download blocked until it
			// is done; until then nothing proves the download may go.
			return s.setJobMessages(ctx, job, message(importCleanupUnfinished, out.committedErr.Error()), now)
		}
		if out.keepErr != nil {
			// Everything targeted is in the library, but the download
			// holds what the import did not take: it stays, and says why.
			p.res.Blocked++
			return s.setJobMessages(ctx, job, message("Import blocked", out.keepErr.Error()), now)
		}
		p.res.Imported++
		_ = p.client.MarkItemAsImported(ctx, item.DownloadID)
		if out.announce != nil {
			out.announce()
		}
		return s.setJobMessages(ctx, job, out.kept, now)
	}
	p.res.Blocked++
	return s.blockJob(ctx, job, out.title, out.err.Error(), now)
}

// releaseTitle is the title a job's release was grabbed under, or the
// client's title of an item nothing grabbed.
func releaseTitle(job sqlc.DownloadJob, item download.DownloadItem) string {
	if g := grabInfoOf(job); strings.TrimSpace(g.Title) != "" {
		return g.Title
	}
	return item.Title
}

// adapterFor is the adapter of a media type: series downloads are TV's,
// every other one a movie's.
func adapterFor(mediaType domain.MediaType, movie *movieAdapter, tv *tvAdapter) mediaAdapter {
	if mediaType == domain.MediaTypeSeries {
		return tv
	}
	return movie
}

// trackJob matches an item the client lists to its job, creating an
// external job for an item nothing tracks; see trackItem. known is what the
// item's job, if it has one, already records.
func (s *Service) trackJob(ctx context.Context, cfg domain.DownloadClientConfig, a mediaAdapter, known jobs.Details, item download.DownloadItem, now time.Time) (sqlc.DownloadJob, bool, error) {
	if err := a.prepare(ctx, item.Title, known); err != nil {
		return sqlc.DownloadJob{}, false, err
	}
	target := func(d *jobs.Details) { a.target(item.Title, d) }
	return s.trackItem(ctx, cfg, item, now,
		func(gen string) (sqlc.DownloadJob, error) {
			var d jobs.Details
			target(&d)
			return s.createExternalJob(ctx, cfg, item, gen, a.mediaType(), d, now)
		}, target)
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

func (a *movieAdapter) prepare(ctx context.Context, _ string, _ jobs.Details) error {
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

// tvAdapter decides for a series download.
type tvAdapter struct {
	s        *Service
	imp      *importer.Importer
	settings loadedSettings
	state    *tvDecisionState
	// what the TV downloads that failed in this poll targeted, to search
	// again
	failedTargets []failedTVRetryTarget
	seenFailed    map[failedTVRetryKey]struct{}
	// lazy adapters (the live refresh) load the series, and the episodes of
	// each series an item names, on demand.
	lazy, seriesLoaded bool
	loadedEpisodes     map[int64]bool
}

// newLazyTVAdapter is the live refresh's TV adapter: nothing is loaded
// until an item needs it.
func newLazyTVAdapter(s *Service) *tvAdapter {
	return &tvAdapter{
		s: s, lazy: true, loadedEpisodes: make(map[int64]bool),
		state: &tvDecisionState{
			episodesBySeries: make(map[int64][]domain.Episode),
			episodesByID:     make(map[int64]domain.Episode),
		},
	}
}

func (a *tvAdapter) mediaType() domain.MediaType { return domain.MediaTypeSeries }

// ensureSeries loads the library's series for title matching, once.
func (a *tvAdapter) ensureSeries(ctx context.Context) error {
	if !a.lazy || a.seriesLoaded {
		return nil
	}
	byID, list, err := a.s.loadSeriesForTitleMatching(ctx)
	if err != nil {
		return err
	}
	a.state.seriesByID, a.state.series, a.seriesLoaded = byID, list, true
	return nil
}

// prepare loads the series and the episodes of the series the item names:
// they name the job's target, and an item whose episodes cannot be read now
// waits for them.
func (a *tvAdapter) prepare(ctx context.Context, title string, known jobs.Details) error {
	if !a.lazy {
		return nil
	}
	if err := a.ensureSeries(ctx); err != nil {
		return err
	}
	seriesID := known.SeriesID
	if seriesID == 0 {
		if ser := matchTitleToSeries(title, a.state.series); ser != nil {
			seriesID = ser.ID
		}
	}
	if seriesID <= 0 || a.loadedEpisodes[seriesID] {
		return nil
	}
	rows, err := a.s.store.ReadQueries().ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return err
	}
	eps := make([]domain.Episode, 0, len(rows))
	for _, row := range rows {
		ep := episodeFromSQLC(row)
		eps = append(eps, ep)
		a.state.episodesByID[ep.ID] = ep
	}
	a.state.episodesBySeries[seriesID] = eps
	a.loadedEpisodes[seriesID] = true
	return nil
}

func (a *tvAdapter) target(title string, d *jobs.Details) {
	st := a.state
	if st == nil {
		return
	}
	if d.SeriesID == 0 && len(st.series) > 0 {
		if ser := matchTitleToSeries(title, st.series); ser != nil {
			d.SeriesID = ser.ID
		}
	}
	if d.SeriesID > 0 && len(d.EpisodeIDs) == 0 {
		if ser, ok := st.seriesByID[d.SeriesID]; ok {
			if parsed := parseEpisodeOrSeasonTitle(title); parsed != nil && parsed.Episode != nil {
				for _, ep := range decision.MatchParsedEpisodes(ser, st.episodesBySeries[ser.ID], parsed.Episode, parsed.SeasonNumbers) {
					if !slices.Contains(d.EpisodeIDs, ep.ID) {
						d.EpisodeIDs = append(d.EpisodeIDs, ep.ID)
					}
				}
			}
		}
	}
	if d.SeasonNumber == nil {
		for _, id := range d.EpisodeIDs {
			if ep, ok := st.episodesByID[id]; ok {
				sn := ep.SeasonNumber
				d.SeasonNumber = &sn
				break
			}
		}
	}
}
