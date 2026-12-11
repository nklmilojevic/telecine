package prowlarr

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// SearchResultResource matches Prowlarr's GET /api/v1/search item schema.
type SearchResultResource struct {
	GUID        string    `json:"guid"`
	IndexerID   int64     `json:"indexerId"`
	Indexer     string    `json:"indexer"`
	Title       string    `json:"title"`
	SortTitle   string    `json:"sortTitle"`
	Size        int64     `json:"size"`
	PublishDate time.Time `json:"publishDate"`
	Age         float64   `json:"age"`
	AgeHours    float64   `json:"ageHours"`
	DownloadURL string    `json:"downloadUrl,omitempty"`
	MagnetURL   string    `json:"magnetUrl,omitempty"`
	InfoURL     string    `json:"infoUrl,omitempty"`
	Protocol    string    `json:"protocol"`
	Categories  []int     `json:"categories"`
	Seeders     *int      `json:"seeders,omitempty"`
	Leechers    *int      `json:"leechers,omitempty"`
	Grabs       *int      `json:"grabs,omitempty"`
	InfoHash    string    `json:"infoHash,omitempty"`
	IMDbID      string    `json:"imdbId,omitempty"`
	TVDBID      int       `json:"tvdbId,omitempty"`
	TMDBID      int       `json:"tmdbId,omitempty"`
}

// IndexerStatsItemResource matches Prowlarr's per-indexer telemetry summary.
type IndexerStatsItemResource struct {
	IndexerID                int64   `json:"indexerId"`
	IndexerName              string  `json:"indexerName"`
	NumberOfQueries          int64   `json:"numberOfQueries"`
	NumberOfGrabs            int64   `json:"numberOfGrabs"`
	NumberOfRssQueries       int64   `json:"numberOfRssQueries"`
	NumberOfFailedQueries    int64   `json:"numberOfFailedQueries"`
	NumberOfFailedGrabs      int64   `json:"numberOfFailedGrabs"`
	NumberOfFailedRssQueries int64   `json:"numberOfFailedRssQueries"`
	AverageResponseTime      float64 `json:"averageResponseTime"`
}

// IndexerStatsResponse wraps Prowlarr's /api/v1/indexerstats response.
type IndexerStatsResponse struct {
	Indexers []IndexerStatsItemResource `json:"indexers"`
}

