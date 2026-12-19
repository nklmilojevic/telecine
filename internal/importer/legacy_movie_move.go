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
	// DestExistingAncestor is the destination's nearest ancestor that
	// existed before a direct move created the folders below it.
	DestExistingAncestor string `json:"destExistingAncestor,omitempty"`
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
	j := fsjournal.New(imp.store, imp.fsys(), fsjournal.WithRoots(roots...), fsjournal.WithClock(imp.cfg.Clock))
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
		addSettled(&report, settled)
		var r fsjournal.Report
		if err == nil {
			r, err = imp.convertLegacyMovieMove(ctx, j, lock, row.Key, rec, legacyRoots{configured: rootFolders, all: roots})
		}
		lock.Unlock()
		// A restore that failed may still report a folder its rollback
		// kept, whose op the journal leaves open for a retry.
		report.Problems = append(report.Problems, r.Problems...)
		if err != nil {
			return report, fmt.Errorf("convert %s: %w", row.Key, err)
		}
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

// legacyRoots are the root folders as configured and, with them, as they
// resolve.
type legacyRoots struct {
	configured, all []string
}

// of returns the configured root dir is in, as configured, preferring the
// most specific; the folder's parent when none is.
func (r legacyRoots) of(dir string) string {
	best, bestLen := "", -1
	for _, c := range r.configured {
		for _, base := range uniquePaths(filepath.Clean(c), physicalPath(c)) {
			if (dir == base || isWithinDir(base, dir)) && len(base) > bestLen {
				best, bestLen = filepath.Clean(c), len(base)
			}
		}
	}
	if best == "" {
		return filepath.Dir(dir)
	}
	return best
}

// holdsRoot returns why the tree at path may not be removed or moved: it
// is, or holds, a configured root folder, or a path, symlink hops
// included, that a root resolves through.
func (r legacyRoots) holdsRoot(path string) string {
	// A file system that folds case or normalization names one folder by
	// several spellings, so the folder's identity is compared too: every
	// directory resolving a root passes through is listed.
	folder, err := os.Stat(path)
	if err != nil || !folder.IsDir() {
		folder = nil
	}
	for _, root := range r.all {
		for _, t := range append([]string{filepath.Clean(root)}, resolutionPaths(root)...) {
			for _, p := range uniquePaths(filepath.Clean(path), physicalPath(path)) {
				if t == p || isWithinDir(p, t) {
					return fmt.Sprintf("%q is or holds %q, which the root folder %q depends on", path, t, root)
				}
			}
			if folder == nil {
				continue
			}
			if info, err := os.Lstat(t); err == nil && info.IsDir() && os.SameFile(info, folder) {
				return fmt.Sprintf("%q is or holds %q, which the root folder %q depends on", path, t, root)
			}
		}
	}
	return ""
}

// resolutionPaths lists every path visited while resolving path one
// component at a time: each prefix, each symlink, and each path a
// symlink's target leads through. A target is not cleaned before it is
// walked: a ".." after a symlink applies to the directory that symlink
// resolved to, as the kernel applies it. A missing component ends
// resolution.
func resolutionPaths(path string) []string {
	var out []string
	rest := splitPath(path)
	cur := string(filepath.Separator)
	for hops := 0; len(rest) > 0 && hops <= 255; {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, name)
		out = append(out, next)
		info, err := os.Lstat(next)
		if err != nil {
			break
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		target, err := os.Readlink(next)
		if err != nil {
			break
		}
		if filepath.IsAbs(target) {
			cur = string(filepath.Separator)
		}
		hops++
		rest = append(splitPath(target), rest...)
	}
	return out
}

