package scheduler

import (
	"context"
	"slices"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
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

	// recordFailure blocklists the job's release and, when blocklistOnly
	// is "", records the failure in history, in one transaction.
	recordFailure(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, downloadID, failMsg, blocklistOnly string, now time.Time) error
	// failed is told of a job that just failed in this poll.
	failed(ctx context.Context, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, failMsg string, now time.Time)
	// redownload searches again after the user blocklisted a queue item.
	redownload(ctx context.Context, job sqlc.DownloadJob)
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
	s      *Service
	movies []domain.Movie
	// lazy adapters (the live refresh) load movies on first prepare.
	lazy, loaded bool
}

func (a *movieAdapter) mediaType() domain.MediaType { return domain.MediaTypeMovie }

func (a *movieAdapter) prepare(ctx context.Context, _ string, _ jobs.Details) error {
	if !a.lazy || a.loaded {
		return nil
	}
	movies, err := a.s.loadMoviesForTitleMatching(ctx)
	if err != nil {
		return err
	}
	a.movies, a.loaded = movies, true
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
	s     *Service
	state *tvDecisionState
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
