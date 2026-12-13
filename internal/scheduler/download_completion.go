package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	movieDownloadCompleteCachePrefix = "movie:download_import_complete:"
	movieDownloadPendingCachePrefix  = "movie:download_import_pending:"
	tvDownloadCompleteCachePrefix    = "tv:download_import_complete:"
)

type downloadCompletionMarker struct {
	ClientID      int64  `json:"clientId"`
	MovieID       int64  `json:"movieId,omitempty"`
	SeriesID      int64  `json:"seriesId,omitempty"`
	DownloadID    string `json:"downloadId"`
	ItemTimestamp string `json:"itemTimestamp,omitempty"`
	CompletedAt   string `json:"completedAt"`
}

func downloadCompletionCacheKey(prefix string, clientID int64, downloadID string) string {
	return fmt.Sprintf("%s%d:%s", prefix, clientID, strings.ToUpper(strings.TrimSpace(downloadID)))
}

type downloadCompletionKey struct {
	clientID      int64
	downloadID    string
	mediaType     domain.MediaType
	mediaID       int64
	itemTimestamp time.Time
}

func completionKeyForItem(cfg domain.DownloadClientConfig, item download.DownloadItem, mediaType domain.MediaType, mediaID int64) downloadCompletionKey {
	return downloadCompletionKey{cfg.ID, item.DownloadID, mediaType, mediaID, downloadItemTimestamp(cfg.Kind, item)}
}

func downloadItemTimestamp(kind domain.DownloadClientKind, item download.DownloadItem) time.Time {
	if item.AddedAt == nil || item.AddedAt.IsZero() {
		return time.Time{}
	}
	switch kind {
	case domain.DownloadClientKindQBittorrent, domain.DownloadClientKindTransmission:
		return item.AddedAt.UTC()
	case domain.DownloadClientKindSABnzbd, domain.DownloadClientKindNZBGet:
		// These clients expose a terminal history timestamp, not a queue creation time.
		if item.Status == download.ItemStatusCompleted {
			return item.AddedAt.UTC()
		}
	}
	return time.Time{}
}

type downloadCompletionState uint8

const (
	downloadIncomplete downloadCompletionState = iota
	downloadComplete
	downloadNeedsRecovery
	// downloadImportedWithoutProof is a TV import known only from legacy
	// markers or history. It is shown as imported but never removed.
	downloadImportedWithoutProof
)

func (s downloadCompletionState) imported() bool {
	return s == downloadComplete || s == downloadImportedWithoutProof
}

type downloadCompletionDecision struct {
	key   downloadCompletionKey
	state downloadCompletionState
}

func (k downloadCompletionKey) valid() bool {
	return k.clientID > 0 && strings.TrimSpace(k.downloadID) != "" && k.mediaID > 0 &&
		(k.mediaType == domain.MediaTypeMovie || k.mediaType == domain.MediaTypeSeries)
}

func (k downloadCompletionKey) episodeDownload(clientTitle string) importer.EpisodeDownloadKey {
	return importer.EpisodeDownloadKey{ClientID: k.clientID, DownloadID: k.downloadID, Generation: k.itemTimestamp, SeriesID: k.mediaID, ClientTitle: clientTitle}
}

// currentGrabHistory drops grabs that belong to an earlier client generation
// of a reused download ID. An earlier generation's import attempt is created
// after its own grab, so any grab older than that attempt is not approval for
// the item the client reports now.
func (s *Service) currentGrabHistory(ctx context.Context, key downloadCompletionKey, history []historyRecord) ([]historyRecord, error) {
	if key.mediaType != domain.MediaTypeSeries || key.itemTimestamp.IsZero() {
		return history, nil
	}
	rows, err := s.store.ReadQueries().ListEpisodeImportAttemptsForDownload(ctx, sqlc.ListEpisodeImportAttemptsForDownloadParams{
		ClientID: key.clientID, DownloadID: strings.ToUpper(strings.TrimSpace(key.downloadID)), SeriesID: key.mediaID,
	})
	if err != nil {
		return nil, fmt.Errorf("list import attempts for %q: %w", key.downloadID, err)
	}
	current := key.itemTimestamp.UTC().Format(time.RFC3339Nano)
	var staleBefore time.Time
	for _, row := range rows {
		if row.Generation == current {
			continue
		}
		created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("decode import attempt time for %q: %w", key.downloadID, err)
		}
		if created.After(staleBefore) {
			staleBefore = created
		}
	}
	if staleBefore.IsZero() {
		return history, nil
	}
	out := make([]historyRecord, 0, len(history))
	for _, hr := range history {
		if hr.EventType == domain.HistoryEventGrabbed && !hr.Date.After(staleBefore) {
			continue
		}
		out = append(out, hr)
	}
	return out, nil
}

