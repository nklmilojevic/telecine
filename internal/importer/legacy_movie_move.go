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
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/mounts"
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
// transaction. It first settles the movie's open journal groups, so a
// restore an earlier startup interrupted is replayed before any path is
// read. A move the movie's catalog row records as done has its staged
// source removed, file by file, once the destination holds the same content;
// any other move is undone and its copies removed once the restored folder
// holds their content. Every folder is checked against its recorded device
// and inode first; one that is not the recorded one is kept and reported,
// and so is a tree on another mount or one the service cannot remove from.
// A record it cannot read is left in place and reported.
func (imp *Importer) convertLegacyMovieMoves(ctx context.Context, rootFolders []string) (fsjournal.Report, error) {
	var report fsjournal.Report
	rows, err := imp.store.ReadQueries().ListSettings(ctx)
	if err != nil {
		return report, fmt.Errorf("list settings: %w", err)
	}
	// The API recorded resolved paths; a root may be a symlink.
	roots := withResolved(rootFolders)
	j := fsjournal.New(imp.store, fsjournal.OS{}, fsjournal.WithRoots(roots...), fsjournal.WithClock(imp.cfg.Clock))
	for _, row := range rows {
		if !strings.HasPrefix(row.Key, legacyMovieMovePrefix) {
			continue
		}
		var rec legacyMovieMove
		if err := json.Unmarshal([]byte(row.ValueJson), &rec); err != nil {
			report.Problems = append(report.Problems, fsjournal.Problem{Path: row.Key, Reason: fmt.Sprintf("unreadable pending movie move: %v", err)})
			continue
		}
		if reason := rec.invalid(roots); reason != "" {
			report.Problems = append(report.Problems, fsjournal.Problem{Path: row.Key, Reason: reason})
			continue
		}
		lock, err := fsjournal.LockMedia(ctx, imp.store, fsjournal.Movie(rec.MovieID))
		if err != nil {
			return report, err
		}
		// A restore an earlier startup left half done is finished or undone
		// first, so the record's paths are read as they really are.
		settled, err := j.Settle(ctx, lock)
		report.Problems = append(report.Problems, settled.Problems...)
		var r fsjournal.Report
		if err == nil {
			r, err = imp.convertLegacyMovieMove(ctx, j, lock, row.Key, rec)
		}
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
	orig, dest := rec.OriginalPath, rec.DestPath
	moviePath, found, err := imp.moviePath(ctx, rec.MovieID)
	if err != nil {
		return fsjournal.Report{}, err
	}
	// settle adopts ops with commit, after which the movie's catalog row
	// names catalog. Any refusal among them is recorded as a kept folder
	// naming catalog as its keeper, the record that refuses to delete the
	// movie's files until its path changes (I6); one that refused only
	// files keeps catalog itself.
	settle := func(catalog string, ops []fsjournal.LegacyOp, commit func(q *sqlc.Queries) error) (fsjournal.Report, error) {
		refused, recorded := false, false
		for i := range ops {
			if ops[i].Refuse == "" {
				continue
			}
			refused = true
			if ops[i].Kind == fsjournal.KindRemoveDir && catalog != "" {
				ops[i].Dst, recorded = catalog, true
			}
		}
		if refused && !recorded && catalog != "" {
			ops = append(ops, fsjournal.LegacyOp{Kind: fsjournal.KindRemoveDir, Src: catalog, Dst: catalog,
				Refuse: fmt.Sprintf("recovery of an interrupted move of movie %d kept files it could not verify", rec.MovieID)})
		}
		return j.Adopt(ctx, fsjournal.Movie(rec.MovieID), nil, ops, commit)
	}
	catalog := ""
	if found && strings.TrimSpace(moviePath) != "" {
		catalog = filepath.Clean(moviePath)
	}
	adopt := func(ops ...fsjournal.LegacyOp) (fsjournal.Report, error) {
		return settle(catalog, ops, forget)
	}
	keep := func(path, reason string) fsjournal.LegacyOp {
		return fsjournal.LegacyOp{Kind: fsjournal.KindRemoveDir, Src: path, Refuse: reason}
	}
	committed := found && movedTo(moviePath, dest, rec.RequestedDestPath)

	if rec.Mode == "direct_rename" {
		// A direct move renamed one folder, whose identity is recorded as
		// the destination's.
		moved := func(path string) bool { return isDir(path, rec.DestDev, rec.DestIno, rec.HasDestIdentity) }
		caseOnly := orig != dest && filepath.Dir(orig) == filepath.Dir(dest) && strings.EqualFold(filepath.Base(orig), filepath.Base(dest))
		switch {
		case !found:
			return adopt()
		case committed && moved(dest):
			return adopt()
		case committed:
			return adopt(keep(dest, fmt.Sprintf("the catalog names %q, which is not the folder moved there from %q", dest, orig)))
		case caseOnly && moved(dest) && spelled(dest):
			return fsjournal.Report{}, moveDirBack(ctx, j, lock, dest, orig, forget)
		case caseOnly && moved(orig) && spelled(orig):
			return adopt()
		case caseOnly:
			return adopt(keep(orig, fmt.Sprintf("interrupted move of %q to %q left neither spelling as recorded", orig, dest)))
		case moved(dest) && !present(orig):
			return fsjournal.Report{}, moveDirBack(ctx, j, lock, dest, orig, forget)
		case moved(dest):
			// The folder cannot go back, so the catalog follows it: left
			// naming orig, a later delete would take the folder there. A tree
			// a delete could not safely remove keeps the record instead, and
			// with it the refusal to delete the movie.
			if reason, err := Unremovable(dest); err != nil {
				return fsjournal.Report{}, err
			} else if reason != "" {
				return fsjournal.Report{Problems: []fsjournal.Problem{{Path: dest, Retry: true,
					Reason: fmt.Sprintf("interrupted move left the movie's folder at %q because %q is taken, and it cannot become the movie's folder: %s", dest, orig, reason)}}}, nil
			}
			return settle(dest,
				[]fsjournal.LegacyOp{keep(orig, fmt.Sprintf("interrupted move left the movie's folder at %q because %q is taken; the movie now points there", dest, orig))},
				func(q *sqlc.Queries) error {
					if err := pointMovieAt(ctx, q, rec.MovieID, dest); err != nil {
						return err
					}
					return forget(q)
				})
		case moved(orig):
			return adopt()
		default:
			return adopt(keep(orig, fmt.Sprintf("interrupted move of %q to %q left neither folder as recorded", orig, dest)))
		}
	}

	staging := rec.StagingPath
	source := func(path string) bool { return isDir(path, rec.SourceDev, rec.SourceIno, rec.HasSourceIdentity) }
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
		switch {
		case !isDir(dest, rec.DestDev, rec.DestIno, rec.HasDestIdentity):
			ops := []fsjournal.LegacyOp{keep(dest, fmt.Sprintf("the catalog names %q, which is not the folder the move published", dest))}
			if present(staging) {
				ops = append(ops, keep(staging, fmt.Sprintf("staged source of a move whose destination %q cannot be verified", dest)))
			}
			return adopt(ops...)
		case !present(staging):
			return adopt()
		case !source(staging):
			return adopt(keep(staging, fmt.Sprintf("staged folder %q is not the recorded one", staging)))
		}
		ops, err := treeRemovals(ctx, fsjournal.KindRemoveSource, staging, dest)
		if err != nil {
			return fsjournal.Report{}, err
		}
		return adopt(ops...)
	}
	switch {
	case present(staging) && present(orig) && source(staging) && !source(orig):
		// The folder cannot go back, so the catalog follows it: left
		// naming orig, a later delete would take the folder there. A tree
		// a delete could not safely remove keeps the record instead, and
		// with it the API's refusal to delete the movie.
		if reason, err := Unremovable(staging); err != nil {
			return fsjournal.Report{}, err
		} else if reason != "" {
			return fsjournal.Report{Problems: []fsjournal.Problem{{Path: staging, Retry: true,
				Reason: fmt.Sprintf("interrupted move left the movie's folder staged at %q because %q is taken, and it cannot become the movie's folder: %s", staging, orig, reason)}}}, nil
		}
		ops := []fsjournal.LegacyOp{keep(orig, fmt.Sprintf("interrupted move left the movie's folder staged at %q because %q is taken; the movie now points there", staging, orig))}
		for _, p := range []string{rec.DestStagingPath, dest} {
			if p != "" && present(p) && (p != dest || rec.HasDestIdentity) {
				ops = append(ops, keep(p, fmt.Sprintf("copy of an interrupted move whose folder stays staged at %q", staging)))
			}
		}
		return settle(staging, ops, func(q *sqlc.Queries) error {
			if err := pointMovieAt(ctx, q, rec.MovieID, staging); err != nil {
				return err
			}
			return forget(q)
		})
	case present(staging) && present(orig):
		ops := []fsjournal.LegacyOp{keep(staging, fmt.Sprintf("interrupted move left both %q and its staged copy %q", orig, staging))}
		if !source(orig) {
			ops = append(ops, keep(orig, fmt.Sprintf("%q is not the folder the interrupted move started from", orig)))
		}
		return adopt(ops...)
	case present(staging):
		if !source(staging) {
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
	if !source(orig) {
		ops = append(ops, keep(orig, fmt.Sprintf("%q is not the folder the interrupted move started from", orig)))
	}
	for _, c := range []struct {
		path     string
		dev, ino uint64
		known    bool
	}{
		{rec.DestStagingPath, rec.DestStageDev, rec.DestStageIno, rec.HasDestStageIdentity},
		{dest, rec.DestDev, rec.DestIno, rec.HasDestIdentity},
	} {
		switch {
		case c.path == "" || !present(c.path):
		case c.path == dest && !c.known:
			// The move never claimed the destination.
		case !isDir(c.path, c.dev, c.ino, c.known):
			ops = append(ops, keep(c.path, fmt.Sprintf("%q is not the copy the interrupted move recorded", c.path)))
		case !source(orig):
			ops = append(ops, keep(c.path, fmt.Sprintf("copy kept because %q is not the folder the move started from", orig)))
		default:
			removals, err := treeRemovals(ctx, fsjournal.KindRetire, c.path, orig)
			if err != nil {
				return fsjournal.Report{}, err
			}
			ops = append(ops, removals...)
		}
	}
	return adopt(ops...)
}

// pointMovieAt moves movie id and its files' rows to the folder dir, as
// committing a move does.
func pointMovieAt(ctx context.Context, q *sqlc.Queries, id int64, dir string) error {
	m, err := q.GetMovie(ctx, id)
	if err != nil {
		return fmt.Errorf("load movie %d: %w", id, err)
	}
	if _, err := q.UpdateMovie(ctx, sqlc.UpdateMovieParams{
		ImdbID: m.ImdbID, Title: m.Title, OriginalTitle: m.OriginalTitle, SortTitle: m.SortTitle, CleanTitle: m.CleanTitle,
		Year: m.Year, SecondaryYear: m.SecondaryYear, Overview: m.Overview, Runtime: m.Runtime, Status: m.Status,
		MinimumAvailability: m.MinimumAvailability, Monitored: m.Monitored, Path: dir, RootFolderPath: filepath.Dir(dir),
		QualityProfileID: m.QualityProfileID, CollectionTmdbID: m.CollectionTmdbID, CollectionTitle: m.CollectionTitle,
		OriginalLanguageID: m.OriginalLanguageID, GenresJson: m.GenresJson, Certification: m.Certification, Studio: m.Studio,
		Website: m.Website, YoutubeTrailerID: m.YoutubeTrailerID, Popularity: m.Popularity, RatingsJson: m.RatingsJson,
		ImagesJson: m.ImagesJson, InCinemas: m.InCinemas, PhysicalRelease: m.PhysicalRelease, DigitalRelease: m.DigitalRelease,
		LastInfoSync: m.LastInfoSync, LastSearchTime: m.LastSearchTime, ID: m.ID,
	}); err != nil {
		return fmt.Errorf("point movie %d at %q: %w", id, dir, err)
	}
	files, err := q.ListMovieFilesByMovie(ctx, id)
	if err != nil {
		return fmt.Errorf("list movie %d files: %w", id, err)
	}
	for _, f := range files {
		if !filepath.IsLocal(f.RelativePath) {
			return fmt.Errorf("cannot move movie file %d: invalid relative path %q", f.ID, f.RelativePath)
		}
		if _, err := q.UpdateMovieFile(ctx, sqlc.UpdateMovieFileParams{
			RelativePath: f.RelativePath, Path: filepath.Join(dir, f.RelativePath), Size: f.Size,
			OriginalFilePath: f.OriginalFilePath, SceneName: f.SceneName, ReleaseGroup: f.ReleaseGroup, Edition: f.Edition,
			QualityJson: f.QualityJson, LanguagesJson: f.LanguagesJson, IndexerFlags: f.IndexerFlags,
			MediaInfoJson: f.MediaInfoJson, ID: f.ID,
		}); err != nil {
			return fmt.Errorf("move movie file %d to %q: %w", f.ID, dir, err)
		}
	}
	return nil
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

// spelled reports whether path's parent lists an entry spelled exactly as
// path's name, which on a case-insensitive filesystem tells two spellings
// of one directory apart.
func spelled(path string) bool {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return false
	}
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == filepath.Base(path) })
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
	if reason, err := Unremovable(root); err != nil {
		return nil, err
	} else if reason != "" {
		return []fsjournal.LegacyOp{{Kind: fsjournal.KindRemoveDir, Src: root, Refuse: reason}}, nil
	}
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

// Unremovable returns why the journal could not remove the tree at root:
// an entry on another mount than root's parent, which a removal would
// reach into, or one whose mount it cannot tell; a directory, root's parent
// included, the service cannot write and search, where it could not hold a
// file before removing it; or an entry of a sticky directory the service
// may not rename.
func Unremovable(root string) (string, error) {
	parent := filepath.Dir(root)
	info, err := os.Lstat(parent)
	if err != nil {
		return "", err
	}
	sameMount, err := sameMountAs(parent, info)
	if err != nil {
		return fmt.Sprintf("cannot tell which mount %q is on: %v", parent, err), nil
	}
	if !writable(parent) {
		return fmt.Sprintf("cannot remove %q from %q without write access to it", root, parent), nil
	}
	dirs := map[string]fs.FileInfo{parent: info}
	caller := currentStickyCaller()
	var reason string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if same, err := sameMount(path, info); err != nil {
			reason = fmt.Sprintf("cannot tell whether %q is on the mount of %q: %v", path, parent, err)
			return filepath.SkipAll
		} else if !same {
			reason = fmt.Sprintf("%q is on another mount than %q", path, parent)
			return filepath.SkipAll
		}
		if dir := filepath.Dir(path); !caller.mayRemove(dirs[dir], info) {
			reason = fmt.Sprintf("the sticky directory %q does not let the service remove %q", dir, path)
			return filepath.SkipAll
		}
		if d.IsDir() {
			if !writable(path) {
				reason = fmt.Sprintf("cannot remove files from %q without write access to it", path)
				return filepath.SkipAll
			}
			dirs[path] = info
		}
		return nil
	})
	return reason, err
}

// sameMountAs returns a check of whether an entry is on the mount of the
// directory root; tests replace it to stand in for a kernel that cannot tell.
var sameMountAs = func(root string, info fs.FileInfo) (func(string, fs.FileInfo) (bool, error), error) {
	c, err := mounts.NewChecker(root, info)
	if err != nil {
		return nil, err
	}
	return c.SameMount, nil
}

// stickyCaller is the process asking to remove an entry of a directory
// that may be sticky: its effective user, and whether the kernel lets it
// override the sticky bit.
type stickyCaller struct {
	euid      int
	overrides bool
}

// mayRemove reports whether c may rename or remove entry from dir: always,
// unless dir is sticky, where only a process that overrides the sticky bit
// and the owners of dir and of entry may.
func (c stickyCaller) mayRemove(dir, entry fs.FileInfo) bool {
	if dir.Mode()&fs.ModeSticky == 0 || c.overrides {
		return true
	}
	owner := func(fi fs.FileInfo) int {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return int(st.Uid)
		}
		return -1
	}
	return owner(dir) == c.euid || owner(entry) == c.euid
}

// writable reports whether the service may add and remove entries in the
// directory at path.
func writable(path string) bool {
	return unix.Access(path, unix.W_OK|unix.X_OK) == nil
}
