package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// StatsRecorder persists and summarizes per-indexer telemetry events.
type StatsRecorder interface {
	Record(ctx context.Context, event domain.IndexerStatEvent) error
	Summarize(ctx context.Context, since time.Time) ([]domain.IndexerStatsSummary, error)
}

// StatsOption configures a StoreStatsRecorder.
type StatsOption func(*StoreStatsRecorder)

// WithStatsClock overrides the clock used when an event has a zero Date.
func WithStatsClock(now func() time.Time) StatsOption {
	return func(r *StoreStatsRecorder) {
		if now != nil {
			r.nowFn = now
		}
	}
}

// WithStatsRedactor attaches a secret redactor used to scrub error messages before persistence.
func WithStatsRedactor(redactor *config.Redactor) StatsOption {
	return func(r *StoreStatsRecorder) {
		if redactor != nil {
			r.redactor = redactor
		}
	}
}

// StoreStatsRecorder records indexer telemetry into SQLite indexer_stats via *store.Store.
type StoreStatsRecorder struct {
	store    *store.Store
	nowFn    func() time.Time
	redactor *config.Redactor
}

// NewStoreStatsRecorder constructs a StoreStatsRecorder backed by s.
// If s is nil, returned recorder methods safely act as no-ops.
func NewStoreStatsRecorder(s *store.Store, opts ...StatsOption) *StoreStatsRecorder {
	r := &StoreStatsRecorder{
		store: s,
		nowFn: func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// Record writes a single indexer telemetry event to indexer_stats.
func (r *StoreStatsRecorder) Record(ctx context.Context, event domain.IndexerStatEvent) error {
	if r == nil || r.store == nil {
		return nil
	}
	if event.IndexerID <= 0 {
		return errors.New("indexer stat requires a positive indexerId")
	}
	if !event.EventType.Valid() {
		return fmt.Errorf("invalid indexer stat event type %q", event.EventType)
	}

	catsJSON := "[]"
	if len(event.Categories) > 0 {
		b, err := json.Marshal(event.Categories)
		if err != nil {
			return fmt.Errorf("marshal stat categories: %w", err)
		}
		catsJSON = string(b)
	}

	ts := event.Date
	if ts.IsZero() {
		ts = r.nowFn()
	}

	errMsg := event.ErrorMessage
	if r.redactor != nil && errMsg != "" {
		errMsg = r.redactor.RedactString(errMsg)
	} else if errMsg != "" {
		errMsg = config.NewRedactor().RedactString(errMsg)
	}

	var successful int64
	if event.Successful {
		successful = 1
	}

	elapsedMS := max(0, event.ElapsedMS)
	resultCount := max(0, int64(event.ResultCount))

	_, err := r.store.WriteQueries().CreateIndexerStat(ctx, sqlc.CreateIndexerStatParams{
		IndexerID:      event.IndexerID,
		EventType:      string(event.EventType),
		Query:          event.Query,
		CategoriesJson: catsJSON,
		Successful:     successful,
		ElapsedMs:      elapsedMS,
		ResultCount:    resultCount,
		ErrorMessage:   errMsg,
		Date:           ts.UTC().Format(time.RFC3339),
	})
	return err
}

// Summarize aggregates query, RSS, grab, failure, and average latency metrics since the given time.
func (r *StoreStatsRecorder) Summarize(ctx context.Context, since time.Time) ([]domain.IndexerStatsSummary, error) {
	if r == nil || r.store == nil {
		return nil, nil
	}

	sinceStr := ""
	if !since.IsZero() {
		sinceStr = since.UTC().Format(time.RFC3339)
	}

	rows, err := r.store.ReadQueries().SummarizeIndexerStats(ctx, sinceStr)
	if err != nil {
		return nil, err
	}

	out := make([]domain.IndexerStatsSummary, len(rows))
	for i, row := range rows {
		out[i] = domain.IndexerStatsSummary{
			IndexerID:                row.IndexerID,
			IndexerName:              row.IndexerName,
			NumberOfQueries:          row.NumberOfQueries,
			NumberOfGrabs:            row.NumberOfGrabs,
			NumberOfRssQueries:       row.NumberOfRssQueries,
			NumberOfFailedQueries:    row.NumberOfFailedQueries,
			NumberOfFailedGrabs:      row.NumberOfFailedGrabs,
			NumberOfFailedRssQueries: row.NumberOfFailedRssQueries,
			AverageResponseTimeMS:    row.AverageResponseTimeMs,
		}
	}
	return out, nil
}

// SummarizeByIndexer aggregates telemetry metrics for a single indexer since the given time.
func (r *StoreStatsRecorder) SummarizeByIndexer(ctx context.Context, indexerID int64, since time.Time) (domain.IndexerStatsSummary, error) {
	if r == nil || r.store == nil {
		return domain.IndexerStatsSummary{IndexerID: indexerID}, nil
	}
	sinceStr := ""
	if !since.IsZero() {
		sinceStr = since.UTC().Format(time.RFC3339)
	}
	row, err := r.store.ReadQueries().GetIndexerStatsSummaryByIndexer(ctx, sqlc.GetIndexerStatsSummaryByIndexerParams{
		Date: sinceStr,
		ID:   indexerID,
	})
	if err != nil {
		return domain.IndexerStatsSummary{}, err
	}
	return domain.IndexerStatsSummary{
		IndexerID:                row.IndexerID,
		IndexerName:              row.IndexerName,
		NumberOfQueries:          row.NumberOfQueries,
		NumberOfGrabs:            row.NumberOfGrabs,
		NumberOfRssQueries:       row.NumberOfRssQueries,
		NumberOfFailedQueries:    row.NumberOfFailedQueries,
		NumberOfFailedGrabs:      row.NumberOfFailedGrabs,
		NumberOfFailedRssQueries: row.NumberOfFailedRssQueries,
		AverageResponseTimeMS:    row.AverageResponseTimeMs,
	}, nil
}

// ListByIndexer returns recent raw telemetry events for indexerID ordered newest-first.
func (r *StoreStatsRecorder) ListByIndexer(ctx context.Context, indexerID int64, limit, offset int) ([]domain.IndexerStatEvent, error) {
	if r == nil || r.store == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := r.store.ReadQueries().ListIndexerStatsByIndexer(ctx, sqlc.ListIndexerStatsByIndexerParams{
		IndexerID: indexerID,
		Limit:     int64(limit),
		Offset:    int64(offset),
	})
	if err != nil {
		return nil, err
	}

	events := make([]domain.IndexerStatEvent, len(rows))
	for i, row := range rows {
		var cats []int
		if row.CategoriesJson != "" && row.CategoriesJson != "[]" {
			_ = json.Unmarshal([]byte(row.CategoriesJson), &cats)
		}
		ts, _ := time.Parse(time.RFC3339, row.Date)
		events[i] = domain.IndexerStatEvent{
			ID:           row.ID,
			IndexerID:    row.IndexerID,
			EventType:    domain.IndexerStatEventType(row.EventType),
			Query:        row.Query,
			Categories:   cats,
			Successful:   row.Successful != 0,
			ElapsedMS:    row.ElapsedMs,
			ResultCount:  int(row.ResultCount),
			ErrorMessage: row.ErrorMessage,
			Date:         ts,
		}
	}
	return events, nil
}

func recordStat(ctx context.Context, r StatsRecorder, event domain.IndexerStatEvent) {
	if r == nil {
		return
	}
	_ = r.Record(ctx, event)
}
