package scheduler

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/parser"
)

// TrackedTVDownload represents a tracked TV series/episode download in the active queue.
type TrackedTVDownload struct {
	domain.TrackedDownload
	QueueID      int64            `json:"queueId"`
	MediaType    domain.MediaType `json:"mediaType"`
	SeriesID     int64            `json:"seriesId"`
	EpisodeIDs   []int64          `json:"episodeIds,omitempty"`
	SeasonNumber *int             `json:"seasonNumber,omitempty"`
}

type trackedEntry struct {
	td           domain.TrackedDownload
	mediaType    domain.MediaType
	seriesID     int64
	episodeIDs   []int64
	seasonNumber *int
}

func dedupeStatusMessages(msgs []domain.TrackedDownloadStatusMessage) []domain.TrackedDownloadStatusMessage {
	if len(msgs) <= 1 {
		return append([]domain.TrackedDownloadStatusMessage(nil), msgs...)
	}
	seen := make(map[string]struct{}, len(msgs))
	out := make([]domain.TrackedDownloadStatusMessage, 0, len(msgs))
	for _, m := range msgs {
		key := m.Title + "\x00" + strings.Join(m.Messages, "\x01")
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, domain.TrackedDownloadStatusMessage{
			Title:    m.Title,
			Messages: append([]string(nil), m.Messages...),
		})
	}
	return out
}

func (e trackedEntry) clone() trackedEntry {
	cp := e
	cp.td.StatusMessages = dedupeStatusMessages(e.td.StatusMessages)
	if e.td.TimeLeft != nil {
		tl := *e.td.TimeLeft
		cp.td.TimeLeft = &tl
	}
	cp.episodeIDs = append([]int64(nil), e.episodeIDs...)
	if e.seasonNumber != nil {
		v := *e.seasonNumber
		cp.seasonNumber = &v
	}
	return cp
}

func (e trackedEntry) toTVDownload() TrackedTVDownload {
	cp := e.clone()
	return TrackedTVDownload{
		TrackedDownload: cp.td,
		QueueID:         QueueItemID(cp.td.DownloadClientID, cp.td.ID),
		MediaType:       domain.MediaTypeSeries,
		SeriesID:        cp.seriesID,
		EpisodeIDs:      cp.episodeIDs,
		SeasonNumber:    cp.seasonNumber,
	}
}

type trackedDownloadStore struct {
	mu    sync.RWMutex
	items map[string]trackedEntry
}

func newTrackedDownloadStore() *trackedDownloadStore {
	return &trackedDownloadStore{
		items: make(map[string]trackedEntry),
	}
}

func trackedKey(clientID int64, downloadID string) string {
	norm := strings.ToUpper(strings.TrimSpace(downloadID))
	return fmt.Sprintf("%d:%s", clientID, norm)
}

// QueueItemID returns a deterministic positive 31-bit integer ID for a tracked download
// suitable for Radarr/Sonarr QueueResource.id (int32).
func QueueItemID(clientID int64, downloadID string) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(trackedKey(clientID, downloadID)))
	id := int64(h.Sum32() & 0x7fffffff)
	if id == 0 {
		return 1
	}
	return id
}

func sortTrackedEntries(entries []trackedEntry) {
	slices.SortFunc(entries, func(a, b trackedEntry) int {
		if c := a.td.AddedAt.Compare(b.td.AddedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.td.DownloadClientID, b.td.DownloadClientID); c != 0 {
			return c
		}
		return cmp.Compare(a.td.ID, b.td.ID)
	})
}

func (s *trackedDownloadStore) Snapshot() []domain.TrackedDownload {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var entries []trackedEntry
	for _, e := range s.items {
		if e.mediaType == domain.MediaTypeSeries {
			continue
		}
		entries = append(entries, e.clone())
	}
	sortTrackedEntries(entries)

	out := make([]domain.TrackedDownload, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.td)
	}
	return out
}

func (s *trackedDownloadStore) SnapshotTV() []TrackedTVDownload {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var entries []trackedEntry
	for _, e := range s.items {
		if e.mediaType != domain.MediaTypeSeries {
			continue
		}
		entries = append(entries, e.clone())
	}
	sortTrackedEntries(entries)

	out := make([]TrackedTVDownload, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.toTVDownload())
	}
	return out
}

func (s *trackedDownloadStore) GetEntry(clientID int64, downloadID string) (trackedEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.items[trackedKey(clientID, downloadID)]
	if !ok {
		return trackedEntry{}, false
	}
	return e.clone(), true
}

func (s *trackedDownloadStore) Get(clientID int64, downloadID string) (domain.TrackedDownload, bool) {
	e, ok := s.GetEntry(clientID, downloadID)
	if !ok {
		return domain.TrackedDownload{}, false
	}
	return e.td, true
}

