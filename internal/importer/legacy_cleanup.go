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
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const legacyMovieCleanupPrefix = "importer:pending_cleanup:movie:"

// convertLegacyMovieCleanup turns each pending-cleanup list a movie import
// left before imports ran on the file journal into one committed journal
// group, deleting the list in the same transaction, so recovery finishes
// it. An entry the journal cannot prove safe becomes an aborted op and a
// problem; a list it cannot read is left in place and reported, which keeps
// the movie's download and folder from being touched.
func (imp *Importer) convertLegacyMovieCleanup(ctx context.Context, rootFolders []string, bin string) (fsjournal.Report, error) {
	var report fsjournal.Report
	rows, err := imp.store.ReadQueries().ListSettings(ctx)
	if err != nil {
		return report, fmt.Errorf("list settings: %w", err)
	}
	roots := append([]string(nil), rootFolders...)
	if bin != "" {
		roots = append(roots, bin)
	}
	j := fsjournal.New(imp.store, fsjournal.OS{}, fsjournal.WithRoots(roots...), fsjournal.WithClock(imp.cfg.Clock))
	for _, row := range rows {
		rest, ok := strings.CutPrefix(row.Key, legacyMovieCleanupPrefix)
		if !ok {
			continue
		}
		keep := func(reason string) {
			report.Problems = append(report.Problems, fsjournal.Problem{Path: row.Key, Reason: reason})
		}
		movieID, err := strconv.ParseInt(rest, 10, 64)
		if err != nil || movieID <= 0 {
			keep("pending cleanup for an unknown movie id")
			continue
		}
		var actions []pendingCleanupAction
		if err := json.Unmarshal([]byte(row.ValueJson), &actions); err != nil {
			keep(fmt.Sprintf("unreadable pending cleanup: %v", err))
			continue
		}
		if slices := unknownKinds(actions); slices != "" {
			keep("pending cleanup of unknown kind " + slices)
			continue
		}
		ops, opRoots := imp.legacyMovieOps(ctx, actions, rootFolders, bin)
		key := row.Key
		r, err := j.Adopt(ctx, fsjournal.Movie(movieID), opRoots, ops, func(q *sqlc.Queries) error {
			return q.DeleteSetting(ctx, key)
		})
		if err != nil {
			return report, fmt.Errorf("convert %s: %w", key, err)
		}
		report.Problems = append(report.Problems, r.Problems...)
	}
	return report, nil
}

func unknownKinds(actions []pendingCleanupAction) string {
	var kinds []string
	for _, a := range actions {
		if a.rawUnknown != nil {
			kinds = append(kinds, strconv.Quote(string(a.Kind)))
		}
	}
	return strings.Join(kinds, ", ")
}

