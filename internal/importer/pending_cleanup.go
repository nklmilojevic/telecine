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
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

type pendingCleanupKind string

const (
	pendingCleanupKindSource   pendingCleanupKind = "source"
	pendingCleanupKindReplaced pendingCleanupKind = "replaced"

	fileIdentityFullHashPrefix = "full:"
	sourceHoldDirPrefix        = ".telecine-source-"
	sourceHoldDigestBytes      = 8
)

type fileIdentity struct {
	Size        int64  `json:"size"`
	ModTimeUnix int64  `json:"modTimeUnix"`
	SysID       string `json:"sysId,omitempty"`
	ContentHash string `json:"contentHash,omitempty"`
}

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

type cancellableHashReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancellableHashReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func computeFileContentHash(ctx context.Context, path string, linfo os.FileInfo) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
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

	if _, err := io.CopyN(h, cancellableHashReader{ctx: ctx, r: f}, size); err != nil {
		return "", err
	}
	var trailing [1]byte
	if n, rerr := f.Read(trailing[:]); n != 0 || (rerr != nil && !errors.Is(rerr, io.EOF)) {
		return "", fmt.Errorf("file %q changed while reading full identity", path)
	}

	afterInfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !afterInfo.Mode().IsRegular() || !os.SameFile(linfo, afterInfo) || afterInfo.Size() != size || !afterInfo.ModTime().Equal(linfo.ModTime()) {
		return "", fmt.Errorf("file %q changed while reading identity", path)
	}
	if err := verifyFileSnapshot(path, linfo); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return fileIdentityFullHashPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

func verifyFileSnapshot(path string, before os.FileInfo) error {
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return fmt.Errorf("file %q changed since verification", path)
	}
	return nil
}

func captureFileIdentity(ctx context.Context, path string) (fileIdentity, error) {
	return captureTransferIdentity(ctx, path, true)
}

func captureTransferIdentity(ctx context.Context, path string, neededForCleanup bool) (fileIdentity, error) {
	if err := ctx.Err(); err != nil {
		return fileIdentity{}, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fileIdentity{}, err
	}
	if !info.Mode().IsRegular() {
		return fileIdentity{}, fmt.Errorf("path %q is not a regular file (mode %s)", path, info.Mode())
	}
	if !neededForCleanup {
		return fileIdentity{}, nil
	}
	return captureFileIdentityFromSnapshot(ctx, path, info)
}

func captureFileIdentityFromSnapshot(ctx context.Context, path string, info os.FileInfo) (fileIdentity, error) {
	sysID := statSysID(info)
	contentHash, err := computeFileContentHash(ctx, path, info)
	if err != nil {
		return fileIdentity{}, fmt.Errorf("compute identity digest for %q: %w", path, err)
	}
	return fileIdentity{
		Size:        info.Size(),
		ModTimeUnix: info.ModTime().UTC().UnixNano(),
		SysID:       sysID,
		ContentHash: contentHash,
	}, nil
}

// matchesFile requires a full digest. An old journal with only a sampled digest
// cannot authorize cleanup of a file that still matches its recorded metadata.
func (id fileIdentity) matchesFile(ctx context.Context, path string, info os.FileInfo) (bool, error) {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, nil
	}
	if info.Size() != id.Size || info.ModTime().UTC().UnixNano() != id.ModTimeUnix {
		return false, nil
	}
	if id.SysID != "" {
		curSysID := statSysID(info)
		if curSysID == "" {
			return false, fmt.Errorf("unable to verify platform file identity for %q", path)
		}
		if curSysID != id.SysID {
			return false, nil
		}
	}
	digest, ok := strings.CutPrefix(id.ContentHash, fileIdentityFullHashPrefix)
	if !ok || len(digest) != hex.EncodedLen(sha256.Size) {
		return false, fmt.Errorf("missing full content digest for %q", path)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return false, fmt.Errorf("invalid content digest for %q: %w", path, err)
	}
	curHash, err := computeFileContentHash(ctx, path, info)
	if err != nil {
		return false, fmt.Errorf("verify content digest for %q: %w", path, err)
	}
	return curHash == id.ContentHash, nil
}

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

