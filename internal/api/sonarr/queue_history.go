package sonarr

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func (s *Server) registerQueueHistoryRoutes() {
	s.mux.HandleFunc("GET /api/v3/queue", s.handleListQueue)
	s.mux.HandleFunc("GET /api/v3/queue/status", s.handleQueueStatus)
	s.mux.HandleFunc("DELETE /api/v3/queue/{id}", s.handleDeleteQueueItem)

	s.mux.HandleFunc("GET /api/v3/history", s.handleListHistory)
	s.mux.HandleFunc("GET /api/v3/history/series", s.handleSeriesHistory)

	s.mux.HandleFunc("GET /api/v3/blocklist", s.handleListBlocklist)
	s.mux.HandleFunc("DELETE /api/v3/blocklist/{id}", s.handleDeleteBlocklistItem)

	s.mux.HandleFunc("GET /api/v3/command", s.handleListCommands)
	s.mux.HandleFunc("POST /api/v3/command", s.handlePostCommand)
	s.mux.HandleFunc("GET /api/v3/command/{id}", s.handleGetCommand)
	s.mux.HandleFunc("DELETE /api/v3/command/{id}", s.handleDeleteCommand)
}

// --- Queue ---

func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	includeSeries := parseBoolQuery(r, "includeSeries", false)
	includeEpisode := parseBoolQuery(r, "includeEpisode", false)
	includeUnknown := parseBoolQuery(r, "includeUnknownSeriesItems", false)
	seriesIDFilter := parseInt64SliceQuery(r, "seriesIds")

	entries, err := s.executor.ListQueue(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	st, err := s.loadEpisodeHydrationState(ctx, includeSeries || len(entries) > 0, false, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	_, clientsByID, err := s.loadDownloadClients(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	wantSeries := make(map[int64]struct{}, len(seriesIDFilter))
	for _, sid := range seriesIDFilter {
		wantSeries[sid] = struct{}{}
	}

	items := make([]QueueResource, 0, len(entries))
	for _, e := range entries {
		var ser *domain.Series
		if e.SeriesID != nil && *e.SeriesID > 0 {
			if found, ok := st.seriesByID[*e.SeriesID]; ok {
				ser = &found
			}
		}
		if !includeUnknown && ser == nil {
			continue
		}
		if len(wantSeries) > 0 {
			if ser == nil {
				continue
			}
			if _, ok := wantSeries[ser.ID]; !ok {
				continue
			}
		}

		var serRes *SeriesResource
		if includeSeries && ser != nil {
			sr := seriesToResource(*ser, "", nil, nil, st.now)
			serRes = &sr
		}

		var epRes *EpisodeResource
		epHasFile := false
		if e.EpisodeID != nil && *e.EpisodeID > 0 {
			if ep, err := s.series.GetEpisode(ctx, *e.EpisodeID); err == nil {
				epHasFile = ep.HasFile()
				if includeEpisode {
					er := s.hydrateEpisode(*ep, st, false, false)
					epRes = &er
				}
			}
		}

		clientName := ""
		hasPostImport := false
		if dc, ok := clientsByID[e.DownloadClientID]; ok {
			clientName = dc.Name
			switch cs := dc.Settings.(type) {
			case domain.QBittorrentSettings:
				hasPostImport = strings.TrimSpace(cs.PostImportCategory) != ""
			case domain.TransmissionSettings:
				hasPostImport = strings.TrimSpace(cs.PostImportCategory) != ""
			}
		}

		qm := parser.ParseQuality(e.Title)
		if e.Quality != nil && e.Quality.Quality.ID != 0 {
			qm = *e.Quality
		}
		qmRes := qualityModelToResource(qm)

		langs := parser.ParseLanguages(e.Title)
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}

		msgs := make([]TrackedDownloadStatusMessageResource, 0, len(e.StatusMessages))
		for _, sm := range e.StatusMessages {
			msgs = append(msgs, TrackedDownloadStatusMessageResource{
				Title:    sm.Title,
				Messages: slices.Clone(sm.Messages),
			})
		}

		var timeLeft *string
		if e.TimeLeft != nil && *e.TimeLeft > 0 {
			d := *e.TimeLeft
			if d >= time.Second {
				d = d.Truncate(time.Second)
			}
			tl := formatTimeSpan(d)
			timeLeft = &tl
		}

		items = append(items, QueueResource{
			ID:                                  e.ID,
			SeriesID:                            e.SeriesID,
			EpisodeID:                           e.EpisodeID,
			SeasonNumber:                        e.SeasonNumber,
			Series:                              serRes,
			Episode:                             epRes,
			Languages:                           languagesToDTO(langs),
			Quality:                             &qmRes,
			CustomFormats:                       []CustomFormatResource{},
			CustomFormatScore:                   0,
			Size:                                float64(e.Size),
			Title:                               e.Title,
			EstimatedCompletionTime:             formatTimePtrUTC(e.EstimatedCompletion),
			Added:                               formatTimePtrUTC(e.Added),
			Status:                              trackedStateToQueueStatus(e.State),
			ClientStatus:                        e.ClientStatus,
			ClientStatusDetail:                  e.ClientStatusDetail,
			TrackedDownloadStatus:               string(e.Status),
			TrackedDownloadState:                trackedStateToSonarr(e.State),
			StatusMessages:                      msgs,
			ErrorMessage:                        e.ErrorMessage,
			DownloadID:                          e.DownloadID,
			Protocol:                            string(e.Protocol),
			DownloadClient:                      clientName,
			DownloadClientHasPostImportCategory: hasPostImport,
			Indexer:                             e.Indexer,
			OutputPath:                          e.OutputPath,
			EpisodeHasFile:                      epHasFile,
			SizeLeft:                            float64(e.SizeLeft),
			TimeLeft:                            timeLeft,
		})
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "timeleft"
	}
	writeJSON(w, http.StatusOK, paginateSlice(items, paging))
}

func (s *Server) handleQueueStatus(w http.ResponseWriter, r *http.Request) {
	res := QueueStatusResource{ID: 1}
	entries, err := s.executor.ListQueue(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	for _, e := range entries {
		if e.SeriesID != nil && *e.SeriesID > 0 {
			res.Count++
			switch e.Status {
			case domain.TrackedDownloadStatusError:
				res.Errors = true
			case domain.TrackedDownloadStatusWarning:
				res.Warnings = true
			}
		} else {
			res.UnknownCount++
			switch e.Status {
			case domain.TrackedDownloadStatusError:
				res.UnknownErrors = true
			case domain.TrackedDownloadStatusWarning:
				res.UnknownWarnings = true
			}
		}
	}
	res.TotalCount = res.Count + res.UnknownCount
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteQueueItem(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	removeFromClient := parseBoolQuery(r, "removeFromClient", true)
	blocklist := parseBoolQuery(r, "blocklist", false)
	if err := s.executor.RemoveQueueItem(r.Context(), id, removeFromClient, blocklist); err != nil {
		if errors.Is(err, ErrQueueItemNotFound) {
			writeError(w, http.StatusNotFound, "Queue item not found", s.redactor)
			return
		}
		status := http.StatusInternalServerError
		if errors.Is(err, download.ErrWatchFolderInLibrary) {
			// The client's configuration refuses it: the user resolves that there.
			status = http.StatusConflict
		}
		writeError(w, status, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func trackedStateToQueueStatus(st domain.TrackedDownloadState) string {
	switch st {
	case domain.TrackedDownloadStateQueued:
		return "queued"
	case domain.TrackedDownloadStateDownloading:
		return "downloading"
	case domain.TrackedDownloadStateImportPending, domain.TrackedDownloadStateImporting, domain.TrackedDownloadStateImported:
		return "completed"
	case domain.TrackedDownloadStateImportBlocked:
		return "warning"
	case domain.TrackedDownloadStateFailed:
		return "failed"
	default:
		return "unknown"
	}
}

func trackedStateToSonarr(st domain.TrackedDownloadState) string {
	switch st {
	case domain.TrackedDownloadStateImportPending:
		return "importPending"
	case domain.TrackedDownloadStateImportBlocked:
		return "importBlocked"
	case domain.TrackedDownloadStateImporting:
		return "importing"
	case domain.TrackedDownloadStateImported:
		return "imported"
	case domain.TrackedDownloadStateFailed:
		return "failed"
	case domain.TrackedDownloadStateIgnored:
		return "ignored"
	default:
		return "downloading"
	}
}

// --- History ---

func (s *Server) handleListHistory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	includeSeries := parseBoolQuery(r, "includeSeries", false)
	includeEpisode := parseBoolQuery(r, "includeEpisode", false)
	eventFilter := strings.TrimSpace(r.URL.Query().Get("eventType"))

	rows, err := s.store.ReadQueries().ListAllHistory(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var tvRows []sqlc.History
	for _, row := range rows {
		if !row.SeriesID.Valid || row.SeriesID.Int64 <= 0 {
			continue
		}
		if eventFilter != "" && !strings.EqualFold(row.EventType, eventFilter) && !strings.EqualFold(sonarrHistoryEventType(row.EventType), eventFilter) {
			continue
		}
		tvRows = append(tvRows, row)
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "date"
	}
	if paging.SortDirection == "default" {
		paging.SortDirection = "descending"
	}
	sortHistoryRows(tvRows, paging.SortKey, paging.SortDirection)

	page := max(1, paging.Page)
	pageSize := max(1, paging.PageSize)
	total := len(tvRows)
	start := (page - 1) * pageSize
	if start >= total {
		writeJSON(w, http.StatusOK, PagingResource[HistoryResource]{
			Page:          page,
			PageSize:      pageSize,
			SortKey:       paging.SortKey,
			SortDirection: paging.SortDirection,
			TotalRecords:  total,
			Records:       []HistoryResource{},
		})
		return
	}
	end := min(start+pageSize, total)

	items, err := s.hydrateHistoryRows(ctx, tvRows[start:end], includeSeries, includeEpisode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	writeJSON(w, http.StatusOK, PagingResource[HistoryResource]{
		Page:          page,
		PageSize:      pageSize,
		SortKey:       paging.SortKey,
		SortDirection: paging.SortDirection,
		TotalRecords:  total,
		Records:       items,
	})
}

func (s *Server) handleSeriesHistory(w http.ResponseWriter, r *http.Request) {
	rawSeriesID := strings.TrimSpace(r.URL.Query().Get("seriesId"))
	seriesID, err := strconv.ParseInt(rawSeriesID, 10, 64)
	if err != nil || seriesID <= 0 {
		writeError(w, http.StatusBadRequest, "seriesId must be a positive integer", s.redactor)
		return
	}

	ctx := r.Context()
	includeSeries := parseBoolQuery(r, "includeSeries", false)
	includeEpisode := parseBoolQuery(r, "includeEpisode", false)
	eventFilter := strings.TrimSpace(r.URL.Query().Get("eventType"))

	rows, err := s.store.ReadQueries().ListHistoryBySeries(ctx, sql.NullInt64{Int64: seriesID, Valid: true})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var filtered []sqlc.History
	for _, row := range rows {
		if eventFilter != "" && !strings.EqualFold(row.EventType, eventFilter) && !strings.EqualFold(sonarrHistoryEventType(row.EventType), eventFilter) {
			continue
		}
		filtered = append(filtered, row)
	}

	items, err := s.hydrateHistoryRows(ctx, filtered, includeSeries, includeEpisode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) hydrateHistoryRows(ctx context.Context, rows []sqlc.History, includeSeries, includeEpisode bool) ([]HistoryResource, error) {
	st, err := s.loadEpisodeHydrationState(ctx, includeSeries || len(rows) > 0, false, nil)
	if err != nil {
		return nil, err
	}
	profiles, err := s.loadQualityProfilesMap(ctx)
	if err != nil {
		return nil, err
	}
	cfs, err := s.loadCustomFormatsList(ctx)
	if err != nil {
		return nil, err
	}
	cfEval := customformat.NewEvaluator()

	out := make([]HistoryResource, 0, len(rows))
	for _, row := range rows {
		var qm domain.QualityModel
		if strings.TrimSpace(row.QualityJson) != "" {
			_ = json.Unmarshal([]byte(row.QualityJson), &qm)
		}
		var langs []domain.Language
		if strings.TrimSpace(row.LanguagesJson) != "" {
			_ = json.Unmarshal([]byte(row.LanguagesJson), &langs)
		}
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}
		dataMap := map[string]string{}
		if strings.TrimSpace(row.DataJson) != "" {
			_ = json.Unmarshal([]byte(row.DataJson), &dataMap)
		}

		sid := row.SeriesID.Int64
		var eid int64
		if row.EpisodeID.Valid {
			eid = row.EpisodeID.Int64
		}

		var serRes *SeriesResource
		if includeSeries {
			if ser, ok := st.seriesByID[sid]; ok {
				sr := seriesToResource(ser, "", nil, nil, st.now)
				serRes = &sr
			}
		}
		var epRes *EpisodeResource
		if includeEpisode && eid > 0 {
			if ep, gerr := s.series.GetEpisode(ctx, eid); gerr == nil {
				er := s.hydrateEpisode(*ep, st, false, false)
				epRes = &er
			}
		}

		var matchedCFs []domain.CustomFormat
		var cfScore int
		var cutoffNotMet bool
		if ser, ok := st.seriesByID[sid]; ok {
			if len(cfs) > 0 {
				parsed := parser.ParseEpisodeTitle(row.SourceTitle)
				var pe domain.ParsedEpisodeInfo
				if parsed != nil {
					pe = *parsed
				} else {
					pe = domain.ParsedEpisodeInfo{ReleaseTitle: row.SourceTitle, Quality: qm, Languages: langs}
				}
				input := newInputFromEpisodeRelease(ser, pe, domain.ReleaseInfo{Title: row.SourceTitle})
				if matched, cerr := cfEval.Calculate(cfs, input); cerr == nil {
					matchedCFs = matched
				}
			}
			if qp, pOk := profiles[ser.QualityProfileID]; pOk {
				cfScore = customformat.Score(qp, matchedCFs)
				cutoffNotMet = decision.CutoffNotMet(qp, qm, matchedCFs, nil)
			}
		}

		cfResources := make([]CustomFormatResource, 0, len(matchedCFs))
		for _, cf := range matchedCFs {
			cfResources = append(cfResources, customFormatToResource(cf))
		}
		qmRes := qualityModelToResource(qm)

		out = append(out, HistoryResource{
			ID:                  row.ID,
			EpisodeID:           eid,
			SeriesID:            sid,
			SourceTitle:         row.SourceTitle,
			Languages:           languagesToDTO(langs),
			Quality:             &qmRes,
			CustomFormats:       cfResources,
			CustomFormatScore:   cfScore,
			QualityCutoffNotMet: cutoffNotMet,
			Date:                row.Date,
			DownloadID:          row.DownloadID,
			EventType:           sonarrHistoryEventType(row.EventType),
			Data:                dataMap,
			Episode:             epRes,
			Series:              serRes,
		})
	}
	return out, nil
}

func sonarrHistoryEventType(raw string) string {
	switch domain.HistoryEventType(raw) {
	case domain.HistoryEventGrabbed:
		return "grabbed"
	case domain.HistoryEventImported:
		return "downloadFolderImported"
	case domain.HistoryEventFailed:
		return "downloadFailed"
	case domain.HistoryEventDeleted:
		return "episodeFileDeleted"
	case domain.HistoryEventRenamed:
		return "episodeFileRenamed"
	default:
		switch raw {
		case "seriesFolderImported", "downloadFolderImported", "downloadFailed", "episodeFileDeleted", "episodeFileRenamed", "downloadIgnored", "grabbed":
			return raw
		default:
			return "unknown"
		}
	}
}

func sortHistoryRows(rows []sqlc.History, sortKey, sortDir string) {
	desc := sortDir == "descending"
	key := strings.ToLower(strings.TrimSpace(sortKey))
	slices.SortStableFunc(rows, func(a, b sqlc.History) int {
		var c int
		switch key {
		case "sourcetitle":
			c = strings.Compare(strings.ToLower(a.SourceTitle), strings.ToLower(b.SourceTitle))
		default: // date
			ta, errA := parseFlexibleTime(a.Date)
			tb, errB := parseFlexibleTime(b.Date)
			if errA == nil && errB == nil {
				c = ta.Compare(tb)
			} else {
				c = strings.Compare(a.Date, b.Date)
			}
		}
		if c == 0 {
			c = cmp.Compare(a.ID, b.ID)
		}
		if desc {
			return -c
		}
		return c
	})
}

func sortSeriesBlocklistRows(rows []sqlc.SeriesBlocklist, sortKey, sortDir string) {
	desc := sortDir == "descending"
	key := strings.ToLower(strings.TrimSpace(sortKey))
	slices.SortStableFunc(rows, func(a, b sqlc.SeriesBlocklist) int {
		var c int
		switch key {
		case "sourcetitle":
			c = strings.Compare(strings.ToLower(a.SourceTitle), strings.ToLower(b.SourceTitle))
		case "indexer":
			c = strings.Compare(strings.ToLower(a.Indexer), strings.ToLower(b.Indexer))
		case "protocol":
			c = strings.Compare(a.Protocol, b.Protocol)
		default: // date
			ta, errA := parseFlexibleTime(a.Date)
			tb, errB := parseFlexibleTime(b.Date)
			if errA == nil && errB == nil {
				c = ta.Compare(tb)
			} else {
				c = strings.Compare(a.Date, b.Date)
			}
		}
		if c == 0 {
			c = cmp.Compare(a.ID, b.ID)
		}
		if desc {
			return -c
		}
		return c
	})
}

// --- Blocklist ---

func (s *Server) handleListBlocklist(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "date"
	}
	if paging.SortDirection == "default" {
		paging.SortDirection = "descending"
	}

	rows, err := s.store.ReadQueries().ListSeriesBlocklist(ctx, sqlc.ListSeriesBlocklistParams{
		Limit:  10000,
		Offset: 0,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	sortSeriesBlocklistRows(rows, paging.SortKey, paging.SortDirection)

	page := max(1, paging.Page)
	pageSize := max(1, paging.PageSize)
	total := len(rows)
	start := (page - 1) * pageSize
	if start >= total {
		writeJSON(w, http.StatusOK, PagingResource[BlocklistResource]{
			Page:          page,
			PageSize:      pageSize,
			SortKey:       paging.SortKey,
			SortDirection: paging.SortDirection,
			TotalRecords:  total,
			Records:       []BlocklistResource{},
		})
		return
	}
	end := min(start+pageSize, total)
	pageRows := rows[start:end]

	out := make([]BlocklistResource, 0, len(pageRows))
	for _, row := range pageRows {
		var qm domain.QualityModel
		if strings.TrimSpace(row.QualityJson) != "" {
			_ = json.Unmarshal([]byte(row.QualityJson), &qm)
		}
		var langs []domain.Language
		if strings.TrimSpace(row.LanguagesJson) != "" {
			_ = json.Unmarshal([]byte(row.LanguagesJson), &langs)
		}
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}
		var epIDs []int64
		if strings.TrimSpace(row.EpisodeIdsJson) != "" {
			_ = json.Unmarshal([]byte(row.EpisodeIdsJson), &epIDs)
		}
		if epIDs == nil {
			epIDs = []int64{}
		}
		qmRes := qualityModelToResource(qm)
		proto := row.Protocol
		if proto == "" {
			proto = string(domain.ProtocolUnknown)
		}
		out = append(out, BlocklistResource{
			ID:            row.ID,
			SeriesID:      row.SeriesID,
			EpisodeIDs:    epIDs,
			SourceTitle:   row.SourceTitle,
			Languages:     languagesToDTO(langs),
			Quality:       &qmRes,
			CustomFormats: []CustomFormatResource{},
			Date:          row.Date,
			Protocol:      proto,
			Indexer:       row.Indexer,
			Message:       row.Message,
		})
	}

	writeJSON(w, http.StatusOK, PagingResource[BlocklistResource]{
		Page:          page,
		PageSize:      pageSize,
		SortKey:       paging.SortKey,
		SortDirection: paging.SortDirection,
		TotalRecords:  total,
		Records:       out,
	})
}

func (s *Server) handleDeleteBlocklistItem(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetSeriesBlocklistItem(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Blocklist item not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteSeriesBlocklistItem(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func seriesBlocklistToDomain(row sqlc.SeriesBlocklist) (domain.BlocklistItem, error) {
	var qm domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		_ = json.Unmarshal([]byte(row.QualityJson), &qm)
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		_ = json.Unmarshal([]byte(row.LanguagesJson), &langs)
	}
	var pubDate *time.Time
	if row.PublishedDate.Valid {
		if t, err := parseFlexibleTime(row.PublishedDate.String); err == nil {
			pubDate = &t
		}
	}
	date, _ := parseFlexibleTime(row.Date)
	return domain.BlocklistItem{
		ID:              row.ID,
		MovieID:         row.SeriesID,
		SourceTitle:     row.SourceTitle,
		Quality:         qm,
		Languages:       langs,
		Protocol:        domain.Protocol(row.Protocol),
		Indexer:         row.Indexer,
		IndexerFlags:    domain.IndexerFlag(row.IndexerFlags),
		TorrentInfoHash: row.TorrentInfohash,
		Message:         row.Message,
		PublishedDate:   pubDate,
		Date:            date,
	}, nil
}

// --- Commands ---

func (s *Server) handleListCommands(w http.ResponseWriter, r *http.Request) {
	cmds, err := s.executor.ListCommands(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if cmds == nil {
		cmds = []CommandResource{}
	}
	writeJSON(w, http.StatusOK, cmds)
}

func (s *Server) handleGetCommand(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusNotFound, "Command not found", s.redactor)
		return
	}
	cmd, err := s.executor.GetCommand(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrCommandNotFound) {
			writeError(w, http.StatusNotFound, "Command not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, cmd)
}

func (s *Server) handlePostCommand(w http.ResponseWriter, r *http.Request) {
	rawBytes, err := readJSONBodyBytes(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	var rawObj map[string]any
	if err := json.Unmarshal(rawBytes, &rawObj); err != nil || rawObj == nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object", s.redactor)
		return
	}
	rawName, _ := rawObj["name"].(string)
	name := strings.TrimSpace(rawName)
	if name == "" {
		writeValidationErrors(w, http.StatusBadRequest, []ValidationFailure{{
			PropertyName: "name",
			ErrorMessage: "Name must not be empty",
		}}, s.redactor)
		return
	}

	cmd, err := s.executor.EnqueueCommand(r.Context(), name, rawObj)
	if err != nil {
		if errors.Is(err, ErrUnknownCommand) {
			writeError(w, http.StatusNotFound, err.Error(), s.redactor)
			return
		}
		if errors.Is(err, ErrCommandConflict) {
			writeError(w, http.StatusConflict, err.Error(), s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	w.Header().Set("Location", s.urlBase+fmt.Sprintf("/api/v3/command/%d", cmd.ID))
	writeJSON(w, http.StatusCreated, cmd)
}

func (s *Server) handleDeleteCommand(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusNotFound, "Command not found", s.redactor)
		return
	}
	if err := s.executor.AbortCommand(r.Context(), id); err != nil {
		if errors.Is(err, ErrCommandNotFound) {
			writeError(w, http.StatusNotFound, "Command not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// --- Default Store-Backed TVCommandExecutor ---

type defaultTVCommandExecutor struct {
	s       *Server
	mu      sync.Mutex
	queue   []QueueEntry
	nextQID int64
}

func newDefaultTVCommandExecutor(s *Server) *defaultTVCommandExecutor {
	return &defaultTVCommandExecutor{s: s, nextQID: 1}
}

var knownSonarrCommands = map[string]string{
	"seriessearch":              "SeriesSearch",
	"seasonsearch":              "SeasonSearch",
	"episodesearch":             "EpisodeSearch",
	"missingepisodesearch":      "MissingEpisodeSearch",
	"cutoffunmetepisodesearch":  "CutoffUnmetEpisodeSearch",
	"refreshseries":             "RefreshSeries",
	"rescanseries":              "RescanSeries",
	"rsssync":                   "RssSync",
	"renamefiles":               "RenameFiles",
	"renameseries":              "RenameSeries",
	"downloadedepisodesscan":    "DownloadedEpisodesScan",
	"refreshmonitoreddownloads": "RefreshMonitoredDownloads",
	"housekeeping":              "Housekeeping",
}

func (e *defaultTVCommandExecutor) EnqueueCommand(ctx context.Context, name string, body map[string]any) (CommandResource, error) {
	canonical, ok := knownSonarrCommands[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return CommandResource{}, fmt.Errorf("%w: %s", ErrUnknownCommand, name)
	}

	bodyJSON := "{}"
	if body != nil {
		if b, err := json.Marshal(body); err == nil {
			bodyJSON = string(b)
		}
	}
	now := e.s.nowFn().UTC()
	nowStr := formatTimeUTC(now)

	created, err := e.s.store.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
		Name:             canonical,
		BodyJson:         bodyJSON,
		Priority:         0,
		Status:           string(domain.CommandStatusCompleted),
		TriggerSource:    string(domain.CommandTriggerManual),
		DeduplicationKey: canonical,
		Message:          fmt.Sprintf("%s completed", canonical),
		Exception:        "",
		QueuedAt:         nowStr,
		StartedAt:        sql.NullString{String: nowStr, Valid: true},
		EndedAt:          sql.NullString{String: nowStr, Valid: true},
	})
	if err != nil {
		return CommandResource{}, err
	}
	return sqlcCommandToResource(created), nil
}

// ListCommands returns the newest 100 commands and every queued or running
// one, however old, newest first, so a caller can tell when nothing is
// left to run.
func (e *defaultTVCommandExecutor) ListCommands(ctx context.Context) ([]CommandResource, error) {
	rows, err := e.s.store.ReadQueries().ListCommands(ctx, sqlc.ListCommandsParams{Limit: 100, Offset: 0})
	if err != nil {
		return nil, err
	}
	active, err := e.s.store.ReadQueries().ListActiveCommands(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]bool, len(rows))
	for _, r := range rows {
		seen[r.ID] = true
	}
	for _, r := range active {
		if !seen[r.ID] {
			rows = append(rows, r)
		}
	}
	slices.SortStableFunc(rows, func(a, b sqlc.Command) int { return cmp.Compare(b.ID, a.ID) })
	out := make([]CommandResource, 0, len(rows))
	for _, r := range rows {
		out = append(out, sqlcCommandToResource(r))
	}
	return out, nil
}

func (e *defaultTVCommandExecutor) GetCommand(ctx context.Context, id int64) (CommandResource, error) {
	row, err := e.s.store.ReadQueries().GetCommand(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CommandResource{}, ErrCommandNotFound
		}
		return CommandResource{}, err
	}
	return sqlcCommandToResource(row), nil
}

func (e *defaultTVCommandExecutor) AbortCommand(ctx context.Context, id int64) error {
	row, err := e.s.store.ReadQueries().GetCommand(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCommandNotFound
		}
		return err
	}
	nowStr := formatTimeUTC(e.s.nowFn().UTC())
	_, err = e.s.store.WriteQueries().UpdateCommandStatus(ctx, sqlc.UpdateCommandStatusParams{
		Status:    string(domain.CommandStatusAborted),
		Message:   "Aborted",
		Exception: "",
		StartedAt: row.StartedAt,
		EndedAt:   sql.NullString{String: nowStr, Valid: true},
		ID:        id,
	})
	return err
}

func (e *defaultTVCommandExecutor) ListTasks(_ context.Context) []TaskResource {
	now := e.s.nowFn().UTC()
	next := formatTimeUTC(now.Add(15 * time.Minute))
	last := formatTimeUTC(now.Add(-5 * time.Minute))
	return []TaskResource{
		{ID: 1, Name: "RSS Sync", TaskName: "RssSync", Interval: 15, LastExecution: last, LastStartTime: last, NextExecution: next, LastDuration: "00:00:01"},
		{ID: 2, Name: "Check For Finished Download", TaskName: "CheckForFinishedDownload", Interval: 1, LastExecution: last, LastStartTime: last, NextExecution: formatTimeUTC(now.Add(1 * time.Minute)), LastDuration: "00:00:00"},
		{ID: 3, Name: "Refresh Series", TaskName: "RefreshSeries", Interval: 720, LastExecution: last, LastStartTime: last, NextExecution: formatTimeUTC(now.Add(12 * time.Hour)), LastDuration: "00:00:02"},
		{ID: 4, Name: "Housekeeping", TaskName: "Housekeeping", Interval: 1440, LastExecution: last, LastStartTime: last, NextExecution: formatTimeUTC(now.Add(24 * time.Hour)), LastDuration: "00:00:01"},
	}
}

func (e *defaultTVCommandExecutor) ListQueue(_ context.Context) ([]QueueEntry, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]QueueEntry, len(e.queue))
	copy(out, e.queue)
	return out, nil
}

func (e *defaultTVCommandExecutor) RemoveQueueItem(_ context.Context, id int64, _, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, item := range e.queue {
		if item.ID == id {
			e.queue = append(e.queue[:i], e.queue[i+1:]...)
			return nil
		}
	}
	return ErrQueueItemNotFound
}

func sqlcCommandToResource(r sqlc.Command) CommandResource {
	var started, ended, dur, stateTime *string
	if r.StartedAt.Valid && r.StartedAt.String != "" {
		s := r.StartedAt.String
		started = &s
		stateTime = &s
	}
	if r.EndedAt.Valid && r.EndedAt.String != "" {
		e := r.EndedAt.String
		ended = &e
		stateTime = &e
	}
	if started != nil && ended != nil {
		st, err1 := parseFlexibleTime(*started)
		en, err2 := parseFlexibleTime(*ended)
		if err1 == nil && err2 == nil {
			d := formatTimeSpan(en.Sub(st))
			dur = &d
		}
	}
	result := "unknown"
	switch domain.CommandStatus(r.Status) {
	case domain.CommandStatusCompleted:
		result = "successful"
	case domain.CommandStatusFailed, domain.CommandStatusAborted:
		result = "unsuccessful"
	}
	trigger := r.TriggerSource
	if trigger == "" {
		trigger = "manual"
	}
	return CommandResource{
		ID:          r.ID,
		Name:        r.Name,
		CommandName: r.Name,
		Message:     r.Message,
		Body: &CommandBodyResource{
			Name:    r.Name,
			Trigger: trigger,
		},
		Priority:        "normal",
		Status:          r.Status,
		Result:          result,
		Queued:          r.QueuedAt,
		Started:         started,
		Ended:           ended,
		Duration:        dur,
		Exception:       r.Exception,
		Trigger:         trigger,
		StateChangeTime: stateTime,
	}
}
