package v3

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func (s *Server) registerQueueHistoryRoutes() {
	s.mux.HandleFunc("GET /api/v3/queue", s.handleListQueue)
	s.mux.HandleFunc("GET /api/v3/queue/details", s.handleQueueDetails)
	s.mux.HandleFunc("GET /api/v3/queue/status", s.handleQueueStatus)
	s.mux.HandleFunc("DELETE /api/v3/queue/bulk", s.handleBulkDeleteQueue)
	s.mux.HandleFunc("DELETE /api/v3/queue/{id}", s.handleDeleteQueueItem)

	s.mux.HandleFunc("GET /api/v3/history", s.handleListHistory)
	s.mux.HandleFunc("GET /api/v3/history/movie", s.handleMovieHistory)
	s.mux.HandleFunc("POST /api/v3/history/failed/{id}", s.handleMarkHistoryFailed)

	s.mux.HandleFunc("GET /api/v3/blocklist", s.handleListBlocklist)
	s.mux.HandleFunc("GET /api/v3/blocklist/movie", s.handleMovieBlocklist)
	s.mux.HandleFunc("DELETE /api/v3/blocklist/bulk", s.handleBulkDeleteBlocklist)
	s.mux.HandleFunc("DELETE /api/v3/blocklist/{id}", s.handleDeleteBlocklistItem)

	s.mux.HandleFunc("GET /api/v3/manualimport", s.handleGetManualImport)
	s.mux.HandleFunc("POST /api/v3/manualimport", s.handlePostManualImport)
}

// --- Queue ---

func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	includeUnknown := parseBoolQuery(r, "includeUnknownMovieItems", false)
	includeMovie := parseBoolQuery(r, "includeMovie", false)
	movieIDFilter := parseInt64SetQuery(r, "movieIds")
	protocolFilter := strings.ToLower(strings.TrimSpace(q.Get("protocol")))
	statusFilter := parseStringSetQuery(r, "status")

	s.refreshQueue(ctx)
	items, err := s.buildQueueResources(ctx, includeUnknown, includeMovie, movieIDFilter, protocolFilter, statusFilter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "timeleft"
	}
	sortQueueResources(items, paging.SortKey, paging.SortDirection)
	writeJSON(w, http.StatusOK, paginateSlice(items, paging))
}

