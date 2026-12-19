package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// submittedGrab is a release a download client accepted: the client, the
// category it went under, and the IDs the download is known by.
type submittedGrab struct {
	client     download.Client
	cfg        domain.DownloadClientConfig
	category   string
	downloadID string
	infoHash   string
}

// grabNoun names a media type's grabs in error messages: "" or "TV ".
func grabNoun(mediaType domain.MediaType) string {
	if mediaType == domain.MediaTypeSeries {
		return "TV "
	}
	return ""
}

// submitGrab fetches a release from its indexer and hands it to the
// download client for the movie's or series' tags, under the media type's
// category. An unknown release.Protocol is filled from the payload. The
// outcome of a known indexer's payload fetch is recorded in its grab stats.
func (s *Service) submitGrab(ctx context.Context, mediaType domain.MediaType, tags []int64, release *domain.ReleaseInfo) (submittedGrab, error) {
	fetchURL := strings.TrimSpace(release.DownloadURL)
	if fetchURL == "" {
		fetchURL = strings.TrimSpace(release.MagnetURL)
	}
	if fetchURL == "" {
		return submittedGrab{}, fmt.Errorf("release %q has no downloadUrl or magnetUrl", release.Title)
	}

	_, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return submittedGrab{}, err
	}

	var payload *indexer.DownloadedPayload
	if idxCfg, ok := idxMap[release.IndexerID]; ok {
		proxies, perr := s.loadIndexerProxies(ctx)
		if perr != nil {
			return submittedGrab{}, perr
		}
		idxClient, cerr := s.buildIndexerClient(idxCfg, proxies)
		if cerr != nil {
			return submittedGrab{}, cerr
		}
		start := s.nowFn().UTC()
		payload, err = idxClient.FetchDownload(ctx, fetchURL)
		elapsed := s.nowFn().UTC().Sub(start)
		if err != nil {
			s.recordIndexerFailure(idxCfg.ID, err)
			s.recordIndexerGrab(ctx, mediaType, idxCfg.ID, release.Title, false, elapsed, err.Error())
			return submittedGrab{}, fmt.Errorf("fetch release %q from indexer %q: %w", release.Title, idxCfg.Name, err)
		}
		s.backoff.RecordSuccess(idxCfg.ID)
		s.recordIndexerGrab(ctx, mediaType, idxCfg.ID, release.Title, true, elapsed, "")
	} else {
		// Fallback for synthetic/pushed releases without an indexer ID in DB.
		payload = &indexer.DownloadedPayload{
			Protocol:  release.Protocol,
			MagnetURL: release.MagnetURL,
		}
	}

	if release.Protocol == "" || release.Protocol == domain.ProtocolUnknown {
		release.Protocol = payload.Protocol
	}

	client, entry, err := s.selectDownloadClientEntry(ctx, release.Protocol, tags)
	if err != nil {
		return submittedGrab{}, err
	}
	// Keep the client's category unless this media type has one configured
	// and the client's is empty or is the other media type's distinct one.
	own, other := entry.movieCategory, entry.tvCategory
	if mediaType == domain.MediaTypeSeries {
		own, other = other, own
	}
	category := strings.TrimSpace(download.CategoryForMedia(client, mediaType))
	if own != "" && (category == "" || (other != "" && strings.EqualFold(category, other) && !strings.EqualFold(own, other))) {
		category = own
	}

	infoHash := extractReleaseInfoHash(*release, payload)
	filename := strings.TrimSpace(payload.Filename)
	if filename == "" {
		ext := ".torrent"
		if release.Protocol == domain.ProtocolUsenet {
			ext = ".nzb"
		}
		filename = organizer.CleanFileNameWithConfig(release.Title, organizer.DefaultNamingConfig()) + ext
	}

	addURL := fetchURL
	if payload.MagnetURL != "" {
		addURL = payload.MagnetURL
	}

	downloadID, err := client.Add(ctx, download.AddRequest{
		Title:       release.Title,
		DownloadURL: addURL,
		Filename:    filename,
		Data:        payload.Data,
		Category:    category,
		MediaType:   mediaType,
		InfoHash:    infoHash,
	})
	if err != nil {
		return submittedGrab{}, fmt.Errorf("submit %srelease %q to download client %q: %w", grabNoun(mediaType), release.Title, entry.cfg.Name, err)
	}

	downloadID = strings.TrimSpace(downloadID)
	if downloadID == "" && infoHash != "" {
		downloadID = strings.ToUpper(infoHash)
	}
	if infoHash == "" && release.Protocol == domain.ProtocolTorrent && isHexHash(downloadID) {
		infoHash = strings.ToUpper(downloadID)
	}
	return submittedGrab{client: client, cfg: entry.cfg, category: category, downloadID: downloadID, infoHash: infoHash}, nil
}

