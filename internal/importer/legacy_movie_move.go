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
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const legacyMovieMovePrefix = "pending_movie_move:"

// legacyMovieMove is the record the API kept while it moved a movie's folder,
// before moves ran on the file journal. A direct move renamed the folder; a
// cross-device move renamed it to a staging name beside itself, copied it to
// a staging name beside the destination and renamed the copy into place.
type legacyMovieMove struct {
	MovieID              int64  `json:"movieId"`
	Mode                 string `json:"mode,omitempty"`
	OriginalPath         string `json:"originalPath"`
	StagingPath          string `json:"stagingPath,omitempty"`
	DestStagingPath      string `json:"destStagingPath,omitempty"`
	DestPath             string `json:"destPath"`
	RequestedDestPath    string `json:"requestedDestPath,omitempty"`
	SourceDev            uint64 `json:"sourceDev,omitempty"`
	SourceIno            uint64 `json:"sourceIno,omitempty"`
	HasSourceIdentity    bool   `json:"hasSourceIdentity,omitempty"`
	DestDev              uint64 `json:"destDev,omitempty"`
	DestIno              uint64 `json:"destIno,omitempty"`
	HasDestIdentity      bool   `json:"hasDestIdentity,omitempty"`
	DestStageDev         uint64 `json:"destStageDev,omitempty"`
	DestStageIno         uint64 `json:"destStageIno,omitempty"`
	HasDestStageIdentity bool   `json:"hasDestStageIdentity,omitempty"`
}

// convertLegacyMovieMoves finishes or undoes each movie folder move the API
// left unfinished, on the journal, and deletes its record in the same
// transaction. A move the movie's catalog row records as done has its staged
// source removed, file by file, once the destination holds the same content;
// any other move is undone and its copies removed once the restored folder
// holds their content. A folder that is not the recorded one is kept and
// reported. A record it cannot read is left in place and reported.
func (imp *Importer) convertLegacyMovieMoves(ctx context.Context, rootFolders []string) (fsjournal.Report, error) {
	var report fsjournal.Report
	rows, err := imp.store.ReadQueries().ListSettings(ctx)
	if err != nil {
		return report, fmt.Errorf("list settings: %w", err)
	}
	j := fsjournal.New(imp.store, fsjournal.OS{}, fsjournal.WithRoots(rootFolders...), fsjournal.WithClock(imp.cfg.Clock))
	for _, row := range rows {
		if !strings.HasPrefix(row.Key, legacyMovieMovePrefix) {
			continue
		}
		var rec legacyMovieMove
		if err := json.Unmarshal([]byte(row.ValueJson), &rec); err != nil {
			report.Problems = append(report.Problems, fsjournal.Problem{Path: row.Key, Reason: fmt.Sprintf("unreadable pending movie move: %v", err)})
			continue
		}
		if reason := rec.invalid(rootFolders); reason != "" {
			report.Problems = append(report.Problems, fsjournal.Problem{Path: row.Key, Reason: reason})
			continue
		}
		lock, err := fsjournal.LockMedia(ctx, imp.store, fsjournal.Movie(rec.MovieID))
		if err != nil {
			return report, err
		}
		r, err := imp.convertLegacyMovieMove(ctx, j, lock, row.Key, rec)
		lock.Unlock()
		if err != nil {
			return report, fmt.Errorf("convert %s: %w", row.Key, err)
		}
		report.Problems = append(report.Problems, r.Problems...)
	}
	return report, nil
}

