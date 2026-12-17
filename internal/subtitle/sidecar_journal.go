package subtitle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Option configures a Service.
type Option func(*Service)

// WithFS sets the filesystem subtitle files are written and deleted on.
func WithFS(fsys fsjournal.FS) Option {
	return func(s *Service) { s.fs = fsys }
}

// writeSidecar publishes content at dest in one journal group of lock's
// media. The bytes go to a journal temp file in dest's folder, which a
// no-replace rename publishes; a subtitle already at dest is retired once
// the new one is in place. commit runs in the group's commit transaction.
func (s *Service) writeSidecar(ctx context.Context, lock *fsjournal.MediaLock, dest string, content []byte, commit func(q *sqlc.Queries) error) error {
	if strings.TrimSpace(dest) == "" {
		return ErrInvalidSubtitlePath
	}
	if err := ensureRegularOrMissingDestination(dest); err != nil {
		return err
	}
	return s.runSidecarGroup(ctx, lock, commit, func(j *fsjournal.Journal, g *fsjournal.Group) error {
		f, tmp, err := j.CreateTemp(filepath.Dir(dest), filepath.Base(dest))
		if err != nil {
			return fmt.Errorf("create temp subtitle file: %w", err)
		}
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
		// The destination is checked again: it may have changed while the
		// temp file was written.
		if err := ensureRegularOrMissingDestination(dest); err != nil {
			return err
		}
		g.Rename(tmp, dest)
		if _, err := os.Lstat(dest); err == nil {
			g.Retire(dest, dest)
		}
		return nil
	})
}

// removeSidecar deletes the subtitle at path once commit lands.
func (s *Service) removeSidecar(ctx context.Context, lock *fsjournal.MediaLock, path string, commit func(q *sqlc.Queries) error) error {
	// The removal runs after the commit; one the journal could not do would
	// leave the delete recorded and the subtitle in place.
	if reason, err := fsjournal.Unremovable(path, fsjournal.SameMount); err != nil {
		return fmt.Errorf("delete subtitle %q: %w", path, err)
	} else if reason != "" {
		return fmt.Errorf("refusing to delete subtitle %q: %s", path, reason)
	}
	return s.runSidecarGroup(ctx, lock, commit, func(_ *fsjournal.Journal, g *fsjournal.Group) error {
		g.Remove(path)
		return nil
	})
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

// settleMedia finishes the locked media's unfinished journal groups, such
// as a rename cut short, so the media's files are read where they are
// meant to be. A file the journal kept where it could not put it back is
// reported by the download whose settle found it, which writes nothing:
// the journal closes the kept op, so later settles report it no more.
func (s *Service) settleMedia(ctx context.Context, lock *fsjournal.MediaLock) error {
	j, err := s.sidecarJournal(ctx)
	if err != nil {
		return err
	}
	report, err := j.Settle(ctx, lock)
	if err = errors.Join(err, problems(report)); err != nil {
		return fmt.Errorf("settle %s before writing its subtitle: %w", lock.Media(), err)
	}
	return nil
}

// runSidecarGroup runs the ops plan adds as one journal group over the
// root folders: nothing changes before the commit, and the commit is the
// point the change happened. A cleanup the journal could not finish after
// the commit is logged and left to recovery; a file it refused to change
// is reported.
func (s *Service) runSidecarGroup(ctx context.Context, lock *fsjournal.MediaLock, commit func(q *sqlc.Queries) error, plan func(*fsjournal.Journal, *fsjournal.Group) error) (err error) {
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
		err = errors.Join(err, cerr, problems(report))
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
	for _, p := range report.Problems {
		if !p.Retry {
			return errors.Join(err, fmt.Errorf("subtitle change committed but the journal kept a file: %s", p))
		}
	}
	if err = errors.Join(err, problems(report)); err != nil {
		s.logger.WarnContext(ctx, "subtitle change committed; finishing it on disk waits for recovery", slog.Any("error", err))
	}
	return nil
}

func problems(report fsjournal.Report) error {
	var errs []error
	for _, p := range report.Problems {
		errs = append(errs, errors.New(p.String()))
	}
	return errors.Join(errs...)
}