func (s *Service) buildIndexerClient(cfg domain.IndexerConfig, proxies []domain.IndexerProxyConfig) (indexer.Client, error) {
	if s.hasCustomIndexerFactory {
		return s.indexerFactory(cfg)
	}
	proxy := indexer.ResolveProxy(cfg.Tags, proxies)
	httpClient, err := indexer.NewProxyHTTPClient(proxy, 30*time.Second)
	if err != nil {
		return nil, err
	}
	return indexer.NewClient(cfg, indexer.WithHTTPClient(httpClient), indexer.WithClock(s.nowFn))
}

// errGrabNotRecorded is a grab the client accepted whose job was not
// recorded: the client has the release, so a search tries no other
// release for its target. The next poll tracks the item as it finds it.
var errGrabNotRecorded = errors.New("the download client accepted the release, but its grab was not recorded")

// notRecorded is err, a submitted grab's failure to be recorded, marked
// errGrabNotRecorded, unless the client added nothing new for it: a grab
// of a release it has failed, or one it named like a download of another
// target, after which the next release is tried.
func notRecorded(err error) error {
	if err == nil || errors.Is(err, errGrabOfFailedDownload) || errors.Is(err, errGrabConflict) {
		return err
	}
	return fmt.Errorf("%w: %w", errGrabNotRecorded, err)
}

// grabRecord is what a submitted grab's history rows and job record.
type grabRecord struct {
	now                          time.Time
	qualJSON, langJSON, dataJSON string
	grab                         grabInfo
}

// recordOf is the record of a submitted grab of release, at quality and
// in langs; extra adds to the history data.
func (s *Service) recordOf(mediaType domain.MediaType, g submittedGrab, release domain.ReleaseInfo, quality domain.QualityModel, langs []domain.Language, extra map[string]string) (grabRecord, error) {
	noun := grabNoun(mediaType)
	r := grabRecord{now: s.nowFn().UTC()}
	qualJSON, err := json.Marshal(quality)
	if err != nil {
		return grabRecord{}, fmt.Errorf("marshal grabbed %squality: %w", noun, err)
	}
	langJSON, err := json.Marshal(langs)
	if err != nil {
		return grabRecord{}, fmt.Errorf("marshal grabbed %slanguages: %w", noun, err)
	}

	dataMap := map[string]string{
		"indexer":          release.Indexer,
		"downloadClient":   g.cfg.Name,
		"downloadClientId": strconv.FormatInt(g.cfg.ID, 10),
		"guid":             release.GUID,
		"protocol":         string(release.Protocol),
	}
	if g.infoHash != "" {
		dataMap["torrentInfoHash"] = strings.ToUpper(g.infoHash)
	}
	if !release.PublishDate.IsZero() {
		dataMap["publishedDate"] = release.PublishDate.UTC().Format(time.RFC3339)
	}
	for k, v := range extra {
		dataMap[k] = v
	}
	dataJSON, err := json.Marshal(dataMap)
	if err != nil {
		return grabRecord{}, fmt.Errorf("marshal grabbed %shistory data: %w", noun, err)
	}
	r.qualJSON, r.langJSON, r.dataJSON = string(qualJSON), string(langJSON), string(dataJSON)
	r.grab = grabInfo{
		Title: release.Title, GUID: release.GUID, InfoHash: strings.ToUpper(g.infoHash),
		PublishedDate: dataMap["publishedDate"], Languages: langs,
	}
	return r, nil
}

