package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrMovieFileNotFound is returned when a requested movie file does not exist in the library.
var ErrMovieFileNotFound = errors.New("movie file not found in library")

// DeleteMovieFile forgets the movie file id and deletes its file, or moves
// it into the movie recycle bin when one is configured. The catalog row is
// deleted first, in the journal group's commit, so a crash never leaves a
// catalogued file missing; the file goes once that commit lands. A row
// whose file is already gone is only forgotten. The file must be below a
// root folder, the movie's own included, and one the service can remove.
func (s *Service) DeleteMovieFile(ctx context.Context, id int64) error {
	q := s.store.ReadQueries()
	row, err := q.GetMovieFile(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMovieFileNotFound
	}
	if err != nil {
		return fmt.Errorf("get movie file %d: %w", id, err)
	}
	lock, err := s.LockMovie(ctx, row.MovieID)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	// An interrupted move's source removal needs the file this removes.
	if err := s.SettleMovie(ctx, lock); err != nil {
		return err
	}
	// A move may have changed the path while this waited for the lock.
	if row, err = q.GetMovieFile(ctx, id); errors.Is(err, sql.ErrNoRows) {
		return ErrMovieFileNotFound
	} else if err != nil {
		return fmt.Errorf("get movie file %d: %w", id, err)
	}
	movie, err := q.GetMovie(ctx, row.MovieID)
	if err != nil {
		return fmt.Errorf("load movie %d: %w", row.MovieID, err)
	}
	if err := RefuseUnverifiedMovieFolder(ctx, q, movie.ID, movie.Path, row.Path); err != nil {
		return err
	}
	forget := func(q *sqlc.Queries) error {
		if err := q.DeleteMovieFile(ctx, row.ID); err != nil {
			return fmt.Errorf("delete movie file row %d: %w", row.ID, err)
		}
		return nil
	}
	if strings.TrimSpace(row.Path) == "" {
		return s.store.WithDurableTx(ctx, forget)
	}
	if _, err := os.Lstat(row.Path); errors.Is(err, fs.ErrNotExist) {
		return s.store.WithDurableTx(ctx, forget)
	} else if err != nil {
		return fmt.Errorf("delete movie file %q: %w", row.Path, err)
	}
	roots, err := s.movieFileRoots(ctx, row.MovieID)
	if err != nil {
		return err
	}
	// The recycle bin is a journal root too, but never one a file is
	// deleted from.
	if _, _, err := importer.EnsureContainedInAny(roots, row.Path); err != nil {
		return fmt.Errorf("delete movie file %q: %w", row.Path, err)
	}
	if reason, err := importer.Unremovable(row.Path); err != nil {
		return fmt.Errorf("delete movie file %q: %w", row.Path, err)
	} else if reason != "" {
		return fmt.Errorf("refusing to delete movie file %q: %s", row.Path, reason)
	}
	bin, err := movieRecycleBin(ctx, q)
	if err != nil {
		return err
	}
	var opts []fsjournal.OpOption
	if bin != "" {
		// The journal never creates a root; make the bin durable first.
		if err := importer.MkdirAllSynced(s.fs, bin); err != nil {
			return fmt.Errorf("create recycle bin: %w", err)
		}
		opts = append(opts, fsjournal.RecycleTo(bin))
		roots = append(roots, bin)
	}
	committed, err := runGroup(ctx, s.journal(roots...), lock, forget, func(g *fsjournal.Group) (func() error, error) {
		g.Remove(row.Path, opts...)
		return nil, nil
	})
	var catalogErr catalogError
	switch {
	case committed && errors.Is(err, errKept):
		return fmt.Errorf("forgot movie file %d but kept %q: %w", row.ID, row.Path, err)
	case committed:
		if err != nil {
			slog.WarnContext(ctx, "forgot the movie file; removing it waits for the movie's next change or startup",
				slog.Int64("movie_file_id", row.ID), slog.String("path", row.Path), slog.Any("error", err))
		}
		return nil
	case errors.As(err, &catalogErr) && !errors.Is(err, errRollbackUnresolved):
		return catalogErr.err
	default:
		return err
	}
}

// movieFileRoots returns the directories a file of the movie may be
// deleted from: the root folders, and the movie's own root folder, which
// stays valid after it is unregistered.
func (s *Service) movieFileRoots(ctx context.Context, movieID int64) ([]string, error) {
	roots, err := configuredRootFolders(ctx, s.store)
	if err != nil {
		return nil, err
	}
	movie, err := s.store.ReadQueries().GetMovie(ctx, movieID)
	if err != nil {
		return nil, fmt.Errorf("get movie %d: %w", movieID, err)
	}
	if strings.TrimSpace(movie.RootFolderPath) != "" {
		roots = append(roots, movie.RootFolderPath)
	}
	return roots, nil
}

// movieRecycleBin returns the movie recycle bin, "" when none is set. A
// relative bin is below the working directory, as imports have always
// taken it; it is joined without cleaning, so a parent step in it is
// still refused rather than resolved lexically.
func movieRecycleBin(ctx context.Context, q *sqlc.Queries) (string, error) {
	bin, err := importer.MovieRecycleBin(ctx, q)
	if err != nil || bin == "" || filepath.IsAbs(bin) {
		return bin, err
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve recycle bin %q: %w", bin, err)
	}
	return wd + string(filepath.Separator) + bin, nil
}
