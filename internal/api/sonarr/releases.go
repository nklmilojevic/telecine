package sonarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func (s *Server) registerReleaseRoutes() {
	s.mux.HandleFunc("GET /api/v3/release", s.handleGetReleases)
	s.mux.HandleFunc("POST /api/v3/release", s.handleGrabRelease)
}

func (s *Server) handleGetReleases(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	var (
		ser       *domain.Series
		seasonPtr *int
		targetEps []domain.Episode
		kind      = decision.EpisodeSearchSeries
	)

	if rawEpID := strings.TrimSpace(q.Get("episodeId")); rawEpID != "" {
		epID, err := strconv.ParseInt(rawEpID, 10, 64)
		if err != nil || epID <= 0 {
			writeError(w, http.StatusBadRequest, "episodeId must be a positive integer", s.redactor)
			return
		}
		ep, err := s.series.GetEpisode(ctx, epID)
		if err != nil {
			if errors.Is(err, library.ErrEpisodeNotFound) {
				writeError(w, http.StatusNotFound, "Episode not found", s.redactor)
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		loadedSer, err := s.series.Get(ctx, ep.SeriesID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		ser = loadedSer
		sn := ep.SeasonNumber
		seasonPtr = &sn
		targetEps = []domain.Episode{*ep}
		kind = decision.EpisodeSearchSingle
	} else if rawSerID := strings.TrimSpace(q.Get("seriesId")); rawSerID != "" {
		serID, err := strconv.ParseInt(rawSerID, 10, 64)
		if err != nil || serID <= 0 {
			writeError(w, http.StatusBadRequest, "seriesId must be a positive integer", s.redactor)
			return
		}
		loadedSer, err := s.series.Get(ctx, serID)
		if err != nil {
			if errors.Is(err, library.ErrSeriesNotFound) {
				writeError(w, http.StatusNotFound, "Series not found", s.redactor)
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		ser = loadedSer
		if rawSeason := strings.TrimSpace(q.Get("seasonNumber")); rawSeason != "" {
			sn, serr := strconv.Atoi(rawSeason)
			if serr != nil || sn < 0 {
				writeError(w, http.StatusBadRequest, "seasonNumber must be a non-negative integer", s.redactor)
				return
			}
			seasonPtr = &sn
			kind = decision.EpisodeSearchSeason
		}
		eps, err := s.series.ListEpisodes(ctx, ser.ID, seasonPtr)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		targetEps = eps
	} else {
		writeError(w, http.StatusBadRequest, "episodeId or seriesId is required", s.redactor)
		return
	}

	allEps, err := s.series.ListEpisodes(ctx, ser.ID, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	epFiles, err := s.series.ListEpisodeFiles(ctx, ser.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	indexers, indexersByID, err := s.loadIndexers(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	proxies, err := s.loadIndexerProxies(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	proxyTags := make(map[int64]struct{})
	for _, p := range proxies {
		for _, tid := range p.Tags {
			proxyTags[tid] = struct{}{}
		}
	}

	eligible := make([]domain.IndexerConfig, 0, len(indexers))
	for _, idx := range indexers {
		if !idx.Enabled || !idx.EnableInteractiveSearch {
			continue
		}
		if !indexerMatchesSeriesTags(idx.Tags, ser.Tags, proxyTags) {
			continue
		}
		eligible = append(eligible, idx)
	}

	var epNumPtr *int
	if kind == decision.EpisodeSearchSingle && len(targetEps) == 1 {
		en := targetEps[0].EpisodeNumber
		epNumPtr = &en
	}

	hub := indexer.NewHub(
		indexer.WithHubStats(s.stats),
		indexer.WithHubClock(s.nowFn),
		indexer.WithHubRedactor(s.redactor),
		indexer.WithHubClientFactory(func(cfg domain.IndexerConfig, _ *domain.IndexerProxyConfig) (indexer.Client, error) {
			return s.indexerFactory(cfg)
		}),
	)

	searchRes := hub.SearchTV(ctx, eligible, proxies, indexer.TVSearchQuery{
		Title:   ser.Title,
		TVDBID:  ser.TVDBID,
		IMDbID:  ser.IMDbID,
		Season:  seasonPtr,
		Episode: epNumPtr,
	})
	s.cacheParsedReleases(searchRes.Parsed)

	profiles, err := s.loadQualityProfilesMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	cfs, err := s.loadCustomFormatsList(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	qDefs, err := s.loadQualityDefinitionsMap(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	blocklistRows, err := s.store.ReadQueries().ListBlocklistBySeries(ctx, ser.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	blocklist := make([]domain.BlocklistItem, 0, len(blocklistRows))
	for _, br := range blocklistRows {
		if bi, berr := seriesBlocklistToDomain(br); berr == nil {
			blocklist = append(blocklist, bi)
		}
	}

	targetEpIDs := make([]int64, 0, len(targetEps))
	for _, ep := range targetEps {
		targetEpIDs = append(targetEpIDs, ep.ID)
	}
	seasonEps := make(map[int][]domain.Episode)
	for _, ep := range allEps {
		seasonEps[ep.SeasonNumber] = append(seasonEps[ep.SeasonNumber], ep)
	}

	cfEval := customformat.NewEvaluator()
	efCFs := make(map[int64][]domain.CustomFormat, len(epFiles))
	for _, ef := range epFiles {
		if len(cfs) > 0 {
			if matched, cerr := cfEval.Calculate(cfs, newInputFromEpisodeFile(*ser, ef)); cerr == nil {
				efCFs[ef.ID] = matched
			}
		}
	}

	evalCtx := decision.DefaultEpisodeDecisionContext()
	evalCtx.Now = s.nowFn().UTC()
	evalCtx.Profile = profiles[ser.QualityProfileID]
	evalCtx.Profiles = profiles
	evalCtx.QualityDefinitions = qDefs
	evalCtx.CustomFormats = cfs
	evalCtx.FormatEvaluator = cfEval
	evalCtx.Indexers = indexersByID
	evalCtx.SeriesList = []domain.Series{*ser}
	evalCtx.EpisodesBySeries = map[int64][]domain.Episode{ser.ID: allEps}
	evalCtx.SeasonEpisodes = seasonEps
	evalCtx.EpisodeFileCustomFormats = efCFs
	evalCtx.Blocklist = blocklist

	snVal := 0
	if seasonPtr != nil {
		snVal = *seasonPtr
	}
	epVal := 0
	if epNumPtr != nil {
		epVal = *epNumPtr
	}
	evalCtx.SearchCriteria = &decision.EpisodeSearchCriteria{
		Kind:              kind,
		SeriesID:          ser.ID,
		SeasonNumber:      snVal,
		EpisodeNumber:     epVal,
		Episodes:          targetEps,
		EpisodeIDs:        targetEpIDs,
		IsSeasonSearch:    kind == decision.EpisodeSearchSeason,
		InteractiveSearch: true,
		UserInvokedSearch: true,
	}

	mapper := buildSearchEpisodeMapper(*ser, allEps, epFiles)
	engine := decision.NewEpisodeEngineWithMapper(mapper)
	decisions := engine.EvaluateReleases(evalCtx, searchRes.Releases)
	ranked := decision.PrioritizeEpisodeDecisionsWithContext(decisions, evalCtx)

	now := s.nowFn().UTC()
	out := make([]ReleaseResource, 0, len(ranked))
	for idx, d := range ranked {
		out = append(out, episodeDecisionToReleaseResource(d, idx, qDefs, now))
	}
	writeJSON(w, http.StatusOK, out)
}

func buildSearchEpisodeMapper(ser domain.Series, allEps []domain.Episode, epFiles []domain.EpisodeFile) decision.EpisodeMapper {
	filesByID := make(map[int64]domain.EpisodeFile, len(epFiles))
	for _, ef := range epFiles {
		filesByID[ef.ID] = ef
	}

	targets := make([]string, 0, 2+len(ser.AlternateTitles))
	if c := parser.CleanSeriesTitle(ser.Title); c != "" {
		targets = append(targets, c)
	}
	if ser.CleanTitle != "" {
		targets = append(targets, ser.CleanTitle)
	}
	for _, at := range ser.AlternateTitles {
		if c := parser.CleanSeriesTitle(at.Title); c != "" {
			targets = append(targets, c)
		}
		if at.CleanTitle != "" {
			targets = append(targets, at.CleanTitle)
		}
	}

	return func(parsed *parser.EpisodeParseResult, _ domain.ReleaseInfo, _ decision.EpisodeDecisionContext) (decision.RemoteEpisode, error) {
		var remote decision.RemoteEpisode
		if parsed == nil || parsed.Episode == nil {
			return remote, nil
		}
		remote.ParsedEpisodeInfo = parsed.Episode
		remote.SeasonNumbers = parsed.SeasonNumbers

		cleanParsed := parser.CleanSeriesTitle(parsed.Episode.SeriesTitle)
		if !slices.Contains(targets, cleanParsed) {
			return remote, nil
		}
		serCopy := ser
		remote.Series = &serCopy
		remote.MappedFromSearch = true

		var matched []domain.Episode
		if parsed.Episode.FullSeason {
			for _, ep := range allEps {
				if slices.Contains(parsed.SeasonNumbers, ep.SeasonNumber) || ep.SeasonNumber == parsed.Episode.SeasonNumber {
					matched = append(matched, ep)
				}
			}
		} else {
			for _, ep := range allEps {
				if ep.SeasonNumber == parsed.Episode.SeasonNumber && slices.Contains(parsed.Episode.EpisodeNumbers, ep.EpisodeNumber) {
					matched = append(matched, ep)
				}
			}
		}
		remote.Episodes = matched

		var existingFiles []domain.EpisodeFile
		seenEF := make(map[int64]struct{})
		for _, ep := range matched {
			if ep.HasFile() {
				if _, seen := seenEF[*ep.EpisodeFileID]; !seen {
					if ef, ok := filesByID[*ep.EpisodeFileID]; ok {
						existingFiles = append(existingFiles, ef)
						seenEF[*ep.EpisodeFileID] = struct{}{}
					}
				}
			}
		}
		remote.EpisodeFiles = existingFiles
		return remote, nil
	}
}

func episodeDecisionToReleaseResource(
	d decision.EpisodeDecision,
	weight int,
	qDefs map[int]domain.QualityDefinition,
	now time.Time,
) ReleaseResource {
	rel := d.RemoteEpisode.Release
	parsed := d.RemoteEpisode.EffectiveParsed()
	qm := qualityModelToResource(parsed.Quality)
	qWeight := qm.Quality.ID
	if qd, ok := qDefs[qm.Quality.ID]; ok {
		qWeight = qd.Weight
	}

	cfs := make([]CustomFormatResource, 0, len(d.RemoteEpisode.CustomFormats))
	for _, cf := range d.RemoteEpisode.CustomFormats {
		cfs = append(cfs, customFormatToResource(cf))
	}

	langs := d.RemoteEpisode.EffectiveLanguages()
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}

	rejections := make([]string, 0, len(d.Rejections))
	for _, rej := range d.Rejections {
		rejections = append(rejections, rej.Reason)
	}

	var age int
	var ageHours, ageMinutes float64
	if !rel.PublishDate.IsZero() {
		dur := now.Sub(rel.PublishDate)
		if dur < 0 {
			dur = 0
		}
		age = int(dur.Hours() / 24)
		ageHours = dur.Hours()
		ageMinutes = dur.Minutes()
	}

	var leechers *int
	if rel.Peers != nil {
		l := *rel.Peers
		if rel.Seeders != nil {
			l = max(0, l-*rel.Seeders)
		}
		leechers = &l
	}

	var (
		seriesIDPtr   *int64
		mappedSerPtr  *int64
		epIDPtr       *int64
		epIDs         = make([]int64, 0, len(d.RemoteEpisode.Episodes))
		mappedEpInfos = make([]ReleaseEpisodeResource, 0, len(d.RemoteEpisode.Episodes))
		mappedSeason  *int
		mappedEpNums  = make([]int, 0, len(d.RemoteEpisode.Episodes))
		tvdbID        int
	)
	if d.RemoteEpisode.Series != nil {
		sid := d.RemoteEpisode.Series.ID
		seriesIDPtr = &sid
		mappedSerPtr = &sid
		tvdbID = d.RemoteEpisode.Series.TVDBID
	}
	for i, ep := range d.RemoteEpisode.Episodes {
		if i == 0 {
			eid := ep.ID
			epIDPtr = &eid
			sn := ep.SeasonNumber
			mappedSeason = &sn
		}
		epIDs = append(epIDs, ep.ID)
		mappedEpNums = append(mappedEpNums, ep.EpisodeNumber)
		mappedEpInfos = append(mappedEpInfos, ReleaseEpisodeResource{
			ID:                    ep.ID,
			SeasonNumber:          ep.SeasonNumber,
			EpisodeNumber:         ep.EpisodeNumber,
			AbsoluteEpisodeNumber: ep.AbsoluteEpisodeNumber,
			Title:                 ep.Title,
		})
	}

	seasonNums := slices.Clone(d.RemoteEpisode.SeasonNumbers)
	if seasonNums == nil {
		seasonNums = []int{parsed.SeasonNumber}
	}
	epNums := slices.Clone(parsed.EpisodeNumbers)
	if epNums == nil {
		epNums = []int{}
	}
	absNums := slices.Clone(parsed.AbsoluteEpisodeNumbers)
	if absNums == nil {
		absNums = []int{}
	}

	proto := string(rel.Protocol)
	if !rel.Protocol.Valid() {
		proto = string(domain.ProtocolUnknown)
	}

	return ReleaseResource{
		ID:                           int64(weight + 1),
		GUID:                         rel.GUID,
		Quality:                      &qm,
		QualityWeight:                qWeight,
		Age:                          age,
		AgeHours:                     ageHours,
		AgeMinutes:                   ageMinutes,
		Size:                         rel.Size,
		IndexerID:                    rel.IndexerID,
		Indexer:                      rel.Indexer,
		ReleaseGroup:                 parsed.ReleaseGroup,
		ReleaseHash:                  parsed.ReleaseHash,
		Title:                        rel.Title,
		FullSeason:                   parsed.FullSeason,
		SceneSource:                  false,
		SeasonNumber:                 parsed.SeasonNumber,
		SeasonNumbers:                seasonNums,
		Languages:                    languagesToDTO(langs),
		LanguageWeight:               1,
		AirDate:                      parsed.AirDate,
		SeriesTitle:                  parsed.SeriesTitle,
		EpisodeNumbers:               epNums,
		AbsoluteEpisodeNumbers:       absNums,
		MappedSeasonNumber:           mappedSeason,
		MappedEpisodeNumbers:         mappedEpNums,
		MappedAbsoluteEpisodeNumbers: []int{},
		MappedSeriesID:               mappedSerPtr,
		MappedEpisodeInfo:            mappedEpInfos,
		Approved:                     d.Approved,
		TemporarilyRejected:          d.TemporarilyRejected,
		Rejected:                     !d.Approved,
		TVDBID:                       tvdbID,
		IMDbID:                       rel.IMDbID,
		TMDBID:                       rel.TMDBID,
		Rejections:                   rejections,
		PublishDate:                  formatTimeUTC(rel.PublishDate),
		CommentURL:                   rel.CommentURL,
		DownloadURL:                  rel.DownloadURL,
		InfoURL:                      rel.InfoURL,
		EpisodeRequested:             true,
		DownloadAllowed:              d.RemoteEpisode.DownloadAllowed,
		ReleaseWeight:                weight,
		CustomFormats:                cfs,
		CustomFormatScore:            d.RemoteEpisode.CustomFormatScore,
		MagnetURL:                    rel.MagnetURL,
		InfoHash:                     rel.InfoHash,
		Seeders:                      rel.Seeders,
		Leechers:                     leechers,
		Protocol:                     proto,
		IndexerFlags:                 int(rel.IndexerFlags),
		IsDaily:                      parsed.IsDaily,
		IsAbsoluteNumbering:          parsed.IsAbsoluteNumbering,
		IsPossibleSpecialEpisode:     parsed.IsPossibleSpecialEpisode,
		Special:                      parsed.Special,
		SeriesID:                     seriesIDPtr,
		EpisodeID:                    epIDPtr,
		EpisodeIDs:                   epIDs,
	}
}

func (s *Server) handleGrabRelease(w http.ResponseWriter, r *http.Request) {
	var req ReleaseResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	rel, _, ok := s.lookupCachedRelease(req.IndexerID, req.GUID)
	if !ok {
		if strings.TrimSpace(req.DownloadURL) == "" && strings.TrimSpace(req.MagnetURL) == "" {
			writeError(w, http.StatusNotFound, "Release not found in cache", s.redactor)
			return
		}
		rel = releaseInfoFromResource(req)
	}

	ctx := r.Context()
	ser, eps, err := s.resolveSeriesAndEpisodesForGrab(ctx, req, rel)
	if err != nil {
		if errors.Is(err, library.ErrSeriesNotFound) {
			writeError(w, http.StatusNotFound, "Series not found for release", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	if err := s.performGrab(ctx, ser, eps, rel); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	sid := ser.ID
	req.SeriesID = &sid
	req.MappedSeriesID = &sid
	if len(eps) > 0 {
		eid := eps[0].ID
		req.EpisodeID = &eid
		epIDs := make([]int64, 0, len(eps))
		for _, ep := range eps {
			epIDs = append(epIDs, ep.ID)
		}
		req.EpisodeIDs = epIDs
	}
	req.Approved = true
	req.Rejected = false
	req.DownloadAllowed = true
	if req.CustomFormats == nil {
		req.CustomFormats = []CustomFormatResource{}
	}
	if req.Languages == nil {
		req.Languages = []LanguageDTO{}
	}
	if req.Rejections == nil {
		req.Rejections = []string{}
	}
	if req.SeasonNumbers == nil {
		req.SeasonNumbers = []int{}
	}
	if req.EpisodeNumbers == nil {
		req.EpisodeNumbers = []int{}
	}
	if req.AbsoluteEpisodeNumbers == nil {
		req.AbsoluteEpisodeNumbers = []int{}
	}
	if req.MappedEpisodeNumbers == nil {
		req.MappedEpisodeNumbers = []int{}
	}
	if req.MappedAbsoluteEpisodeNumbers == nil {
		req.MappedAbsoluteEpisodeNumbers = []int{}
	}
	if req.MappedEpisodeInfo == nil {
		req.MappedEpisodeInfo = []ReleaseEpisodeResource{}
	}
	if req.EpisodeIDs == nil {
		req.EpisodeIDs = []int64{}
	}
	writeJSON(w, http.StatusOK, req)
}

func (s *Server) resolveSeriesAndEpisodesForGrab(ctx context.Context, req ReleaseResource, rel domain.ReleaseInfo) (domain.Series, []domain.Episode, error) {
	var ser *domain.Series
	var err error
	if req.SeriesID != nil && *req.SeriesID > 0 {
		ser, err = s.series.Get(ctx, *req.SeriesID)
	} else if req.MappedSeriesID != nil && *req.MappedSeriesID > 0 {
		ser, err = s.series.Get(ctx, *req.MappedSeriesID)
	} else if req.TVDBID > 0 {
		ser, err = s.series.GetByTVDBID(ctx, req.TVDBID)
	}
	if ser == nil && err == nil {
		if parsed := parser.ParseEpisodeTitleDetailed(rel.Title); parsed != nil && parsed.Episode != nil {
			clean := parser.CleanSeriesTitle(parsed.Episode.SeriesTitle)
			all, lerr := s.series.List(ctx)
			if lerr != nil {
				return domain.Series{}, nil, lerr
			}
			for i := range all {
				if parser.CleanSeriesTitle(all[i].Title) == clean || all[i].CleanTitle == clean {
					cp := all[i]
					ser = &cp
					break
				}
			}
		}
	}
	if err != nil {
		return domain.Series{}, nil, err
	}
	if ser == nil {
		return domain.Series{}, nil, library.ErrSeriesNotFound
	}

	allEps, err := s.series.ListEpisodes(ctx, ser.ID, nil)
	if err != nil {
		return domain.Series{}, nil, err
	}
	var matched []domain.Episode
	wantIDs := make(map[int64]struct{})
	for _, eid := range req.EpisodeIDs {
		wantIDs[eid] = struct{}{}
	}
	if req.EpisodeID != nil && *req.EpisodeID > 0 {
		wantIDs[*req.EpisodeID] = struct{}{}
	}
	if len(wantIDs) > 0 {
		for _, ep := range allEps {
			if _, ok := wantIDs[ep.ID]; ok {
				matched = append(matched, ep)
			}
		}
	} else if parsed := parser.ParseEpisodeTitleDetailed(rel.Title); parsed != nil && parsed.Episode != nil {
		for _, ep := range allEps {
			if parsed.Episode.FullSeason {
				if ep.SeasonNumber == parsed.Episode.SeasonNumber {
					matched = append(matched, ep)
				}
			} else if ep.SeasonNumber == parsed.Episode.SeasonNumber && slices.Contains(parsed.Episode.EpisodeNumbers, ep.EpisodeNumber) {
				matched = append(matched, ep)
			}
		}
	}
	return *ser, matched, nil
}

func (s *Server) performGrab(ctx context.Context, ser domain.Series, eps []domain.Episode, rel domain.ReleaseInfo) error {
	start := s.nowFn()
	if s.releaseGrabber != nil {
		err := s.releaseGrabber(ctx, ser, eps, rel)
		s.recordGrabTelemetry(ctx, rel, err == nil, s.nowFn().Sub(start), err)
		return err
	}

	clients, _, err := s.loadDownloadClients(ctx)
	if err != nil {
		return err
	}
	var chosen *domain.DownloadClientConfig
	for i := range clients {
		c := &clients[i]
		if !c.Enabled {
			continue
		}
		if rel.Protocol != "" && rel.Protocol != domain.ProtocolUnknown && downloadClientProtocol(*c) != rel.Protocol {
			continue
		}
		chosen = c
		break
	}
	if chosen == nil {
		return fmt.Errorf("no enabled download client configured for protocol %q", rel.Protocol)
	}

	dlClient, err := s.downloadClientFactory(*chosen)
	if err != nil {
		return fmt.Errorf("create download client %q: %w", chosen.Name, err)
	}

	addReq := download.AddRequest{
		Title:       rel.Title,
		DownloadURL: rel.DownloadURL,
		MediaType:   domain.MediaTypeSeries,
		InfoHash:    rel.InfoHash,
	}
	if addReq.DownloadURL == "" && rel.MagnetURL != "" {
		addReq.DownloadURL = rel.MagnetURL
	}
	if rel.IndexerID > 0 && rel.DownloadURL != "" && !strings.HasPrefix(strings.ToLower(rel.DownloadURL), "magnet:") {
		if idxCfg, ierr := s.getIndexer(ctx, rel.IndexerID); ierr == nil {
			if idxClient, cerr := s.indexerFactory(idxCfg); cerr == nil {
				if payload, derr := idxClient.FetchDownload(ctx, rel.DownloadURL); derr == nil && payload != nil {
					if len(payload.Data) > 0 {
						addReq.Data = payload.Data
						addReq.Filename = payload.Filename
					} else if payload.MagnetURL != "" {
						addReq.DownloadURL = payload.MagnetURL
					}
				}
			}
		}
	}

	dlID, err := dlClient.Add(ctx, addReq)
	s.recordGrabTelemetry(ctx, rel, err == nil, s.nowFn().Sub(start), err)
	if err != nil {
		return fmt.Errorf("download client %q add failed: %w", chosen.Name, err)
	}

	parsed := parser.ParseEpisodeTitle(rel.Title)
	var qm domain.QualityModel
	var langs []domain.Language
	if parsed != nil {
		qm = parsed.Quality
		langs = parsed.Languages
	} else {
		qm = parser.ParseQuality(rel.Title)
		langs = parser.ParseLanguages(rel.Title)
	}
	if len(langs) == 0 {
		langs = rel.Languages
	}
	qBytes, _ := json.Marshal(qm)
	lBytes, _ := json.Marshal(langs)
	dataBytes, _ := json.Marshal(map[string]string{
		"indexer":        rel.Indexer,
		"downloadClient": chosen.Name,
		"guid":           rel.GUID,
	})
	nowStr := formatTimeUTC(s.nowFn())

	var epIDNull sql.NullInt64
	if len(eps) > 0 {
		epIDNull = sql.NullInt64{Int64: eps[0].ID, Valid: true}
	}
	_, _ = s.store.WriteQueries().CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
		SeriesID:      sql.NullInt64{Int64: ser.ID, Valid: true},
		EpisodeID:     epIDNull,
		SourceTitle:   rel.Title,
		QualityJson:   string(qBytes),
		LanguagesJson: string(lBytes),
		EventType:     string(domain.HistoryEventGrabbed),
		DownloadID:    dlID,
		DataJson:      string(dataBytes),
		Date:          nowStr,
	})
	for _, ep := range eps {
		_ = s.store.WriteQueries().UpdateEpisodeGrabbed(ctx, sqlc.UpdateEpisodeGrabbedParams{
			Grabbed: 1,
			ID:      ep.ID,
		})
	}
	return nil
}

func (s *Server) recordGrabTelemetry(ctx context.Context, rel domain.ReleaseInfo, ok bool, elapsed time.Duration, err error) {
	if s.stats == nil || rel.IndexerID <= 0 {
		return
	}
	errMsg := ""
	if err != nil {
		errMsg = redactSafeError(err, s.redactor)
	}
	_ = s.stats.Record(ctx, domain.IndexerStatEvent{
		IndexerID:    rel.IndexerID,
		EventType:    domain.IndexerStatEventGrab,
		Query:        rel.Title,
		Successful:   ok,
		ElapsedMS:    max(0, elapsed.Milliseconds()),
		ResultCount:  boolCount(ok),
		ErrorMessage: errMsg,
		Date:         s.nowFn(),
	})
}

func boolCount(ok bool) int {
	if ok {
		return 1
	}
	return 0
}

func releaseInfoFromResource(req ReleaseResource) domain.ReleaseInfo {
	proto := domain.Protocol(strings.ToLower(strings.TrimSpace(req.Protocol)))
	if !proto.Valid() {
		proto = domain.ProtocolUnknown
	}
	pubDate := time.Now().UTC()
	if strings.TrimSpace(req.PublishDate) != "" {
		if t, err := parseFlexibleTime(req.PublishDate); err == nil {
			pubDate = t
		}
	}
	var peers *int
	if req.Leechers != nil {
		total := *req.Leechers
		if req.Seeders != nil {
			total += *req.Seeders
		}
		peers = &total
	}
	return domain.ReleaseInfo{
		GUID:         strings.TrimSpace(req.GUID),
		Title:        strings.TrimSpace(req.Title),
		Size:         req.Size,
		DownloadURL:  strings.TrimSpace(req.DownloadURL),
		InfoURL:      strings.TrimSpace(req.InfoURL),
		CommentURL:   strings.TrimSpace(req.CommentURL),
		IndexerID:    req.IndexerID,
		Indexer:      strings.TrimSpace(req.Indexer),
		Protocol:     proto,
		TMDBID:       req.TMDBID,
		IMDbID:       strings.TrimSpace(req.IMDbID),
		PublishDate:  pubDate,
		Languages:    languagesFromDTO(req.Languages),
		IndexerFlags: domain.IndexerFlag(req.IndexerFlags),
		MagnetURL:    strings.TrimSpace(req.MagnetURL),
		InfoHash:     strings.TrimSpace(req.InfoHash),
		Seeders:      req.Seeders,
		Peers:        peers,
	}
}

func indexerMatchesSeriesTags(indexerTags, seriesTags []int64, proxyTags map[int64]struct{}) bool {
	if len(indexerTags) == 0 {
		return true
	}
	var restrict []int64
	for _, tid := range indexerTags {
		if _, isProxy := proxyTags[tid]; isProxy {
			continue
		}
		restrict = append(restrict, tid)
	}
	if len(restrict) == 0 {
		return true
	}
	return slicesOverlapInt64(restrict, seriesTags)
}
