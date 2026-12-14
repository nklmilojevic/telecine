package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

var (
	// ErrEpisodeDownloadUnproven means no import record proves the whole
	// download imported. Such downloads are never removed automatically.
	ErrEpisodeDownloadUnproven = errors.New("no import record proves the whole download imported")
	// ErrEpisodeVideoChanged means an imported video no longer matches its receipt.
	ErrEpisodeVideoChanged = errors.New("imported video no longer matches its import record")

	errVideoUnbound = errors.New("import record does not name an installed video")
)

// EpisodeDownloadKey identifies one client generation of a TV download.
type EpisodeDownloadKey struct {
	ClientID    int64
	DownloadID  string
	Generation  time.Time // Zero when the client gave no stable generation.
	SeriesID    int64
	ClientTitle string // The title the client currently reports.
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

// EpisodeDownloadCompleted reports whether this exact download was recorded
// complete. It is import evidence for display, not permission to remove data:
// removal must go through RemoveProvenEpisodeDownload.
func EpisodeDownloadCompleted(ctx context.Context, st *store.Store, key EpisodeDownloadKey) (bool, error) {
	attempt, plan, err := loadEpisodeImportAttempt(ctx, st.ReadQueries(), key)
	if errors.Is(err, ErrEpisodeDownloadUnproven) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return attempt.CompletedAt.Valid && plan.coversDownload(key), nil
}

// EpisodeDownloadImportStarted reports whether an import from this exact
// download began, recording its plan. Until the import is recorded complete,
// the download holds files a retry needs.
func EpisodeDownloadImportStarted(ctx context.Context, st *store.Store, key EpisodeDownloadKey) (bool, error) {
	_, _, err := loadEpisodeImportAttempt(ctx, st.ReadQueries(), key)
	if errors.Is(err, ErrEpisodeDownloadUnproven) {
		return false, nil
	}
	return err == nil, err
}

// EpisodeDownloadImportAttempted reports whether an import of the client's
// download was planned in generation, or in any generation when generation
// is zero: its files may be all that is left of what that import read.
func EpisodeDownloadImportAttempted(ctx context.Context, st *store.Store, clientID int64, downloadID string, generation time.Time) (bool, error) {
	downloadID = strings.ToUpper(strings.TrimSpace(downloadID))
	if generation.IsZero() {
		return st.ReadQueries().HasEpisodeImportAttemptForDownloadID(ctx, sqlc.HasEpisodeImportAttemptForDownloadIDParams{
			ClientID: clientID, DownloadID: downloadID,
		})
	}
	return st.ReadQueries().HasEpisodeImportAttemptForGeneration(ctx, sqlc.HasEpisodeImportAttemptForGenerationParams{
		ClientID: clientID, DownloadID: downloadID, Generation: generation.UTC().Format(time.RFC3339Nano),
	})
}

// CompleteEpisodeDownload records completion once every episode the grab
// targeted has a commit receipt whose file and links still verify, and no
// cleanup for this download is pending.
func (imp *Importer) CompleteEpisodeDownload(ctx context.Context, key EpisodeDownloadKey, seriesDir string) error {
	if key.SeriesID <= 0 {
		// No series, so no import record can prove it.
		return ErrEpisodeDownloadUnproven
	}
	lock, err := fsjournal.LockMedia(ctx, imp.store, fsjournal.Series(key.SeriesID))
	if err != nil {
		return err
	}
	defer lock.Unlock()

	attempt, plan, err := loadEpisodeImportAttempt(ctx, imp.store.ReadQueries(), key)
	if err != nil {
		return err
	}
	if err := imp.proveEpisodeImport(ctx, attempt, plan, key, seriesDir); err != nil {
		return err
	}
	if attempt.CompletedAt.Valid {
		return nil
	}
	return imp.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		return q.CompleteEpisodeImportAttempt(ctx, sqlc.CompleteEpisodeImportAttemptParams{
			CompletedAt: sql.NullString{String: imp.cfg.Clock().UTC().Format(time.RFC3339Nano), Valid: true},
			ID:          attempt.ID,
		})
	})
}