// releaseName is the grabbed release title when history has one, else the client's title.
func (k downloadCompletionKey) releaseName(title string, history []historyRecord) string {
	for _, hr := range history {
		if hr.EventType == domain.HistoryEventGrabbed && k.matchesHistoryMedia(hr) {
			if strings.TrimSpace(hr.SourceTitle) != "" {
				return hr.SourceTitle
			}
			break
		}
	}
	return title
}

func (k downloadCompletionKey) matchesImport(hr historyRecord) bool {
	if hr.EventType != domain.HistoryEventImported || !strings.EqualFold(strings.TrimSpace(hr.DownloadID), strings.TrimSpace(k.downloadID)) {
		return false
	}
	cid, owned := historyRecordClientID(hr)
	return (!owned || cid == k.clientID) && k.matchesHistoryMedia(hr)
}

func (k downloadCompletionKey) matchesCurrentImport(hr historyRecord) bool {
	cid, owned := historyRecordClientID(hr)
	return owned && cid == k.clientID && !k.itemTimestamp.IsZero() && hr.Date.After(k.itemTimestamp) && k.matchesImport(hr)
}

func (k downloadCompletionKey) matchesHistoryMedia(hr historyRecord) bool {
	if k.mediaType == domain.MediaTypeSeries {
		return hr.SeriesID != nil && *hr.SeriesID == k.mediaID
	}
	return hr.MovieID != nil && *hr.MovieID == k.mediaID
}

// decideDownloadCompletion consumes client-scoped history. Episode rows are retry evidence,
// never whole-download proof. Legacy download-level rows need an extant target and no pending work.
func (s *Service) decideDownloadCompletion(ctx context.Context, key downloadCompletionKey, title string, history []historyRecord) (downloadCompletionDecision, error) {
	state, err := s.readDownloadCompletion(ctx, key, title, history)
	return downloadCompletionDecision{key: key, state: state}, err
}

