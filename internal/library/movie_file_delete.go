package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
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
// whose file is already gone is only forgotten.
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

	j, bin, err := s.movieJournal(ctx)
	if err != nil {
		return err
	}
	var opts []fsjournal.OpOption
	if bin != "" {
		opts = append(opts, fsjournal.RecycleTo(bin))
	}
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
	if bin != "" {
		// The journal never creates a root; make the bin durable first.
		if err := importer.MkdirAllSynced(s.fs, bin); err != nil {
			return fmt.Errorf("create recycle bin: %w", err)
		}
	}
	committed, err := runGroup(ctx, j, lock, forget, func(g *fsjournal.Group) (func() error, error) {
		g.Remove(row.Path, opts...)
		return nil, nil
	})
	var catalogErr catalogError
	switch {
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
