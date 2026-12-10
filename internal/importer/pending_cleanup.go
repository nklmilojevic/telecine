package importer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

type pendingCleanupKind string

const (
	pendingCleanupKindSource   pendingCleanupKind = "source"
	pendingCleanupKindReplaced pendingCleanupKind = "replaced"
)

type fileIdentity struct {
	Size        int64  `json:"size"`
	ModTimeUnix int64  `json:"modTimeUnix"`
	SysID       string `json:"sysId,omitempty"`
}

type pendingCleanupAction struct {
	ID         string             `json:"id"`
	DownloadID string             `json:"downloadId,omitempty"`
	EpisodeIDs []int64            `json:"episodeIds,omitempty"`
	Kind       pendingCleanupKind `json:"kind"`
	Path       string             `json:"path"`
	KeepPath   string             `json:"keepPath,omitempty"`
	Identity   fileIdentity       `json:"identity"`
}

func moviePendingCleanupKey(movieID int64) string {
	return fmt.Sprintf("importer:pending_cleanup:movie:%d", movieID)
}

func seriesPendingCleanupKey(seriesID int64) string {
	return fmt.Sprintf("importer:pending_cleanup:series:%d", seriesID)
}

func statSysID(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}

func captureFileIdentity(path string) (fileIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileIdentity{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fileIdentity{}, fmt.Errorf("path %q is not a regular file (mode %s)", path, info.Mode())
	}
	return fileIdentity{
		Size:        info.Size(),
		ModTimeUnix: info.ModTime().UTC().UnixNano(),
		SysID:       statSysID(info),
	}, nil
}

func (id fileIdentity) matchesFileInfo(info os.FileInfo) bool {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false
	}
	if info.Size() != id.Size || info.ModTime().UTC().UnixNano() != id.ModTimeUnix {
		return false
	}
	if id.SysID != "" && statSysID(info) != id.SysID {
		return false
	}
	return true
}

func newPendingCleanupAction(
	kind pendingCleanupKind,
	downloadID string,
	episodeIDs []int64,
	path string,
	keepPath string,
	identity fileIdentity,
) pendingCleanupAction {
	cleaned := filepath.Clean(path)
	sum := sha256.Sum256([]byte(strings.Join([]string{
		string(kind),
		downloadID,
		cleaned,
		identity.SysID,
		strconv.FormatInt(identity.Size, 10),
		strconv.FormatInt(identity.ModTimeUnix, 10),
	}, "\x00")))

	var epCopy []int64
	if len(episodeIDs) > 0 {
		epCopy = append([]int64(nil), episodeIDs...)
	}

	return pendingCleanupAction{
		ID:         hex.EncodeToString(sum[:8]),
		DownloadID: downloadID,
		EpisodeIDs: epCopy,
		Kind:       kind,
		Path:       cleaned,
		KeepPath:   keepPath,
		Identity:   identity,
	}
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

func savePendingCleanupTx(ctx context.Context, q *sqlc.Queries, key string, actions []pendingCleanupAction, now time.Time) error {
	if len(actions) == 0 {
		if err := q.DeleteSetting(ctx, key); err != nil {
			return fmt.Errorf("delete pending cleanup %q: %w", key, err)
		}
		return nil
	}
	raw, err := json.Marshal(actions)
	if err != nil {
		return fmt.Errorf("marshal pending cleanup %q: %w", key, err)
	}
	if _, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       key,
		ValueJson: string(raw),
		UpdatedAt: now.UTC().Format(time.RFC3339Nano),
	}); err != nil {
		return fmt.Errorf("save pending cleanup %q: %w", key, err)
	}
	return nil
}

func appendPendingCleanupTx(ctx context.Context, q *sqlc.Queries, key string, additions []pendingCleanupAction, now time.Time) error {
	if len(additions) == 0 {
		return nil
	}
	existing, err := loadPendingCleanupTx(ctx, q, key)
	if err != nil {
		return err
	}
	merged := mergePendingCleanupActions(existing, nil, additions)
	return savePendingCleanupTx(ctx, q, key, merged, now)
}

func mergePendingCleanupActions(existing []pendingCleanupAction, retireIDs map[string]struct{}, additions []pendingCleanupAction) []pendingCleanupAction {
	out := make([]pendingCleanupAction, 0, len(existing)+len(additions))
	indexByID := make(map[string]int, len(existing)+len(additions))
	for _, act := range existing {
		if _, retired := retireIDs[act.ID]; retired {
			continue
		}
		if prevIdx, dup := indexByID[act.ID]; dup {
			out[prevIdx] = act
			continue
		}
		indexByID[act.ID] = len(out)
		out = append(out, act)
	}
	for _, act := range additions {
		if _, retired := retireIDs[act.ID]; retired {
			continue
		}
		if prevIdx, dup := indexByID[act.ID]; dup {
			out[prevIdx] = act
			continue
		}
		indexByID[act.ID] = len(out)
		out = append(out, act)
	}
	return out
}

func (imp *Importer) loadPendingCleanup(ctx context.Context, key string) ([]pendingCleanupAction, error) {
	return loadPendingCleanupTx(ctx, imp.store.ReadQueries(), key)
}

