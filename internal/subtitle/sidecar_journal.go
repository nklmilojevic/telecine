package subtitle

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Option configures a Service.
type Option func(*Service)

// WithFS sets the filesystem subtitle files are written and deleted on;
// nil keeps the default.
func WithFS(fsys fsjournal.FS) Option {
	return func(s *Service) {
		if fsys != nil {
			s.fs = fsys
		}
	}
}

// errNoSafePublish means the library filesystem has no no-replace rename
// and a hard link, the fallback publishing a subtitle needs so that it
// never replaces a file it did not check, could not be made.
var errNoSafePublish = errors.New("the library filesystem has no no-replace rename and subtitle writes could not fall back to a hard link")

// writeSidecar publishes content at dest in one journal group of lock's
// media. The bytes go to a journal temp file in dest's folder, which a
// no-replace rename publishes; a subtitle already at dest is retired once
// the new one is in place. commit runs in the group's commit transaction.
// A temp file a failed write left is removed once the group is rolled back.
func (s *Service) writeSidecar(ctx context.Context, lock *fsjournal.MediaLock, dest string, content []byte, commit func(q *sqlc.Queries) error) error {
	if strings.TrimSpace(dest) == "" {
		return ErrInvalidSubtitlePath
	}
	if err := ensureRegularOrMissingDestination(dest); err != nil {
		return err
	}
	dest, err := resolveParent(dest)
	if err != nil {
		return err
	}
	var tmp string
	err = s.runSidecarGroup(ctx, lock, commit, func(j *fsjournal.Journal, g *fsjournal.Group) error {
		f, path, err := g.CreateTemp(filepath.Dir(dest), filepath.Base(dest))
		if err != nil {
			return fmt.Errorf("create temp subtitle file: %w", err)
		}
		tmp = path
		_, err = f.Write(content)
		if err == nil {
			err = f.Chmod(0o644)
		}
		if err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return fmt.Errorf("write temp subtitle file: %w", err)
		}
		// The destination is checked again, through the journal: it may
		// have changed while the temp file was written.
		info, err := j.Lstat(dest)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		case !info.Mode().IsRegular():
			return fmt.Errorf("%w: destination is not a regular file", ErrInvalidSubtitlePath)
		}
		g.Rename(tmp, dest)
		if err == nil {
			g.Retire(dest, dest)
		}
		return nil
	}, func() {
		if tmp == "" {
			return
		}
		if d, err := s.fs.OpenDir(filepath.Dir(tmp), "."); err == nil {
			_ = d.Remove(filepath.Base(tmp))
			_ = d.Close()
		}
	})
	if why := linkRefusal(err); why != "" {
		return fmt.Errorf("%w (%s): %w", errNoSafePublish, why, err)
	}
	return err
}

// linkRefusal explains a hard link the journal could not make, which it
// falls back to where it has no no-replace rename, or returns "" for any
// other error. EPERM may be the filesystem or the linked file's owner and
// permissions, such as Linux's protected_hardlinks.
func linkRefusal(err error) string {
	var le *os.LinkError
	switch {
	case !errors.As(err, &le) || le.Op != "link":
		return ""
	case errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP):
		return "the filesystem does not support hard links"
	case errors.Is(err, syscall.EPERM):
		return "the filesystem may not support hard links, or the file's owner and permissions forbid linking it"
	}
	return ""
}

// resolveParent returns path with its folder's symlinks resolved, keeping
// its final name, so a subtitle beside a video reached through a symlinked
// folder inside a root is changed where it is. The journal still confines
// the resolved path to the root folders.
func resolveParent(path string) (string, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(filepath.Clean(path)))
	if errors.Is(err, fs.ErrNotExist) {
		// The journal refuses a path whose folder is missing.
		return filepath.Clean(path), nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve subtitle folder: %w", err)
	}
	return filepath.Join(dir, filepath.Base(path)), nil
}

// removeSidecar deletes the subtitle at path once commit lands. The path is
// cleaned as checkSidecarDeletion validated it, after settleBeforeDelete.
// A subtitle an earlier delete finished removing while this waited is
// reported as not found.
func (s *Service) removeSidecar(ctx context.Context, lock *fsjournal.MediaLock, path string, commit func(q *sqlc.Queries) error) error {
	path, err := resolveParent(filepath.Clean(path))
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: subtitle %q", ErrNotFound, path)
	}
	// The removal runs after the commit; one the journal could not do would
	// leave the delete recorded and the subtitle in place.
	if reason, err := fsjournal.Unremovable(path, fsjournal.SameMount); err != nil {
		return fmt.Errorf("delete subtitle %q: %w", path, err)
	} else if reason != "" {
		return fmt.Errorf("refusing to delete subtitle %q: %s", path, reason)
	}
	return s.runSidecarGroup(ctx, lock, commit, func(j *fsjournal.Journal, g *fsjournal.Group) error {
		// Begin finished the media's earlier groups, which may have removed it.
		if _, err := j.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: subtitle %q", ErrNotFound, path)
		} else if err != nil {
			return err
		}
		g.Remove(path)
		return nil
	}, nil)
}

// sidecarJournal is the file journal subtitles change files through: over
// the root folders.
func (s *Service) sidecarJournal(ctx context.Context) (*fsjournal.Journal, error) {
	rows, err := s.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	var roots []string
	for _, rf := range rows {
		if strings.TrimSpace(rf.Path) != "" {
			roots = append(roots, rf.Path)
		}
	}
	return fsjournal.New(s.store, s.fs, fsjournal.WithRoots(roots...)), nil
}