func (s *Service) readDownloadCompletion(ctx context.Context, key downloadCompletionKey, title string, history []historyRecord) (downloadCompletionState, error) {
	if !key.valid() {
		return downloadIncomplete, nil
	}

	kind, prefix := "movie", movieDownloadCompleteCachePrefix
	if key.mediaType == domain.MediaTypeSeries {
		kind, prefix = "tv", tvDownloadCompleteCachePrefix
	}
	row, err := s.store.ReadQueries().GetMetadataCache(ctx, downloadCompletionCacheKey(prefix, key.clientID, key.downloadID))
	var markerMatches bool
	noMarker := errors.Is(err, sql.ErrNoRows)
	switch {
	case err == nil:
		var marker downloadCompletionMarker
		if err := json.Unmarshal([]byte(row.PayloadJson), &marker); err != nil {
			return downloadNeedsRecovery, fmt.Errorf("decode %s download completion marker %q: %w", kind, key.downloadID, err)
		}
		mediaID := marker.MovieID
		if key.mediaType == domain.MediaTypeSeries {
			mediaID = marker.SeriesID
		}
		if marker.ClientID <= 0 || mediaID <= 0 || strings.TrimSpace(marker.DownloadID) == "" {
			return downloadNeedsRecovery, fmt.Errorf("incomplete %s download completion marker %q", kind, key.downloadID)
		}
		if marker.ClientID != key.clientID || !strings.EqualFold(strings.TrimSpace(marker.DownloadID), strings.TrimSpace(key.downloadID)) {
			return downloadNeedsRecovery, fmt.Errorf("mismatched %s download completion marker %q", kind, key.downloadID)
		}
		if mediaID == key.mediaID && marker.ItemTimestamp != "" && !key.itemTimestamp.IsZero() {
			recorded, err := time.Parse(time.RFC3339Nano, marker.ItemTimestamp)
			if err != nil {
				return downloadNeedsRecovery, fmt.Errorf("decode %s download completion marker %q item timestamp: %w", kind, key.downloadID, err)
			}
			markerMatches = recorded.Equal(key.itemTimestamp)
		}
	case !noMarker:
		return downloadNeedsRecovery, fmt.Errorf("read %s download completion marker %q: %w", kind, key.downloadID, err)
	}

	if key.mediaType == domain.MediaTypeMovie {
		pending, err := s.hasMetadataCacheKey(ctx, downloadCompletionCacheKey(movieDownloadPendingCachePrefix, key.clientID, key.downloadID))
		if err != nil {
			return downloadNeedsRecovery, fmt.Errorf("read movie download pending marker %q: %w", key.downloadID, err)
		}
		if pending {
			return downloadNeedsRecovery, nil
		}
	} else {
		pending, err := s.loadTVPendingSidecars(ctx, key.clientID, key.mediaID, key.downloadID)
		if err != nil || len(pending) > 0 {
			return downloadNeedsRecovery, err
		}
		completed, err := importer.EpisodeDownloadCompleted(ctx, s.store, key.episodeDownload(title))
		if err != nil {
			return downloadNeedsRecovery, err
		}
		if completed {
			return downloadComplete, nil
		}
	}

	if !markerMatches {
		var wholeDownload, episodeImport bool
		for _, hr := range history {
			if !key.matchesImport(hr) {
				continue
			}
			if key.mediaType == domain.MediaTypeSeries {
				if hr.EpisodeID != nil && *hr.EpisodeID > 0 {
					episodeImport = true
					continue
				}
				if raw := strings.TrimSpace(hr.Data["episodeIds"]); raw != "" {
					if _, err := decodeInt64Slice(raw); err != nil {
						return downloadNeedsRecovery, fmt.Errorf("decode legacy history episodeIds for %q: %w", key.downloadID, err)
					}
					episodeImport = true
					continue
				}
				if !legacyTVImportMatchesRelease(title, hr.SourceTitle) {
					continue
				}
			} else if !movieImportMatchesRelease(title, hr.SourceTitle) {
				continue
			}
			// An existing unbound or mismatched marker cannot be overridden by legacy proof.
			if noMarker && key.matchesCurrentImport(hr) {
				wholeDownload = true
			}
		}
		if episodeImport {
			return downloadNeedsRecovery, nil
		}
		if !wholeDownload {
			return downloadIncomplete, nil
		}

		var pending bool
		if key.mediaType == domain.MediaTypeMovie {
			pending, err = importer.MovieCleanupPending(ctx, s.store, key.mediaID)
		} else {
			pending, err = importer.SeriesCleanupPending(ctx, s.store, key.mediaID)
		}
		if err != nil || pending {
			return downloadNeedsRecovery, err
		}
	}

	if key.mediaType == domain.MediaTypeMovie {
		_, err = s.store.ReadQueries().GetMovie(ctx, key.mediaID)
	} else {
		_, err = s.store.ReadQueries().GetSeries(ctx, key.mediaID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return downloadIncomplete, nil
	}
	if err != nil {
		return downloadNeedsRecovery, fmt.Errorf("verify completion marker %s %d: %w", kind, key.mediaID, err)
	}
	if key.mediaType == domain.MediaTypeSeries {
		// TV markers and history record an import, not which files it committed.
		return downloadImportedWithoutProof, nil
	}
	return downloadComplete, nil
}

func movieImportMatchesRelease(title, sourceTitle string) bool {
	if strings.TrimSpace(title) != "" && strings.EqualFold(strings.TrimSpace(title), strings.TrimSpace(sourceTitle)) {
		return true
	}
	current, recorded := parser.ParseMovieTitle(title), parser.ParseMovieTitle(sourceTitle)
	if current == nil || recorded == nil {
		return false
	}
	return (current.Year == 0 || recorded.Year == 0 || current.Year == recorded.Year) &&
		parser.NormalizeTitle(current.PrimaryMovieTitle()) == parser.NormalizeTitle(recorded.PrimaryMovieTitle())
}

func legacyTVImportMatchesRelease(title, sourceTitle string) bool {
	current := parseEpisodeOrSeasonTitle(title)
	if current == nil || current.Episode == nil {
		return false
	}
	legacy := parseEpisodeOrSeasonTitle(sourceTitle)
	if legacy == nil || legacy.Episode == nil {
		return false
	}
	a, b := current.Episode, legacy.Episode
	return a.SeriesTitleClean == b.SeriesTitleClean && a.FullSeason == b.FullSeason &&
		a.SeasonNumber == b.SeasonNumber && a.SeasonPart == b.SeasonPart && a.AirDate == b.AirDate &&
		slices.Equal(current.SeasonNumbers, legacy.SeasonNumbers) && slices.Equal(a.EpisodeNumbers, b.EpisodeNumbers) &&
		slices.Equal(a.AbsoluteEpisodeNumbers, b.AbsoluteEpisodeNumbers) && slices.Equal(a.SpecialAbsoluteEpisodeNumbers, b.SpecialAbsoluteEpisodeNumbers)
}

// persistDownloadCompletion is called only after the whole import and cleanup have succeeded.
// For TV it records an import that no attempt can prove; that marker never authorizes removal.
func (s *Service) persistDownloadCompletion(ctx context.Context, key downloadCompletionKey, now time.Time) (downloadCompletionDecision, error) {
	decision := downloadCompletionDecision{key: key, state: downloadNeedsRecovery}
	if !key.valid() {
		return decision, errors.New("cannot persist completion without a client, download and media target")
	}
	if key.mediaType == domain.MediaTypeMovie {
		err := s.store.WithTx(ctx, func(q *sqlc.Queries) error {
			if err := writeDownloadCompletionMarker(ctx, q, movieDownloadCompleteCachePrefix, key, now); err != nil {
				return err
			}
			if err := q.DeleteMetadataCache(ctx, downloadCompletionCacheKey(movieDownloadPendingCachePrefix, key.clientID, key.downloadID)); err != nil {
				return fmt.Errorf("clear movie download pending marker for %q: %w", key.downloadID, err)
			}
			return nil
		})
		if err != nil {
			return decision, err
		}
		decision.state = downloadComplete
		return decision, nil
	}
	if err := writeDownloadCompletionMarker(ctx, s.store.WriteQueries(), tvDownloadCompleteCachePrefix, key, now); err != nil {
		return decision, err
	}
	decision.state = downloadImportedWithoutProof
	return decision, nil
}

func (s *Service) markMovieDownloadImportPending(ctx context.Context, key downloadCompletionKey, now time.Time) error {
	if !key.valid() {
		return errors.New("cannot persist pending completion without a client, download and media target")
	}
	return writeDownloadCompletionMarker(ctx, s.store.WriteQueries(), movieDownloadPendingCachePrefix, key, now)
}

// movieJobImportPending reports whether the pending import marker of key's
// download was written for this exact client job: the same client, download
// ID, movie and item timestamp. A reused download ID has another timestamp.
func (s *Service) movieJobImportPending(ctx context.Context, key downloadCompletionKey) bool {
	if !key.valid() || key.mediaType != domain.MediaTypeMovie || key.itemTimestamp.IsZero() {
		return false
	}
	row, err := s.store.ReadQueries().GetMetadataCache(ctx, downloadCompletionCacheKey(movieDownloadPendingCachePrefix, key.clientID, key.downloadID))
	if err != nil {
		return false
	}
	var marker downloadCompletionMarker
	if err := json.Unmarshal([]byte(row.PayloadJson), &marker); err != nil {
		return false
	}
	recorded, err := time.Parse(time.RFC3339Nano, marker.ItemTimestamp)
	return err == nil && marker.ClientID == key.clientID && marker.MovieID == key.mediaID &&
		strings.EqualFold(strings.TrimSpace(marker.DownloadID), strings.TrimSpace(key.downloadID)) &&
		recorded.Equal(key.itemTimestamp)
}

func writeDownloadCompletionMarker(ctx context.Context, q *sqlc.Queries, prefix string, key downloadCompletionKey, now time.Time) error {
	timestamp := now.UTC().Format(time.RFC3339Nano)
	marker := downloadCompletionMarker{
		ClientID: key.clientID, DownloadID: strings.ToUpper(strings.TrimSpace(key.downloadID)), CompletedAt: timestamp,
	}
	if !key.itemTimestamp.IsZero() {
		marker.ItemTimestamp = key.itemTimestamp.Format(time.RFC3339Nano)
	}
	if key.mediaType == domain.MediaTypeMovie {
		marker.MovieID = key.mediaID
	} else {
		marker.SeriesID = key.mediaID
	}
	payload, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("marshal download completion marker %q: %w", key.downloadID, err)
	}
	if _, err := q.UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    downloadCompletionCacheKey(prefix, key.clientID, key.downloadID),
		PayloadJson: string(payload),
		FetchedAt:   timestamp,
		ExpiresAt:   "9999-12-31T23:59:59Z",
	}); err != nil {
		return fmt.Errorf("persist download marker %q for %q: %w", prefix, key.downloadID, err)
	}
	return nil
}