func (s *Server) registerSearchAndTorznabRoutes() {
	s.mux.HandleFunc("GET /api/v1/search", s.handleSearch)
	s.mux.HandleFunc("POST /api/v1/search", s.handleGrabSearchResult)
	s.mux.HandleFunc("GET /api/v1/indexerstats", s.handleIndexerStats)
	s.mux.HandleFunc("GET /{id}/api", s.handleTorznabProxy)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	queryType, mediaType, err := parseSearchType(q.Get("type"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	cats, err := parseCSVInts(q.Get("categories"))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid categories: %v", err), s.redactor)
		return
	}
	indexerIDs, err := parseCSVInt64s(q.Get("indexerIds"))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid indexerIds: %v", err), s.redactor)
		return
	}

	searchQuery := indexer.SearchQuery{
		Type:       queryType,
		MediaType:  mediaType,
		Query:      strings.TrimSpace(q.Get("query")),
		IMDbID:     strings.TrimSpace(q.Get("imdbId")),
		Categories: cats,
	}
	if raw := strings.TrimSpace(q.Get("tvdbId")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid tvdbId", s.redactor)
			return
		}
		searchQuery.TVDBID = v
	}
	if raw := strings.TrimSpace(q.Get("tmdbId")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid tmdbId", s.redactor)
			return
		}
		searchQuery.TMDBID = v
	}
	if raw := strings.TrimSpace(q.Get("year")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid year", s.redactor)
			return
		}
		searchQuery.Year = v
	}
	if raw := strings.TrimSpace(q.Get("season")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid season", s.redactor)
			return
		}
		searchQuery.Season = &v
	}
	if raw := strings.TrimSpace(q.Get("episode")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid episode", s.redactor)
			return
		}
		searchQuery.Episode = &v
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid limit", s.redactor)
			return
		}
		searchQuery.Limit = v
	}
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid offset", s.redactor)
			return
		}
		searchQuery.Offset = v
	}

	indexers, err := s.loadIndexers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	indexers = filterIndexersByID(indexers, indexerIDs)

	proxies, err := s.loadProxies(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	res := s.hub.SearchGeneral(r.Context(), indexers, proxies, searchQuery)
	kept := s.cache.put(res.Parsed)

	now := s.now()
	out := make([]SearchResultResource, 0, len(kept))
	for _, entry := range kept {
		out = append(out, parsedReleaseToSearchResource(entry, now))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGrabSearchResult(w http.ResponseWriter, r *http.Request) {
	var req SearchGrabRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	var failures []ValidationFailure
	if req.IndexerID <= 0 {
		failures = append(failures, ValidationFailure{
			PropertyName: "indexerId",
			ErrorMessage: "indexerId must be positive",
		})
	}
	if strings.TrimSpace(req.GUID) == "" {
		failures = append(failures, ValidationFailure{
			PropertyName: "guid",
			ErrorMessage: "guid is required",
		})
	}
	if len(failures) > 0 {
		writeValidationErrors(w, http.StatusBadRequest, failures, s.redactor)
		return
	}

	cached, hasCached := s.cache.get(req.IndexerID, req.GUID)
	if hasCached {
		if req.Title == "" {
			req.Title = cached.release.Title
		}
		if req.DownloadURL == "" {
			req.DownloadURL = cached.release.DownloadURL
		}
		if req.MagnetURL == "" {
			req.MagnetURL = cached.release.MagnetURL
		}
		if req.InfoHash == "" {
			req.InfoHash = cached.release.InfoHash
		}
		if req.Protocol == "" {
			req.Protocol = string(cached.release.Protocol)
		}
		if len(req.Categories) == 0 {
			req.Categories = cached.categories
		}
	}

	if strings.TrimSpace(req.DownloadURL) == "" && strings.TrimSpace(req.MagnetURL) == "" {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "downloadUrl",
			ErrorMessage: "downloadUrl or magnetUrl is required",
		}}, s.redactor)
		return
	}

	start := s.now()
	var err error
	if s.grabRelease != nil {
		err = s.grabRelease(r.Context(), req)
	} else {
		err = s.defaultGrabReleaseWithCached(r.Context(), req, cached, hasCached)
	}
	elapsed := s.now().Sub(start)

	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	_ = s.hub.RecordGrab(r.Context(), req.IndexerID, req.Title, req.Categories, err == nil, elapsed, errMsg)

	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"guid":      req.GUID,
		"indexerId": req.IndexerID,
		"title":     req.Title,
	})
}

