package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func hubParsedForGrab(hubRes indexer.HubSearchResult) []indexer.ParsedRelease {
	if len(hubRes.AllParsed) > 0 {
		return hubRes.AllParsed
	}
	return hubRes.Parsed
}

// SearchMovies searches automatic-search-enabled indexers for each movie ID and grabs
// the highest-ranked approved release when found.
func (s *Service) SearchMovies(ctx context.Context, movieIDs []int64, isUserInvoked bool) (int, error) {
	if len(movieIDs) == 0 {
		return 0, nil
	}

	indexers, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return 0, err
	}
	state, err := s.loadDecisionState(ctx, idxMap)
	if err != nil {
		return 0, err
	}

	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		return 0, err
	}
	proxyTags := buildProxyTagSet(proxies)

	grabbed := 0
	freeSpace := make(map[string]cachedFreeSpaceResult)
	var spaceErrs []error
	for _, movieID := range movieIDs {
		movie, ok := state.movieByID[movieID]
		if !ok {
			// The batch stops here; what it found before goes with it.
			return grabbed, errors.Join(append(spaceErrs, fmt.Errorf("movie %d not found", movieID))...)
		}

		var matchingIdx []domain.IndexerConfig
		for _, cfg := range indexers {
			if !cfg.Enabled || !cfg.EnableAutomaticSearch {
				continue
			}
			if !indexerMatchesMediaTags(cfg.Tags, movie.Tags, proxyTags) {
				continue
			}
			if blocked, _ := s.backoff.IsBlocked(cfg.ID); blocked {
				continue
			}
			matchingIdx = append(matchingIdx, cfg)
		}

		var releases []domain.ReleaseInfo
		if len(matchingIdx) > 0 {
			hubRes := s.indexerHub.SearchMovies(ctx, matchingIdx, proxies, indexer.MovieQuery{
				Title:  movie.Title,
				Year:   movie.Year,
				TMDBID: movie.TMDBID,
				IMDbID: movie.IMDbID,
			})
			for _, pr := range hubParsedForGrab(hubRes) {
				releases = append(releases, pr.Release)
			}
		}

		now := s.nowFn().UTC()
		_ = s.store.WriteQueries().UpdateMovieLastSearchTime(ctx, sqlc.UpdateMovieLastSearchTimeParams{
			LastSearchTime: sql.NullString{String: now.Format(time.RFC3339Nano), Valid: true},
			ID:             movie.ID,
		})

		if len(releases) == 0 {
			continue
		}

		evalCtx := s.buildEvalContext(state, true, isUserInvoked)
		mCopy := movie
		evalCtx.Movie = &mCopy
		evalCtx.Movies = []domain.Movie{mCopy}
		evalCtx.SearchMovieID = movie.ID
		if mf, hasFile := state.movieFiles[movie.ID]; hasFile {
			mfCopy := mf
			evalCtx.ExistingFile = &mfCopy
		}
		queue, qerr := s.movieQueue(ctx)
		if qerr != nil {
			return grabbed, errors.Join(append(spaceErrs, qerr)...)
		}
		evalCtx.Queue = queuedMovieReleases(queue, state.movieByID)
		if ferr := s.setMovieFreeSpace(ctx, &evalCtx, movie, state.settings.naming, freeSpace); ferr != nil {
			// The space of one movie's folder is not another's.
			spaceErrs = append(spaceErrs, ferr)
			continue
		}

		decisions := s.engine.Evaluate(releases, evalCtx)
		ranked := decision.PrioritizeWithContext(decisions, evalCtx)
		for _, d := range ranked {
			if !d.Approved || d.Candidate.Movie == nil {
				continue
			}
			if _, gerr := s.GrabRelease(ctx, *d.Candidate.Movie, d.Candidate.Release); gerr == nil {
				grabbed++
				break
			}
		}
	}

	return grabbed, errors.Join(spaceErrs...)
}