// RemoveProvenEpisodeDownload is the only way TV client data is deleted. Under
// the series lock it re-proves the completed record (installed videos, links,
// no pending cleanup), checks that the client still reports the imported
// folder and that every video left there is one the import recorded, and only
// then calls remove. The lock is held through remove, so library writers that
// take it cannot invalidate the proof before the client deletes the data.
func (imp *Importer) RemoveProvenEpisodeDownload(ctx context.Context, key EpisodeDownloadKey, seriesDir, source string, remove func(context.Context) error) error {
	if key.SeriesID <= 0 {
		// No series, so no import record can prove it.
		return ErrEpisodeDownloadUnproven
	}
	lock, err := fsjournal.LockMedia(ctx, imp.store, fsjournal.Series(key.SeriesID))
	if err != nil {
		return err
	}
	defer lock.Unlock()

	attempt, plan, err := loadEpisodeImportAttempt(ctx, imp.store.ReadQueries(), key)
	if err != nil {
		return err
	}
	if !attempt.CompletedAt.Valid {
		return ErrEpisodeDownloadUnproven
	}
	if err := imp.proveEpisodeImport(ctx, attempt, plan, key, seriesDir); err != nil {
		return err
	}
	if filepath.Clean(source) != plan.SourceRoot {
		return fmt.Errorf("%w: the client now reports %q, not the imported %q", ErrEpisodeDownloadUnproven, source, plan.SourceRoot)
	}
	current, err := sourceVideoInventory(plan.SourceRoot)
	if err != nil {
		return err
	}
	for path, info := range current {
		// Recorded videos may be gone after a move; any other video, or
		// different bytes at a recorded path, is not what the import saw.
		recorded, ok := plan.Inventory[path]
		if !ok {
			return fmt.Errorf("%w: %q was added after the import", ErrEpisodeDownloadUnproven, path)
		}
		same, err := recorded.matchesFile(ctx, path, info)
		if err != nil {
			return fmt.Errorf("verify download video %q: %w", path, err)
		}
		if !same {
			return fmt.Errorf("%w: %q changed after the import", ErrEpisodeDownloadUnproven, path)
		}
	}
	return remove(ctx)
}

func loadEpisodeImportAttempt(ctx context.Context, q *sqlc.Queries, key EpisodeDownloadKey) (sqlc.EpisodeImportAttempt, episodeImportPlan, error) {
	params, ok := key.attemptParams()
	if !ok {
		return sqlc.EpisodeImportAttempt{}, episodeImportPlan{}, ErrEpisodeDownloadUnproven
	}
	attempt, err := q.GetEpisodeImportAttempt(ctx, params)
	if errors.Is(err, sql.ErrNoRows) {
		return attempt, episodeImportPlan{}, ErrEpisodeDownloadUnproven
	}
	if err != nil {
		return attempt, episodeImportPlan{}, fmt.Errorf("read episode import attempt %q: %w", params.DownloadID, err)
	}
	var plan episodeImportPlan
	if err := json.Unmarshal([]byte(attempt.PlanJson), &plan); err != nil {
		return attempt, plan, fmt.Errorf("decode episode import plan %d: %w", attempt.ID, err)
	}
	return attempt, plan, nil
}

// coversDownload reports whether the plan was frozen from the grab for the
// title the client still reports, with a recorded source inventory.
func (plan episodeImportPlan) coversDownload(key EpisodeDownloadKey) bool {
	return plan.Targets.provesWholeDownload() && len(plan.EpisodeIDs) > 0 && len(plan.Inventory) > 0 &&
		plan.ClientTitle != "" && plan.ClientTitle == strings.TrimSpace(key.ClientTitle)
}

func (imp *Importer) proveEpisodeImport(ctx context.Context, attempt sqlc.EpisodeImportAttempt, plan episodeImportPlan, key EpisodeDownloadKey, seriesDir string) error {
	if !plan.coversDownload(key) {
		return ErrEpisodeDownloadUnproven
	}
	q := imp.store.ReadQueries()
	receipts, err := q.ListEpisodeImportCommits(ctx, attempt.ID)
	if err != nil {
		return fmt.Errorf("list episode import receipts for attempt %d: %w", attempt.ID, err)
	}
	proofs := make(videoProofs)
	var installed []string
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
			if errors.Is(err, errVideoUnbound) {
				return fmt.Errorf("%w: %q imported from %q: %s", ErrEpisodeVideoChanged, video.Destination, receipt.SourcePath,
					strings.TrimPrefix(err.Error(), errVideoUnbound.Error()+": "))
			}
			return fmt.Errorf("verify video imported from %q: %w", receipt.SourcePath, err)
		}
		installed = append(installed, video.Destination)
		for _, id := range video.EpisodeIDs {
			imported[id] = struct{}{}
		}
	}
	for _, id := range plan.EpisodeIDs {
		if _, ok := imported[id]; !ok {
			// Earlier generations or legacy imports may hold the file, but
			// they are not this attempt's proof.
			return fmt.Errorf("%w: grabbed episode %d has no import receipt", ErrEpisodeDownloadUnproven, id)
		}
	}
	if open, err := fsjournal.HasOpenOps(ctx, q, fsjournal.Series(key.SeriesID)); err != nil {
		return fmt.Errorf("check unfinished file operations: %w", err)
	} else if open {
		return errors.New("file operations of this series are unfinished")
	}
	if err := keptInDownload(ctx, q, key.SeriesID, plan.SourceRoot, installed); err != nil {
		return err
	}
	for _, path := range plan.Unplaced {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%q matched an episode but could not be installed beside it; move it out of the download to release the download", path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if pending, err := LegacySubtitleTransfersPending(ctx, imp.store, key.ClientID, key.DownloadID); err != nil {
		return err
	} else if pending {
		return errors.New("a subtitle transfer planned before the file journal is unresolved; see the startup report")
	}
	actions, err := loadPendingCleanupTx(ctx, q, seriesPendingCleanupKey(key.SeriesID))
	if err != nil {
		return err
	}
	for _, action := range actions {
		// Without a client ID an action may still belong to this download.
		sameClient := action.DownloadClientID == nil || *action.DownloadClientID == key.ClientID
		if sameClient && strings.EqualFold(strings.TrimSpace(action.DownloadID), strings.TrimSpace(key.DownloadID)) {
			return fmt.Errorf("cleanup for %q is still pending", action.Path)
		}
	}
	return nil
}

