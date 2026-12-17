package importer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type pendingCleanupKind string

const (
	pendingCleanupKindSource   pendingCleanupKind = "source"
	pendingCleanupKindReplaced pendingCleanupKind = "replaced"

	sourceHoldDigestBytes = 8
)

type pendingCleanupAction struct {
	ID               string               `json:"id"`
	DownloadID       string               `json:"downloadId,omitempty"`
	DownloadClientID *int64               `json:"downloadClientId,omitempty"`
	EpisodeIDs       []int64              `json:"episodeIds,omitempty"`
	Kind             pendingCleanupKind   `json:"kind"`
	Path             string               `json:"path"`
	KeepPath         string               `json:"keepPath,omitempty"`
	KeepIdentity     *fileIdentity        `json:"keepIdentity,omitempty"`
	SourcePath       string               `json:"sourcePath,omitempty"`
	SourceIdentity   *fileIdentity        `json:"sourceIdentity,omitempty"`
	IsSidecar        bool                 `json:"isSidecar,omitempty"`
	SidecarStagePath string               `json:"sidecarStagePath,omitempty"`
	BoundVideo       *episodeVideoBinding `json:"boundVideo,omitempty"`
	Identity         fileIdentity         `json:"identity"`
	rawUnknown       json.RawMessage
}

type pendingCleanupJSON pendingCleanupAction

func (action *pendingCleanupAction) UnmarshalJSON(raw []byte) error {
	var decoded pendingCleanupJSON
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	*action = pendingCleanupAction(decoded)
	if action.Kind != pendingCleanupKindSource && action.Kind != pendingCleanupKindReplaced {
		action.rawUnknown = append(json.RawMessage(nil), raw...)
	}
	return nil
}

func (action pendingCleanupAction) MarshalJSON() ([]byte, error) {
	if action.rawUnknown != nil {
		return action.rawUnknown, nil
	}
	return json.Marshal(pendingCleanupJSON(action))
}

func moviePendingCleanupKey(movieID int64) string {
	return fmt.Sprintf("importer:pending_cleanup:movie:%d", movieID)
}

// MovieCleanupPending reports whether a movie has an unfinished file journal
// group, a download file whose removal recovery refused that is still there,
// or cleanup from before the journal that could not be converted.
// Callers changing its path must hold the fsjournal media lock until the update completes.
func MovieCleanupPending(ctx context.Context, st *store.Store, movieID int64) (bool, error) {
	open, err := fsjournal.HasOpenOps(ctx, st.ReadQueries(), fsjournal.Movie(movieID))
	if err != nil || open {
		return open, err
	}
	refused, err := fsjournal.RefusedSourceRemovals(ctx, st.ReadQueries(), fsjournal.Movie(movieID))
	if err != nil {
		return false, fmt.Errorf("list refused source removals: %w", err)
	}
	for _, r := range refused {
		for _, p := range []string{r.Src, r.Hold} {
			if p == "" {
				continue
			}
			// The kept file is not proven to be in the library: it may be
			// the only copy, and the download must not go with it.
			if _, err := os.Lstat(p); err == nil {
				return true, nil
			} else if !errors.Is(err, fs.ErrNotExist) {
				return false, err
			}
		}
	}
	actions, err := loadPendingCleanupTx(ctx, st.ReadQueries(), moviePendingCleanupKey(movieID))
	return len(actions) != 0, err
}

// MovieCleanupUnfinished reports whether a movie has cleanup left to
// retry: an unfinished file journal group, or cleanup from before the
// journal that could not be converted. A source removal recovery refused
// is not: nothing retries it, though MovieCleanupPending still keeps the
// download for it.
func MovieCleanupUnfinished(ctx context.Context, st *store.Store, movieID int64) (bool, error) {
	open, err := fsjournal.HasOpenOps(ctx, st.ReadQueries(), fsjournal.Movie(movieID))
	if err != nil || open {
		return open, err
	}
	actions, err := loadPendingCleanupTx(ctx, st.ReadQueries(), moviePendingCleanupKey(movieID))
	return len(actions) != 0, err
}

