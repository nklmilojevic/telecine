package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var ErrUnboundEpisodeSidecar = errors.New("pending subtitle is not bound to a committed video")

// VerifyEpisodeSidecarBinding requires the caller to hold the series lock until
// the transfer finishes. An observation or a history row is not a receipt.
func VerifyEpisodeSidecarBinding(ctx context.Context, st *store.Store, seriesID, clientID int64, downloadID string, generation time.Time, seriesDir string, intent EpisodeSidecarIntent) error {
	if generation.IsZero() || intent.VideoSource == "" {
		return ErrUnboundEpisodeSidecar
	}
	q := st.ReadQueries()
	attempt, err := q.GetEpisodeImportAttempt(ctx, sqlc.GetEpisodeImportAttemptParams{
		ClientID: clientID, DownloadID: strings.ToUpper(strings.TrimSpace(downloadID)),
		Generation: generation.UTC().Format(time.RFC3339Nano), SeriesID: seriesID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnboundEpisodeSidecar
	}
	if err != nil {
		return err
	}
	commit, err := q.GetEpisodeImportCommit(ctx, sqlc.GetEpisodeImportCommitParams{AttemptID: attempt.ID, SourcePath: intent.VideoSource})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnboundEpisodeSidecar
	}
	if err != nil {
		return err
	}
	var video committedEpisodeVideo
	if err := json.Unmarshal([]byte(commit.VideoJson), &video); err != nil {
		return fmt.Errorf("decode episode import receipt: %w", err)
	}
	if video.Destination != intent.VideoDestination || !slices.Contains(video.Sidecars, intent) || len(video.EpisodeIDs) == 0 {
		return ErrUnboundEpisodeSidecar
	}
	file, err := q.GetEpisodeFile(ctx, commit.EpisodeFileID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnboundEpisodeSidecar
	}
	if err != nil {
		return err
	}
	path, err := storedRowPathChecked(file.Path, file.RelativePath, seriesDir)
	if err != nil {
		return err
	}
	if file.SeriesID != seriesID || path != video.Destination {
		return ErrUnboundEpisodeSidecar
	}
	for _, episodeID := range video.EpisodeIDs {
		ep, err := q.GetEpisode(ctx, episodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnboundEpisodeSidecar
		}
		if err != nil {
			return err
		}
		if ep.SeriesID != seriesID || !ep.EpisodeFileID.Valid || ep.EpisodeFileID.Int64 != file.ID {
			return ErrUnboundEpisodeSidecar
		}
	}
	path, err = ensureContainedNonSymlinkLeaf(seriesDir, path)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	matches, err := video.Identity.matchesFile(ctx, path, info)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%w: installed video %q changed", ErrUnboundEpisodeSidecar, path)
	}
	return nil
}