// keptInDownload fails while root still holds a file whose removal the
// journal refused for the series: the file there is not what the import
// placed, so deleting the download would lose it. A hold always counts. A
// file at a refused source no longer counts once it is proven to be what an
// import took: the source of a committed placement that still holds the
// placed content, or a hard link of an installed video the attempt's
// receipts verified. A group that rolled back refused nothing, and a later
// download may reuse the path; either way such a file is accounted for.
func keptInDownload(ctx context.Context, q *sqlc.Queries, seriesID int64, root string, installed []string) error {
	refused, err := fsjournal.RefusedSourceRemovals(ctx, q, fsjournal.Series(seriesID))
	if err != nil {
		return fmt.Errorf("list refused source removals: %w", err)
	}
	root = filepath.Clean(root)
	var placed []fsjournal.ImportedSource
	for _, r := range refused {
		for _, p := range []string{r.Src, r.Hold} {
			if p == "" || (p != root && !isWithinDir(root, p)) {
				continue
			}
			info, err := os.Lstat(p)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			if p == r.Src {
				if placed == nil {
					if placed, err = fsjournal.ImportedSources(ctx, q, fsjournal.Series(seriesID)); err != nil {
						return fmt.Errorf("list committed imports: %w", err)
					}
				}
				imported, err := takenByImport(ctx, p, info, placed, installed)
				if err != nil {
					return err
				}
				if imported {
					continue
				}
			}
			return fmt.Errorf("%q was kept in the download because it was not proven to be the imported file", p)
		}
	}
	return nil
}

// takenByImport reports whether the download file at path is proven to be
// what an import took.
func takenByImport(ctx context.Context, path string, info fs.FileInfo, placed []fsjournal.ImportedSource, installed []string) (bool, error) {
	for _, dest := range installed {
		if dinfo, err := os.Lstat(dest); err == nil && dinfo.Mode().IsRegular() && os.SameFile(info, dinfo) {
			return true, nil
		}
	}
	for _, p := range placed {
		if p.Src != path || !p.SrcID.Describes(info) {
			continue
		}
		if ok, err := stillPlacedContent(ctx, p, path, info); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// sourceVideoInventory lists every video file under root, which may itself be a file.
func sourceVideoInventory(root string) (map[string]os.FileInfo, error) {
	videos := make(map[string]os.FileInfo)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !IsVideoFile(path) {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		videos[filepath.Clean(path)] = info
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list videos in %q: %w", root, err)
	}
	return videos, nil
}

// recordSourceInventory identifies every video under root by content.
func recordSourceInventory(ctx context.Context, root string) (map[string]fileIdentity, error) {
	videos, err := sourceVideoInventory(root)
	if err != nil {
		return nil, err
	}
	inventory := make(map[string]fileIdentity, len(videos))
	for path, info := range videos {
		id, err := captureFileIdentityFromSnapshot(ctx, path, info)
		if err != nil {
			return nil, err
		}
		inventory[path] = id
	}
	return inventory, nil
}

// videoProofs remembers bindings verified during one series-locked operation,
// so a proof does not rehash the same video twice.
type videoProofs map[string]struct{}

func (p videoProofs) verify(ctx context.Context, st *store.Store, seriesDir string, v *episodeVideoBinding) error {
	if v == nil {
		return errVideoUnbound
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
		return errVideoUnbound
	}
	q := st.ReadQueries()
	file, err := q.GetEpisodeFile(ctx, v.FileID)
	if errors.Is(err, sql.ErrNoRows) {
		return errVideoUnbound
	}
	if err != nil {
		return err
	}
	path, err := storedRowPathChecked(file.Path, file.RelativePath, seriesDir)
	if err != nil {
		return err
	}
	if file.SeriesID != v.SeriesID || path != v.Destination {
		return errVideoUnbound
	}
	for _, episodeID := range v.EpisodeIDs {
		ep, err := q.GetEpisode(ctx, episodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return errVideoUnbound
		}
		if err != nil {
			return err
		}
		if ep.SeriesID != v.SeriesID || !ep.EpisodeFileID.Valid || ep.EpisodeFileID.Int64 != file.ID {
			return fmt.Errorf("%w: episode link changed for %d", errVideoUnbound, episodeID)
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
		return fmt.Errorf("%w: installed video %q changed", errVideoUnbound, path)
	}
	return nil
}
