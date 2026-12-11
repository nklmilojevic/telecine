package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrEpisodeDownloadUnproven means the import finished, but no attempt record
// can prove the whole download imported. Such downloads are never removed
// automatically.
var ErrEpisodeDownloadUnproven = errors.New("no import record proves the whole download imported")

// EpisodeDownloadKey identifies one client generation of a TV download.
type EpisodeDownloadKey struct {
	ClientID   int64
	DownloadID string
	Generation time.Time // Zero when the client gave no stable generation.
	SeriesID   int64
	Release    string // The release the targets were frozen from.
}

func (k EpisodeDownloadKey) attemptParams() (sqlc.GetEpisodeImportAttemptParams, bool) {
	downloadID := strings.ToUpper(strings.TrimSpace(k.DownloadID))
	if k.ClientID <= 0 || downloadID == "" || k.Generation.IsZero() || k.SeriesID <= 0 {
		return sqlc.GetEpisodeImportAttemptParams{}, false
	}
	return sqlc.GetEpisodeImportAttemptParams{
		ClientID: k.ClientID, DownloadID: downloadID,
		Generation: k.Generation.UTC().Format(time.RFC3339Nano), SeriesID: k.SeriesID,
	}, true
}

// EpisodeDownloadCompleted reports whether CompleteEpisodeDownload recorded
// this exact generation. It is the only removal proof for TV downloads.
func EpisodeDownloadCompleted(ctx context.Context, st *store.Store, key EpisodeDownloadKey) (bool, error) {
	params, ok := key.attemptParams()
	if !ok {
		return false, nil
	}
	row, err := st.ReadQueries().GetEpisodeImportAttempt(ctx, params)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read episode import attempt %q: %w", params.DownloadID, err)
	}
	if !row.CompletedAt.Valid {
		return false, nil
	}
	plan, err := decodeEpisodeImportPlan(row)
	if err != nil {
		return false, err
	}
	return plan.provesRelease(key.Release), nil
}

func decodeEpisodeImportPlan(row sqlc.EpisodeImportAttempt) (episodeImportPlan, error) {
	var plan episodeImportPlan
	if err := json.Unmarshal([]byte(row.PlanJson), &plan); err != nil {
		return plan, fmt.Errorf("decode episode import plan %d: %w", row.ID, err)
	}
	return plan, nil
}

// provesRelease reports whether the plan's targets were frozen before the
// import, from the release the client still reports for this generation.
func (plan episodeImportPlan) provesRelease(release string) bool {
	return plan.Targets.provesWholeDownload() && len(plan.EpisodeIDs) > 0 &&
		plan.Release != "" && plan.Release == strings.TrimSpace(release)
}

// CompleteEpisodeDownload records completion once every episode targeted
// before the import has a commit receipt whose file and links still verify,
// and no cleanup for this download is pending.
func (imp *Importer) CompleteEpisodeDownload(ctx context.Context, key EpisodeDownloadKey, seriesDir string) error {
	params, ok := key.attemptParams()
	if !ok {
		return ErrEpisodeDownloadUnproven
	}
	unlock, err := LockSeries(ctx, imp.store, key.SeriesID)
	if err != nil {
		return err
	}
	defer unlock()

	q := imp.store.ReadQueries()
	attempt, err := q.GetEpisodeImportAttempt(ctx, params)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEpisodeDownloadUnproven
	}
	if err != nil {
		return fmt.Errorf("read episode import attempt %q: %w", params.DownloadID, err)
	}
	plan, err := decodeEpisodeImportPlan(attempt)
	if err != nil {
		return err
	}
	// A changed release under the same generation changes what "the whole
	// download" means, so its frozen targets cannot prove completion.
	if !plan.provesRelease(key.Release) {
		return ErrEpisodeDownloadUnproven
	}
	if attempt.CompletedAt.Valid {
		return nil
	}
	receipts, err := q.ListEpisodeImportCommits(ctx, attempt.ID)
	if err != nil {
		return fmt.Errorf("list episode import receipts for attempt %d: %w", attempt.ID, err)
	}
	proofs := make(videoProofs)
	imported := make(map[int64]struct{}, len(plan.EpisodeIDs))
	for _, receipt := range receipts {
		var video committedEpisodeVideo
		if err := json.Unmarshal([]byte(receipt.VideoJson), &video); err != nil {
			return fmt.Errorf("decode episode import receipt for %q: %w", receipt.SourcePath, err)
		}
		binding := &episodeVideoBinding{
			SeriesID: key.SeriesID, FileID: receipt.EpisodeFileID, EpisodeIDs: video.EpisodeIDs,
			Destination: video.Destination, Identity: video.Identity,
		}
		if err := proofs.verify(ctx, imp.store, seriesDir, binding); err != nil {
			return fmt.Errorf("verify imported video from %q: %w", receipt.SourcePath, err)
		}
		for _, id := range video.EpisodeIDs {
			imported[id] = struct{}{}
		}
	}
	for _, id := range plan.EpisodeIDs {
		if _, ok := imported[id]; !ok {
			// Earlier generations or legacy imports may hold the file, but
			// they are not this attempt's proof.
			return fmt.Errorf("%w: episode %d of download %q has no import receipt", ErrEpisodeDownloadUnproven, id, params.DownloadID)
		}
	}

	return imp.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		actions, err := loadPendingCleanupTx(ctx, q, seriesPendingCleanupKey(key.SeriesID))
		if err != nil {
			return err
		}
		for _, action := range actions {
			// Without a client ID an action may still belong to this download.
			sameClient := action.DownloadClientID == nil || *action.DownloadClientID == key.ClientID
			if sameClient && strings.EqualFold(strings.TrimSpace(action.DownloadID), params.DownloadID) {
				return fmt.Errorf("cleanup for %q is still pending", action.Path)
			}
		}
		return q.CompleteEpisodeImportAttempt(ctx, sqlc.CompleteEpisodeImportAttemptParams{
			CompletedAt: sql.NullString{String: imp.cfg.Clock().UTC().Format(time.RFC3339Nano), Valid: true},
			ID:          attempt.ID,
		})
	})
}
