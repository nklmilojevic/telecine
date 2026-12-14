package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// The importer records observations, not permission to remove client data.
type episodeImportPlan struct {
	SourceRoot  string                  `json:"sourceRoot"`
	Targets     episodeTargets          `json:"targets,omitempty"`
	ClientTitle string                  `json:"clientTitle,omitempty"`
	Inventory   map[string]fileIdentity `json:"inventory,omitempty"` // Every video under SourceRoot, with its content, when first planned.
	EpisodeIDs  []int64                 `json:"episodeIds"`
	Videos      map[string][]int64      `json:"videos"`
	Sidecars    []string                `json:"sidecars"`
	Unmatched   []string                `json:"unmatched"`
	// Unplaced are sidecars matched to an episode that the import could not
	// install; the download is not fully imported while one is in it.
	Unplaced []string `json:"unplaced,omitempty"`
}

// episodeTargets records where a plan's EpisodeIDs came from. Only the grab's
// targets can prove a whole download imported: release titles and files can
// name a subset when the episode catalog is incomplete.
type episodeTargets string

const (
	episodeTargetsGrabbed  episodeTargets = "grabbed"
	episodeTargetsRelease  episodeTargets = "release"
	episodeTargetsInferred episodeTargets = "inferred"
)

func (t episodeTargets) provesWholeDownload() bool {
	return t == episodeTargetsGrabbed
}

type committedEpisodeVideo struct {
	EpisodeIDs  []int64      `json:"episodeIds"`
	Destination string       `json:"destination"`
	Identity    fileIdentity `json:"identity"`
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
	generation := req.DownloadGeneration.UTC().Format(time.RFC3339Nano)
	// Only a plan that can authorize removal needs the download's contents.
	// Hash them once, for the first plan of this generation; a retry reuses
	// the frozen plan and its inventory.
	if plan.Targets.provesWholeDownload() && plan.ClientTitle != "" {
		_, err := imp.store.ReadQueries().GetEpisodeImportAttempt(ctx, sqlc.GetEpisodeImportAttemptParams{
			ClientID: req.DownloadClientID, DownloadID: downloadID, Generation: generation, SeriesID: req.Series.ID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			if plan.Inventory, err = recordSourceInventory(ctx, plan.SourceRoot); err != nil {
				return 0, err
			}
		} else if err != nil {
			return 0, err
		}
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		return 0, fmt.Errorf("encode episode import plan: %w", err)
	}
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
			rows, err := q.ListEpisodeImportCommits(ctx, row.ID)
			if err != nil {
				return err
			}
			committed := make(map[string][]int64, len(rows))
			for _, receipt := range rows {
				var video committedEpisodeVideo
				if err := json.Unmarshal([]byte(receipt.VideoJson), &video); err != nil {
					return fmt.Errorf("decode episode import receipt for %q: %w", receipt.SourcePath, err)
				}
				committed[receipt.SourcePath] = video.EpisodeIDs
			}
			if err := original.checkRetry(committed, plan.Videos); err != nil {
				return fmt.Errorf("episode import attempt %d: %w", row.ID, err)
			}
			// A subtitle a retry cannot install keeps the download as one
			// the first attempt could not install does.
			if unplaced := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(original.Unplaced), plan.Unplaced...)))); !slices.Equal(unplaced, original.Unplaced) {
				original.Unplaced = unplaced
				payload, err := json.Marshal(original)
				if err != nil {
					return fmt.Errorf("encode episode import plan %d: %w", row.ID, err)
				}
				if err := q.UpdateEpisodeImportAttemptPlan(ctx, sqlc.UpdateEpisodeImportAttemptPlanParams{PlanJson: string(payload), ID: row.ID}); err != nil {
					return fmt.Errorf("record episode import plan %d: %w", row.ID, err)
				}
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

func (plan episodeImportPlan) checkRetry(committed, videos map[string][]int64) error {
	known := maps.Clone(plan.Videos)
	if known == nil {
		known = make(map[string][]int64)
	}
	maps.Copy(known, committed)

	assigned := make(map[int64]string)
	for path, ids := range known {
		for _, id := range ids {
			assigned[id] = path
		}
	}
	for path, ids := range videos {
		if prior, matched := known[path]; matched && !slices.Equal(prior, ids) {
			return fmt.Errorf("video %q no longer matches its recorded episodes", path)
		}
		// A newly visible or newly matched source may produce a receipt. It
		// does not rewrite the original intent or prove whole-pack completion.
		for _, id := range ids {
			if owner := assigned[id]; owner != "" && owner != path {
				return fmt.Errorf("video %q and %q both target episode %d", owner, path, id)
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
