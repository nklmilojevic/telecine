package importer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

type pendingCleanupKind string

const (
	pendingCleanupKindSource   pendingCleanupKind = "source"
	pendingCleanupKindReplaced pendingCleanupKind = "replaced"

	fileIdentityHashChunkSize int64 = 64 * 1024
)

type fileIdentity struct {
	Size        int64  `json:"size"`
	ModTimeUnix int64  `json:"modTimeUnix"`
	SysID       string `json:"sysId,omitempty"`
	ContentHash string `json:"contentHash,omitempty"`
}

type pendingCleanupAction struct {
	ID             string             `json:"id"`
	DownloadID     string             `json:"downloadId,omitempty"`
	EpisodeIDs     []int64            `json:"episodeIds,omitempty"`
	Kind           pendingCleanupKind `json:"kind"`
	Path           string             `json:"path"`
	KeepPath       string             `json:"keepPath,omitempty"`
	KeepIdentity   *fileIdentity      `json:"keepIdentity,omitempty"`
	SourcePath     string             `json:"sourcePath,omitempty"`
	SourceIdentity *fileIdentity      `json:"sourceIdentity,omitempty"`
	IsSidecar      bool               `json:"isSidecar,omitempty"`
	Identity       fileIdentity       `json:"identity"`
}

func moviePendingCleanupKey(movieID int64) string {
	return fmt.Sprintf("importer:pending_cleanup:movie:%d", movieID)
}

func seriesPendingCleanupKey(seriesID int64) string {
	return fmt.Sprintf("importer:pending_cleanup:series:%d", seriesID)
}