func matchReleaseToLibraryMovie(parsed domain.ParsedMovieInfo, release domain.ReleaseInfo, ctx decision.EvalContext) (*domain.Movie, error) {
	candidates := ctx.Movies
	if len(candidates) == 0 && ctx.Movie != nil {
		candidates = []domain.Movie{*ctx.Movie}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	tmdbID := release.TMDBID
	if tmdbID == 0 {
		tmdbID = parsed.TMDBID
	}
	imdbID := parser.NormalizeImdbID(release.IMDbID)
	if imdbID == "" {
		imdbID = parser.NormalizeImdbID(parsed.IMDbID)
	}

	for i := range candidates {
		m := candidates[i]
		if tmdbID > 0 && m.TMDBID == tmdbID {
			return &m, nil
		}
		if imdbID != "" && m.IMDbID != "" && strings.EqualFold(imdbID, parser.NormalizeImdbID(m.IMDbID)) {
			return &m, nil
		}
	}

	for i := range candidates {
		m := candidates[i]
		if movieMatchesTitleAndYear(m, parsed) {
			return &m, nil
		}
	}
	return nil, nil
}

func matchTitleToMovie(title string, movies []domain.Movie) *domain.Movie {
	if strings.TrimSpace(title) == "" || len(movies) == 0 {
		return nil
	}
	parsed := parser.ParseMovieTitle(title)
	if parsed == nil {
		return nil
	}
	m, _ := matchReleaseToLibraryMovie(*parsed, domain.ReleaseInfo{Title: title}, decision.EvalContext{Movies: movies})
	return m
}

func movieMatchesTitleAndYear(m domain.Movie, parsed domain.ParsedMovieInfo) bool {
	if parsed.Year > 0 && m.Year > 0 {
		diff := parsed.Year - m.Year
		secMatch := m.SecondaryYear != nil && absInt(parsed.Year-*m.SecondaryYear) <= 1
		if (diff < -1 || diff > 1) && !secMatch {
			return false
		}
	}

	targets := make([]string, 0, 3+len(m.AlternateTitles)*2)
	addTarget := func(t string) {
		norm := parser.NormalizeTitle(t)
		if norm != "" {
			targets = append(targets, norm)
		}
	}
	addTarget(m.Title)
	addTarget(m.OriginalTitle)
	addTarget(m.CleanTitle)
	for _, at := range m.AlternateTitles {
		addTarget(at.Title)
		addTarget(at.CleanTitle)
	}

	for _, pt := range parsed.MovieTitles {
		norm := parser.NormalizeTitle(pt)
		if norm == "" {
			continue
		}
		if slices.Contains(targets, norm) {
			return true
		}
	}
	return false
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// setMovieFreeSpace gives a movie's evaluation the free space where its
// file would be placed, so a release that would not fit is rejected, as
// for TV. A free space that cannot be measured stops the movie's grabs.
// The place is the folder naming puts the file in, below the movie's folder
// as the import builds it when none is stored, as the import measures it;
// when that folder depends on the release (its quality, group or edition,
// say), no grab-time check is made and the import's placement check
// decides.
func (s *Service) setMovieFreeSpace(ctx context.Context, evalCtx *decision.EvalContext, movie domain.Movie, naming organizer.NamingConfig, cache map[string]cachedFreeSpaceResult) error {
	if evalCtx.MediaManagement.SkipFreeSpaceCheckWhenImporting {
		return nil
	}
	if r := evalCtx.MediaManagement.MinimumFreeSpaceWhenImporting; r > math.MaxInt64/(1024*1024) {
		return fmt.Errorf("%w: movie %q: import reserve %d MiB exceeds the supported range", ErrInsufficientDiskSpace, movie.Title, r)
	}
	// Only a movie with neither a folder nor a root falls back to the
	// first movie root, as the import does.
	var roots []string
	if strings.TrimSpace(movie.Path) == "" && strings.TrimSpace(movie.RootFolderPath) == "" {
		_, movieRoots, _, err := s.loadRootFolderLists(ctx)
		if err != nil {
			return fmt.Errorf("measure available disk space for movie %q: %w", movie.Title, err)
		}
		roots = movieRoots
	}
	movie.Path = importer.MovieFolderPath(organizer.NewBuilder(naming), movie, roots)
	if movie.Path == "" {
		return fmt.Errorf("measure available disk space for movie %q: destination path is empty", movie.Title)
	}
	target, known := movieFileFolder(movie, naming)
	if !known {
		return nil
	}
	// A folder not made yet is measured on its nearest existing ancestor;
	// one that cannot be looked up is not measured at all.
	key, _, err := resolveExistingPath(target)
	if err != nil {
		return fmt.Errorf("measure available disk space for movie %q: %w", movie.Title, err)
	}
	res, ok := cache[key]
	if !ok {
		res.avail, res.err = s.measureAvailableSpaceForPath(key)
		cache[key] = res
	}
	if res.err != nil {
		return res.err
	}
	avail := res.avail
	evalCtx.FreeSpaceBytes = &avail
	return nil
}

// movieFileFolder is the folder naming puts a file of movie in, rendered
// as the importer renders it, and whether it is known before the release
// is: two files that differ in everything a release decides (scene name,
// group, edition, quality and its revision, languages, media info and
// custom formats) must land in the same folder.
func movieFileFolder(movie domain.Movie, naming organizer.NamingConfig) (string, bool) {
	b := organizer.NewBuilder(naming)
	type probe struct {
		file domain.MovieFile
		cfs  []domain.CustomFormat
	}
	probes := []probe{{
		file: domain.MovieFile{SceneName: "a", ReleaseGroup: "a", Edition: "a",
			Quality: domain.QualityModel{Quality: domain.QualitySDTV, Revision: domain.Revision{Version: 1}},
			MediaInfo: &domain.MediaInfo{ContainerFormat: "MPEG-4", VideoFormat: "AVC", VideoCodecID: "avc1", VideoBitDepth: 8,
				Height: 480, Width: 720, Resolution: "720x480", ScanType: "Progressive", VideoFPS: 24, AudioCodec: "AAC", AudioChannels: 2,
				AudioLanguages: []string{"eng"}, Subtitles: []string{"eng"}}},
		cfs: []domain.CustomFormat{{Name: "a", IncludeCustomFormatWhenRenaming: true}},
	}, {
		file: domain.MovieFile{SceneName: "b", ReleaseGroup: "b", Edition: "b",
			Quality:   domain.QualityModel{Quality: domain.QualityWEBDL1080p, Revision: domain.Revision{Version: 2, Real: 1, IsRepack: true}},
			Languages: []domain.Language{{ID: 2, Name: "French"}},
			MediaInfo: &domain.MediaInfo{ContainerFormat: "Matroska", VideoFormat: "HEVC", VideoCodecID: "hvc1", VideoBitDepth: 10, VideoMultiViewCount: 2,
				Height: 2160, Width: 3840, Resolution: "3840x2160", ScanType: "Interlaced", VideoFPS: 50, AudioCodec: "TrueHD", AudioChannels: 8,
				AudioAtmos: true, AudioLanguages: []string{"fra"}, Subtitles: []string{"fra"}}},
		cfs: []domain.CustomFormat{{Name: "b", IncludeCustomFormatWhenRenaming: true}},
	}}
	dir := filepath.Dir(b.BuildFilePath(movie, probes[0].file, ".mkv", probes[0].cfs))
	if filepath.Dir(b.BuildFilePath(movie, probes[1].file, ".mkv", probes[1].cfs)) != dir {
		return "", false
	}
	return dir, true
}