func (s *Server) defaultGrabReleaseWithCached(ctx context.Context, req SearchGrabRequest, cached cachedSearchEntry, hasCached bool) error {
	if s.downloadClientFactory == nil {
		return fmt.Errorf("no download client factory configured")
	}

	targetProto := domain.Protocol(strings.ToLower(strings.TrimSpace(req.Protocol)))
	if targetProto == "" {
		if strings.HasSuffix(strings.ToLower(req.DownloadURL), ".nzb") {
			targetProto = domain.ProtocolUsenet
		} else {
			targetProto = domain.ProtocolTorrent
		}
	}

	rows, err := s.store.ReadQueries().ListDownloadClients(ctx)
	if err != nil {
		return fmt.Errorf("list download clients: %w", err)
	}

	var matched []domain.DownloadClientConfig
	for _, row := range rows {
		if row.Enabled == 0 {
			continue
		}
		cfg, err := downloadClientFromSQLC(row)
		if err != nil {
			continue
		}
		if downloadClientProtocol(cfg) == targetProto {
			matched = append(matched, cfg)
		}
	}
	if len(matched) == 0 {
		return fmt.Errorf("no enabled %s download client configured", targetProto)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		return matched[i].Priority < matched[j].Priority
	})

	client, err := s.downloadClientFactory(matched[0])
	if err != nil {
		return fmt.Errorf("init download client %q: %w", matched[0].Name, err)
	}

	dlURL := strings.TrimSpace(req.MagnetURL)
	if dlURL == "" || strings.TrimSpace(req.DownloadURL) != "" {
		if strings.TrimSpace(req.DownloadURL) != "" {
			dlURL = strings.TrimSpace(req.DownloadURL)
		}
	}

	mediaType := domain.MediaType(strings.ToLower(strings.TrimSpace(req.MediaType)))
	addReq := download.AddRequest{
		Title:       req.Title,
		DownloadURL: dlURL,
		MediaType:   mediaType,
		InfoHash:    req.InfoHash,
	}

	if matched[0].Kind == domain.DownloadClientKindBlackhole {
		if strings.HasPrefix(strings.ToLower(dlURL), "magnet:") {
			if targetProto != domain.ProtocolTorrent {
				return fmt.Errorf("magnet download is not valid for %s blackhole client", targetProto)
			}
			addReq.Filename = blackholeMagnetFilename(req.IndexerID, req.GUID, req.Title, matched[0])
		} else {
			if !hasCached || strings.TrimSpace(cached.release.DownloadURL) == "" {
				return fmt.Errorf("blackhole grab requires a cached indexer release downloadUrl")
			}
			trustedURL := strings.TrimSpace(cached.release.DownloadURL)
			if strings.HasPrefix(strings.ToLower(trustedURL), "magnet:") {
				if targetProto != domain.ProtocolTorrent {
					return fmt.Errorf("cached magnet download is not valid for %s blackhole client", targetProto)
				}
				addReq.DownloadURL = trustedURL
				addReq.Filename = blackholeMagnetFilename(req.IndexerID, req.GUID, req.Title, matched[0])
			} else {
				idxCfg, err := s.getIndexer(ctx, req.IndexerID)
				if err != nil {
					return fmt.Errorf("load indexer %d for blackhole grab: %w", req.IndexerID, err)
				}
				proxies, err := s.loadProxies(ctx)
				if err != nil {
					return fmt.Errorf("list indexer proxies: %w", err)
				}
				idxClient, err := s.indexerClientFactory(idxCfg, indexer.ResolveProxy(idxCfg.Tags, proxies))
				if err != nil {
					return fmt.Errorf("init indexer %q for blackhole grab: %w", idxCfg.Name, err)
				}
				payload, err := idxClient.FetchDownload(ctx, trustedURL)
				if err != nil {
					return fmt.Errorf("fetch release payload from %q: %w", idxCfg.Name, err)
				}
				if payload == nil || (len(payload.Data) == 0 && strings.TrimSpace(payload.MagnetURL) == "") {
					return fmt.Errorf("indexer %q returned empty release payload", idxCfg.Name)
				}
				payloadProto := payload.Protocol
				if payloadProto == "" && strings.TrimSpace(payload.MagnetURL) != "" {
					payloadProto = domain.ProtocolTorrent
				}
				if payloadProto != targetProto {
					return fmt.Errorf("indexer %q returned %s payload for %s blackhole client", idxCfg.Name, payloadProto, targetProto)
				}
				if len(payload.Data) > 0 {
					addReq.Data = payload.Data
					addReq.Filename = blackholeReleaseFilename(req.IndexerID, req.GUID, req.Title, targetProto)
					addReq.DownloadURL = trustedURL
				} else if magnetURL := strings.TrimSpace(payload.MagnetURL); magnetURL != "" {
					if targetProto != domain.ProtocolTorrent {
						return fmt.Errorf("indexer %q redirected to magnet for %s blackhole client", idxCfg.Name, targetProto)
					}
					addReq.DownloadURL = magnetURL
					addReq.Filename = blackholeMagnetFilename(req.IndexerID, req.GUID, req.Title, matched[0])
				}
			}
		}
	}

	if _, err := client.Add(ctx, addReq); err != nil {
		return fmt.Errorf("submit grab to %q: %w", matched[0].Name, err)
	}
	return nil
}

const maxBlackholeStemLen = 120

func blackholeReleaseFilename(indexerID int64, guid, title string, proto domain.Protocol) string {
	ext := ".torrent"
	if proto == domain.ProtocolUsenet {
		ext = ".nzb"
	}
	return blackholeReleaseFilenameWithExt(indexerID, guid, title, ext)
}

func blackholeMagnetFilename(indexerID int64, guid, title string, cfg domain.DownloadClientConfig) string {
	return blackholeReleaseFilenameWithExt(indexerID, guid, title, blackholeMagnetExtension(cfg))
}

func blackholeMagnetExtension(cfg domain.DownloadClientConfig) string {
	var ext string
	switch s := cfg.Settings.(type) {
	case domain.BlackholeSettings:
		ext = strings.TrimSpace(s.MagnetFileExtension)
	case *domain.BlackholeSettings:
		if s != nil {
			ext = strings.TrimSpace(s.MagnetFileExtension)
		}
	}
	if ext == "" {
		return ".magnet"
	}
	if !strings.HasPrefix(ext, ".") {
		return "." + ext
	}
	return ext
}

func blackholeReleaseFilenameWithExt(indexerID int64, guid, title, ext string) string {
	sum := sha256.Sum256([]byte(guid))
	digest := hex.EncodeToString(sum[:8])
	stem := sanitizeBlackholeStem(title)
	if stem == "" {
		stem = "release"
	}
	return fmt.Sprintf("%s-idx%d-%s%s", stem, indexerID, digest, ext)
}