// splitProblems returns the problems of group g and logs those of earlier
// groups of the media, which recovering them reported.
func (s *Service) splitProblems(ctx context.Context, g *fsjournal.Group, all []fsjournal.Problem) []fsjournal.Problem {
	var own, earlier []fsjournal.Problem
	for _, p := range all {
		if p.GroupID == g.ID() {
			own = append(own, p)
		} else {
			earlier = append(earlier, p)
		}
	}
	if len(earlier) > 0 {
		s.logger.WarnContext(ctx, "an earlier change of the media kept files", slog.Any("problems", problems(earlier)))
	}
	return own
}

// settleMedia finishes the locked media's unfinished journal groups, such
// as a rename cut short or a replacement whose rollback could not finish,
// so the media's files are where they are meant to be before a subtitle is
// written. A file the journal kept where it could not put it back is
// reported by the download whose settle found it, which writes nothing:
// the journal closes the kept op, so later settles report it no more and
// a later write goes ahead. A refused removal leaves only a file that was
// to go, in place or in the journal's hold, and puts nothing where the
// media's files belong, so it is only logged.
func (s *Service) settleMedia(ctx context.Context, lock *fsjournal.MediaLock) error {
	return s.settle(ctx, lock, "writing its subtitle")
}

// settleBeforeDelete finishes the locked media's earlier groups before a
// delete reads the media's target and checks the subtitle's ownership: a
// rename they finish may move the subtitle or put back a sibling video that
// owns it, and an earlier delete may remove it. A file one of them kept is
// reported, as a download does.
func (s *Service) settleBeforeDelete(ctx context.Context, lock *fsjournal.MediaLock) error {
	return s.settle(ctx, lock, "deleting its subtitle")
}

// settleBeforeScan settles the locked media's unfinished journal groups as
// settleMedia does, so a scan reads the media's files where they are meant
// to be. The groups may be any change of the media, not only subtitle
// ones; a file the journal kept fails this one scan, as it fails a
// download, since the journal reports it only once. It fails while any
// group is still open.
func (s *Service) settleBeforeScan(ctx context.Context, lock *fsjournal.MediaLock) error {
	return s.settle(ctx, lock, "reading its subtitles")
}

// settle finishes the locked media's unfinished journal groups before the
// work named by doing, as settleMedia describes.
func (s *Service) settle(ctx context.Context, lock *fsjournal.MediaLock, doing string) error {
	j, err := s.sidecarJournal(ctx)
	if err != nil {
		return err
	}
	report, err := j.Settle(ctx, lock)
	var kept, removals []fsjournal.Problem
	for _, p := range report.Problems {
		switch p.Kind {
		case fsjournal.KindRemove, fsjournal.KindRemoveDir, fsjournal.KindRemoveSource:
			removals = append(removals, p)
		default:
			kept = append(kept, p)
		}
	}
	if len(removals) > 0 {
		s.logger.WarnContext(ctx, "an earlier change of the media kept files it was to remove", slog.Any("problems", problems(removals)))
	}
	if err = errors.Join(err, problems(kept)); err != nil {
		return fmt.Errorf("settle %s before %s: %w", lock.Media(), doing, err)
	}
	return nil
}

// runSidecarGroup runs the ops plan adds as one journal group over the
// root folders. Apply may stage or publish files before the commit, which
// is the point the change happened; a group that does not commit is rolled
// back, and rolledBack, when set, runs once that rollback finished. A
// cleanup the journal could not finish after the commit is logged and left
// to recovery; a file it refused to change in this group is reported. A
// refusal recovering an earlier group of the media is only logged.
func (s *Service) runSidecarGroup(ctx context.Context, lock *fsjournal.MediaLock, commit func(q *sqlc.Queries) error, plan func(*fsjournal.Journal, *fsjournal.Group) error, rolledBack func()) (err error) {
	j, err := s.sidecarJournal(ctx)
	if err != nil {
		return err
	}
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		report, cerr := g.Close(context.WithoutCancel(ctx))
		own := s.splitProblems(ctx, g, report.Problems)
		if rerr := errors.Join(cerr, problems(own)); rerr != nil {
			err = errors.Join(err, rerr)
		} else if rolledBack != nil {
			rolledBack()
		}
	}()
	if err := plan(j, g); err != nil {
		return err
	}
	if err := g.Intend(ctx); err != nil {
		return err
	}
	if err := g.Apply(ctx); err != nil {
		return err
	}
	if commit == nil {
		commit = func(*sqlc.Queries) error { return nil }
	}
	if err := g.Commit(ctx, commit); err != nil {
		return err
	}
	committed = true
	report, err := g.Finish(context.WithoutCancel(ctx))
	own := s.splitProblems(ctx, g, report.Problems)
	for _, p := range own {
		if !p.Retry {
			return errors.Join(err, fmt.Errorf("subtitle change committed but the journal kept a file: %s", p))
		}
	}
	if err = errors.Join(err, problems(own)); err != nil {
		s.logger.WarnContext(ctx, "subtitle change committed; finishing it on disk waits for recovery", slog.Any("error", err))
	}
	return nil
}

func problems(ps []fsjournal.Problem) error {
	var errs []error
	for _, p := range ps {
		errs = append(errs, errors.New(p.String()))
	}
	return errors.Join(errs...)
}
