package importer

import (
	"context"
	"errors"
	"fmt"
	"os"
)

func sidecarStagePath(dest string) string {
	return suffixedPathForDest(dest, ".telecine.sidecar-stage")
}

func (imp *Importer) reconcileSidecarPromotions(ctx context.Context, seriesID int64, seriesDir, matchedRoot string) error {
	key := seriesPendingCleanupKey(seriesID)
	actions, err := imp.loadPendingCleanup(ctx, key)
	if err != nil {
		return err
	}
	for _, act := range actions {
		if act.Kind == pendingCleanupKindReplaced && act.IsSidecar && act.SidecarStagePath != "" {
			if _, err := imp.reconcileSidecarPromotion(ctx, key, seriesDir, matchedRoot, act, actions, true); err != nil {
				return fmt.Errorf("reconcile subtitle replacement for %q: %w", act.KeepPath, err)
			}
		}
	}
	return nil
}

// A recorded stage path means the promotion is unresolved. The verified destination
// distinguishes a completed promotion from a rollback if either journal update was interrupted.
func (imp *Importer) reconcileSidecarPromotion(ctx context.Context, key, seriesDir, root string, act pendingCleanupAction, actions []pendingCleanupAction, promote bool) (bool, error) {
	dest, stage, backup := act.KeepPath, act.SidecarStagePath, act.Path
	if act.KeepIdentity == nil || act.DownloadClientID == nil || stage != sidecarStagePath(dest) || backup != sidecarBackupPath(dest) {
		return false, fmt.Errorf("invalid subtitle promotion for %q", dest)
	}
	for _, path := range []string{dest, stage, backup} {
		for _, base := range []string{seriesDir, root} {
			if resolved, err := resolveContainedLeaf(base, path); err != nil || resolved != path {
				return false, fmt.Errorf("invalid subtitle promotion path %q under %q: %w", path, base, errors.Join(ErrPathTraversal, err))
			}
		}
	}
	stageInfo, err := verifiedSidecarPromotionFile(stage, *act.KeepIdentity)
	if err != nil {
		return false, err
	}
	destInfo, err := os.Lstat(dest)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	promoted := false
	if destInfo != nil {
		promoted, err = act.KeepIdentity.matchesFile(dest, destInfo)
		if err != nil {
			return false, err
		}
		if !promoted {
			old, err := act.Identity.matchesFile(dest, destInfo)
			if err != nil {
				return false, err
			}
			if !old {
				return false, fmt.Errorf("unrecognized subtitle destination %q", dest)
			}
		}
	}
	if !promoted {
		backupInfo, err := verifiedSidecarPromotionFile(backup, act.Identity)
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
			// Link does not overwrite a subtitle that appeared after the destination check.
			if err := imp.cfg.TransferHooks.linkFn()(from, dest); err != nil {
				return false, fmt.Errorf("recover subtitle %q from %q: %w", dest, from, err)
			}
			if err := verifyFileSnapshot(dest, fromInfo); err != nil {
				return false, err
			}
			destInfo, promoted = fromInfo, from == stage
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

func verifiedSidecarPromotionFile(path string, identity fileIdentity) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	matches, err := identity.matchesFile(path, info)
	if err != nil {
		return nil, err
	}
	if !matches {
		return nil, fmt.Errorf("unrecognized subtitle promotion file %q", path)
	}
	return info, nil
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