func sanitizeBlackholeStem(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxBlackholeStemLen))
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= maxBlackholeStemLen {
			break
		}
	}
	out := strings.Trim(b.String(), "._-")
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "_")
	}
	return out
}

func (s *Server) handleIndexerStats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	startTime, hasStart, err := parseFilterDate(q.Get("startDate"), false)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid startDate: %v", err), s.redactor)
		return
	}
	endTime, hasEnd, err := parseFilterDate(q.Get("endDate"), true)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid endDate: %v", err), s.redactor)
		return
	}

	indexers, err := s.loadIndexers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	sinceStr := ""
	if hasStart {
		sinceStr = startTime.UTC().Format(time.RFC3339)
	}
	rows, err := s.store.ReadQueries().ListRecentIndexerStats(r.Context(), sqlc.ListRecentIndexerStatsParams{
		Date:  sinceStr,
		Limit: 100000,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	items := aggregateIndexerStats(indexers, rows, startTime, hasStart, endTime, hasEnd)
	writeJSON(w, http.StatusOK, IndexerStatsResponse{Indexers: items})
}

func aggregateIndexerStats(
	indexers []domain.IndexerConfig,
	rows []sqlc.IndexerStat,
	startTime time.Time,
	hasStart bool,
	endTime time.Time,
	hasEnd bool,
) []IndexerStatsItemResource {
	type acc struct {
		item         IndexerStatsItemResource
		totalElapsed int64
		totalEvents  int64
	}

	byID := make(map[int64]*acc, len(indexers))
	order := make([]int64, 0, len(indexers))
	for _, cfg := range indexers {
		byID[cfg.ID] = &acc{
			item: IndexerStatsItemResource{
				IndexerID:   cfg.ID,
				IndexerName: cfg.Name,
			},
		}
		order = append(order, cfg.ID)
	}

	for _, row := range rows {
		ts, err := time.Parse(time.RFC3339, row.Date)
		if err != nil {
			continue
		}
		if hasStart && ts.Before(startTime) {
			continue
		}
		if hasEnd && ts.After(endTime) {
			continue
		}

		entry, ok := byID[row.IndexerID]
		if !ok {
			entry = &acc{
				item: IndexerStatsItemResource{
					IndexerID:   row.IndexerID,
					IndexerName: fmt.Sprintf("Indexer %d", row.IndexerID),
				},
			}
			byID[row.IndexerID] = entry
			order = append(order, row.IndexerID)
		}

		entry.totalElapsed += row.ElapsedMs
		entry.totalEvents++

		switch domain.IndexerStatEventType(row.EventType) {
		case domain.IndexerStatEventQuery:
			entry.item.NumberOfQueries++
			if row.Successful == 0 {
				entry.item.NumberOfFailedQueries++
			}
		case domain.IndexerStatEventGrab:
			entry.item.NumberOfGrabs++
			if row.Successful == 0 {
				entry.item.NumberOfFailedGrabs++
			}
		case domain.IndexerStatEventRSS:
			entry.item.NumberOfRssQueries++
			if row.Successful == 0 {
				entry.item.NumberOfFailedRssQueries++
			}
		}
	}

	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	out := make([]IndexerStatsItemResource, 0, len(order))
	for _, id := range order {
		entry := byID[id]
		if entry.totalEvents > 0 {
			entry.item.AverageResponseTime = float64(entry.totalElapsed) / float64(entry.totalEvents)
		}
		out = append(out, entry.item)
	}
	return out
}

func (s *Server) handleTorznabProxy(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(r.PathValue("id"))
	var (
		selected  []domain.IndexerConfig
		feedTitle string
	)

	if strings.EqualFold(rawID, "all") {
		all, err := s.loadIndexers(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		selected = all
		feedTitle = s.instanceName + " (All)"
	} else {
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusNotFound, "Indexer not found", s.redactor)
			return
		}
		cfg, err := s.getIndexer(r.Context(), id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusNotFound, "Indexer not found", s.redactor)
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		selected = []domain.IndexerConfig{cfg}
		feedTitle = cfg.Name
	}

	q := r.URL.Query()
	action := strings.ToLower(strings.TrimSpace(q.Get("t")))
	if action == "" {
		action = "caps"
	}

	proxies, err := s.loadProxies(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	if action == "caps" {
		caps := s.buildTorznabCaps(r.Context(), selected, proxies)
		xmlBytes, err := indexer.RenderTorznabCapsXML(caps, feedTitle)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(xmlBytes)
		return
	}

	queryType, mediaType, err := parseSearchType(action)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	cats, err := parseCSVInts(q.Get("cat"))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid cat: %v", err), s.redactor)
		return
	}

	sq := indexer.SearchQuery{
		Type:       queryType,
		MediaType:  mediaType,
		Query:      strings.TrimSpace(q.Get("q")),
		IMDbID:     strings.TrimSpace(q.Get("imdbid")),
		Categories: cats,
	}
	if raw := strings.TrimSpace(q.Get("tvdbid")); raw != "" {
		if v, convErr := strconv.Atoi(raw); convErr == nil {
			sq.TVDBID = v
		}
	}
	if raw := strings.TrimSpace(q.Get("tmdbid")); raw != "" {
		if v, convErr := strconv.Atoi(raw); convErr == nil {
			sq.TMDBID = v
		}
	}
	if raw := strings.TrimSpace(q.Get("season")); raw != "" {
		if v, convErr := strconv.Atoi(raw); convErr == nil {
			sq.Season = &v
		}
	}
	if raw := strings.TrimSpace(q.Get("ep")); raw != "" {
		if v, convErr := strconv.Atoi(raw); convErr == nil {
			sq.Episode = &v
		}
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if v, convErr := strconv.Atoi(raw); convErr == nil {
			sq.Limit = v
		}
	}
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		if v, convErr := strconv.Atoi(raw); convErr == nil {
			sq.Offset = v
		}
	}

	res := s.hub.SearchGeneral(r.Context(), selected, proxies, sq)

	xmlBytes, err := indexer.RenderTorznabXMLWithAttrs(res.Parsed, feedTitle)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(xmlBytes)
}