// GrabRelease fetches the release payload from its indexer, submits it to the highest-priority
// matching download client, records a grabbed history event, tracks it in the queue,
// and dispatches EventGrab notifications.
func (s *Service) GrabRelease(ctx context.Context, movie domain.Movie, release domain.ReleaseInfo) (domain.TrackedDownload, error) {
	since := s.nowFn().UTC()
	g, err := s.submitGrab(ctx, domain.MediaTypeMovie, movie.Tags, &release)
	if err != nil {
		return domain.TrackedDownload{}, err
	}
	clientCfg, downloadID := g.cfg, g.downloadID

	parsed := parser.ParseMovieTitle(release.Title)
	quality := parser.ParseQuality(release.Title)
	langs := release.Languages
	if parsed != nil {
		if parsed.Quality.Quality.ID != 0 {
			quality = parsed.Quality
		}
		if len(langs) == 0 {
			langs = parsed.Languages
		}
	}
	if len(langs) == 0 {
		langs = parser.ParseLanguages(release.Title)
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}

	var extra map[string]string
	if g.category != "" {
		extra = map[string]string{"category": g.category}
	}
	r, err := s.recordOf(domain.MediaTypeMovie, g, release, quality, langs, extra)
	if err != nil {
		return domain.TrackedDownload{}, notRecorded(err)
	}
	now := r.now
	// The grab is a job from here on, recorded with its history row.
	var job sqlc.DownloadJob
	listing := &grabListing{}
	err = s.recordGrab(ctx, g, &job, listing, func(q *sqlc.Queries) error {
		if _, err := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			MovieID:       sql.NullInt64{Int64: movie.ID, Valid: true},
			SourceTitle:   release.Title,
			QualityJson:   r.qualJSON,
			LanguagesJson: r.langJSON,
			EventType:     string(domain.HistoryEventGrabbed),
			DownloadID:    downloadID,
			DataJson:      r.dataJSON,
			Date:          now.Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("record grabbed history event: %w", err)
		}
		var err error
		job, err = grabJob(ctx, q, clientCfg.ID, downloadID, domain.MediaTypeMovie, jobs.Details{MovieID: movie.ID}, release, quality, r.grab, listing, since, now)
		if err != nil {
			return err
		}
		return s.refuseFailedDownload(job)
	})
	if err != nil {
		return domain.TrackedDownload{}, notRecorded(err)
	}

	td := domain.NewTrackedDownload(downloadID, clientCfg.ID, release.Title, release.Protocol, now)
	if job.ID > 0 {
		td = trackedFromJob(s.queueJobOf(ctx, job), liveProgress{}, false)
	}
	movieID := movie.ID
	td.MovieID = &movieID

	s.publishMovieQueue(ctx, EventActionUpdated)
	s.dispatchNotification(ctx, notify.Event{
		Type:           notify.EventGrab,
		InstanceName:   s.instanceName,
		ApplicationURL: s.applicationURL,
		Movie:          &movie,
		Release:        &release,
		DownloadClient: clientCfg.Name,
		DownloadID:     downloadID,
		Timestamp:      now,
	})

	return td, nil
}

func (s *Service) selectDownloadClientEntry(ctx context.Context, protocol domain.Protocol, mediaTags []int64) (download.Client, downloadClientEntry, error) {
	entries, err := s.loadDownloadClientEntries(ctx)
	if err != nil {
		return nil, downloadClientEntry{}, err
	}

	var fallbackClient download.Client
	var fallbackEntry downloadClientEntry

	for _, entry := range entries {
		cfg := entry.cfg
		if !cfg.Enabled {
			continue
		}
		client, cerr := s.buildDownloadClient(entry)
		if cerr != nil {
			continue
		}
		if protocol != "" && protocol != domain.ProtocolUnknown && client.Protocol() != protocol {
			continue
		}
		if len(cfg.Tags) > 0 {
			if hasAnyTagOverlap(cfg.Tags, mediaTags) {
				return client, entry, nil
			}
			continue
		}
		if fallbackClient == nil {
			fallbackClient = client
			fallbackEntry = entry
		}
	}

	if fallbackClient != nil {
		return fallbackClient, fallbackEntry, nil
	}
	return nil, downloadClientEntry{}, fmt.Errorf("no enabled download client configured for protocol %q", protocol)
}

