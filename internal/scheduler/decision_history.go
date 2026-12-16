package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// History is not a download's authority: download jobs are. Only the
// decision engine reads it, through these loaders, called from
// loadDecisionState and loadTVDecisionState. The forbidigo rule in
// .golangci.yml keeps every other part of this package off history.

func (s *Service) loadHistoryRecords(ctx context.Context) ([]historyRecord, error) {
	const maxHistoryLoad = 10000
	rows, err := s.store.ReadQueries().ListHistory(ctx, sqlc.ListHistoryParams{ //nolint:forbidigo // the decision engine's one history read
		Limit:  maxHistoryLoad,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("list history: %w", err)
	}
	out := make([]historyRecord, 0, len(rows))
	for _, r := range rows {
		ev, cerr := historyRecordFromSQLC(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, ev)
	}
	return out, nil
}

func (s *Service) loadHistory(ctx context.Context) ([]domain.HistoryEvent, error) {
	recs, err := s.loadHistoryRecords(ctx) //nolint:forbidigo // same read, unwrapped for loadDecisionState
	if err != nil {
		return nil, err
	}
	return unwrapHistoryEvents(recs), nil
}

type historyRecord struct {
	domain.HistoryEvent
	SeriesID  *int64
	EpisodeID *int64
}

func unwrapHistoryEvents(recs []historyRecord) []domain.HistoryEvent {
	out := make([]domain.HistoryEvent, len(recs))
	for i := range recs {
		out[i] = recs[i].HistoryEvent
	}
	return out
}

func historyRecordFromSQLC(r sqlc.History) (historyRecord, error) {
	var mid, sid, eid *int64
	if r.MovieID.Valid {
		v := r.MovieID.Int64
		mid = &v
	}
	if r.SeriesID.Valid {
		v := r.SeriesID.Int64
		sid = &v
	}
	if r.EpisodeID.Valid {
		v := r.EpisodeID.Int64
		eid = &v
	}
	var quality domain.QualityModel
	if strings.TrimSpace(r.QualityJson) != "" {
		if err := json.Unmarshal([]byte(r.QualityJson), &quality); err != nil {
			return historyRecord{}, fmt.Errorf("unmarshal history %d quality: %w", r.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(r.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
			return historyRecord{}, fmt.Errorf("unmarshal history %d languages: %w", r.ID, err)
		}
	}
	var data map[string]string
	if strings.TrimSpace(r.DataJson) != "" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.DataJson), &fields); err != nil {
			return historyRecord{}, fmt.Errorf("unmarshal history %d data: %w", r.ID, err)
		}
		data = make(map[string]string, len(fields))
		for key, raw := range fields {
			var value string
			if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &value) == nil {
				data[key] = value
				continue
			}
			switch key {
			case "episodeIds":
				data[key] = string(raw)
			case "downloadClientId":
				var id int64
				if json.Unmarshal(raw, &id) == nil && id > 0 {
					data[key] = strconv.FormatInt(id, 10)
				} else {
					data[key] = string(raw)
				}
			}
		}
	}
	dt, _ := parseTimestamp(r.Date)
	return historyRecord{
		HistoryEvent: domain.HistoryEvent{
			ID:          r.ID,
			MovieID:     mid,
			SourceTitle: r.SourceTitle,
			Quality:     quality,
			Languages:   langs,
			EventType:   domain.HistoryEventType(r.EventType),
			DownloadID:  r.DownloadID,
			Data:        data,
			Date:        dt,
		},
		SeriesID:  sid,
		EpisodeID: eid,
	}, nil
}