func (s *trackedDownloadStore) Upsert(td domain.TrackedDownload) {
	s.UpsertEntry(trackedEntry{
		td:        td,
		mediaType: domain.MediaTypeMovie,
	})
}

func (s *trackedDownloadStore) UpsertEntry(entry trackedEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry.mediaType == "" {
		if entry.seriesID > 0 || len(entry.episodeIDs) > 0 {
			entry.mediaType = domain.MediaTypeSeries
		} else {
			entry.mediaType = domain.MediaTypeMovie
		}
	}
	s.items[trackedKey(entry.td.DownloadClientID, entry.td.ID)] = entry.clone()
}

func (s *trackedDownloadStore) UpsertTV(td domain.TrackedDownload, seriesID int64, episodeIDs []int64, seasonNumber *int) TrackedTVDownload {
	entry := trackedEntry{
		td:           td,
		mediaType:    domain.MediaTypeSeries,
		seriesID:     seriesID,
		episodeIDs:   append([]int64(nil), episodeIDs...),
		seasonNumber: seasonNumber,
	}
	s.UpsertEntry(entry)
	return entry.toTVDownload()
}

func (s *trackedDownloadStore) Remove(clientID int64, downloadID string) (domain.TrackedDownload, bool) {
	e, ok := s.RemoveEntry(clientID, downloadID)
	if !ok {
		return domain.TrackedDownload{}, false
	}
	return e.td, true
}

func (s *trackedDownloadStore) RemoveEntry(clientID int64, downloadID string) (trackedEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := trackedKey(clientID, downloadID)
	e, ok := s.items[k]
	if !ok {
		return trackedEntry{}, false
	}
	delete(s.items, k)
	return e.clone(), true
}

func (s *trackedDownloadStore) FindByQueueID(queueID int64) (domain.TrackedDownload, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.items {
		if e.mediaType == domain.MediaTypeSeries {
			continue
		}
		if QueueItemID(e.td.DownloadClientID, e.td.ID) == queueID {
			return e.clone().td, true
		}
	}
	return domain.TrackedDownload{}, false
}

func (s *trackedDownloadStore) FindTVByQueueID(queueID int64) (TrackedTVDownload, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.items {
		if e.mediaType != domain.MediaTypeSeries {
			continue
		}
		if QueueItemID(e.td.DownloadClientID, e.td.ID) == queueID {
			return e.toTVDownload(), true
		}
	}
	return TrackedTVDownload{}, false
}

func (s *trackedDownloadStore) HasActive() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.items {
		if !e.td.State.IsTerminal() {
			return true
		}
	}
	return false
}

func (s *trackedDownloadStore) PruneClientMissing(clientID int64, activeDownloadIDs map[string]struct{}) (movieChanged, tvChanged bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for k, e := range s.items {
		if e.td.DownloadClientID != clientID {
			continue
		}
		norm := strings.ToUpper(strings.TrimSpace(e.td.ID))
		if _, ok := activeDownloadIDs[norm]; !ok {
			delete(s.items, k)
			if e.mediaType == domain.MediaTypeSeries {
				tvChanged = true
			} else {
				movieChanged = true
			}
		}
	}
	return movieChanged, tvChanged
}

func (s *trackedDownloadStore) ToQueuedReleases(movies map[int64]domain.Movie) []decision.QueuedRelease {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]decision.QueuedRelease, 0, len(s.items))
	for _, e := range s.items {
		if e.mediaType == domain.MediaTypeSeries {
			continue
		}
		td := e.td
		if td.State == domain.TrackedDownloadStateImported ||
			td.State == domain.TrackedDownloadStateFailed ||
			td.State == domain.TrackedDownloadStateIgnored {
			continue
		}
		if td.MovieID == nil {
			continue
		}
		movie, ok := movies[*td.MovieID]
		if !ok {
			continue
		}

		parsed := parser.ParseMovieTitle(td.Title)
		var parsedVal domain.ParsedMovieInfo
		if parsed != nil {
			parsedVal = *parsed
		} else {
			parsedVal = domain.ParsedMovieInfo{
				ReleaseTitle: td.Title,
				Quality:      parser.ParseQuality(td.Title),
				Languages:    parser.ParseLanguages(td.Title),
			}
		}
		if td.Quality != nil && td.Quality.Quality.ID != 0 {
			parsedVal.Quality = *td.Quality
		}

		mCopy := movie
		out = append(out, decision.QueuedRelease{
			Movie:  &mCopy,
			Parsed: parsedVal,
			Release: domain.ReleaseInfo{
				Title:    td.Title,
				Size:     td.Size,
				Protocol: td.Protocol,
				Indexer:  td.Indexer,
			},
			Size:  td.Size,
			State: td.State,
		})
	}
	return out
}