func splitPath(path string) []string {
	var parts []string
	for _, p := range strings.Split(path, string(filepath.Separator)) {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

func (imp *Importer) convertLegacyMovieMove(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, key string, rec legacyMovieMove, roots legacyRoots) (fsjournal.Report, error) {
	forget := func(q *sqlc.Queries) error { return q.DeleteSetting(ctx, key) }
	orig, dest := rec.OriginalPath, rec.DestPath
	moviePath, found, err := imp.moviePath(ctx, rec.MovieID)
	if err != nil {
		return fsjournal.Report{}, err
	}
	// retain reports a move startup cannot resolve now, and keeps its
	// record, which keeps refusing to change the movie's files.
	retain := func(path, reason string) (fsjournal.Report, error) {
		return fsjournal.Report{Problems: []fsjournal.Problem{{Path: path, Retry: true, Reason: reason + "; the move stays recorded"}}}, nil
	}
	for _, p := range []string{orig, dest, rec.StagingPath, rec.DestStagingPath} {
		if p == "" {
			continue
		}
		if _, err := os.Lstat(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return retain(p, fmt.Sprintf("cannot inspect %q: %v", p, err))
		}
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
	if found && !committed && !namesPath(moviePath, orig) {
		// The catalog has moved on since, to a path the move never named.
		return retain(moviePath, fmt.Sprintf("the catalog names %q, neither the start %q nor the end %q of an interrupted move", moviePath, orig, dest))
	}
	// forgetSynced forgets a move whose folders are where they belong, once
	// the entries naming them are durable: the old code may have stopped
	// before it synced them.
	forgetSynced := func(paths ...string) (fsjournal.Report, error) {
		for _, p := range paths {
			if err := syncDir(nearestExistingDir(filepath.Dir(p))); err != nil {
				return retain(p, fmt.Sprintf("cannot make the entry naming %q durable: %v", p, err))
			}
		}
		return adopt()
	}
	// restore renames from back to to, unless that would move a root
	// folder, cross a symlink the journal does not follow, or replace
	// what is at to; each of those keeps the record and the folder.
	restore := func(from, to string, commit func(q *sqlc.Queries) error) (fsjournal.Report, bool, error) {
		if why := roots.holdsRoot(from); why != "" {
			r, err := retain(from, fmt.Sprintf("cannot restore %q to %q: %s", from, to, why))
			return r, false, err
		}
		for _, p := range []string{from, to} {
			if err := ensureNoSymlinkBelowRoot(roots.all, p); err != nil {
				r, err := retain(p, fmt.Sprintf("cannot restore %q to %q: %v", from, to, err))
				return r, false, err
			}
		}
		// A restore that rolls back cleanly, as on a filesystem that cannot
		// rename a folder without replacing what is there, keeps the record.
		r, err := moveDirBack(ctx, j, lock, from, to, commit)
		return r, err == nil && len(r.Problems) == 0, err
	}
	// keepSelf keeps path, guarding it by its own path, not the folder the
	// catalog names: recovery verified that folder.
	keepSelf := func(path, reason string) fsjournal.LegacyOp {
		op := keep(path, reason)
		op.Dst = path
		return op
	}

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
			r, _, err := restore(dest, orig, forget)
			return r, err
		case caseOnly && moved(orig) && spelled(orig):
			return forgetSynced(orig)
		case caseOnly:
			return adopt(keep(orig, fmt.Sprintf("interrupted move of %q to %q left neither spelling as recorded", orig, dest)))
		case moved(dest) && !present(orig):
			r, _, err := restore(dest, orig, forget)
			return r, err
		case moved(dest):
			// The folder cannot go back, so the catalog follows it: left
			// naming orig, a later delete would take the folder there. A tree
			// a delete could not safely remove keeps the record instead, and
			// with it the refusal to delete the movie.
			if reason, err := fsjournal.Unremovable(dest, sameMountAs); err != nil {
				return fsjournal.Report{}, err
			} else if reason != "" {
				return fsjournal.Report{Problems: []fsjournal.Problem{{Path: dest, Retry: true,
					Reason: fmt.Sprintf("interrupted move left the movie's folder at %q because %q is taken, and it cannot become the movie's folder: %s", dest, orig, reason)}}}, nil
			}
			rels, why, err := imp.movieFileRebases(ctx, rec.MovieID, orig)
			if err != nil {
				return fsjournal.Report{}, err
			} else if why != "" {
				return retain(dest, fmt.Sprintf("interrupted move left the movie's folder at %q because %q is taken, and the movie cannot point there: %s", dest, orig, why))
			}
			return settle("",
				[]fsjournal.LegacyOp{keepSelf(orig, fmt.Sprintf("interrupted move left the movie's folder at %q because %q is taken; the movie now points there", dest, orig))},
				func(q *sqlc.Queries) error {
					if err := pointMovieAt(ctx, q, rec.MovieID, dest, roots.of(dest), rels); err != nil {
						return err
					}
					return forget(q)
				})
		case moved(orig):
			// The move may have stopped while it made the destination's new
			// parents durable; each entry it created reaches disk first.
			if err := syncNewAncestors(filepath.Dir(dest), rec.DestExistingAncestor); err != nil {
				return retain(dest, fmt.Sprintf("cannot make the folders created for %q durable: %v", dest, err))
			}
			return forgetSynced(orig, dest)
		case !present(orig) && !present(dest):
			// The volume may not be mounted yet.
			return retain(orig, fmt.Sprintf("neither %q nor %q is there", orig, dest))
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
			// Only a staging parent that is there shows the staged source
			// gone: a missing one may be a volume not mounted yet, whose
			// staged source still needs this record to be retired.
			parent := filepath.Dir(staging)
			if !present(parent) {
				return retain(staging, fmt.Sprintf("the folder %q that held the staged source is not there", parent))
			}
			// Nor does one on another file system than the source was
			// staged on, as a mountpoint whose volume is not mounted.
			if rec.HasSourceIdentity && !onDevice(parent, rec.SourceDev) {
				return retain(staging, fmt.Sprintf("the folder %q that held the staged source is not on the file system the move staged it on: its volume may not be mounted, or the staged folder was a file system of its own, such as a btrfs subvolume, so it is not known to be gone", parent))
			}
			if err := syncDir(parent); err != nil {
				return retain(staging, fmt.Sprintf("cannot make the removal of %q durable: %v", staging, err))
			}
			return adopt()
		case !source(staging):
			return adopt(keep(staging, fmt.Sprintf("staged folder %q is not the recorded one", staging)))
		}
		// The staged tree is the old library folder, not a download: its
		// files are retired in favour of the copies at the destination.
		ops, err := treeRemovals(ctx, fsjournal.KindRetire, staging, dest, roots)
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
		if reason, err := fsjournal.Unremovable(staging, sameMountAs); err != nil {
			return fsjournal.Report{}, err
		} else if reason != "" {
			return fsjournal.Report{Problems: []fsjournal.Problem{{Path: staging, Retry: true,
				Reason: fmt.Sprintf("interrupted move left the movie's folder staged at %q because %q is taken, and it cannot become the movie's folder: %s", staging, orig, reason)}}}, nil
		}
		rels, why, err := imp.movieFileRebases(ctx, rec.MovieID, orig)
		if err != nil {
			return fsjournal.Report{}, err
		} else if why != "" {
			return retain(staging, fmt.Sprintf("interrupted move left the movie's folder staged at %q because %q is taken, and the movie cannot point there: %s", staging, orig, why))
		}
		ops := []fsjournal.LegacyOp{keepSelf(orig, fmt.Sprintf("interrupted move left the movie's folder staged at %q because %q is taken; the movie now points there", staging, orig))}
		for _, p := range []string{rec.DestStagingPath, dest} {
			if p != "" && present(p) && (p != dest || rec.HasDestIdentity) {
				ops = append(ops, keepSelf(p, fmt.Sprintf("copy of an interrupted move whose folder stays staged at %q", staging)))
			}
		}
		return settle("", ops, func(q *sqlc.Queries) error {
			if err := pointMovieAt(ctx, q, rec.MovieID, staging, roots.of(staging), rels); err != nil {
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
		if r, ok, err := restore(staging, orig, nil); err != nil || !ok {
			return r, err
		}
	case !present(orig):
		// The volume may not be mounted yet.
		return retain(orig, fmt.Sprintf("interrupted move of %q left neither the folder nor its staged copy there", orig))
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
			removals, err := treeRemovals(ctx, fsjournal.KindRetire, c.path, orig, roots)
			if err != nil {
				return fsjournal.Report{}, err
			}
			ops = append(ops, removals...)
		}
	}
	return adopt(ops...)
}

// movieFileRebases returns the path of each of the movie's files relative
// to its folder from, or why one cannot be told: a row whose relative path
// is not a local path is rebased from its stored path below from, and
// otherwise cannot be.
func (imp *Importer) movieFileRebases(ctx context.Context, id int64, from string) (map[int64]string, string, error) {
	files, err := imp.store.ReadQueries().ListMovieFilesByMovie(ctx, id)
	if err != nil {
		return nil, "", fmt.Errorf("list movie %d files: %w", id, err)
	}
	rels := make(map[int64]string, len(files))
	for _, f := range files {
		rel := f.RelativePath
		if !filepath.IsLocal(rel) && f.Path != "" {
			rel, _ = filepath.Rel(from, filepath.Clean(f.Path))
		}
		if !filepath.IsLocal(rel) || rel == "." {
			return nil, fmt.Sprintf("movie file %d has no path below %q (relative path %q, path %q)", f.ID, from, f.RelativePath, f.Path), nil
		}
		rels[f.ID] = rel
	}
	return rels, "", nil
}

// pointMovieAt moves movie id, in root, and its files' rows to the folder
// dir, as committing a move does, each file at its path in rels.
func pointMovieAt(ctx context.Context, q *sqlc.Queries, id int64, dir, root string, rels map[int64]string) error {
	m, err := q.GetMovie(ctx, id)
	if err != nil {
		return fmt.Errorf("load movie %d: %w", id, err)
	}
	if _, err := q.UpdateMovie(ctx, sqlc.UpdateMovieParams{
		ImdbID: m.ImdbID, Title: m.Title, OriginalTitle: m.OriginalTitle, SortTitle: m.SortTitle, CleanTitle: m.CleanTitle,
		Year: m.Year, SecondaryYear: m.SecondaryYear, Overview: m.Overview, Runtime: m.Runtime, Status: m.Status,
		MinimumAvailability: m.MinimumAvailability, Monitored: m.Monitored, Path: dir, RootFolderPath: root,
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
		rel, ok := rels[f.ID]
		if !ok {
			return fmt.Errorf("cannot move movie file %d: its path below the old folder was not worked out", f.ID)
		}
		if _, err := q.UpdateMovieFile(ctx, sqlc.UpdateMovieFileParams{
			RelativePath: filepath.ToSlash(rel), Path: filepath.Join(dir, rel), Size: f.Size,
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

// namesPath reports whether moviePath names path: the same path, or the
// same name in the same directory reached through a symlink. The names are
// compared exactly, so the two spellings of a case-only move stay apart.
func namesPath(moviePath, path string) bool {
	m := filepath.Clean(moviePath)
	if m == path {
		return true
	}
	if filepath.Base(m) != filepath.Base(path) {
		return false
	}
	a, errA := filepath.EvalSymlinks(filepath.Dir(m))
	b, errB := filepath.EvalSymlinks(filepath.Dir(path))
	return errA == nil && errB == nil && a == b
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

// onDevice reports whether the directory at path is on the device dev.
func onDevice(path string, dev uint64) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	id := statSysID(info)
	return id != "" && strings.HasPrefix(id, fmt.Sprintf("%d:", dev))
}

// isDir reports whether path is the directory with the recorded device and
// inode, which a symlink never is.
func isDir(path string, dev, ino uint64, known bool) bool {
	info, err := os.Lstat(path)
	return err == nil && known && info.IsDir() && statSysID(info) == fmt.Sprintf("%d:%d", dev, ino)
}

// moveDirBack renames the folder at from back to to as a journal group,
// running commit in its commit transaction. A restore that fails before its
// commit and rolls back cleanly, on a folder holding a file the service
// cannot read or a filesystem without a no-replace rename, keeps the record
// and is reported for the next start rather than stopping this one.
func moveDirBack(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, from, to string, commit func(q *sqlc.Queries) error) (fsjournal.Report, error) {
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return fsjournal.Report{}, err
	}
	closed := false
	defer func() {
		if !closed {
			_, _ = g.Close(context.WithoutCancel(ctx))
		}
	}()
	undo := func(err error) (fsjournal.Report, error) {
		closed = true
		report, cerr := g.Close(context.WithoutCancel(ctx))
		if cerr != nil || len(report.Problems) != 0 {
			return report, errors.Join(err, cerr)
		}
		return fsjournal.Report{Problems: []fsjournal.Problem{{Path: from, Retry: true,
			Reason: fmt.Sprintf("could not move the movie's folder back from %q to %q, so its move record is kept for the next start: %v", from, to, err)}}}, nil
	}
	g.MoveDir(from, to)
	if err := g.Intend(ctx); err != nil {
		return undo(err)
	}
	if err := g.Apply(ctx); err != nil {
		return undo(err)
	}
	if err := g.Commit(ctx, commit); err != nil {
		return undo(err)
	}
	closed = true
	_, err = g.Finish(ctx)
	return fsjournal.Report{}, err
}

// treeRemovals removes the tree at root file by file, each file only once
// the same path below keepers holds its content, then its directories,
// deepest first. A file without such a keeper is kept and reported, and so
// is every directory above it.
//
// A tree that is or holds a configured root, that the service cannot read,
// or whose parent it cannot open, is kept whole. A keeper must be another
// file than the one it keeps, on the keepers' own mount, in a folder the
// journal can open to verify it.
func treeRemovals(ctx context.Context, kind fsjournal.Kind, root, keepers string, roots legacyRoots) ([]fsjournal.LegacyOp, error) {
	refuse := func(reason string) []fsjournal.LegacyOp {
		return []fsjournal.LegacyOp{{Kind: fsjournal.KindRemoveDir, Src: root, Refuse: reason}}
	}
	if why := roots.holdsRoot(root); why != "" {
		return refuse(why), nil
	}
	if d, err := os.Open(filepath.Dir(root)); err != nil {
		return refuse(fmt.Sprintf("cannot open %q to remove %q from it: %v", filepath.Dir(root), root, err)), nil
	} else {
		_ = d.Close()
	}
	if reason, err := fsjournal.Unremovable(root, sameMountAs); errors.Is(err, fs.ErrPermission) {
		return refuse(fmt.Sprintf("cannot read %q: %v", root, err)), nil
	} else if err != nil {
		return nil, err
	} else if reason != "" {
		return refuse(reason), nil
	}
	keepersInfo, err := os.Lstat(filepath.Dir(keepers))
	if err != nil {
		return nil, err
	}
	keeperMount, err := sameMountAs(filepath.Dir(keepers), keepersInfo)
	if err != nil {
		return refuse(fmt.Sprintf("cannot tell which mount %q is on: %v", filepath.Dir(keepers), err)), nil
	}
	var files, dirs []fsjournal.LegacyOp
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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
		} else if why := independentKeeper(path, info, op.Dst, keeperMount); why != "" {
			op.Refuse = why
		}
		op.SrcID, op.DstID = fsjournal.Identity(src), fsjournal.Identity(keep)
		files = append(files, op)
		return nil
	})
	if errors.Is(err, fs.ErrPermission) {
		return refuse(fmt.Sprintf("cannot read %q: %v", root, err)), nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %q: %w", root, err)
	}
	slices.Reverse(dirs)
	return append(files, dirs...), nil
}

// independentKeeper returns why the file at keeper cannot stand in for the
// one at path. A matching inode is refused conservatively: the two paths
// may be aliases of one directory entry, as through a bind mount, not
// necessarily distinct hard links, and nothing here tells them apart. The
// keeper must also be on the keepers' mount, in a folder the journal can
// open to verify it before a removal.
func independentKeeper(path string, info fs.FileInfo, keeper string, keeperMount func(string, fs.FileInfo) (bool, error)) string {
	kinfo, err := os.Lstat(keeper)
	if err != nil {
		return fmt.Sprintf("cannot inspect %q: %v", keeper, err)
	}
	if os.SameFile(info, kinfo) {
		return fmt.Sprintf("%q is the same file as %q, not a copy of it", keeper, path)
	}
	if same, err := keeperMount(keeper, kinfo); err != nil || !same {
		return fmt.Sprintf("%q is not on the mount of the folder it keeps files for", keeper)
	}
	d, err := os.Open(filepath.Dir(keeper))
	if err != nil {
		return fmt.Sprintf("cannot open %q to verify %q: %v", filepath.Dir(keeper), keeper, err)
	}
	_ = d.Close()
	return ""
}

// sameMountAs is the mount check startup runs before adopting a tree; tests
// replace it to stand in for a kernel that cannot tell.
var sameMountAs = fsjournal.SameMount

// syncNewAncestors flushes the nearest existing directory of dir and each
// ancestor through ancestor, the one that existed before the folders below
// it were created, so every entry made for dir is durable. An empty
// ancestor means none were created.
func syncNewAncestors(dir, ancestor string) error {
	if ancestor == "" {
		return nil
	}
	ancestor = filepath.Clean(ancestor)
	from := nearestExistingDir(dir)
	if !filepath.IsAbs(ancestor) || (from != ancestor && !isWithinDir(ancestor, from)) {
		return fmt.Errorf("recorded ancestor %q is not an ancestor of %q", ancestor, dir)
	}
	for p := from; ; p = filepath.Dir(p) {
		if err := syncDir(p); err != nil {
			return fmt.Errorf("sync %q: %w", p, err)
		}
		if p == ancestor {
			return nil
		}
	}
}
