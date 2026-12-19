package scheduler

import (
	"context"
	"errors"
	"fmt"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// RssSyncResult summarizes one RSS sync cycle.
type RssSyncResult struct {
	IndexersQueried   int      `json:"indexersQueried"`
	ReleasesEvaluated int      `json:"releasesEvaluated"`
	Grabbed           int      `json:"grabbed"`
	GrabErrors        []string `json:"grabErrors,omitempty"`
}

// RssSync fetches RSS feeds from enabled, non-backed-off indexers, evaluates releases against
// the movie and TV libraries and decision engines, and grabs the highest-ranked approved releases.
func (s *Service) RssSync(ctx context.Context) (RssSyncResult, error) {
	indexers, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return RssSyncResult{}, err
	}
	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		return RssSyncResult{}, err
	}

	state, err := s.loadDecisionState(ctx, idxMap)
	if err != nil {
		return RssSyncResult{}, err
	}
	tvState, err := s.loadTVDecisionState(ctx, idxMap, proxies)
	if err != nil {
		return RssSyncResult{}, err
	}

	var (
		res           RssSyncResult
		movieReleases []domain.ReleaseInfo
		fetchErrs     []error
		queriedIDs    = make(map[int64]struct{})
	)

	if len(state.movies) > 0 || len(tvState.series) == 0 {
		var eligible []domain.IndexerConfig
		for _, cfg := range indexers {
			if !cfg.Enabled || !cfg.EnableRSS {
				continue
			}
			if blocked, _ := s.backoff.IsBlocked(cfg.ID); blocked {
				continue
			}
			eligible = append(eligible, cfg)
			queriedIDs[cfg.ID] = struct{}{}
		}
		if len(eligible) > 0 {
			hubRes := s.indexerHub.FetchRSS(ctx, eligible, proxies)
			for _, e := range hubRes.Errors {
				if e.Blocked {
					continue
				}
				fetchErrs = append(fetchErrs, fmt.Errorf("indexer %q: %s", e.IndexerName, e.Error))
			}
			for _, pr := range hubParsedForGrab(hubRes) {
				movieReleases = append(movieReleases, pr.Release)
			}
		}
	}

	res.ReleasesEvaluated = len(movieReleases)
	if len(movieReleases) > 0 && len(state.movies) > 0 {
		evalCtx := s.buildEvalContext(state, false, false)
		grouped, gerr := s.groupReleasesByMovie(movieReleases, evalCtx)
		if gerr != nil {
			res.IndexersQueried = len(queriedIDs)
			return res, gerr
		}

		freeSpace := make(map[string]cachedFreeSpaceResult)
		for _, movie := range state.movies {
			mReleases := grouped[movie.ID]
			if len(mReleases) == 0 {
				continue
			}

			movieCtx := evalCtx
			mCopy := movie
			movieCtx.Movie = &mCopy
			movieCtx.Movies = []domain.Movie{mCopy}
			if mf, ok := state.movieFiles[movie.ID]; ok {
				mfCopy := mf
				movieCtx.ExistingFile = &mfCopy
			}
			queue, qerr := s.movieQueue(ctx)
			if qerr != nil {
				// Without the queue a release already on its way would be
				// grabbed again.
				res.GrabErrors = append(res.GrabErrors, fmt.Sprintf("movie %d: %v", movie.ID, qerr))
				continue
			}
			movieCtx.Queue = queuedMovieReleases(queue, state.movieByID)
			if ferr := s.setMovieFreeSpace(ctx, &movieCtx, movie, state.settings.naming, freeSpace); ferr != nil {
				res.GrabErrors = append(res.GrabErrors, ferr.Error())
				continue
			}

			decisions := s.engine.Evaluate(mReleases, movieCtx)
			ranked := decision.PrioritizeWithContext(decisions, movieCtx)
			for _, d := range ranked {
				if !d.Approved || d.Candidate.Movie == nil {
					continue
				}
				if _, grabErr := s.GrabRelease(ctx, *d.Candidate.Movie, d.Candidate.Release); grabErr == nil {
					res.Grabbed++
					break
				} else if !errors.Is(grabErr, errGrabOfFailedDownload) {
					res.GrabErrors = append(res.GrabErrors, grabErr.Error())
					if errors.Is(grabErr, errGrabNotRecorded) {
						// The client has this release: no other is tried.
						break
					}
				}
			}
		}
	}

	tvFetchedCount := s.rssSyncTV(ctx, indexers, proxies, tvState, &res, queriedIDs, &fetchErrs)
	res.IndexersQueried = len(queriedIDs)

	if res.IndexersQueried > 0 && len(movieReleases) == 0 && tvFetchedCount == 0 && len(fetchErrs) >= res.IndexersQueried {
		return res, errors.Join(fetchErrs...)
	}

	return res, nil
}

func (s *Service) groupReleasesByMovie(releases []domain.ReleaseInfo, evalCtx decision.EvalContext) (map[int64][]domain.ReleaseInfo, error) {
	grouped := make(map[int64][]domain.ReleaseInfo)
	for _, rel := range releases {
		parsed := parser.ParseMovieTitle(rel.Title)
		var parsedVal domain.ParsedMovieInfo
		if parsed != nil {
			parsedVal = *parsed
		} else {
			parsedVal = domain.ParsedMovieInfo{
				ReleaseTitle: rel.Title,
				Quality:      parser.ParseQuality(rel.Title),
				Languages:    parser.ParseLanguages(rel.Title),
			}
		}

		movie, err := matchReleaseToLibraryMovie(parsedVal, rel, evalCtx)
		if err != nil {
			return nil, err
		}
		if movie == nil {
			continue
		}
		grouped[movie.ID] = append(grouped[movie.ID], rel)
	}
	return grouped, nil
}

func (s *Service) rssSyncTV(
	ctx context.Context,
	rssIndexers []domain.IndexerConfig,
	proxies []domain.IndexerProxyConfig,
	tvState tvDecisionState,
	res *RssSyncResult,
	queriedIDs map[int64]struct{},
	fetchErrs *[]error,
) int {
	if len(rssIndexers) == 0 || len(tvState.series) == 0 {
		return 0
	}

	var eligible []domain.IndexerConfig
	for _, cfg := range rssIndexers {
		if !cfg.Enabled || !cfg.EnableRSS {
			continue
		}
		if blocked, _ := s.backoff.IsBlocked(cfg.ID); blocked {
			continue
		}
		eligible = append(eligible, cfg)
		queriedIDs[cfg.ID] = struct{}{}
	}
	if len(eligible) == 0 {
		return 0
	}

	hubRes := s.indexerHub.FetchRSSTV(ctx, eligible, proxies)
	for _, e := range hubRes.Errors {
		if e.Blocked {
			continue
		}
		*fetchErrs = append(*fetchErrs, fmt.Errorf("indexer %q: %s", e.IndexerName, e.Error))
	}

	res.ReleasesEvaluated += len(hubRes.Parsed)
	if len(hubRes.Parsed) == 0 {
		return 0
	}

	tvCtx, qerr := s.buildTVEvalContext(ctx, tvState, nil)
	if qerr != nil {
		res.GrabErrors = append(res.GrabErrors, qerr.Error())
		return len(hubRes.Parsed)
	}
	grabbed, _, grabErr := s.evaluateAndGrabTVReleases(ctx, hubRes.Parsed, tvState.episodeFilesByID, tvCtx, nil)
	res.Grabbed += grabbed
	if grabErr != nil {
		res.GrabErrors = append(res.GrabErrors, grabErr.Error())
	}
	return len(hubRes.Parsed)
}