func (s *trackedDownloadStore) ToQueuedEpisodeReleases(seriesByID map[int64]domain.Series, episodesByID map[int64]domain.Episode) []decision.RemoteEpisode {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]decision.RemoteEpisode, 0, len(s.items))
	for _, e := range s.items {
		if e.mediaType != domain.MediaTypeSeries {
			continue
		}
		td := e.td
		if td.State == domain.TrackedDownloadStateImported ||
			td.State == domain.TrackedDownloadStateFailed ||
			td.State == domain.TrackedDownloadStateIgnored {
			continue
		}
		ser, ok := seriesByID[e.seriesID]
		if !ok {
			continue
		}

		parsed := parser.ParseEpisodeTitle(td.Title)
		if parsed == nil {
			if seasonRes := parser.ParseSeasonTitle(td.Title); seasonRes != nil {
				parsed = seasonRes.Episode
			}
		}
		if parsed == nil {
			parsed = &domain.ParsedEpisodeInfo{
				SeriesTitle:  ser.Title,
				ReleaseTitle: td.Title,
				Quality:      parser.ParseQuality(td.Title),
				Languages:    parser.ParseLanguages(td.Title),
			}
		}
		if td.Quality != nil && td.Quality.Quality.ID != 0 {
			parsed.Quality = *td.Quality
		}

		eps := make([]domain.Episode, 0, len(e.episodeIDs))
		for _, epID := range e.episodeIDs {
			if ep, exists := episodesByID[epID]; exists {
				eps = append(eps, ep)
			}
		}

		serCopy := ser
		out = append(out, decision.RemoteEpisode{
			Release: domain.ReleaseInfo{
				Title:    td.Title,
				Size:     td.Size,
				Protocol: td.Protocol,
				Indexer:  td.Indexer,
			},
			ParsedEpisodeInfo: parsed,
			Series:            &serCopy,
			Episodes:          eps,
			TrackedState:      td.State,
			QueueSize:         td.Size,
		})
	}
	return out
}

func syncTrackedDownloadFromItem(td *domain.TrackedDownload, item download.DownloadItem, now time.Time) {
	syncTrackedDownloadFromItemWithOptions(td, item, now, true)
}

func syncTrackedDownloadFromItemWithOptions(td *domain.TrackedDownload, item download.DownloadItem, now time.Time, allowTerminalFailure bool) {
	if td == nil {
		return
	}
	if strings.TrimSpace(item.Title) != "" {
		td.Title = item.Title
	}
	if strings.TrimSpace(item.OutputPath) != "" {
		td.OutputPath = item.OutputPath
	}
	if item.TotalSize > 0 {
		td.Size = item.TotalSize
	}
	if cs := strings.TrimSpace(item.ClientStatus); cs != "" {
		td.ClientStatus = cs
	} else if item.Status != "" {
		td.ClientStatus = string(item.Status)
	}
	if item.Status == download.ItemStatusCompleted {
		td.SizeLeft = 0
		td.TimeLeft = nil
		td.ClientStatusDetail = ""
	} else {
		td.ClientStatusDetail = strings.TrimSpace(item.ClientStatusDetail)
		switch {
		case item.RemainingSize > 0:
			sizeLeft := item.RemainingSize
			if td.Size > 0 && sizeLeft > td.Size {
				sizeLeft = td.Size
			}
			td.SizeLeft = sizeLeft
		case item.Status == download.ItemStatusQueued && td.Size > 0 && item.RemainingSize == 0:
			td.SizeLeft = td.Size
		case item.RemainingSize >= 0:
			td.SizeLeft = item.RemainingSize
		default:
			td.SizeLeft = 0
		}
		if item.RemainingTime != nil && *item.RemainingTime >= 0 {
			tl := *item.RemainingTime
			td.TimeLeft = &tl
		} else {
			td.TimeLeft = nil
		}
	}
	if td.Quality == nil || td.Quality.Quality.ID == 0 {
		q := parser.ParseQuality(td.Title)
		if q.Quality.ID != 0 {
			td.Quality = &q
		}
	}
	td.UpdatedAt = now.UTC()
	// Reset previous poll cycle warnings/errors so persistent blocked/warned items do not
	// accumulate duplicate status messages across poll cycles and recovered items clear warnings.
	td.StatusMessages = nil
	td.Status = domain.TrackedDownloadStatusOk

	switch item.Status {
	case download.ItemStatusDownloading:
		switch td.State {
		case domain.TrackedDownloadStateImportBlocked:
			// The client has resumed transferring data rather than waiting for import.
			td.State = domain.TrackedDownloadStateDownloading
		case domain.TrackedDownloadStateQueued:
			_ = td.Transition(domain.TrackedDownloadStateDownloading)
		}
	case download.ItemStatusWarning:
		if td.State != domain.TrackedDownloadStateImportBlocked && !td.State.IsTerminal() {
			_ = td.Transition(domain.TrackedDownloadStateImportBlocked)
		}
		if msg := strings.TrimSpace(item.Message); msg != "" {
			td.Warn("Download client warning", msg)
		} else if td.Status != domain.TrackedDownloadStatusError {
			td.Status = domain.TrackedDownloadStatusWarning
		}
	case download.ItemStatusCompleted:
		if td.State == domain.TrackedDownloadStateQueued ||
			td.State == domain.TrackedDownloadStateDownloading ||
			td.State == domain.TrackedDownloadStateImportBlocked {
			_ = td.Transition(domain.TrackedDownloadStateImportPending)
		}
	case download.ItemStatusFailed:
		if allowTerminalFailure && td.State != domain.TrackedDownloadStateFailed && !td.State.IsTerminal() {
			_ = td.Transition(domain.TrackedDownloadStateFailed)
		}
		msg := strings.TrimSpace(item.Message)
		if msg == "" {
			msg = "Download failed in client"
		}
		td.SetError("Download failed", msg)
	}
}