// legacyMovieOps maps a movie's pending cleanup to journal removals. A moved
// source is parked where the old code parked it, so a file it already held
// is found; the directory holding it is recorded as its root, since the
// download directories of that time are not known at startup.
func (imp *Importer) legacyMovieOps(ctx context.Context, actions []pendingCleanupAction, rootFolders []string, bin string) ([]fsjournal.LegacyOp, []string) {
	var ops []fsjournal.LegacyOp
	var roots []string
	for _, a := range actions {
		op := fsjournal.LegacyOp{Src: filepath.Clean(a.Path), Dst: filepath.Clean(a.KeepPath), SrcID: fsjournal.Identity(a.Identity)}
		op.Kind = fsjournal.KindRetire
		if a.Kind == pendingCleanupKindSource {
			op.Kind = fsjournal.KindRemoveSource
		}
		if a.KeepIdentity != nil {
			op.DstID = fsjournal.Identity(*a.KeepIdentity)
		}
		refuse := func(reason string) {
			op.Refuse = reason
			ops = append(ops, op)
		}
		switch {
		case a.IsSidecar || a.SidecarStagePath != "" || a.BoundVideo != nil:
			refuse("a sidecar cleanup is not a movie cleanup")
			continue
		case strings.TrimSpace(a.KeepPath) == "" || a.KeepIdentity == nil || a.KeepIdentity.ContentHash == "":
			refuse(fmt.Sprintf("no recorded keeper for %q", a.Path))
			continue
		case rootOf(rootFolders, op.Dst) == "":
			refuse(fmt.Sprintf("keeper %q is outside the root folders", a.KeepPath))
			continue
		}
		switch a.Kind {
		case pendingCleanupKindSource:
			// Only a copy whose content was proven equal to the source may
			// stand in for it.
			if a.Identity.ContentHash == "" || a.Identity.ContentHash != a.KeepIdentity.ContentHash {
				refuse(fmt.Sprintf("moved source %q was not proven to match its copy %q", a.Path, a.KeepPath))
				continue
			}
			op.Hold = a.sourceHoldPath(op.Src)
			roots = append(roots, filepath.Dir(op.Src))
		case pendingCleanupKindReplaced:
			root := rootOf(rootFolders, op.Src)
			if root == "" {
				refuse(fmt.Sprintf("replaced file %q is outside the root folders", a.Path))
				continue
			}
			if bin != "" {
				logical := op.Src
				if strings.HasSuffix(op.Src, BackupFileSuffix) {
					logical = op.Dst
				}
				target, err := imp.legacyRecycleTarget(ctx, root, logical, bin, a.Identity)
				if err != nil {
					refuse(err.Error())
					continue
				}
				op.RecycleTo = target
			}
		}
		ops = append(ops, op)
	}
	return ops, roots
}

func rootOf(roots []string, path string) string {
	best := ""
	for _, r := range roots {
		r = filepath.Clean(r)
		if (path == r || isWithinDir(r, path)) && len(r) > len(best) {
			best = r
		}
	}
	return best
}

// legacyRecycleTarget mirrors logical below root inside bin. A bin entry
// holding the same content is what an interrupted cross-device recycle of
// the old code left, so it is reused; any other entry is kept and the
// target takes a timestamp, as the old code did.
func (imp *Importer) legacyRecycleTarget(ctx context.Context, root, logical, bin string, id fileIdentity) (string, error) {
	rel, err := filepath.Rel(root, logical)
	if err != nil {
		return "", err
	}
	target := filepath.Join(bin, rel)
	info, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return target, nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect recycle bin entry %q: %w", target, err)
	}
	if info.Mode().IsRegular() && id.ContentHash != "" && info.Size() == id.Size {
		if digest, err := computeFileContentHash(ctx, target, info); err == nil && digest == id.ContentHash {
			return target, nil
		}
	}
	ext := filepath.Ext(target)
	stamp := imp.cfg.Clock().UTC().UnixNano()
	for i := int64(0); ; i++ {
		candidate := fmt.Sprintf("%s.%d%s", strings.TrimSuffix(target, ext), stamp+i, ext)
		if _, err := os.Lstat(candidate); errors.Is(err, fs.ErrNotExist) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
}

// recycleBinSetting returns the recycle bin configured in the media
// management settings, which serving uses for movie imports.
func recycleBinSetting(ctx context.Context, q *sqlc.Queries) (string, error) {
	row, err := q.GetSetting(ctx, "mediamanagement")
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var mm struct {
		RecycleBin     string `json:"recycleBin"`
		RecycleBinPath string `json:"recycleBinPath"`
	}
	if strings.TrimSpace(row.ValueJson) == "" {
		return "", nil
	}
	if err := json.Unmarshal([]byte(row.ValueJson), &mm); err != nil {
		return "", fmt.Errorf("unmarshal mediamanagement setting: %w", err)
	}
	if p := strings.TrimSpace(mm.RecycleBinPath); p != "" {
		return p, nil
	}
	return strings.TrimSpace(mm.RecycleBin), nil
}