func (imp *Importer) updatePendingCleanup(
	ctx context.Context,
	key string,
	retireIDs map[string]struct{},
	additions []pendingCleanupAction,
	now time.Time,
) error {
	if len(retireIDs) == 0 && len(additions) == 0 {
		return nil
	}
	return imp.store.WithTx(ctx, func(q *sqlc.Queries) error {
		existing, err := loadPendingCleanupTx(ctx, q, key)
		if err != nil {
			return err
		}
		merged := mergePendingCleanupActions(existing, retireIDs, additions)
		return savePendingCleanupTx(ctx, q, key, merged, now)
	})
}

func isPendingDisposalForPath(actions []pendingCleanupAction, diskPath string) bool {
	if len(actions) == 0 {
		return false
	}
	cleanedDisk := filepath.Clean(diskPath)
	linfo, lerr := os.Lstat(cleanedDisk)
	if lerr != nil {
		return false
	}
	for _, act := range actions {
		if act.Kind != pendingCleanupKindReplaced {
			continue
		}
		pathMatches := filepath.Clean(act.Path) == cleanedDisk
		if !pathMatches {
			if resolved, err := resolvePathParentKeepingLeaf(act.Path); err == nil && filepath.Clean(resolved) == cleanedDisk {
				pathMatches = true
			}
		}
		if pathMatches && act.Identity.matchesFileInfo(linfo) {
			return true
		}
	}
	return false
}

func actionMatchesEpisodes(act pendingCleanupAction, episodeIDSet map[int64]struct{}, candidatePath string) bool {
	if candidatePath != "" && filepath.Clean(act.Path) == filepath.Clean(candidatePath) {
		return true
	}
	if len(act.EpisodeIDs) == 0 || len(episodeIDSet) == 0 {
		return len(act.EpisodeIDs) == 0
	}
	for _, id := range act.EpisodeIDs {
		if _, ok := episodeIDSet[id]; ok {
			return true
		}
	}
	return false
}

func (imp *Importer) executePendingCleanupAction(
	ctx context.Context,
	action pendingCleanupAction,
	mediaDir string,
	matchedRoot string,
	allowedDownloadDirs []string,
	committedCleanPaths map[string]struct{},
) (retire bool, replacedPath string, recycledPath string, err error) {
	switch action.Kind {
	case pendingCleanupKindSource:
		leafPath, _, cerr := resolveContainedLeafInAny(allowedDownloadDirs, action.Path)
		if cerr != nil {
			return false, "", "", fmt.Errorf("validate moved source file %q: %w", action.Path, cerr)
		}
		linfo, lerr := os.Lstat(leafPath)
		if errors.Is(lerr, os.ErrNotExist) {
			return true, "", "", nil
		}
		if lerr != nil {
			return false, "", "", fmt.Errorf("lstat moved source file %q: %w", leafPath, lerr)
		}
		if !action.Identity.matchesFileInfo(linfo) {
			// A different file now occupies the reused path; retire the obsolete action without deleting it.
			return true, "", "", nil
		}
		for committedPath := range committedCleanPaths {
			if filepath.Clean(leafPath) == committedPath {
				return true, "", "", nil
			}
			if same, serr := SameFile(leafPath, committedPath); serr == nil && same {
				return true, "", "", nil
			}
		}
		if rmErr := os.Remove(leafPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return false, "", "", fmt.Errorf("remove moved source file %q: %w", leafPath, rmErr)
		}
		return true, "", "", nil

	case pendingCleanupKindReplaced:
		leafPath, cerr := resolveContainedLeaf(mediaDir, action.Path)
		if cerr != nil {
			return false, "", "", fmt.Errorf("refusing to dispose replaced file %q outside library folder: %w", action.Path, cerr)
		}
		if _, cerr := resolveContainedLeaf(matchedRoot, leafPath); cerr != nil {
			return false, "", "", fmt.Errorf("refusing to dispose replaced file %q outside root folder: %w", action.Path, cerr)
		}
		linfo, lerr := os.Lstat(leafPath)
		if errors.Is(lerr, os.ErrNotExist) {
			return true, "", "", nil
		}
		if lerr != nil {
			return false, "", "", fmt.Errorf("lstat replaced file %q: %w", leafPath, lerr)
		}
		if !action.Identity.matchesFileInfo(linfo) {
			// A different file now occupies the previously replaced path; retire without touching it.
			return true, "", "", nil
		}
		if _, isCommitted := committedCleanPaths[filepath.Clean(leafPath)]; isCommitted {
			return true, "", "", nil
		}
		for committedPath := range committedCleanPaths {
			if same, serr := SameFile(leafPath, committedPath); serr == nil && same {
				return true, "", "", nil
			}
		}
		if strings.TrimSpace(imp.cfg.RecycleBinPath) != "" {
			recycled, rerr := moveToRecycleBin(ctx, leafPath, matchedRoot, imp.cfg.RecycleBinPath, imp.cfg.TransferHooks)
			if rerr != nil {
				return false, "", "", rerr
			}
			return true, leafPath, recycled, nil
		}
		if rerr := os.Remove(leafPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return false, "", "", fmt.Errorf("remove replaced file %q: %w", leafPath, rerr)
		}
		oldStem := strings.TrimSuffix(filepath.Base(leafPath), filepath.Ext(leafPath))
		keepStem := strings.TrimSuffix(filepath.Base(action.KeepPath), filepath.Ext(action.KeepPath))
		if action.KeepPath == "" || !strings.EqualFold(oldStem, keepStem) {
			subtitle.CleanupOrphanSidecars(leafPath)
		}
		return true, leafPath, "", nil

	default:
		return true, "", "", nil
	}
}
