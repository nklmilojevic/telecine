package importer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/nklmilojevic/telecine/internal/store"
)

func (act pendingCleanupAction) isSidecarPromotion() bool {
	return act.Kind == pendingCleanupKindReplaced && act.IsSidecar && act.SidecarStagePath != ""
}

func sidecarStagePath(dest string) string {
	return suffixedPathForDest(dest, ".telecine.sidecar-stage")
}

// reconcileSidecarPromotions resolves interrupted subtitle promotions that can
// be proven against their installed video. An unresolved promotion only blocks
// its own subtitle paths and its owning download; other imports may continue.
func (imp *Importer) reconcileSidecarPromotions(
	ctx context.Context,
	seriesID int64,
	seriesDir, matchedRoot string,
	downloadID string,
	downloadClientID int64,
	proofs videoProofs,
) (map[string]error, error) {
	key := seriesPendingCleanupKey(seriesID)
	actions, err := imp.loadPendingCleanup(ctx, key)
	if err != nil {
		return nil, err
	}
	blocked := make(map[string]error)
	var owned []error
	for _, act := range actions {
		if !act.isSidecarPromotion() {
			continue
		}
		if _, err := imp.reconcileSidecarPromotion(ctx, proofs, key, seriesDir, matchedRoot, act, actions, true); err != nil {
			err = fmt.Errorf("reconcile subtitle replacement for %q: %w", act.KeepPath, err)
			for _, path := range []string{act.KeepPath, act.SidecarStagePath, act.Path} {
				blocked[filepath.Clean(path)] = err
			}
			if act.matchesDownload(downloadID, downloadClientID) {
				owned = append(owned, err)
			}
		}
	}
	return blocked, errors.Join(owned...)
}

// A recorded stage path means the promotion is unresolved. The verified destination
// distinguishes a completed promotion from a rollback if either journal update was interrupted.
func (imp *Importer) reconcileSidecarPromotion(ctx context.Context, proofs videoProofs, key, seriesDir, root string, act pendingCleanupAction, actions []pendingCleanupAction, promote bool) (bool, error) {
	dest, stage, backup := act.KeepPath, act.SidecarStagePath, act.Path
	if act.KeepIdentity == nil || act.DownloadClientID == nil || stage != sidecarStagePath(dest) || backup != sidecarBackupPath(dest) {
		return false, fmt.Errorf("invalid subtitle promotion for %q", dest)
	}
	if err := proofs.verify(ctx, imp.store, seriesDir, act.BoundVideo); err != nil {
		return false, err
	}
	for _, path := range []string{dest, stage, backup} {
		for _, base := range []string{seriesDir, root} {
			if resolved, err := resolveContainedLeaf(base, path); err != nil || resolved != path {
				return false, fmt.Errorf("invalid subtitle promotion path %q under %q: %w", path, base, errors.Join(ErrPathTraversal, err))
			}
		}
	}
	stageInfo, err := verifiedSidecarPromotionFile(ctx, stage, *act.KeepIdentity)
	if err != nil {
		return false, err
	}
	destInfo, err := os.Lstat(dest)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	promoted := false
	if destInfo != nil {
		promoted, err = act.KeepIdentity.matchesFile(ctx, dest, destInfo)
		if err != nil {
			return false, err
		}
		if !promoted {
			old, err := act.Identity.matchesFile(ctx, dest, destInfo)
			if err != nil {
				return false, err
			}
			if !old {
				return false, fmt.Errorf("unrecognized subtitle destination %q", dest)
			}
		}
	}
	if !promoted {
		backupInfo, err := verifiedSidecarPromotionFile(ctx, backup, act.Identity)
		if err != nil {
			return false, err
		}
		if destInfo == nil {
			if backupInfo == nil {
				return false, fmt.Errorf("cannot recover missing subtitle %q without its verified backup", dest)
			}
			from, fromInfo := backup, backupInfo
			if promote && stageInfo != nil {
				from, fromInfo = stage, stageInfo
			}
			if err := moveSidecarFileNoReplace(from, dest, fromInfo, imp.cfg.TransferHooks); err != nil {
				return false, fmt.Errorf("recover subtitle %q from %q: %w", dest, from, err)
			}
			destInfo, promoted = fromInfo, from == stage
			if promoted {
				stageInfo = nil
			} else {
				backupInfo = nil
			}
		}
		if !promoted && backupInfo != nil {
			if err := removeSidecarPromotionFile(backup, backupInfo, dest, destInfo); err != nil {
				return false, err
			}
		}
	}
	if stageInfo != nil {
		if err := removeSidecarPromotionFile(stage, stageInfo, dest, destInfo); err != nil {
			return false, err
		}
	}

	var completed []pendingCleanupAction
	retired := make(map[string]struct{})
	for _, candidate := range actions {
		pairedSource := candidate.Kind == pendingCleanupKindSource && candidate.IsSidecar &&
			candidate.SidecarStagePath == stage && candidate.KeepPath == dest && candidate.KeepIdentity != nil &&
			*candidate.KeepIdentity == *act.KeepIdentity && candidate.matchesDownload(act.DownloadID, *act.DownloadClientID)
		if candidate.ID != act.ID && !pairedSource {
			continue
		}
		if promoted {
			candidate.SidecarStagePath = ""
			completed = append(completed, candidate)
		} else {
			retired[candidate.ID] = struct{}{}
		}
	}
	return promoted, imp.updatePendingCleanup(ctx, key, retired, completed, imp.cfg.Clock().UTC())
}