func sameLiveItem(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, proven download.DownloadItem) error {
	items, err := client.GetItems(ctx)
	if err != nil {
		return fmt.Errorf("recheck %q before removal: %w", proven.DownloadID, err)
	}
	for _, live := range items {
		if !strings.EqualFold(strings.TrimSpace(live.DownloadID), strings.TrimSpace(proven.DownloadID)) {
			continue
		}
		if live.Title != proven.Title || live.OutputPath != proven.OutputPath ||
			!downloadItemTimestamp(cfg.Kind, live).Equal(downloadItemTimestamp(cfg.Kind, proven)) ||
			live.Status != download.ItemStatusCompleted || !live.CanBeRemoved {
			return fmt.Errorf("%w: %q changed in the client before removal", importer.ErrEpisodeDownloadUnproven, proven.DownloadID)
		}
		return nil
	}
	return fmt.Errorf("%w: %q is no longer listed by the client", importer.ErrEpisodeDownloadUnproven, proven.DownloadID)
}

// removeCompletedItem is the only place completed downloads are removed. TV
// removal goes through removeProven, which re-proves the import and calls
// remove while still holding the series lock; a recorded completion alone
// never deletes client data. It returns why an eligible TV download was kept.
func (d downloadCompletionDecision) removeCompletedItem(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, item download.DownloadItem, removeProven func(ctx context.Context, remove func(context.Context) error) error) error {
	if d.state != downloadComplete || d.key.clientID != cfg.ID ||
		!strings.EqualFold(strings.TrimSpace(d.key.downloadID), strings.TrimSpace(item.DownloadID)) ||
		!d.key.itemTimestamp.Equal(downloadItemTimestamp(cfg.Kind, item)) ||
		!cfg.RemoveCompletedDownloads || item.Status != download.ItemStatusCompleted || !item.CanBeRemoved {
		return nil
	}
	remove := func(ctx context.Context) error { return client.RemoveItem(ctx, item.DownloadID, true) }
	if d.key.mediaType == domain.MediaTypeSeries {
		// The client deletes by ID. Ask it again, inside the proof, that the ID
		// still names the item that was proven; a re-added item reuses the ID.
		remove = func(ctx context.Context) error {
			if err := sameLiveItem(ctx, client, cfg, item); err != nil {
				return err
			}
			return client.RemoveItem(ctx, item.DownloadID, true)
		}
		if removeProven == nil {
			return importer.ErrEpisodeDownloadUnproven
		}
		return removeProven(ctx, remove)
	}
	_ = remove(ctx)
	return nil
}

func (d downloadCompletionDecision) reconcileTracked(td *domain.TrackedDownload, now time.Time) {
	if d.state.imported() {
		fastForwardTrackedState(td, domain.TrackedDownloadStateImported, now)
		td.SizeLeft = 0
		td.TimeLeft = nil
	} else if td.State == domain.TrackedDownloadStateImported {
		// Cached queue state is not proof, and Imported is normally terminal.
		td.State = domain.TrackedDownloadStateImportBlocked
	}
}

func syncTrackedDownloadForRefresh(td *domain.TrackedDownload, item download.DownloadItem, history []domain.HistoryEvent, completion downloadCompletionDecision, now time.Time) {
	completion.reconcileTracked(td, now)
	if completion.state.imported() {
		return
	}
	if completion.state != downloadNeedsRecovery && hasHistoryEventType(history, domain.HistoryEventFailed) {
		fastForwardTrackedState(td, domain.TrackedDownloadStateFailed, now)
		return
	}
	syncTrackedDownloadProgressFromItem(td, item, now)
}