func computeFileContentHash(path string, linfo os.FileInfo) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close()
	}()

	finfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return "", fmt.Errorf("file %q changed while reading identity", path)
	}
	size := finfo.Size()
	if size != linfo.Size() {
		return "", fmt.Errorf("file %q size changed while reading identity", path)
	}

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "size:%d\x00", size)

	if size <= 2*fileIdentityHashChunkSize {
		if _, err := io.CopyN(h, f, size); err != nil {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}

	if _, err := io.CopyN(h, f, fileIdentityHashChunkSize); err != nil {
		return "", err
	}
	_, _ = h.Write([]byte("\x00tail\x00"))
	if _, err := f.Seek(size-fileIdentityHashChunkSize, io.SeekStart); err != nil {
		return "", err
	}
	if _, err := io.CopyN(h, f, fileIdentityHashChunkSize); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func captureFileIdentity(path string) (fileIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileIdentity{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fileIdentity{}, fmt.Errorf("path %q is not a regular file (mode %s)", path, info.Mode())
	}
	contentHash, err := computeFileContentHash(path, info)
	if err != nil {
		return fileIdentity{}, fmt.Errorf("compute identity digest for %q: %w", path, err)
	}
	return fileIdentity{
		Size:        info.Size(),
		ModTimeUnix: info.ModTime().UTC().UnixNano(),
		SysID:       statPathSysID(path, info),
		ContentHash: contentHash,
	}, nil
}

// matchesFile verifies whether path/info matches id. It never authorizes a match on
// size and mtime alone: when no platform SysID or content digest can be verified, it
// returns a non-nil error so destructive cleanup fails closed.
func (id fileIdentity) matchesFile(path string, info os.FileInfo) (bool, error) {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, nil
	}
	if id.SysID == "" && id.ContentHash == "" {
		return false, fmt.Errorf("missing verifiable file identity for %q", path)
	}
	if info.Size() != id.Size || info.ModTime().UTC().UnixNano() != id.ModTimeUnix {
		return false, nil
	}
	if id.SysID != "" {
		curSysID := statPathSysID(path, info)
		if curSysID == "" {
			return false, fmt.Errorf("unable to verify platform file identity for %q", path)
		}
		if curSysID != id.SysID {
			return false, nil
		}
	}
	if id.ContentHash != "" {
		curHash, err := computeFileContentHash(path, info)
		if err != nil {
			return false, fmt.Errorf("verify content digest for %q: %w", path, err)
		}
		if curHash != id.ContentHash {
			return false, nil
		}
	}
	return true, nil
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
	cleanedKeep := ""
	if strings.TrimSpace(keepPath) != "" {
		cleanedKeep = filepath.Clean(keepPath)
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		string(kind),
		downloadID,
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
		ID:         hex.EncodeToString(sum[:8]),
		DownloadID: downloadID,
		EpisodeIDs: epCopy,
		Kind:       kind,
		Path:       cleaned,
		KeepPath:   cleanedKeep,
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
		if pathMatches {
			if matched, merr := act.Identity.matchesFile(cleanedDisk, linfo); merr == nil && matched {
				return true
			}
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

func isCommittedLibraryPath(destLeaf string, committedCleanPaths map[string]struct{}) bool {
	if len(committedCleanPaths) == 0 {
		return false
	}
	cleanedDest := filepath.Clean(destLeaf)
	if _, ok := committedCleanPaths[cleanedDest]; ok {
		return true
	}
	if resolved, err := resolvePathParentKeepingLeaf(destLeaf); err == nil {
		if _, ok := committedCleanPaths[filepath.Clean(resolved)]; ok {
			return true
		}
	}
	return false
}

func hasCommittedSameDirStem(removedPath string, committedCleanPaths map[string]struct{}, keepPath string) bool {
	removedClean := filepath.Clean(removedPath)
	removedDir := filepath.Clean(filepath.Dir(removedClean))
	removedStem := strings.TrimSuffix(filepath.Base(removedClean), filepath.Ext(removedClean))

	checkCandidate := func(candidate string) bool {
		if strings.TrimSpace(candidate) == "" {
			return false
		}
		candClean := filepath.Clean(candidate)
		if candClean == removedClean {
			return false
		}
		if filepath.Clean(filepath.Dir(candClean)) != removedDir {
			return false
		}
		candStem := strings.TrimSuffix(filepath.Base(candClean), filepath.Ext(candClean))
		return strings.EqualFold(removedStem, candStem)
	}

	if checkCandidate(keepPath) {
		return true
	}
	for committedPath := range committedCleanPaths {
		if checkCandidate(committedPath) {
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
		matched, merr := action.Identity.matchesFile(leafPath, linfo)
		if merr != nil {
			return false, "", "", fmt.Errorf("verify moved source file %q: %w", leafPath, merr)
		}
		if !matched {
			// A different file now occupies the reused path; retire the obsolete action without deleting it.
			return true, "", "", nil
		}

		// Require a verifiable transferred destination in the library before unlinking the move source.
		if strings.TrimSpace(action.KeepPath) == "" {
			return false, "", "", fmt.Errorf("refusing to remove moved source %q: missing recorded destination path", leafPath)
		}
		destLeaf, dcerr := resolveContainedLeaf(mediaDir, action.KeepPath)
		if dcerr != nil {
			return false, "", "", fmt.Errorf("refusing to remove moved source %q: validate destination %q: %w", leafPath, action.KeepPath, dcerr)
		}
		if _, dcerr := resolveContainedLeaf(matchedRoot, destLeaf); dcerr != nil {
			return false, "", "", fmt.Errorf("refusing to remove moved source %q: validate destination %q in root: %w", leafPath, action.KeepPath, dcerr)
		}
		destInfo, derr := os.Lstat(destLeaf)
		if derr != nil {
			return false, "", "", fmt.Errorf("refusing to remove moved source %q: destination %q unavailable: %w", leafPath, destLeaf, derr)
		}
		if destInfo.Mode()&os.ModeSymlink != 0 || !destInfo.Mode().IsRegular() {
			return false, "", "", fmt.Errorf("refusing to remove moved source %q: destination %q is not a regular file (mode %s)", leafPath, destLeaf, destInfo.Mode())
		}
		if action.KeepIdentity != nil {
			destMatched, dmerr := action.KeepIdentity.matchesFile(destLeaf, destInfo)
			if dmerr != nil {
				return false, "", "", fmt.Errorf("refusing to remove moved source %q: verify destination %q: %w", leafPath, destLeaf, dmerr)
			}
			if !destMatched {
				return false, "", "", fmt.Errorf("refusing to remove moved source %q: destination %q no longer matches transferred file identity", leafPath, destLeaf)
			}
		}
		if !action.IsSidecar && !isCommittedLibraryPath(destLeaf, committedCleanPaths) {
			return false, "", "", fmt.Errorf("refusing to remove moved source %q: destination %q is no longer a committed library file", leafPath, destLeaf)
		}

		if filepath.Clean(leafPath) == filepath.Clean(destLeaf) || os.SameFile(linfo, destInfo) {
			return true, "", "", nil
		}
		for committedPath := range committedCleanPaths {
			if filepath.Clean(leafPath) == committedPath {
				return true, "", "", nil
			}
			same, serr := SameFile(leafPath, committedPath)
			if serr != nil && !errors.Is(serr, os.ErrNotExist) {
				return false, "", "", fmt.Errorf("compare moved source %q with committed file %q: %w", leafPath, committedPath, serr)
			}
			if same {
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
		matched, merr := action.Identity.matchesFile(leafPath, linfo)
		if merr != nil {
			return false, "", "", fmt.Errorf("verify replaced file %q: %w", leafPath, merr)
		}
		if !matched {
			// A different file now occupies the previously replaced path; retire without touching it.
			return true, "", "", nil
		}
		if _, isCommitted := committedCleanPaths[filepath.Clean(leafPath)]; isCommitted {
			return true, "", "", nil
		}
		for committedPath := range committedCleanPaths {
			same, serr := SameFile(leafPath, committedPath)
			if serr != nil && !errors.Is(serr, os.ErrNotExist) {
				return false, "", "", fmt.Errorf("compare replaced file %q with committed file %q: %w", leafPath, committedPath, serr)
			}
			if same {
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
		if !hasCommittedSameDirStem(leafPath, committedCleanPaths, action.KeepPath) {
			subtitle.CleanupOrphanSidecars(leafPath)
		}
		return true, leafPath, "", nil

	default:
		return true, "", "", nil
	}
}