func (rec legacyMovieMove) invalid(rootFolders []string) string {
	if rec.MovieID <= 0 {
		return "pending movie move for an unknown movie id"
	}
	if rec.Mode != "direct_rename" && rec.Mode != "cross_device" && rec.Mode != "" {
		return fmt.Sprintf("pending movie move of unknown mode %q", rec.Mode)
	}
	paths := []string{rec.OriginalPath, rec.DestPath}
	if rec.Mode != "direct_rename" {
		paths = append(paths, rec.StagingPath)
		if filepath.Dir(rec.StagingPath) != filepath.Dir(rec.OriginalPath) || !strings.HasPrefix(filepath.Base(rec.StagingPath), ".telecine-moving-") {
			return fmt.Sprintf("pending movie move stages %q outside its folder's parent", rec.StagingPath)
		}
		if rec.DestStagingPath != "" {
			paths = append(paths, rec.DestStagingPath)
			if filepath.Dir(rec.DestStagingPath) != filepath.Dir(rec.DestPath) || !strings.HasPrefix(filepath.Base(rec.DestStagingPath), ".telecine-dest-") {
				return fmt.Sprintf("pending movie move stages %q outside its destination's parent", rec.DestStagingPath)
			}
		}
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Sprintf("pending movie move path %q is not a clean absolute path", p)
		}
		if rootOf(rootFolders, p) == "" {
			return fmt.Sprintf("pending movie move path %q is outside the root folders", p)
		}
	}
	return ""
}

func (imp *Importer) convertLegacyMovieMove(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, key string, rec legacyMovieMove) (fsjournal.Report, error) {
	forget := func(q *sqlc.Queries) error { return q.DeleteSetting(ctx, key) }
	adopt := func(ops ...fsjournal.LegacyOp) (fsjournal.Report, error) {
		return j.Adopt(ctx, fsjournal.Movie(rec.MovieID), nil, ops, forget)
	}
	keep := func(path, reason string) fsjournal.LegacyOp {
		return fsjournal.LegacyOp{Kind: fsjournal.KindRemoveDir, Src: path, Refuse: reason}
	}
	orig, dest := rec.OriginalPath, rec.DestPath
	moviePath, found, err := imp.moviePath(ctx, rec.MovieID)
	if err != nil {
		return fsjournal.Report{}, err
	}
	committed := found && movedTo(moviePath, dest, rec.RequestedDestPath)

	if rec.Mode == "direct_rename" {
		switch {
		case !found || committed:
			return adopt()
		case isDir(dest, rec.DestDev, rec.DestIno, rec.HasDestIdentity) && !present(orig):
			return fsjournal.Report{}, moveDirBack(ctx, j, lock, dest, orig, forget)
		case present(orig):
			return adopt()
		default:
			return adopt(keep(orig, fmt.Sprintf("interrupted move of %q to %q left neither folder as recorded", orig, dest)))
		}
	}

	staging := rec.StagingPath
	if !found {
		var ops []fsjournal.LegacyOp
		for _, p := range []string{staging, rec.DestStagingPath} {
			if p != "" && present(p) {
				ops = append(ops, keep(p, fmt.Sprintf("staged folder of an interrupted move of movie %d, which no longer exists", rec.MovieID)))
			}
		}
		return adopt(ops...)
	}
	if committed {
		if !present(staging) {
			return adopt()
		}
		ops, err := treeRemovals(ctx, fsjournal.KindRemoveSource, staging, dest)
		if err != nil {
			return fsjournal.Report{}, err
		}
		return adopt(ops...)
	}
	switch {
	case present(staging) && present(orig):
		return adopt(keep(staging, fmt.Sprintf("interrupted move left both %q and its staged copy %q", orig, staging)))
	case present(staging):
		if !isDir(staging, rec.SourceDev, rec.SourceIno, rec.HasSourceIdentity) {
			return adopt(keep(staging, fmt.Sprintf("staged folder %q is not the recorded one", staging)))
		}
		// The record stays until the copies are handled below, so a crash
		// between the two finds the folder restored and continues.
		if err := moveDirBack(ctx, j, lock, staging, orig, nil); err != nil {
			return fsjournal.Report{}, err
		}
	case !present(orig):
		return adopt(keep(orig, fmt.Sprintf("interrupted move of %q left neither the folder nor its staged copy", orig)))
	}
	var ops []fsjournal.LegacyOp
	for _, c := range []struct {
		path     string
		dev, ino uint64
		known    bool
	}{
		{rec.DestStagingPath, rec.DestStageDev, rec.DestStageIno, rec.HasDestStageIdentity},
		{dest, rec.DestDev, rec.DestIno, rec.HasDestIdentity},
	} {
		if c.path == "" || !isDir(c.path, c.dev, c.ino, c.known) {
			continue
		}
		removals, err := treeRemovals(ctx, fsjournal.KindRetire, c.path, orig)
		if err != nil {
			return fsjournal.Report{}, err
		}
		ops = append(ops, removals...)
	}
	return adopt(ops...)
}