func (s *Server) buildTorznabCaps(ctx context.Context, indexers []domain.IndexerConfig, proxies []domain.IndexerProxyConfig) indexer.Capabilities {
	merged := indexer.Capabilities{
		SearchAvailable:      true,
		MovieSearchAvailable: true,
		TVSearchAvailable:    true,
		SupportsTMDBID:       true,
		SupportsIMDbID:       true,
		SupportsTVDBID:       true,
	}

	catSeen := make(map[int]indexer.Category)
	for _, cfg := range indexers {
		if !cfg.Enabled {
			continue
		}
		if client, err := s.indexerClientFactory(cfg, indexer.ResolveProxy(cfg.Tags, proxies)); err == nil {
			if caps, cerr := client.Test(ctx); cerr == nil && caps != nil {
				for _, c := range caps.Categories {
					catSeen[c.ID] = c
				}
			}
		}
		for _, cid := range indexerCategories(cfg) {
			if _, ok := catSeen[cid]; !ok {
				catSeen[cid] = defaultTorznabCategory(cid)
			}
		}
	}

	if len(catSeen) == 0 {
		catSeen[2000] = defaultTorznabCategory(2000)
		catSeen[5000] = defaultTorznabCategory(5000)
	}

	catIDs := make([]int, 0, len(catSeen))
	for id := range catSeen {
		catIDs = append(catIDs, id)
	}
	sort.Ints(catIDs)
	for _, id := range catIDs {
		merged.Categories = append(merged.Categories, catSeen[id])
	}
	return merged
}

func indexerCategories(cfg domain.IndexerConfig) []int {
	switch st := cfg.Settings.(type) {
	case domain.TorznabSettings:
		return st.Categories
	case *domain.TorznabSettings:
		if st != nil {
			return st.Categories
		}
	case domain.NewznabSettings:
		return st.Categories
	case *domain.NewznabSettings:
		if st != nil {
			return st.Categories
		}
	}
	return nil
}

func defaultTorznabCategory(id int) indexer.Category {
	switch {
	case id >= 2000 && id < 3000:
		return indexer.Category{ID: id, Name: "Movies"}
	case id >= 5000 && id < 6000:
		return indexer.Category{ID: id, Name: "TV"}
	case id >= 3000 && id < 4000:
		return indexer.Category{ID: id, Name: "Audio"}
	case id >= 4000 && id < 5000:
		return indexer.Category{ID: id, Name: "PC"}
	default:
		return indexer.Category{ID: id, Name: fmt.Sprintf("Category %d", id)}
	}
}

