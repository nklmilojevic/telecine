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

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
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

// EpisodeFileBoundToKeptCleanup reports whether the series' kept legacy
// cleanup records a subtitle replacement for fileID, or for a video it does
// not name. Startup proves such a replacement against that video, so the
// file stays until the replacement is resolved.
func EpisodeFileBoundToKeptCleanup(ctx context.Context, st *store.Store, seriesID, fileID int64) (bool, error) {
	actions, err := loadPendingCleanupTx(ctx, st.ReadQueries(), seriesPendingCleanupKey(seriesID))
	if err != nil {
		return false, err
	}
	for _, a := range actions {
		if a.SidecarStagePath != "" && (a.BoundVideo == nil || a.BoundVideo.FileID == fileID) {
			return true, nil
		}
	}
	return false, nil
}