func (imp *Importer) moviePath(ctx context.Context, movieID int64) (string, bool, error) {
	row, err := imp.store.ReadQueries().GetMovie(ctx, movieID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("load movie %d: %w", movieID, err)
	}
	return row.Path, true, nil
}

// movedTo reports whether the movie's catalogued path names the move's
// destination, as the API recorded it or as requested.
func movedTo(moviePath, dest, requested string) bool {
	if strings.TrimSpace(moviePath) == "" {
		return false
	}
	p := filepath.Clean(moviePath)
	if p == dest || (requested != "" && p == filepath.Clean(requested)) {
		return true
	}
	resolved, err := filepath.EvalSymlinks(p)
	return err == nil && resolved == dest
}

func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// isDir reports whether path is the directory with the recorded device and
// inode, which a symlink never is.
func isDir(path string, dev, ino uint64, known bool) bool {
	info, err := os.Lstat(path)
	return err == nil && known && info.IsDir() && statSysID(info) == fmt.Sprintf("%d:%d", dev, ino)
}

// moveDirBack renames the folder at from back to to as a journal group,
// running commit in its commit transaction.
func moveDirBack(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, from, to string, commit func(q *sqlc.Queries) error) error {
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return err
	}
	defer func() { _, _ = g.Close(context.WithoutCancel(ctx)) }()
	g.MoveDir(from, to)
	if err := g.Intend(ctx); err != nil {
		return err
	}
	if err := g.Apply(ctx); err != nil {
		return err
	}
	if err := g.Commit(ctx, commit); err != nil {
		return err
	}
	_, err = g.Finish(ctx)
	return err
}

// treeRemovals removes the tree at root file by file, each file only once
// the same path below keepers holds its content, then its directories,
// deepest first. A file without such a keeper is kept and reported, and so
// is every directory above it.
func treeRemovals(ctx context.Context, kind fsjournal.Kind, root, keepers string) ([]fsjournal.LegacyOp, error) {
	var files, dirs []fsjournal.LegacyOp
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			dirs = append(dirs, fsjournal.LegacyOp{Kind: fsjournal.KindRemoveDir, Src: path, SrcID: fsjournal.Identity{SysID: statSysID(info)}})
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		op := fsjournal.LegacyOp{Kind: kind, Src: path, Dst: filepath.Join(keepers, rel)}
		if !info.Mode().IsRegular() {
			op.Kind, op.Dst, op.Refuse = fsjournal.KindRemove, "", fmt.Sprintf("%q is not a regular file", path)
			files = append(files, op)
			return nil
		}
		src, serr := captureFileIdentity(ctx, path)
		keep, kerr := captureFileIdentity(ctx, op.Dst)
		if serr != nil || kerr != nil || src.ContentHash == "" || src.ContentHash != keep.ContentHash {
			op.Refuse = fmt.Sprintf("%q does not hold the content of %q", op.Dst, path)
		}
		op.SrcID, op.DstID = fsjournal.Identity(src), fsjournal.Identity(keep)
		files = append(files, op)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list %q: %w", root, err)
	}
	slices.Reverse(dirs)
	return append(files, dirs...), nil
}