func verifiedSidecarPromotionFile(ctx context.Context, path string, identity fileIdentity) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	matches, err := identity.matchesFile(ctx, path, info)
	if err != nil {
		return nil, err
	}
	if !matches {
		return nil, fmt.Errorf("unrecognized subtitle promotion file %q", path)
	}
	return info, nil
}

func moveVerifiedSidecarFileNoReplace(ctx context.Context, from, dest string, identity fileIdentity, hooks TransferHooks) error {
	info, err := verifiedSidecarPromotionFile(ctx, from, identity)
	if err != nil {
		return err
	}
	if info == nil {
		return &os.PathError{Op: "verify", Path: from, Err: os.ErrNotExist}
	}
	return moveSidecarFileNoReplace(from, dest, info, hooks)
}

func moveSidecarFileNoReplace(from, dest string, info os.FileInfo, hooks TransferHooks) error {
	if err := verifyFileSnapshot(from, info); err != nil {
		return err
	}
	rename := hooks.RenameNoReplace
	if rename == nil {
		rename = renameSidecarNoReplace
	}
	err := rename(from, dest)
	if !errors.Is(err, errors.ErrUnsupported) {
		if err != nil {
			return err
		}
		return verifyFileSnapshot(dest, info)
	}
	if err := hooks.linkFn()(from, dest); err != nil {
		return fmt.Errorf("exclusive rename unsupported; hard-link fallback: %w", err)
	}
	return removeSidecarPromotionFile(from, info, dest, info)
}

func removeSidecarPromotionFile(path string, info os.FileInfo, dest string, destInfo os.FileInfo) error {
	if err := verifyFileSnapshot(dest, destInfo); err != nil {
		return err
	}
	if err := verifyFileSnapshot(path, info); err != nil {
		return err
	}
	return os.Remove(path)
}

// EpisodeFileHasPendingPromotion reports whether an unfinished subtitle
// promotion is bound to fileID. Its recovery proves the binding against that
// video, so the file must not be deleted until the promotion resolves.
func EpisodeFileHasPendingPromotion(ctx context.Context, st *store.Store, seriesID, fileID int64) (bool, error) {
	actions, err := loadPendingCleanupTx(ctx, st.ReadQueries(), seriesPendingCleanupKey(seriesID))
	if err != nil {
		return false, err
	}
	for _, act := range actions {
		if act.isSidecarPromotion() && (act.BoundVideo == nil || act.BoundVideo.FileID == fileID) {
			return true, nil
		}
	}
	return false, nil
}

// RenameNoReplace is the platform exclusive rename TransferHooks.RenameNoReplace
// defaults to. It returns errors.ErrUnsupported where the file system has none.
func RenameNoReplace(oldpath, newpath string) error {
	return renameSidecarNoReplace(oldpath, newpath)
}