func extractReleaseInfoHash(release domain.ReleaseInfo, payload *indexer.DownloadedPayload) string {
	if payload != nil {
		if payload.Torrent != nil && payload.Torrent.InfoHash != "" {
			return strings.ToUpper(payload.Torrent.InfoHash)
		}
		if payload.Magnet != nil && payload.Magnet.InfoHash != "" {
			return strings.ToUpper(payload.Magnet.InfoHash)
		}
	}
	if strings.TrimSpace(release.InfoHash) != "" {
		return strings.ToUpper(strings.TrimSpace(release.InfoHash))
	}
	if strings.TrimSpace(release.MagnetURL) != "" {
		if mag, err := indexer.ParseMagnet(release.MagnetURL); err == nil && mag.InfoHash != "" {
			return strings.ToUpper(mag.InfoHash)
		}
	}
	return ""
}

func isHexHash(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) != 40 && len(trimmed) != 64 {
		return false
	}
	for _, r := range trimmed {
		isDigit := r >= '0' && r <= '9'
		isHexLower := r >= 'a' && r <= 'f'
		isHexUpper := r >= 'A' && r <= 'F'
		if !isDigit && !isHexLower && !isHexUpper {
			return false
		}
	}
	return true
}

// GrabEpisodeRelease fetches the release payload from its indexer, submits it to the highest-priority
// matching download client with its resolved TV category, records grab stats and grabbed history,
// tracks it in the TV queue, and dispatches EventGrab notifications + SSE events.
func (s *Service) GrabEpisodeRelease(ctx context.Context, series domain.Series, episodes []domain.Episode, release domain.ReleaseInfo) (TrackedTVDownload, error) {
	since := s.nowFn().UTC()
	g, err := s.submitGrab(ctx, domain.MediaTypeSeries, series.Tags, &release)
	if err != nil {
		return TrackedTVDownload{}, err
	}
	downloadID := g.downloadID

	parsedResult := parseEpisodeOrSeasonTitle(release.Title)
	var parsed *domain.ParsedEpisodeInfo
	if parsedResult != nil {
		parsed = parsedResult.Episode
	}
	quality := parser.ParseQuality(release.Title)
	langs := release.Languages
	if parsed != nil {
		if parsed.Quality.Quality.ID != 0 {
			quality = parsed.Quality
		}
		if len(langs) == 0 {
			langs = parsed.Languages
		}
	}
	if len(langs) == 0 {
		langs = parser.ParseLanguages(release.Title)
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}

	if len(episodes) == 0 && series.ID > 0 && parsed != nil {
		if epRows, lerr := s.store.ReadQueries().ListEpisodesBySeries(ctx, series.ID); lerr == nil {
			allEps := make([]domain.Episode, 0, len(epRows))
			for _, er := range epRows {
				allEps = append(allEps, episodeFromSQLC(er))
			}
			episodes = decision.MatchParsedEpisodes(series, allEps, parsed, parsedResult.SeasonNumbers)
		}
	}

	epIDs := make([]int64, 0, len(episodes))
	var seasonNum *int
	for _, ep := range episodes {
		if ep.ID > 0 {
			epIDs = append(epIDs, ep.ID)
		}
		if seasonNum == nil {
			sn := ep.SeasonNumber
			seasonNum = &sn
		}
	}
	if seasonNum == nil && parsed != nil && (parsed.SeasonNumber > 0 || parsed.FullSeason) {
		sn := parsed.SeasonNumber
		seasonNum = &sn
	}

	extra := make(map[string]string)
	if len(epIDs) > 0 {
		if epBytes, merr := json.Marshal(epIDs); merr == nil {
			extra["episodeIds"] = string(epBytes)
		}
	}
	if g.category != "" {
		extra["category"] = g.category
	}
	r, err := s.recordOf(domain.MediaTypeSeries, g, release, quality, langs, extra)
	if err != nil {
		return TrackedTVDownload{}, notRecorded(err)
	}
	now := r.now
	// The grab is a job from here on, recorded with its history rows.
	var job sqlc.DownloadJob
	listing := &grabListing{}
	err = s.recordGrab(ctx, g, &job, listing, func(q *sqlc.Queries) error {
		var err error
		job, err = grabJob(ctx, q, g.cfg.ID, downloadID, domain.MediaTypeSeries,
			jobs.Details{SeriesID: series.ID, EpisodeIDs: epIDs, SeasonNumber: seasonNum}, release, quality, r.grab, listing, since, now)
		if err != nil {
			return err
		}
		if err := s.refuseFailedDownload(job); err != nil {
			return err
		}
		if len(episodes) > 0 {
			for _, ep := range episodes {
				if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
					SeriesID:      sql.NullInt64{Int64: series.ID, Valid: true},
					EpisodeID:     sql.NullInt64{Int64: ep.ID, Valid: true},
					SourceTitle:   release.Title,
					QualityJson:   r.qualJSON,
					LanguagesJson: r.langJSON,
					EventType:     string(domain.HistoryEventGrabbed),
					DownloadID:    downloadID,
					DataJson:      r.dataJSON,
					Date:          now.Format(time.RFC3339Nano),
				}); herr != nil {
					return fmt.Errorf("record grabbed series history: %w", herr)
				}
				if uerr := q.UpdateEpisodeGrabbed(ctx, sqlc.UpdateEpisodeGrabbedParams{
					Grabbed: 1,
					ID:      ep.ID,
				}); uerr != nil {
					return fmt.Errorf("mark episode %d grabbed: %w", ep.ID, uerr)
				}
			}
			return nil
		}

		if _, herr := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
			SeriesID:      sql.NullInt64{Int64: series.ID, Valid: true},
			EpisodeID:     sql.NullInt64{},
			SourceTitle:   release.Title,
			QualityJson:   r.qualJSON,
			LanguagesJson: r.langJSON,
			EventType:     string(domain.HistoryEventGrabbed),
			DownloadID:    downloadID,
			DataJson:      r.dataJSON,
			Date:          now.Format(time.RFC3339Nano),
		}); herr != nil {
			return fmt.Errorf("record grabbed series history: %w", herr)
		}
		return nil
	})
	if err != nil {
		return TrackedTVDownload{}, notRecorded(err)
	}

	tvTD := TrackedTVDownload{
		TrackedDownload: domain.NewTrackedDownload(downloadID, g.cfg.ID, release.Title, release.Protocol, now),
		MediaType:       domain.MediaTypeSeries,
		SeriesID:        series.ID, EpisodeIDs: epIDs, SeasonNumber: seasonNum,
	}
	if job.ID > 0 {
		tvTD = tvQueueEntry(s.queueJobOf(ctx, job), liveProgress{}, false)
	}

	s.publishEvent(EventEpisodeGrabbed, EventActionCreated, tvTD)
	s.publishTVQueue(ctx, EventActionUpdated)

	seriesCopy := series
	s.dispatchNotification(ctx, notify.Event{
		Type:           notify.EventGrab,
		InstanceName:   s.instanceName,
		ApplicationURL: s.applicationURL,
		Series:         &seriesCopy,
		Episodes:       episodes,
		Release:        &release,
		DownloadClient: g.cfg.Name,
		DownloadID:     downloadID,
		Timestamp:      now,
	})

	return tvTD, nil
}

// recordIndexerGrab records a grab's payload fetch in the indexer's stats,
// under the categories a search of mediaType asks for: TV's defaults, or
// none for a movie search.
func (s *Service) recordIndexerGrab(ctx context.Context, mediaType domain.MediaType, indexerID int64, query string, ok bool, elapsed time.Duration, errMsg string) {
	if indexerID <= 0 {
		return
	}
	var categories []int
	if mediaType == domain.MediaTypeSeries {
		categories = defaultTVCategories
	}
	if s.indexerHub != nil && s.indexerHub.Stats() != nil {
		_ = s.indexerHub.RecordGrab(ctx, indexerID, query, categories, ok, elapsed, errMsg)
		return
	}
	if s.statsRecorder != nil {
		var resultCount int
		if ok {
			resultCount = 1
		}
		_ = s.statsRecorder.Record(ctx, domain.IndexerStatEvent{
			IndexerID:    indexerID,
			EventType:    domain.IndexerStatEventGrab,
			Query:        query,
			Categories:   categories,
			Successful:   ok,
			ElapsedMS:    max(0, elapsed.Milliseconds()),
			ResultCount:  resultCount,
			ErrorMessage: errMsg,
			Date:         s.nowFn().UTC(),
		})
	}
}
