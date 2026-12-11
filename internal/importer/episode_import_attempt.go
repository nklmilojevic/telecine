package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// The importer records observations, not permission to remove client data.
type episodeImportPlan struct {
	SourceRoot string             `json:"sourceRoot"`
	EpisodeIDs []int64            `json:"episodeIds"`
	Videos     map[string][]int64 `json:"videos"`
	Sidecars   []string           `json:"sidecars"`
	Unmatched  []string           `json:"unmatched"`
}

type committedEpisodeVideo struct {
	EpisodeIDs  []int64      `json:"episodeIds"`
	Destination string       `json:"destination"`
	Identity    fileIdentity `json:"identity"`
	CleanupIDs  []string     `json:"cleanupIds"`
}

func episodeIDsForImport(episodes []domain.Episode) []int64 {
	ids := make([]int64, 0, len(episodes))
	for _, ep := range episodes {
		ids = append(ids, ep.ID)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (imp *Importer) recordEpisodeImportPlan(ctx context.Context, req ImportEpisodeRequest, plan episodeImportPlan, now time.Time) (int64, error) {
	downloadID := strings.ToUpper(strings.TrimSpace(req.DownloadID))
	if req.DownloadGeneration.IsZero() || req.DownloadClientID <= 0 || downloadID == "" || len(plan.Videos) == 0 {
		return 0, nil
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		return 0, fmt.Errorf("encode episode import plan: %w", err)
	}
	generation := req.DownloadGeneration.UTC().Format(time.RFC3339Nano)
	var attemptID int64
	err = imp.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		row, err := q.CreateEpisodeImportAttempt(ctx, sqlc.CreateEpisodeImportAttemptParams{
			ClientID: req.DownloadClientID, DownloadID: downloadID, Generation: generation,
			SeriesID: req.Series.ID, PlanJson: string(payload), CreatedAt: now.Format(time.RFC3339Nano),
		})
		if errors.Is(err, sql.ErrNoRows) {
			row, err = q.GetEpisodeImportAttempt(ctx, sqlc.GetEpisodeImportAttemptParams{
				ClientID: req.DownloadClientID, DownloadID: downloadID, Generation: generation, SeriesID: req.Series.ID,
			})
			if err != nil {
				return err
			}
			var original episodeImportPlan
			if err := json.Unmarshal([]byte(row.PlanJson), &original); err != nil {
				return fmt.Errorf("decode episode import plan %d: %w", row.ID, err)
			}
			if original.SourceRoot != plan.SourceRoot {
				return fmt.Errorf("episode import attempt %d changed source root", row.ID)
			}
			if err := original.checkRetry(plan.Videos); err != nil {
				return fmt.Errorf("episode import attempt %d: %w", row.ID, err)
			}
		} else if err != nil {
			return err
		}
		attemptID = row.ID
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("record episode import plan: %w", err)
	}
	return attemptID, nil
}

func (plan episodeImportPlan) checkRetry(videos map[string][]int64) error {
	assigned := make(map[int64]string)
	for path, ids := range plan.Videos {
		for _, id := range ids {
			assigned[id] = path
		}
	}
	for path, ids := range videos {
		if original, matched := plan.Videos[path]; matched && slices.Equal(original, ids) {
			continue
		}
		if !slices.Contains(plan.Unmatched, path) {
			return fmt.Errorf("unexpected video or target change for %q", path)
		}
		// An originally visible video can resolve an unassigned target. It
		// cannot expand the frozen target set or displace a planned member.
		for _, id := range ids {
			if !slices.Contains(plan.EpisodeIDs, id) || assigned[id] != "" {
				return fmt.Errorf("video %q now targets an unplanned or assigned episode %d", path, id)
			}
			assigned[id] = path
		}
	}
	return nil
}

func recordEpisodeImportCommit(ctx context.Context, q *sqlc.Queries, attemptID, fileID int64, source string, video committedEpisodeVideo) error {
	payload, err := json.Marshal(video)
	if err != nil {
		return fmt.Errorf("encode episode import commit: %w", err)
	}
	if err := q.CreateEpisodeImportCommit(ctx, sqlc.CreateEpisodeImportCommitParams{
		AttemptID: attemptID, EpisodeFileID: fileID, SourcePath: filepath.Clean(source), VideoJson: string(payload),
	}); err != nil {
		return fmt.Errorf("record episode import commit: %w", err)
	}
	return nil
}