func (action pendingCleanupAction) matchesDownload(downloadID string, downloadClientID int64) bool {
	if strings.TrimSpace(downloadID) == "" {
		if strings.TrimSpace(action.DownloadID) != "" {
			return false
		}
		return (action.DownloadClientID == nil && downloadClientID == 0) ||
			(action.DownloadClientID != nil && *action.DownloadClientID == downloadClientID)
	}
	return action.DownloadID == downloadID && action.DownloadClientID != nil && *action.DownloadClientID == downloadClientID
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
		if act.rawUnknown != nil {
			out = append(out, act)
			continue
		}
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
	withTx := imp.store.WithTx
	for _, action := range additions {
		if action.BoundVideo != nil || action.SidecarStagePath != "" {
			withTx = imp.store.WithDurableTx
			break
		}
	}
	return withTx(ctx, func(q *sqlc.Queries) error {
		existing, err := loadPendingCleanupTx(ctx, q, key)
		if err != nil {
			return err
		}
		merged := mergePendingCleanupActions(existing, retireIDs, additions)
		return savePendingCleanupTx(ctx, q, key, merged, now)
	})
}

func isPendingDisposalForPath(ctx context.Context, actions []pendingCleanupAction, diskPath string) (bool, error) {
	cleanedDisk := filepath.Clean(diskPath)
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
		if !pathMatches {
			continue
		}
		linfo, err := os.Lstat(cleanedDisk)
		if err != nil {
			return false, err
		}
		matched, err := act.Identity.matchesFile(ctx, cleanedDisk, linfo)
		if err != nil || matched {
			return matched, err
		}
	}
	return false, nil
}