func seriesPendingCleanupKey(seriesID int64) string {
	return fmt.Sprintf("importer:pending_cleanup:series:%d", seriesID)
}

// SeriesCleanupPending reports whether a series has an unfinished file
// journal group or unfinished subtitle cleanup.
// Callers changing its path must hold the fsjournal media lock until the update completes.
func SeriesCleanupPending(ctx context.Context, st *store.Store, seriesID int64) (bool, error) {
	open, err := fsjournal.HasOpenOps(ctx, st.ReadQueries(), fsjournal.Series(seriesID))
	if err != nil || open {
		return open, err
	}
	actions, err := loadPendingCleanupTx(ctx, st.ReadQueries(), seriesPendingCleanupKey(seriesID))
	return len(actions) != 0, err
}

func loadPendingCleanupTx(ctx context.Context, q *sqlc.Queries, key string) ([]pendingCleanupAction, error) {
	row, err := q.GetSetting(ctx, key)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load pending cleanup %q: %w", key, err)
	}
	if strings.TrimSpace(row.ValueJson) == "" {
		return nil, nil
	}
	var actions []pendingCleanupAction
	if err := json.Unmarshal([]byte(row.ValueJson), &actions); err != nil {
		return nil, fmt.Errorf("unmarshal pending cleanup %q: %w", key, err)
	}
	return actions, nil
}

// newPendingCleanupAction builds an entry with the id the pre-journal
// importer gave it, from which its source hold path derives.
func newPendingCleanupAction(
	kind pendingCleanupKind,
	downloadID string,
	downloadClientID int64,
	episodeIDs []int64,
	path string,
	keepPath string,
	identity fileIdentity,
) pendingCleanupAction {
	cleaned := filepath.Clean(path)
	cleanedKeep := ""
	if strings.TrimSpace(keepPath) != "" {
		cleanedKeep = filepath.Clean(keepPath)
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		string(kind),
		downloadID,
		strconv.FormatInt(downloadClientID, 10),
		cleaned,
		cleanedKeep,
		identity.SysID,
		identity.ContentHash,
		strconv.FormatInt(identity.Size, 10),
		strconv.FormatInt(identity.ModTimeUnix, 10),
	}, "\x00")))

	var epCopy []int64
	if len(episodeIDs) > 0 {
		epCopy = append([]int64(nil), episodeIDs...)
	}

	return pendingCleanupAction{
		ID:               hex.EncodeToString(sum[:8]),
		DownloadID:       downloadID,
		DownloadClientID: &downloadClientID,
		EpisodeIDs:       epCopy,
		Kind:             kind,
		Path:             cleaned,
		KeepPath:         cleanedKeep,
		Identity:         identity,
	}
}

func (action pendingCleanupAction) sourceHoldPath(leafPath string) string {
	sum := sha256.Sum256([]byte(action.ID))
	return filepath.Join(filepath.Dir(leafPath), fsjournal.HoldDirPrefix+hex.EncodeToString(sum[:sourceHoldDigestBytes]), filepath.Base(leafPath))
}

// SourceHoldPath returns where the cleanup action with this id parks path
// before unlinking it, so a reader can tell a held source from a deleted one.
func SourceHoldPath(actionID, path string) string {
	return pendingCleanupAction{ID: actionID}.sourceHoldPath(path)
}

// EpisodeFileBoundToKeptCleanup reports whether the series' kept legacy
// cleanup records a subtitle cleanup bound to fileID, whether or not its
// replacement still has a stage, or a staged replacement for a video it does
// not name. Startup proves such a cleanup against that video, so the file
// stays until the cleanup is resolved.
func EpisodeFileBoundToKeptCleanup(ctx context.Context, st *store.Store, seriesID, fileID int64) (bool, error) {
	actions, err := loadPendingCleanupTx(ctx, st.ReadQueries(), seriesPendingCleanupKey(seriesID))
	if err != nil {
		return false, err
	}
	for _, a := range actions {
		if a.BoundVideo != nil && a.BoundVideo.FileID == fileID || a.SidecarStagePath != "" && a.BoundVideo == nil {
			return true, nil
		}
	}
	return false, nil
}
