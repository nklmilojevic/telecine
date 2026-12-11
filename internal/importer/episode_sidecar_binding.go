package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	return (&episodeVideoBinding{
		SeriesID: seriesID, FileID: commit.EpisodeFileID, EpisodeIDs: video.EpisodeIDs,
		Destination: video.Destination, Identity: video.Identity,
	}).verify(ctx, st, seriesDir)
}

// videoProofs remembers bindings verified during one series-locked operation,
// so several sidecar journal steps do not rehash the same video.
type videoProofs map[string]struct{}

func (p videoProofs) verify(ctx context.Context, st *store.Store, seriesDir string, v *episodeVideoBinding) error {
	if v == nil {
		return ErrUnboundEpisodeSidecar
	}
	key := fmt.Sprintf("%s\x00%d\x00%d\x00%v\x00%s\x00%+v", filepath.Clean(seriesDir), v.SeriesID, v.FileID, v.EpisodeIDs, v.Destination, v.Identity)
	if _, ok := p[key]; ok {
		return nil
	}
	if err := v.verify(ctx, st, seriesDir); err != nil {
		return err
	}
	if p != nil {
		p[key] = struct{}{}
	}
	return nil
}

type episodeVideoBinding struct {
	SeriesID    int64        `json:"seriesId"`
	FileID      int64        `json:"fileId"`
	EpisodeIDs  []int64      `json:"episodeIds"`
	Destination string       `json:"destination"`
	Identity    fileIdentity `json:"identity"`
}

func (v *episodeVideoBinding) verify(ctx context.Context, st *store.Store, seriesDir string) error {
	if v == nil || v.SeriesID <= 0 || v.FileID <= 0 || len(v.EpisodeIDs) == 0 {
		return ErrUnboundEpisodeSidecar
	}
	q := st.ReadQueries()
	file, err := q.GetEpisodeFile(ctx, v.FileID)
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
	if file.SeriesID != v.SeriesID || path != v.Destination {
		return ErrUnboundEpisodeSidecar
	}
	for _, episodeID := range v.EpisodeIDs {
		ep, err := q.GetEpisode(ctx, episodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnboundEpisodeSidecar
		}
		if err != nil {
			return err
		}
		if ep.SeriesID != v.SeriesID || !ep.EpisodeFileID.Valid || ep.EpisodeFileID.Int64 != file.ID {
			return fmt.Errorf("%w: episode link changed for %d", ErrUnboundEpisodeSidecar, episodeID)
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
	matches, err := v.Identity.matchesFile(ctx, path, info)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%w: installed video %q changed", ErrUnboundEpisodeSidecar, path)
	}
	return nil
}