// hasPendingReplacedActionForPath reports whether targetPath is tracked by any persisted
// pendingCleanupKindReplaced action so recovery backup reconciliation defers disposal to
// executePendingCleanupAction (which verifies KeepIdentity via verifyRetainedCopy).
func hasPendingReplacedActionForPath(actions []pendingCleanupAction, targetPath string) bool {
	if len(actions) == 0 {
		return false
	}
	cleanedTarget := filepath.Clean(targetPath)
	resolvedTarget, rerr := resolvePathParentKeepingLeaf(cleanedTarget)
	for _, act := range actions {
		if act.Kind != pendingCleanupKindReplaced {
			continue
		}
		cleanedAct := filepath.Clean(act.Path)
		if cleanedAct == cleanedTarget {
			return true
		}
		if rerr == nil {
			if resolvedAct, aerr := resolvePathParentKeepingLeaf(cleanedAct); aerr == nil && filepath.Clean(resolvedAct) == filepath.Clean(resolvedTarget) {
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

func verifyMoveCopyContents(source, retained fileIdentity, destPath string) error {
	if source.ContentHash == "" || source.ContentHash != retained.ContentHash {
		return fmt.Errorf("retained copy %q differs from the move source", destPath)
	}
	return nil
}

func verifyRetainedCopy(
	ctx context.Context,
	action pendingCleanupAction,
	verb string,
	leafPath string,
	mediaDir string,
	matchedRoot string,
	committedCleanPaths map[string]struct{},
) (string, os.FileInfo, error) {
	if strings.TrimSpace(action.KeepPath) == "" {
		return "", nil, fmt.Errorf("refusing to %s %q: missing recorded destination path", verb, leafPath)
	}
	destLeaf, dcerr := resolveContainedLeaf(mediaDir, action.KeepPath)
	if dcerr != nil {
		return "", nil, fmt.Errorf("refusing to %s %q: validate destination %q: %w", verb, leafPath, action.KeepPath, dcerr)
	}
	if _, dcerr := resolveContainedLeaf(matchedRoot, destLeaf); dcerr != nil {
		return "", nil, fmt.Errorf("refusing to %s %q: validate destination %q in root: %w", verb, leafPath, action.KeepPath, dcerr)
	}
	destInfo, derr := os.Lstat(destLeaf)
	if derr != nil {
		return "", nil, fmt.Errorf("refusing to %s %q: destination %q unavailable: %w", verb, leafPath, destLeaf, derr)
	}
	if destInfo.Mode()&os.ModeSymlink != 0 || !destInfo.Mode().IsRegular() {
		return "", nil, fmt.Errorf("refusing to %s %q: destination %q is not a regular file (mode %s)", verb, leafPath, destLeaf, destInfo.Mode())
	}
	if action.KeepIdentity == nil {
		return "", nil, fmt.Errorf("refusing to %s %q: missing recorded destination identity for %q", verb, leafPath, destLeaf)
	}
	destMatched, dmerr := action.KeepIdentity.matchesFile(ctx, destLeaf, destInfo)
	if dmerr != nil {
		return "", nil, fmt.Errorf("refusing to %s %q: verify destination %q: %w", verb, leafPath, destLeaf, dmerr)
	}
	if !destMatched {
		return "", nil, fmt.Errorf("refusing to %s %q: destination %q no longer matches transferred file identity", verb, leafPath, destLeaf)
	}
	if !action.IsSidecar && !isCommittedLibraryPath(destLeaf, committedCleanPaths) {
		return "", nil, fmt.Errorf("refusing to %s %q: destination %q is no longer a committed library file", verb, leafPath, destLeaf)
	}
	if action.Kind == pendingCleanupKindSource {
		if err := verifyMoveCopyContents(action.Identity, *action.KeepIdentity, destLeaf); err != nil {
			return "", nil, fmt.Errorf("refusing to %s %q: %w", verb, leafPath, err)
		}
	}
	return destLeaf, destInfo, nil
}

func (action pendingCleanupAction) sourceHoldPath(leafPath string) string {
	sum := sha256.Sum256([]byte(action.ID))
	return filepath.Join(filepath.Dir(leafPath), sourceHoldDirPrefix+hex.EncodeToString(sum[:sourceHoldDigestBytes]), filepath.Base(leafPath))
}

func isSourceHoldDir(name string) bool {
	digest, ok := strings.CutPrefix(name, sourceHoldDirPrefix)
	if !ok || len(digest) != hex.EncodedLen(sourceHoldDigestBytes) || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// removeVerifiedSource moves the entry into a private directory before checking
// which file was moved. Never unlink the public download pathname directly.
func removeVerifiedSource(ctx context.Context, action pendingCleanupAction, leafPath string, verified os.FileInfo, held bool, destPath string, destInfo os.FileInfo, hooks TransferHooks) error {
	parent, err := os.OpenRoot(filepath.Dir(leafPath))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	leaf := filepath.Base(leafPath)
	holdPath := action.sourceHoldPath(leafPath)
	holdDir := filepath.Base(filepath.Dir(holdPath))
	holdLeaf := filepath.Join(holdDir, leaf)
	if !held {
		if err := parent.Mkdir(holdDir, 0o700); errors.Is(err, os.ErrExist) {
			info, err := parent.Lstat(holdDir)
			if err != nil {
				return err
			}
			if info.Mode().Type() != os.ModeDir || info.Mode().Perm() != 0o700 {
				return fmt.Errorf("unrecognized source cleanup hold %q", holdDir)
			}
			// Remove only an empty hold, then make a fresh private directory.
			if err := parent.Remove(holdDir); err != nil {
				return err
			}
			if err := parent.Mkdir(holdDir, 0o700); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	info, err := parent.Lstat(holdDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("source cleanup hold %q is not a directory", holdDir)
	}
	hold, err := parent.OpenRoot(holdDir)
	if err != nil {
		return err
	}
	defer func() { _ = hold.Close() }()
	opened, err := hold.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("source cleanup hold %q changed", holdDir)
	}
	defer func() {
		if current, err := parent.Lstat(holdDir); err == nil && os.SameFile(opened, current) {
			_ = parent.Remove(holdDir) // Nonempty holds must survive for recovery.
		}
	}()
	if !held {
		if err := parent.Rename(leaf, holdLeaf); err != nil {
			return err
		}
	}
	restore := func(cause error) error {
		if held {
			return cause
		}
		// Link does not overwrite a file that has since appeared at leaf.
		if err := parent.Link(holdLeaf, leaf); err != nil {
			return errors.Join(cause, fmt.Errorf("preserved source in %q: %w", holdPath, err))
		}
		saved, err := hold.Lstat(leaf)
		restored, linkErr := parent.Lstat(leaf)
		if err != nil || linkErr != nil || !os.SameFile(saved, restored) {
			return errors.Join(cause, fmt.Errorf("could not confirm restoration of source hold %q", holdPath), err, linkErr)
		}
		if err := hold.Remove(leaf); err != nil {
			return errors.Join(cause, fmt.Errorf("remove restored source hold %q: %w", holdPath, err))
		}
		return cause
	}
	staged, err := hold.Lstat(leaf)
	if err != nil {
		return fmt.Errorf("inspect source cleanup hold %q: %w", holdPath, err)
	}
	if !os.SameFile(verified, staged) {
		return restore(fmt.Errorf("file moved into source cleanup hold %q changed", holdPath))
	}
	matched, err := action.Identity.matchesFile(ctx, holdPath, staged)
	if err != nil || !matched {
		return restore(errors.Join(fmt.Errorf("cannot verify file in source cleanup hold %q", holdPath), err))
	}
	if err := verifyFileSnapshot(destPath, destInfo); err != nil {
		return restore(fmt.Errorf("recheck retained copy %q: %w", destPath, err))
	}
	// The retained copy's directory entry must survive a crash before the
	// source, the only other copy, is deleted.
	if err := syncDir(filepath.Dir(destPath)); err != nil {
		return restore(fmt.Errorf("flush retained copy %q: %w", destPath, err))
	}
	if hooks.Remove != nil {
		err = hooks.Remove(holdPath)
	} else {
		err = hold.Remove(leaf)
	}
	if err != nil {
		return restore(err)
	}
	return nil
}

// sameFileEntry distinguishes aliases of the same directory entry from
// separate hard links. Neither inode identity nor path spelling alone suffices.
func sameFileEntry(path string, info os.FileInfo, other string) (bool, error) {
	if filepath.Clean(path) == filepath.Clean(other) {
		return true, nil
	}
	otherInfo, err := os.Lstat(other)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if otherInfo.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(other)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		other = target
		otherInfo, err = os.Lstat(other)
		if err != nil {
			return false, err
		}
	}
	if !os.SameFile(info, otherInfo) {
		return false, nil
	}
	dir, otherDir := filepath.Dir(path), filepath.Dir(other)
	if dir != otherDir {
		a, err := os.Stat(dir)
		if err != nil {
			return false, err
		}
		b, err := os.Stat(otherDir)
		if err != nil || !os.SameFile(a, b) {
			return false, err
		}
	}
	name, otherName := filepath.Base(path), filepath.Base(other)
	if name == otherName {
		return true, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	var exact, exactOther bool
	for _, entry := range entries {
		exact = exact || entry.Name() == name
		exactOther = exactOther || entry.Name() == otherName
	}
	return !exact || !exactOther, nil
}

func cleanupPathIsRetained(path string, info os.FileInfo, keepPath string, committedCleanPaths map[string]struct{}) (bool, error) {
	if retained, err := sameFileEntry(path, info, keepPath); retained || err != nil {
		return retained, err
	}
	for committedPath := range committedCleanPaths {
		if retained, err := sameFileEntry(path, info, committedPath); retained || err != nil {
			return retained, err
		}
	}
	return false, nil
}

func (imp *Importer) executePendingCleanupAction(
	ctx context.Context,
	action pendingCleanupAction,
	mediaDir string,
	matchedRoot string,
	allowedDownloadDirs []string,
	committedCleanPaths map[string]struct{},
) (retire bool, replacedPath string, recycledPath string, err error) {
	return imp.executePendingCleanupActionWithProofs(ctx, nil, action, mediaDir, matchedRoot, allowedDownloadDirs, committedCleanPaths)
}

func (imp *Importer) executePendingCleanupActionWithProofs(
	ctx context.Context,
	proofs videoProofs,
	action pendingCleanupAction,
	mediaDir string,
	matchedRoot string,
	allowedDownloadDirs []string,
	committedCleanPaths map[string]struct{},
) (retire bool, replacedPath string, recycledPath string, err error) {
	if action.SidecarStagePath != "" {
		return false, "", "", fmt.Errorf("sidecar promotion for %q must be reconciled before cleanup", action.KeepPath)
	}
	if action.BoundVideo != nil {
		if err := proofs.verify(ctx, imp.store, mediaDir, action.BoundVideo); err != nil {
			return false, "", "", err
		}
	}
	removeFn := imp.cfg.TransferHooks.removeFn()
	switch action.Kind {
	case pendingCleanupKindSource:
		leafPath, _, cerr := resolveContainedLeafInAny(allowedDownloadDirs, action.Path)
		if cerr != nil {
			return false, "", "", fmt.Errorf("validate moved source file %q: %w", action.Path, cerr)
		}
		holdPath := action.sourceHoldPath(leafPath)
		holdDir := filepath.Dir(holdPath)
		dirInfo, lerr := os.Lstat(holdDir)
		var linfo os.FileInfo
		if lerr == nil {
			if !dirInfo.IsDir() {
				return false, "", "", fmt.Errorf("source cleanup hold %q is not a directory", holdDir)
			}
			linfo, lerr = os.Lstat(holdPath)
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return false, "", "", fmt.Errorf("inspect moved source file %q: lstat cleanup hold %q: %w", leafPath, holdDir, lerr)
		}
		held := lerr == nil
		verifiedPath := holdPath
		if errors.Is(lerr, os.ErrNotExist) {
			verifiedPath = leafPath
			linfo, lerr = os.Lstat(leafPath)
			if errors.Is(lerr, os.ErrNotExist) {
				return true, "", "", nil
			}
		}
		if lerr != nil {
			return false, "", "", fmt.Errorf("lstat moved source file %q: %w", verifiedPath, lerr)
		}
		matched, merr := action.Identity.matchesFile(ctx, verifiedPath, linfo)
		if merr != nil {
			return false, "", "", fmt.Errorf("verify moved source file %q: %w", verifiedPath, merr)
		}
		if !matched {
			if held {
				return false, "", "", fmt.Errorf("refusing to unlink an unrecognized file in source cleanup hold %q", verifiedPath)
			}
			if _, err := os.Lstat(holdPath); !errors.Is(err, os.ErrNotExist) {
				return false, "", "", fmt.Errorf("source pathname changed while cleanup hold %q is unresolved", holdPath)
			}
			return true, "", "", nil
		}

		// Require a verifiable transferred destination in the library before unlinking the move source.
		destLeaf, destInfo, verr := verifyRetainedCopy(ctx, action, "remove moved source", leafPath, mediaDir, matchedRoot, committedCleanPaths)
		if verr != nil {
			return false, "", "", verr
		}

		if retained, err := cleanupPathIsRetained(verifiedPath, linfo, destLeaf, committedCleanPaths); err != nil {
			return false, "", "", fmt.Errorf("check retained paths for moved source %q: %w", verifiedPath, err)
		} else if retained {
			return true, "", "", nil
		}
		// Restoration links the held entry back to the public name before removing
		// the hold. A retry may need to finish the interrupted move at both names.
		restored := false
		if held {
			public, err := os.Lstat(leafPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, "", "", fmt.Errorf("inspect restored move source %q: %w", leafPath, err)
			}
			restored = err == nil && os.SameFile(linfo, public)
		}
		if err := removeVerifiedSource(ctx, action, leafPath, linfo, held, destLeaf, destInfo, imp.cfg.TransferHooks); err != nil {
			return false, "", "", fmt.Errorf("remove moved source file %q: %w", leafPath, err)
		}
		if restored {
			return imp.executePendingCleanupActionWithProofs(ctx, proofs, action, mediaDir, matchedRoot, allowedDownloadDirs, committedCleanPaths)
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
		matched, merr := action.Identity.matchesFile(ctx, leafPath, linfo)
		if merr != nil {
			return false, "", "", fmt.Errorf("verify replaced file %q: %w", leafPath, merr)
		}
		if !matched {
			// A different file now occupies the previously replaced path; retire without touching it.
			return true, "", "", nil
		}

		// Require a verifiable retained replacement in the library before disposing of the old version.
		destLeaf, destInfo, verr := verifyRetainedCopy(ctx, action, "dispose replaced file", leafPath, mediaDir, matchedRoot, committedCleanPaths)
		if verr != nil {
			return false, "", "", verr
		}
		if retained, err := cleanupPathIsRetained(leafPath, linfo, destLeaf, committedCleanPaths); err != nil {
			return false, "", "", fmt.Errorf("check retained paths for replaced file %q: %w", leafPath, err)
		} else if retained {
			return true, "", "", nil
		}
		if err := verifyFileSnapshot(leafPath, linfo); err != nil {
			return false, "", "", fmt.Errorf("recheck replaced file %q: %w", leafPath, err)
		}
		if err := verifyFileSnapshot(destLeaf, destInfo); err != nil {
			return false, "", "", fmt.Errorf("recheck retained copy %q: %w", destLeaf, err)
		}
		isBackup := strings.HasSuffix(leafPath, BackupFileSuffix) ||
			(action.IsSidecar && filepath.Base(filepath.Dir(leafPath)) == longSidecarBackupDir)
		if strings.TrimSpace(imp.cfg.RecycleBinPath) != "" {
			logicalOrig := leafPath
			if isBackup {
				logicalOrig = destLeaf
			}
			recycled, rerr := moveFileToRecycleBin(ctx, leafPath, logicalOrig, matchedRoot, imp.cfg.RecycleBinPath, imp.cfg.TransferHooks)
			if rerr != nil {
				return false, "", "", rerr
			}
			return true, leafPath, recycled, nil
		}
		if rerr := removeFn(leafPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return false, "", "", fmt.Errorf("remove replaced file %q: %w", leafPath, rerr)
		}
		if !action.IsSidecar && !isBackup && !hasCommittedSameDirStem(leafPath, committedCleanPaths, action.KeepPath) {
			subtitle.CleanupOrphanSidecars(leafPath)
		}
		return true, leafPath, "", nil

	default:
		return false, "", "", fmt.Errorf("unrecognized pending cleanup kind %q for %q", action.Kind, action.Path)
	}
}

// SourceHoldPath returns where the cleanup action with this id parks path
// before unlinking it, so a reader can tell a held source from a deleted one.
func SourceHoldPath(actionID, path string) string {
	return pendingCleanupAction{ID: actionID}.sourceHoldPath(path)
}

// MatchesRecordedIdentity reports whether path is a regular, non-symlink file
// with the identity a cleanup journal recorded as raw JSON. It only reads.
func MatchesRecordedIdentity(ctx context.Context, path string, recorded json.RawMessage) (bool, error) {
	var id fileIdentity
	if err := json.Unmarshal(recorded, &id); err != nil {
		return false, fmt.Errorf("decode recorded identity: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	return id.matchesFile(ctx, path, info)
}

// RecordedIdentity captures path's identity in the form a cleanup journal
// records it.
func RecordedIdentity(ctx context.Context, path string) (json.RawMessage, error) {
	id, err := captureFileIdentity(ctx, path)
	if err != nil {
		return nil, err
	}
	return json.Marshal(id)
}