func (s *Server) handleQueueDetails(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	includeMovie := parseBoolQuery(r, "includeMovie", false)
	var movieFilter map[int64]struct{}
	if rawMovieID := strings.TrimSpace(r.URL.Query().Get("movieId")); rawMovieID != "" {
		mid, err := strconv.ParseInt(rawMovieID, 10, 64)
		if err != nil || mid <= 0 {
			writeError(w, http.StatusBadRequest, "invalid movieId", s.redactor)
			return
		}
		movieFilter = map[int64]struct{}{mid: {}}
	}

	s.refreshQueue(ctx)
	items, err := s.buildQueueResources(ctx, movieFilter == nil, includeMovie, movieFilter, "", nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleQueueStatus(w http.ResponseWriter, r *http.Request) {
	res := QueueStatusResource{ID: 1}
	if s.service == nil {
		writeJSON(w, http.StatusOK, res)
		return
	}

	snap, err := s.loadLibrarySnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	for _, td := range s.service.TrackedDownloads() {
		hasMovie := false
		if td.MovieID != nil && *td.MovieID > 0 {
			_, hasMovie = snap.movieByID[*td.MovieID]
		}
		if hasMovie {
			res.Count++
			switch td.Status {
			case domain.TrackedDownloadStatusError:
				res.Errors = true
			case domain.TrackedDownloadStatusWarning:
				res.Warnings = true
			}
		} else {
			res.UnknownCount++
			switch td.Status {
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
	if s.service == nil {
		writeError(w, http.StatusNotFound, "Queue item not found", s.redactor)
		return
	}

	removeFromClient := parseBoolQuery(r, "removeFromClient", true)
	blocklist := parseBoolQuery(r, "blocklist", false)
	skipRedownload := parseBoolQuery(r, "skipRedownload", false)

	if err := s.service.RemoveTrackedDownload(r.Context(), id, removeFromClient, blocklist, skipRedownload); err != nil {
		if errors.Is(err, scheduler.ErrTrackedDownloadNotFound) {
			writeError(w, http.StatusNotFound, "Queue item not found", s.redactor)
			return
		}
		writeError(w, removalErrorStatus(err), err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// removalErrorStatus is the status of a failed queue removal: a removal
// the client's configuration refuses is a conflict the user resolves there.
func removalErrorStatus(err error) int {
	if errors.Is(err, download.ErrWatchFolderInLibrary) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func (s *Server) handleBulkDeleteQueue(w http.ResponseWriter, r *http.Request) {
	var req BulkDeleteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if s.service == nil {
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}

	removeFromClient := parseBoolQuery(r, "removeFromClient", true)
	blocklist := parseBoolQuery(r, "blocklist", false)
	skipRedownload := parseBoolQuery(r, "skipRedownload", false)

	// A refused item does not stop the others; the response names it. A
	// failure stops the batch, and its response names the failed item and
	// those refused before it. An item the batch names again is tried
	// once: a removal done or refused stays so, and a repeat would only
	// repeat its report.
	var refused []string
	tried := make(map[int64]bool, len(req.IDs))
	for _, id := range req.IDs {
		if tried[id] {
			continue
		}
		tried[id] = true
		err := s.service.RemoveTrackedDownload(r.Context(), id, removeFromClient, blocklist, skipRedownload)
		switch {
		case err == nil || errors.Is(err, scheduler.ErrTrackedDownloadNotFound):
		case errors.Is(err, download.ErrWatchFolderInLibrary):
			refused = append(refused, fmt.Sprintf("queue item %d: %v", id, err))
		default:
			refused = append(refused, fmt.Sprintf("queue item %d: %v", id, err))
			writeError(w, http.StatusInternalServerError, strings.Join(refused, "\n"), s.redactor)
			return
		}
	}
	if len(refused) > 0 {
		writeError(w, http.StatusConflict, strings.Join(refused, "\n"), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// refreshQueue polls the clients of active downloads, at most every three
// seconds, before a queue request renders.
func (s *Server) refreshQueue(ctx context.Context) {
	if s.service != nil {
		s.service.RefreshActiveDownloadsIfStale(ctx, 3*time.Second)
	}
}

// QueueRecords is every record GET /api/v3/queue?includeUnknownMovieItems=true
// renders, unpaged and without polling the clients first: the queue as
// the scheduler holds it now.
func (s *Server) QueueRecords(ctx context.Context) ([]QueueResource, error) {
	return s.buildQueueResources(ctx, true, false, nil, "", nil)
}

func (s *Server) buildQueueResources(
	ctx context.Context,
	includeUnknown bool,
	includeMovie bool,
	movieIDFilter map[int64]struct{},
	protocolFilter string,
	statusFilter map[string]struct{},
) ([]QueueResource, error) {
	if s.service == nil {
		return []QueueResource{}, nil
	}

	tracked := s.service.TrackedDownloads()
	if len(tracked) == 0 {
		return []QueueResource{}, nil
	}

	snap, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	_, clientsByID, err := s.loadDownloadClients(ctx)
	if err != nil {
		return nil, err
	}

	cfEval := customformat.NewEvaluator()
	now := s.nowFn().UTC()
	out := make([]QueueResource, 0, len(tracked))

	for _, td := range tracked {
		var movie *domain.Movie
		if td.MovieID != nil && *td.MovieID > 0 {
			if m, ok := snap.movieByID[*td.MovieID]; ok {
				movie = &m
			}
		}

		if !includeUnknown && movie == nil {
			continue
		}
		if len(movieIDFilter) > 0 {
			if movie == nil {
				continue
			}
			if _, ok := movieIDFilter[movie.ID]; !ok {
				continue
			}
		}
		if protocolFilter != "" && !strings.EqualFold(string(td.Protocol), protocolFilter) {
			continue
		}
		if len(statusFilter) > 0 {
			qStat := strings.ToLower(trackedStateToQueueStatus(td.State))
			rState := strings.ToLower(trackedStateToRadarr(td.State))
			rawState := strings.ToLower(string(td.State))
			_, ok1 := statusFilter[qStat]
			_, ok2 := statusFilter[rState]
			_, ok3 := statusFilter[rawState]
			if !ok1 && !ok2 && !ok3 {
				continue
			}
		}

		var movieRes *MovieResource
		if includeMovie && movie != nil {
			mr := buildMovieResourceForSnapshot(*movie, snap, cfEval, now)
			movieRes = &mr
		}

		clientName := ""
		hasPostImport := false
		if dc, ok := clientsByID[td.DownloadClientID]; ok {
			clientName = dc.Name
			switch cs := dc.Settings.(type) {
			case domain.QBittorrentSettings:
				hasPostImport = strings.TrimSpace(cs.PostImportCategory) != ""
			case domain.TransmissionSettings:
				hasPostImport = strings.TrimSpace(cs.PostImportCategory) != ""
			}
		}

		langs := parser.ParseLanguages(td.Title)
		var matchedCFs []domain.CustomFormat
		var cfScore int
		if movie != nil && len(snap.formats) > 0 {
			parsed := parser.ParseMovieTitle(td.Title)
			var parsedVal domain.ParsedMovieInfo
			if parsed != nil {
				parsedVal = *parsed
			} else {
				parsedVal = domain.ParsedMovieInfo{
					ReleaseTitle: td.Title,
					Quality:      parser.ParseQuality(td.Title),
					Languages:    langs,
				}
			}
			if td.Quality != nil && td.Quality.Quality.ID != 0 {
				parsedVal.Quality = *td.Quality
			}
			input := customformat.NewInputFromRelease(*movie, parsedVal, domain.ReleaseInfo{
				Title:    td.Title,
				Size:     td.Size,
				Protocol: td.Protocol,
				Indexer:  td.Indexer,
			})
			if matched, cerr := cfEval.Calculate(snap.formats, input); cerr == nil {
				matchedCFs = matched
				if prof, ok := snap.profiles[movie.QualityProfileID]; ok {
					cfScore = customformat.Score(prof, matched)
				}
			}
		}

		out = append(out, trackedDownloadToQueueResource(td, movieRes, clientName, hasPostImport, matchedCFs, cfScore, langs, now))
	}
	return out, nil
}

func sortQueueResources(items []QueueResource, sortKey, sortDir string) {
	desc := sortDir == "descending"
	key := strings.ToLower(strings.TrimSpace(sortKey))
	slices.SortStableFunc(items, func(a, b QueueResource) int {
		var c int
		switch key {
		case "title", "movies.sorttitle":
			c = strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
		case "size":
			c = cmp.Compare(a.Size, b.Size)
		case "status":
			c = strings.Compare(a.Status, b.Status)
		case "added":
			c = strings.Compare(derefStr(a.Added), derefStr(b.Added))
		default: // "timeleft", "estimatedcompletiontime"
			c = cmp.Compare(a.SizeLeft, b.SizeLeft)
			if c == 0 {
				c = cmp.Compare(a.ID, b.ID)
			}
		}
		if desc {
			return -c
		}
		return c
	})
}

// --- History ---

func (s *Server) handleListHistory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.store.ReadQueries().ListAllHistory(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	includeMovie := parseBoolQuery(r, "includeMovie", false)
	eventFilter := parseHistoryEventTypesQuery(r, "eventType")
	downloadID := strings.TrimSpace(r.URL.Query().Get("downloadId"))
	movieIDs := parseInt64SetQuery(r, "movieIds")

	filteredRows := make([]sqlc.History, 0, len(rows))
	for _, row := range rows {
		// Exclude TV-only rows from the Radarr movie history feed.
		if row.SeriesID.Valid && row.SeriesID.Int64 > 0 && !row.MovieID.Valid {
			continue
		}
		if len(eventFilter) > 0 {
			if _, ok := eventFilter[domain.HistoryEventType(row.EventType)]; !ok {
				continue
			}
		}
		if downloadID != "" && !strings.EqualFold(strings.TrimSpace(row.DownloadID), downloadID) {
			continue
		}
		if len(movieIDs) > 0 {
			if !row.MovieID.Valid {
				continue
			}
			if _, ok := movieIDs[row.MovieID.Int64]; !ok {
				continue
			}
		}
		filteredRows = append(filteredRows, row)
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "date"
	}
	if paging.SortDirection == "default" {
		paging.SortDirection = "descending"
	}
	sortHistoryRows(filteredRows, paging.SortKey, paging.SortDirection)

	page := max(1, paging.Page)
	pageSize := max(1, paging.PageSize)
	total := len(filteredRows)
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
	pageRows := filteredRows[start:end]

	pageEvents := make([]domain.HistoryEvent, 0, len(pageRows))
	for _, row := range pageRows {
		ev, cerr := historyEventFromSQLCRow(row)
		if cerr != nil {
			writeError(w, http.StatusInternalServerError, cerr.Error(), s.redactor)
			return
		}
		pageEvents = append(pageEvents, ev)
	}

	records, err := s.convertHistoryEvents(ctx, pageEvents, nil, "", nil, includeMovie)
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
		Records:       records,
	})
}

func (s *Server) handleMovieHistory(w http.ResponseWriter, r *http.Request) {
	rawMovieID := strings.TrimSpace(r.URL.Query().Get("movieId"))
	movieID, err := strconv.ParseInt(rawMovieID, 10, 64)
	if err != nil || movieID <= 0 {
		writeError(w, http.StatusBadRequest, "movieId query parameter must be a positive integer", s.redactor)
		return
	}

	ctx := r.Context()
	rows, err := s.store.ReadQueries().ListHistoryByMovie(ctx, sql.NullInt64{Int64: movieID, Valid: true})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	events := make([]domain.HistoryEvent, 0, len(rows))
	for _, row := range rows {
		ev, cerr := historyEventFromSQLCRow(row)
		if cerr != nil {
			writeError(w, http.StatusInternalServerError, cerr.Error(), s.redactor)
			return
		}
		events = append(events, ev)
	}

	includeMovie := parseBoolQuery(r, "includeMovie", false)
	eventFilter := parseHistoryEventTypesQuery(r, "eventType")
	out, err := s.convertHistoryEvents(ctx, events, eventFilter, "", nil, includeMovie)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMarkHistoryFailed(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	ctx := r.Context()
	row, err := s.store.ReadQueries().GetHistoryEvent(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "History event not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	ev, err := historyEventFromSQLCRow(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	now := s.nowFn().UTC()
	dataCopy := make(map[string]string, len(ev.Data)+2)
	for k, v := range ev.Data {
		dataCopy[k] = v
	}
	dataCopy["message"] = "Manually marked as failed"
	dataCopy["failedSourceHistoryId"] = strconv.FormatInt(id, 10)
	dataJSONBytes, err := json.Marshal(dataCopy)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	proto := strings.ToLower(strings.TrimSpace(ev.Data["protocol"]))
	if !domain.Protocol(proto).Valid() {
		proto = string(domain.ProtocolUnknown)
	}
	indexerName := strings.TrimSpace(ev.Data["indexer"])
	infoHash := strings.ToUpper(strings.TrimSpace(ev.Data["torrentInfoHash"]))
	var pubDate sql.NullString
	if pd := strings.TrimSpace(ev.Data["publishedDate"]); pd != "" {
		pubDate = sql.NullString{String: pd, Valid: true}
	}

	err = s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		if _, cerr := q.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
			MovieID:       row.MovieID,
			SourceTitle:   row.SourceTitle,
			QualityJson:   row.QualityJson,
			LanguagesJson: row.LanguagesJson,
			EventType:     string(domain.HistoryEventFailed),
			DownloadID:    row.DownloadID,
			DataJson:      string(dataJSONBytes),
			Date:          now.Format(time.RFC3339Nano),
		}); cerr != nil {
			return cerr
		}

		if row.MovieID.Valid && row.MovieID.Int64 > 0 {
			if _, berr := q.CreateBlocklistItem(ctx, sqlc.CreateBlocklistItemParams{
				MovieID:         row.MovieID.Int64,
				SourceTitle:     row.SourceTitle,
				QualityJson:     row.QualityJson,
				LanguagesJson:   row.LanguagesJson,
				Protocol:        proto,
				Indexer:         indexerName,
				IndexerFlags:    0,
				TorrentInfohash: infoHash,
				Message:         "Manually marked as failed",
				PublishedDate:   pubDate,
				Date:            now.Format(time.RFC3339Nano),
			}); berr != nil {
				return berr
			}
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) convertHistoryEvents(
	ctx context.Context,
	events []domain.HistoryEvent,
	eventFilter map[domain.HistoryEventType]struct{},
	downloadID string,
	movieIDs map[int64]struct{},
	includeMovie bool,
) ([]HistoryResource, error) {
	snap, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		return nil, err
	}

	cfEval := customformat.NewEvaluator()
	now := s.nowFn().UTC()
	out := make([]HistoryResource, 0, len(events))

	for _, ev := range events {
		if len(eventFilter) > 0 {
			if _, ok := eventFilter[ev.EventType]; !ok {
				continue
			}
		}
		if downloadID != "" && !strings.EqualFold(strings.TrimSpace(ev.DownloadID), downloadID) {
			continue
		}
		if len(movieIDs) > 0 {
			if ev.MovieID == nil {
				continue
			}
			if _, ok := movieIDs[*ev.MovieID]; !ok {
				continue
			}
		}

		var movieRes *MovieResource
		var matchedCFs []domain.CustomFormat
		var cfScore int
		var cutoffNotMet bool

		if ev.MovieID != nil {
			if m, ok := snap.movieByID[*ev.MovieID]; ok {
				if includeMovie {
					mr := buildMovieResourceForSnapshot(m, snap, cfEval, now)
					movieRes = &mr
				}
				if len(snap.formats) > 0 {
					parsed := parser.ParseMovieTitle(ev.SourceTitle)
					var parsedVal domain.ParsedMovieInfo
					if parsed != nil {
						parsedVal = *parsed
					}
					parsedVal.Quality = ev.Quality
					if len(ev.Languages) > 0 {
						parsedVal.Languages = ev.Languages
					}
					input := customformat.NewInputFromRelease(m, parsedVal, domain.ReleaseInfo{
						Title:     ev.SourceTitle,
						Languages: ev.Languages,
					})
					if matched, cerr := cfEval.Calculate(snap.formats, input); cerr == nil {
						matchedCFs = matched
					}
				}
				if prof, ok := snap.profiles[m.QualityProfileID]; ok {
					cfScore = customformat.Score(prof, matchedCFs)
					cutoffNotMet = decision.CutoffNotMet(prof, ev.Quality, matchedCFs, nil)
				}
			}
		}

		out = append(out, historyToResource(ev, movieRes, matchedCFs, cfScore, cutoffNotMet))
	}
	return out, nil
}

func sortHistoryRows(rows []sqlc.History, sortKey, sortDir string) {
	desc := sortDir == "descending"
	key := strings.ToLower(strings.TrimSpace(sortKey))
	slices.SortStableFunc(rows, func(a, b sqlc.History) int {
		var c int
		switch key {
		case "sourcetitle":
			c = strings.Compare(strings.ToLower(a.SourceTitle), strings.ToLower(b.SourceTitle))
		case "eventtype":
			c = strings.Compare(
				historyEventTypeToRadarr(domain.HistoryEventType(a.EventType)),
				historyEventTypeToRadarr(domain.HistoryEventType(b.EventType)),
			)
		default: // "date"
			ta, errA := parseTimestampStr(a.Date)
			tb, errB := parseTimestampStr(b.Date)
			if errA == nil && errB == nil {
				c = ta.Compare(tb)
			} else {
				c = strings.Compare(a.Date, b.Date)
			}
			if c == 0 {
				c = cmp.Compare(a.ID, b.ID)
			}
		}
		if desc {
			return -c
		}
		return c
	})
}

func (s *Server) loadHistoryList(ctx context.Context, limit int64) ([]domain.HistoryEvent, error) {
	rows, err := s.store.ReadQueries().ListHistory(ctx, sqlc.ListHistoryParams{
		Limit:  limit,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("list history: %w", err)
	}
	out := make([]domain.HistoryEvent, 0, len(rows))
	for _, r := range rows {
		ev, cerr := historyEventFromSQLCRow(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, ev)
	}
	return out, nil
}

func historyEventFromSQLCRow(r sqlc.History) (domain.HistoryEvent, error) {
	var mid *int64
	if r.MovieID.Valid {
		v := r.MovieID.Int64
		mid = &v
	}
	var quality domain.QualityModel
	if strings.TrimSpace(r.QualityJson) != "" {
		if err := json.Unmarshal([]byte(r.QualityJson), &quality); err != nil {
			return domain.HistoryEvent{}, fmt.Errorf("unmarshal history %d quality: %w", r.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(r.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
			return domain.HistoryEvent{}, fmt.Errorf("unmarshal history %d languages: %w", r.ID, err)
		}
	}
	var data map[string]string
	if strings.TrimSpace(r.DataJson) != "" {
		_ = json.Unmarshal([]byte(r.DataJson), &data)
	}
	dt, _ := parseTimestampStr(r.Date)
	return domain.HistoryEvent{
		ID:          r.ID,
		MovieID:     mid,
		SourceTitle: r.SourceTitle,
		Quality:     quality,
		Languages:   langs,
		EventType:   domain.HistoryEventType(r.EventType),
		DownloadID:  r.DownloadID,
		Data:        data,
		Date:        dt,
	}, nil
}

// --- Blocklist ---

func (s *Server) handleListBlocklist(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.store.ReadQueries().ListBlocklist(ctx, sqlc.ListBlocklistParams{
		Limit:  10000,
		Offset: 0,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	movieIDs := parseInt64SetQuery(r, "movieIds")
	protocols := parseStringSetQuery(r, "protocols")

	filteredRows := make([]sqlc.Blocklist, 0, len(rows))
	for _, row := range rows {
		if len(movieIDs) > 0 {
			if _, ok := movieIDs[row.MovieID]; !ok {
				continue
			}
		}
		if len(protocols) > 0 {
			if _, ok := protocols[strings.ToLower(strings.TrimSpace(row.Protocol))]; !ok {
				continue
			}
		}
		filteredRows = append(filteredRows, row)
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "date"
	}
	if paging.SortDirection == "default" {
		paging.SortDirection = "descending"
	}
	sortBlocklistRows(filteredRows, paging.SortKey, paging.SortDirection)

	page := max(1, paging.Page)
	pageSize := max(1, paging.PageSize)
	total := len(filteredRows)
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
	pageRows := filteredRows[start:end]

	pageItems := make([]domain.BlocklistItem, 0, len(pageRows))
	for _, row := range pageRows {
		b, cerr := blocklistItemFromSQLCRow(row)
		if cerr != nil {
			writeError(w, http.StatusInternalServerError, cerr.Error(), s.redactor)
			return
		}
		pageItems = append(pageItems, b)
	}

	records, err := s.convertBlocklistItems(ctx, pageItems, nil, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	writeJSON(w, http.StatusOK, PagingResource[BlocklistResource]{
		Page:          page,
		PageSize:      pageSize,
		SortKey:       paging.SortKey,
		SortDirection: paging.SortDirection,
		TotalRecords:  total,
		Records:       records,
	})
}

func (s *Server) handleMovieBlocklist(w http.ResponseWriter, r *http.Request) {
	rawMovieID := strings.TrimSpace(r.URL.Query().Get("movieId"))
	movieID, err := strconv.ParseInt(rawMovieID, 10, 64)
	if err != nil || movieID <= 0 {
		writeError(w, http.StatusBadRequest, "movieId query parameter must be a positive integer", s.redactor)
		return
	}

	ctx := r.Context()
	rows, err := s.store.ReadQueries().ListBlocklistByMovie(ctx, movieID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	items := make([]domain.BlocklistItem, 0, len(rows))
	for _, row := range rows {
		b, cerr := blocklistItemFromSQLCRow(row)
		if cerr != nil {
			writeError(w, http.StatusInternalServerError, cerr.Error(), s.redactor)
			return
		}
		items = append(items, b)
	}
	out, err := s.convertBlocklistItems(ctx, items, nil, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDeleteBlocklistItem(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if _, err := s.store.ReadQueries().GetBlocklistItem(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Blocklist item not found", s.redactor)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if err := s.store.WriteQueries().DeleteBlocklistItem(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) handleBulkDeleteBlocklist(w http.ResponseWriter, r *http.Request) {
	var req BulkDeleteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	ctx := r.Context()
	if err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, id := range req.IDs {
			if err := q.DeleteBlocklistItem(ctx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) convertBlocklistItems(
	ctx context.Context,
	items []domain.BlocklistItem,
	movieIDs map[int64]struct{},
	protocols map[string]struct{},
) ([]BlocklistResource, error) {
	snap, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		return nil, err
	}

	cfEval := customformat.NewEvaluator()
	now := s.nowFn().UTC()
	out := make([]BlocklistResource, 0, len(items))

	for _, b := range items {
		if len(movieIDs) > 0 {
			if _, ok := movieIDs[b.MovieID]; !ok {
				continue
			}
		}
		if len(protocols) > 0 {
			if _, ok := protocols[strings.ToLower(string(b.Protocol))]; !ok {
				continue
			}
		}

		var movieRes *MovieResource
		var matchedCFs []domain.CustomFormat
		if m, ok := snap.movieByID[b.MovieID]; ok {
			mr := buildMovieResourceForSnapshot(m, snap, cfEval, now)
			movieRes = &mr
			if len(snap.formats) > 0 {
				parsed := parser.ParseMovieTitle(b.SourceTitle)
				var parsedVal domain.ParsedMovieInfo
				if parsed != nil {
					parsedVal = *parsed
				}
				parsedVal.Quality = b.Quality
				if len(b.Languages) > 0 {
					parsedVal.Languages = b.Languages
				}
				input := customformat.NewInputFromRelease(m, parsedVal, domain.ReleaseInfo{
					Title:        b.SourceTitle,
					Protocol:     b.Protocol,
					Indexer:      b.Indexer,
					IndexerFlags: b.IndexerFlags,
					Languages:    b.Languages,
				})
				if matched, cerr := cfEval.Calculate(snap.formats, input); cerr == nil {
					matchedCFs = matched
				}
			}
		}

		out = append(out, blocklistToResource(b, movieRes, matchedCFs))
	}
	return out, nil
}

func sortBlocklistRows(rows []sqlc.Blocklist, sortKey, sortDir string) {
	desc := sortDir == "descending"
	key := strings.ToLower(strings.TrimSpace(sortKey))
	slices.SortStableFunc(rows, func(a, b sqlc.Blocklist) int {
		var c int
		switch key {
		case "sourcetitle":
			c = strings.Compare(strings.ToLower(a.SourceTitle), strings.ToLower(b.SourceTitle))
		case "indexer":
			c = strings.Compare(strings.ToLower(a.Indexer), strings.ToLower(b.Indexer))
		case "protocol":
			c = strings.Compare(a.Protocol, b.Protocol)
		default: // "date"
			ta, errA := parseTimestampStr(a.Date)
			tb, errB := parseTimestampStr(b.Date)
			if errA == nil && errB == nil {
				c = ta.Compare(tb)
			} else {
				c = strings.Compare(a.Date, b.Date)
			}
			if c == 0 {
				c = cmp.Compare(a.ID, b.ID)
			}
		}
		if desc {
			return -c
		}
		return c
	})
}

func (s *Server) loadBlocklistList(ctx context.Context, limit int64) ([]domain.BlocklistItem, error) {
	rows, err := s.store.ReadQueries().ListBlocklist(ctx, sqlc.ListBlocklistParams{
		Limit:  limit,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("list blocklist: %w", err)
	}
	out := make([]domain.BlocklistItem, 0, len(rows))
	for _, r := range rows {
		b, cerr := blocklistItemFromSQLCRow(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, b)
	}
	return out, nil
}

func blocklistItemFromSQLCRow(r sqlc.Blocklist) (domain.BlocklistItem, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(r.QualityJson) != "" {
		if err := json.Unmarshal([]byte(r.QualityJson), &quality); err != nil {
			return domain.BlocklistItem{}, fmt.Errorf("unmarshal blocklist %d quality: %w", r.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(r.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
			return domain.BlocklistItem{}, fmt.Errorf("unmarshal blocklist %d languages: %w", r.ID, err)
		}
	}
	var pubDate *time.Time
	if r.PublishedDate.Valid && strings.TrimSpace(r.PublishedDate.String) != "" {
		if t, perr := parseTimestampStr(r.PublishedDate.String); perr == nil {
			pubDate = &t
		}
	}
	dt, _ := parseTimestampStr(r.Date)
	return domain.BlocklistItem{
		ID:              r.ID,
		MovieID:         r.MovieID,
		SourceTitle:     r.SourceTitle,
		Quality:         quality,
		Languages:       langs,
		Protocol:        domain.Protocol(r.Protocol),
		Indexer:         r.Indexer,
		IndexerFlags:    domain.IndexerFlag(r.IndexerFlags),
		TorrentInfoHash: r.TorrentInfohash,
		Message:         r.Message,
		PublishedDate:   pubDate,
		Date:            dt,
	}, nil
}

// --- Manual Import ---

func (s *Server) handleGetManualImport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	folder := strings.TrimSpace(q.Get("folder"))
	downloadID := strings.TrimSpace(q.Get("downloadId"))
	filterExisting := parseBoolQuery(r, "filterExistingFiles", true)

	var forcedMovieID int64
	if rawMID := strings.TrimSpace(q.Get("movieId")); rawMID != "" {
		id, err := strconv.ParseInt(rawMID, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid movieId", s.redactor)
			return
		}
		forcedMovieID = id
	}

	ctx := r.Context()
	if folder == "" && downloadID != "" && s.service != nil {
		for _, td := range s.service.TrackedDownloads() {
			if strings.EqualFold(strings.TrimSpace(td.ID), downloadID) {
				rawOutput := strings.TrimSpace(td.OutputPath)
				if rawOutput != "" {
					if hasPathTraversalSegment(rawOutput) {
						writeError(w, http.StatusBadRequest, "invalid folder path", s.redactor)
						return
					}
					mapped, merr := s.applyDownloadRemotePathMappings(ctx, td.DownloadClientID, rawOutput)
					if merr != nil {
						writeError(w, http.StatusInternalServerError, merr.Error(), s.redactor)
						return
					}
					folder = mapped
				}
				if forcedMovieID == 0 && td.MovieID != nil && *td.MovieID > 0 {
					forcedMovieID = *td.MovieID
				}
				break
			}
		}
	}

	if folder == "" {
		writeJSON(w, http.StatusOK, []ManualImportResource{})
		return
	}
	if hasPathTraversalSegment(folder) {
		writeError(w, http.StatusBadRequest, "invalid folder path", s.redactor)
		return
	}

	snap, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	var forcedMovie *domain.Movie
	var forcedRuntime int
	if forcedMovieID > 0 {
		if m, ok := snap.movieByID[forcedMovieID]; ok {
			forcedMovie = &m
			forcedRuntime = m.Runtime
		}
	}

	cleanFolder := filepath.Clean(folder)
	info, statErr := os.Stat(cleanFolder)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			writeJSON(w, http.StatusOK, []ManualImportResource{})
			return
		}
		writeError(w, http.StatusBadRequest, statErr.Error(), s.redactor)
		return
	}

	baseDir := cleanFolder
	if !info.IsDir() {
		baseDir = filepath.Dir(cleanFolder)
	}

	candidates, err := s.scanManualImportFiles(ctx, baseDir, cleanFolder, forcedRuntime)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	existingPaths := make(map[string]struct{}, len(snap.movieFiles))
	for _, mf := range snap.movieFiles {
		if p := strings.TrimSpace(mf.Path); p != "" {
			existingPaths[filepath.Clean(p)] = struct{}{}
		}
	}

	cfEval := customformat.NewEvaluator()
	now := s.nowFn().UTC()
	out := make([]ManualImportResource, 0, len(candidates))

	for i, cand := range candidates {
		if filterExisting {
			if _, exists := existingPaths[filepath.Clean(cand.Path)]; exists {
				continue
			}
		}

		parsed := parser.ParseMoviePath(cand.Path)
		var parsedVal domain.ParsedMovieInfo
		if parsed != nil {
			parsedVal = *parsed
		} else {
			parsedVal = domain.ParsedMovieInfo{
				ReleaseTitle: filepath.Base(cand.Path),
				Quality:      parser.ParseQuality(cand.Path),
				Languages:    parser.ParseLanguages(cand.Path),
			}
		}

		matchedMovie := forcedMovie
		if matchedMovie == nil {
			matchedMovie, _ = matchReleaseToLibraryMovieAPI(parsedVal, domain.ReleaseInfo{
				Title: filepath.Base(cand.Path),
				Size:  cand.Size,
			}, decision.EvalContext{Movies: snap.movies})
		}

		var movieRes *MovieResource
		var movieFileIDPtr *int64
		var matchedCFs []domain.CustomFormat
		var cfScore int
		rejections := []ImportRejectionResource{}

		if matchedMovie != nil {
			mr := buildMovieResourceForSnapshot(*matchedMovie, snap, cfEval, now)
			movieRes = &mr
			if matchedMovie.MovieFileID != nil && *matchedMovie.MovieFileID > 0 {
				fid := *matchedMovie.MovieFileID
				movieFileIDPtr = &fid
			}
			if len(snap.formats) > 0 {
				input := customformat.NewInputFromRelease(*matchedMovie, parsedVal, domain.ReleaseInfo{
					Title:     filepath.Base(cand.Path),
					Size:      cand.Size,
					Languages: parsedVal.Languages,
				})
				if mCFs, cerr := cfEval.Calculate(snap.formats, input); cerr == nil {
					matchedCFs = mCFs
					if prof, ok := snap.profiles[matchedMovie.QualityProfileID]; ok {
						cfScore = customformat.Score(prof, mCFs)
					}
				}
			}
		} else {
			rejections = append(rejections, ImportRejectionResource{
				Reason: "Unknown Movie",
				Type:   "permanent",
			})
		}

		resolvedBase := baseDir
		if evalBase, berr := filepath.EvalSymlinks(baseDir); berr == nil {
			resolvedBase = evalBase
		}
		relPath, rerr := filepath.Rel(resolvedBase, cand.Path)
		if rerr != nil || strings.HasPrefix(relPath, "..") {
			relPath = filepath.Base(cand.Path)
		}
		qm := qualityModelToResource(parsedVal.Quality)
		qWeight := qm.Quality.ID
		if qd, ok := snap.definitions[qm.Quality.ID]; ok {
			qWeight = qd.Weight
		}
		langs := parsedVal.Languages
		if len(langs) == 0 {
			langs = []domain.Language{domain.LanguageUnknown}
		}
		cfRes := make([]CustomFormatResource, 0, len(matchedCFs))
		for _, cf := range matchedCFs {
			cfRes = append(cfRes, customFormatToResource(cf))
		}

		out = append(out, ManualImportResource{
			ID:                int64(i + 1),
			Path:              cand.Path,
			RelativePath:      filepath.ToSlash(relPath),
			FolderName:        filepath.Base(filepath.Dir(cand.Path)),
			Name:              filepath.Base(cand.Path),
			Size:              cand.Size,
			Movie:             movieRes,
			MovieFileID:       movieFileIDPtr,
			ReleaseGroup:      parsedVal.ReleaseGroup,
			Quality:           &qm,
			Languages:         languagesToDTO(langs),
			QualityWeight:     qWeight,
			DownloadID:        downloadID,
			CustomFormats:     cfRes,
			CustomFormatScore: cfScore,
			Rejections:        rejections,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) scanManualImportFiles(ctx context.Context, baseDir, target string, movieRuntime int) ([]importer.VideoCandidate, error) {
	cands, err := importer.ScanDownloadCandidates(
		ctx,
		s.prober,
		baseDir,
		target,
		movieRuntime,
		0,
		importer.DefaultSampleMinDuration,
		s.nowFn().UTC(),
	)
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	if err == nil {
		return cands, nil
	}
	if errors.Is(err, importer.ErrPathTraversal) || errors.Is(err, importer.ErrPathOutsideAllowedRoot) || errors.Is(err, importer.ErrDownloadNotReady) {
		return nil, err
	}
	if errors.Is(err, importer.ErrNoVideoFiles) || errors.Is(err, importer.ErrSampleOnly) {
		return nil, nil
	}

	// Fallback when ffprobe is unavailable or test files are synthetic stubs:
	// scan directory entries directly and check video file extensions.
	return scanManualImportFilesFallback(ctx, baseDir, target)
}

func scanManualImportFilesFallback(ctx context.Context, baseDir, target string) ([]importer.VideoCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, cerr := importer.EnsureContained(baseDir, target); cerr != nil {
		return nil, cerr
	}
	info, statErr := os.Stat(target)
	if statErr != nil {
		return nil, statErr
	}
	if !info.IsDir() {
		if importer.IsVideoFile(target) && !importer.HasPartialMarker(filepath.Base(target)) {
			return []importer.VideoCandidate{{Path: target, Size: info.Size(), ModTime: info.ModTime()}}, nil
		}
		return nil, nil
	}

	var fallback []importer.VideoCandidate
	if err := filepath.WalkDir(target, func(entryPath string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if _, cerr := importer.EnsureContained(baseDir, entryPath); cerr != nil {
			return cerr
		}
		if d.IsDir() || importer.HasPartialMarker(d.Name()) || !importer.IsVideoFile(entryPath) {
			return nil
		}
		if finfo, serr := os.Stat(entryPath); serr == nil {
			fallback = append(fallback, importer.VideoCandidate{
				Path:    entryPath,
				Size:    finfo.Size(),
				ModTime: finfo.ModTime(),
			})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return fallback, nil
}

func (s *Server) applyDownloadRemotePathMappings(ctx context.Context, clientID int64, remotePath string) (string, error) {
	if s.store == nil || clientID <= 0 || strings.TrimSpace(remotePath) == "" {
		return remotePath, nil
	}
	clientRow, err := s.store.ReadQueries().GetDownloadClient(ctx, clientID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return remotePath, nil
		}
		return "", fmt.Errorf("lookup download client %d: %w", clientID, err)
	}
	settings, err := domain.UnmarshalDownloadClientSettings(domain.DownloadClientKind(clientRow.Kind), []byte(clientRow.SettingsJson))
	if err != nil {
		return "", fmt.Errorf("decode download client %d settings: %w", clientID, err)
	}
	host := clientRow.Name
	switch st := settings.(type) {
	case domain.QBittorrentSettings:
		if strings.TrimSpace(st.Host) != "" {
			host = st.Host
		}
	case domain.TransmissionSettings:
		if strings.TrimSpace(st.Host) != "" {
			host = st.Host
		}
	case domain.SABnzbdSettings:
		if strings.TrimSpace(st.Host) != "" {
			host = st.Host
		}
	case domain.NZBGetSettings:
		if strings.TrimSpace(st.Host) != "" {
			host = st.Host
		}
	}
	rows, err := s.store.ReadQueries().ListRemotePathMappings(ctx)
	if err != nil {
		return "", fmt.Errorf("list remote path mappings: %w", err)
	}
	if len(rows) == 0 {
		return remotePath, nil
	}
	mappings := make([]domain.RemotePathMapping, 0, len(rows))
	for _, row := range rows {
		mappings = append(mappings, domain.RemotePathMapping{
			ID:         row.ID,
			Host:       row.Host,
			RemotePath: row.RemotePath,
			LocalPath:  row.LocalPath,
		})
	}
	return importer.ApplyRemotePathMappings(host, remotePath, mappings), nil
}

func (s *Server) handlePostManualImport(w http.ResponseWriter, r *http.Request) {
	var req []ManualImportReprocessResource
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if len(req) == 0 {
		writeError(w, http.StatusBadRequest, "manual import list must not be empty", s.redactor)
		return
	}

	ctx := r.Context()
	snap, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	imp := s.importer
	fallbackMode := false
	if imp == nil {
		fallbackMode = true
		builder, berr := s.currentNamingBuilder(ctx)
		if berr != nil {
			writeError(w, http.StatusInternalServerError, berr.Error(), s.redactor)
			return
		}
		cfg := importer.DefaultConfig()
		cfg.ReadinessAge = time.Nanosecond
		cfg.CustomFormats = snap.formats
		cfg.Clock = s.nowFn
		if mmRow, mmErr := s.store.ReadQueries().GetSetting(ctx, settingKeyMediaManagement); mmErr == nil && strings.TrimSpace(mmRow.ValueJson) != "" {
			var mm struct {
				CopyUsingHardlinks *bool  `json:"copyUsingHardlinks"`
				HardlinkEnabled    *bool  `json:"hardlinkEnabled"`
				UseHardlinks       *bool  `json:"useHardlinks"`
				RecycleBin         string `json:"recycleBin"`
				RecycleBinPath     string `json:"recycleBinPath"`
			}
			if json.Unmarshal([]byte(mmRow.ValueJson), &mm) == nil {
				switch {
				case mm.HardlinkEnabled != nil:
					cfg.HardlinkEnabled = *mm.HardlinkEnabled
				case mm.CopyUsingHardlinks != nil:
					cfg.HardlinkEnabled = *mm.CopyUsingHardlinks
				case mm.UseHardlinks != nil:
					cfg.HardlinkEnabled = *mm.UseHardlinks
				}
				if strings.TrimSpace(mm.RecycleBinPath) != "" {
					cfg.RecycleBinPath = strings.TrimSpace(mm.RecycleBinPath)
				} else if strings.TrimSpace(mm.RecycleBin) != "" {
					cfg.RecycleBinPath = strings.TrimSpace(mm.RecycleBin)
				}
			}
		}
		imp = importer.New(s.store, s.prober, builder, cfg)
	}

	cfEval := customformat.NewEvaluator()
	now := s.nowFn().UTC()
	out := make([]ManualImportReprocessResource, 0, len(req))

	for _, item := range req {
		if item.CustomFormats == nil {
			item.CustomFormats = []CustomFormatResource{}
		}
		if item.Languages == nil {
			item.Languages = []LanguageDTO{}
		}
		if item.Rejections == nil {
			item.Rejections = []ImportRejectionResource{}
		}

		movieID := item.MovieID
		if movieID <= 0 && item.Movie != nil && item.Movie.ID > 0 {
			movieID = item.Movie.ID
		}
		if movieID <= 0 {
			item.Rejections = append(item.Rejections, ImportRejectionResource{
				Reason: "MovieId is required",
				Type:   "permanent",
			})
			out = append(out, item)
			continue
		}
		if strings.TrimSpace(item.Path) == "" || hasPathTraversalSegment(item.Path) {
			item.Rejections = append(item.Rejections, ImportRejectionResource{
				Reason: "Valid Path is required",
				Type:   "permanent",
			})
			out = append(out, item)
			continue
		}

		if m, ok := snap.movieByID[movieID]; ok {
			mr := buildMovieResourceForSnapshot(m, snap, cfEval, now)
			item.Movie = &mr
			item.MovieID = m.ID
		}

		title := strings.TrimSuffix(filepath.Base(item.Path), filepath.Ext(item.Path))
		impReq := importer.ImportRequest{
			DownloadID:   item.DownloadID,
			Title:        title,
			SourcePath:   item.Path,
			MovieID:      movieID,
			Protocol:     domain.ProtocolTorrent,
			IndexerFlags: domain.IndexerFlag(item.IndexerFlags),
		}
		if fallbackMode {
			impReq.AllowedDownloadDirs = []string{filepath.Dir(filepath.Clean(item.Path))}
		}

		if _, ierr := imp.ImportDownload(ctx, impReq); ierr != nil {
			msg := ierr.Error()
			if s.redactor != nil {
				msg = s.redactor.RedactString(msg)
			}
			item.Rejections = append(item.Rejections, ImportRejectionResource{
				Reason: msg,
				Type:   "permanent",
			})
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// --- Shared snapshot/query helpers ---

func buildMovieResourceForSnapshot(
	m domain.Movie,
	snap librarySnapshot,
	cfEval *customformat.Evaluator,
	now time.Time,
) MovieResource {
	var mfPtr *domain.MovieFile
	var matchedCFs []domain.CustomFormat
	var cfScore int
	var cutoffNotMet bool

	if mf, ok := snap.movieFiles[m.ID]; ok {
		mfCopy := mf
		mfPtr = &mfCopy
		if len(snap.formats) > 0 {
			input := customformat.NewInputFromMovieFile(m, mf)
			if mCFs, err := cfEval.Calculate(snap.formats, input); err == nil {
				matchedCFs = mCFs
			}
		}
		if prof, hasProf := snap.profiles[m.QualityProfileID]; hasProf {
			cfScore = customformat.Score(prof, matchedCFs)
			cutoffNotMet = decision.CutoffNotMet(prof, mf.Quality, matchedCFs, nil)
		}
	}
	return movieToResource(m, mfPtr, matchedCFs, cfScore, cutoffNotMet, now)
}

func parseInt64SetQuery(r *http.Request, key string) map[int64]struct{} {
	vals := r.URL.Query()[key]
	if len(vals) == 0 {
		return nil
	}
	out := make(map[int64]struct{})
	for _, raw := range vals {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if id, err := strconv.ParseInt(trimmed, 10, 64); err == nil && id > 0 {
				out[id] = struct{}{}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseStringSetQuery(r *http.Request, key string) map[string]struct{} {
	vals := r.URL.Query()[key]
	if len(vals) == 0 {
		return nil
	}
	out := make(map[string]struct{})
	for _, raw := range vals {
		for _, part := range strings.Split(raw, ",") {
			if norm := strings.ToLower(strings.TrimSpace(part)); norm != "" {
				out[norm] = struct{}{}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseHistoryEventTypesQuery(r *http.Request, key string) map[domain.HistoryEventType]struct{} {
	rawSet := parseStringSetQuery(r, key)
	if len(rawSet) == 0 {
		return nil
	}
	out := make(map[domain.HistoryEventType]struct{})
	for val := range rawSet {
		switch val {
		case "1", "grabbed":
			out[domain.HistoryEventGrabbed] = struct{}{}
		case "2", "3", "imported", "downloadfolderimported", "moviefolderimported":
			out[domain.HistoryEventImported] = struct{}{}
		case "4", "failed", "downloadfailed":
			out[domain.HistoryEventFailed] = struct{}{}
		case "5", "deleted", "moviefiledeleted":
			out[domain.HistoryEventDeleted] = struct{}{}
		case "6", "renamed", "moviefilerenamed":
			out[domain.HistoryEventRenamed] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func hasPathTraversalSegment(p string) bool {
	parts := strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	for _, seg := range parts {
		if seg == ".." {
			return true
		}
	}
	return false
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