func parseSearchType(raw string) (indexer.QueryType, domain.MediaType, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "search":
		return indexer.QueryTypeSearch, "", nil
	case "tvsearch", "tv":
		return indexer.QueryTypeTVSearch, domain.MediaTypeSeries, nil
	case "movie", "moviesearch":
		return indexer.QueryTypeMovie, domain.MediaTypeMovie, nil
	default:
		return "", "", fmt.Errorf("unsupported search type %q", raw)
	}
}

func filterIndexersByID(all []domain.IndexerConfig, ids []int64) []domain.IndexerConfig {
	if len(ids) == 0 {
		return all
	}
	out := make([]domain.IndexerConfig, 0, len(ids))
	for _, cfg := range all {
		if slices.Contains(ids, cfg.ID) {
			out = append(out, cfg)
		}
	}
	return out
}

func parsedReleaseToSearchResource(entry indexer.ParsedRelease, now time.Time) SearchResultResource {
	rel := entry.Release
	attrs := entry.Attrs

	cats := make([]int, len(attrs.Categories))
	copy(cats, attrs.Categories)

	var leechers *int
	if rel.Peers != nil {
		v := *rel.Peers
		if rel.Seeders != nil {
			v -= *rel.Seeders
		}
		if v < 0 {
			v = 0
		}
		leechers = &v
	}

	var ageDays, ageHours float64
	if !rel.PublishDate.IsZero() && now.After(rel.PublishDate) {
		dur := now.Sub(rel.PublishDate)
		ageHours = dur.Hours()
		ageDays = ageHours / 24.0
	}

	return SearchResultResource{
		GUID:        rel.GUID,
		IndexerID:   rel.IndexerID,
		Indexer:     rel.Indexer,
		Title:       rel.Title,
		SortTitle:   strings.ToLower(rel.Title),
		Size:        rel.Size,
		PublishDate: rel.PublishDate,
		Age:         ageDays,
		AgeHours:    ageHours,
		DownloadURL: rel.DownloadURL,
		MagnetURL:   rel.MagnetURL,
		InfoURL:     rel.InfoURL,
		Protocol:    string(rel.Protocol),
		Categories:  cats,
		Seeders:     rel.Seeders,
		Leechers:    leechers,
		Grabs:       attrs.Grabs,
		InfoHash:    rel.InfoHash,
		IMDbID:      rel.IMDbID,
		TVDBID:      attrs.TVDBID,
		TMDBID:      rel.TMDBID,
	}
}

func parseFilterDate(raw string, endOfDay bool) (time.Time, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false, nil
	}
	if len(raw) == 10 {
		t, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return time.Time{}, false, err
		}
		if endOfDay {
			t = t.Add(24*time.Hour - time.Nanosecond)
		}
		return t.UTC(), true, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t2, err2 := time.Parse(time.RFC3339Nano, raw)
		if err2 != nil {
			return time.Time{}, false, err
		}
		return t2.UTC(), true, nil
	}
	return t.UTC(), true, nil
}

func downloadClientFromSQLC(row sqlc.DownloadClient) (domain.DownloadClientConfig, error) {
	kind := domain.DownloadClientKind(row.Kind)
	settings, err := domain.UnmarshalDownloadClientSettings(kind, []byte(row.SettingsJson))
	if err != nil {
		return domain.DownloadClientConfig{}, err
	}
	var tags []int64
	if row.TagsJson != "" && row.TagsJson != "[]" {
		if err := json.Unmarshal([]byte(row.TagsJson), &tags); err != nil {
			return domain.DownloadClientConfig{}, err
		}
	}
	return domain.DownloadClientConfig{
		ID:                       row.ID,
		Kind:                     kind,
		Name:                     row.Name,
		Enabled:                  row.Enabled != 0,
		Priority:                 int(row.Priority),
		RemoveCompletedDownloads: row.RemoveCompletedDownloads != 0,
		RemoveFailedDownloads:    row.RemoveFailedDownloads != 0,
		Tags:                     tags,
		Settings:                 settings,
	}, nil
}

func downloadClientProtocol(cfg domain.DownloadClientConfig) domain.Protocol {
	switch cfg.Kind {
	case domain.DownloadClientKindSABnzbd, domain.DownloadClientKindNZBGet:
		return domain.ProtocolUsenet
	case domain.DownloadClientKindBlackhole:
		switch st := cfg.Settings.(type) {
		case domain.BlackholeSettings:
			if st.Protocol.Valid() {
				return st.Protocol
			}
		case *domain.BlackholeSettings:
			if st != nil && st.Protocol.Valid() {
				return st.Protocol
			}
		}
		return domain.ProtocolTorrent
	default:
		return domain.ProtocolTorrent
	}
}