// syncTrackedDownloadProgressFromItem updates live transfer progress and client status during
// lightweight HTTP queue refreshes without running disk imports, clobbering ImportBlocked
// state/messages on already-completed items, or performing terminal failure transitions
// (which belong to the full poll so blocklisting, history, removal, and retries run).
func syncTrackedDownloadProgressFromItem(td *domain.TrackedDownload, item download.DownloadItem, now time.Time) {
	if td == nil {
		return
	}
	if item.Status == download.ItemStatusCompleted && td.State == domain.TrackedDownloadStateImportBlocked {
		td.SizeLeft = 0
		td.TimeLeft = nil
		td.ClientStatusDetail = ""
		if cs := strings.TrimSpace(item.ClientStatus); cs != "" {
			td.ClientStatus = cs
		} else {
			td.ClientStatus = string(item.Status)
		}
		td.UpdatedAt = now.UTC()
		return
	}
	syncTrackedDownloadFromItemWithOptions(td, item, now, false)
}

func fastForwardTrackedState(td *domain.TrackedDownload, target domain.TrackedDownloadState, now time.Time) {
	if td == nil || td.State == target {
		return
	}
	switch target {
	case domain.TrackedDownloadStateImported:
		switch td.State {
		case domain.TrackedDownloadStateQueued, domain.TrackedDownloadStateDownloading:
			_ = td.Transition(domain.TrackedDownloadStateImportPending)
			_ = td.Transition(domain.TrackedDownloadStateImporting)
		case domain.TrackedDownloadStateImportPending, domain.TrackedDownloadStateImportBlocked:
			_ = td.Transition(domain.TrackedDownloadStateImporting)
		}
		_ = td.Transition(domain.TrackedDownloadStateImported)
	case domain.TrackedDownloadStateFailed:
		if !td.State.IsTerminal() {
			_ = td.Transition(domain.TrackedDownloadStateFailed)
		}
	}
	td.UpdatedAt = now.UTC()
}

type trackedChangeSnapshot struct {
	state              domain.TrackedDownloadState
	size               int64
	sizeLeft           int64
	clientStatus       string
	clientStatusDetail string
	status             domain.TrackedDownloadStatus
	messages           string
}

func statusMessagesKey(msgs []domain.TrackedDownloadStatusMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Title)
		for _, line := range m.Messages {
			b.WriteByte(0)
			b.WriteString(line)
		}
		b.WriteByte(1)
	}
	return b.String()
}

func snapshotTrackedChange(td domain.TrackedDownload) trackedChangeSnapshot {
	return trackedChangeSnapshot{
		state:              td.State,
		size:               td.Size,
		sizeLeft:           td.SizeLeft,
		clientStatus:       td.ClientStatus,
		clientStatusDetail: td.ClientStatusDetail,
		status:             td.Status,
		messages:           statusMessagesKey(td.StatusMessages),
	}
}

func (prev trackedChangeSnapshot) changed(td domain.TrackedDownload) bool {
	return prev.state != td.State ||
		prev.size != td.Size ||
		prev.sizeLeft != td.SizeLeft ||
		prev.clientStatus != td.ClientStatus ||
		prev.clientStatusDetail != td.ClientStatusDetail ||
		prev.status != td.Status ||
		prev.messages != statusMessagesKey(td.StatusMessages)
}
