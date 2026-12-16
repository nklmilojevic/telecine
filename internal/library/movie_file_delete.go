package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	roots, err := s.movieFileRoots(ctx, movie, row.Path)
	if err != nil {
		return err
	}
	bin := func() (string, error) { return recycleBin(importer.MovieRecycleBin(ctx, q)) }
	return deletion{st: s.store, fs: s.fs, clock: s.nowFn, lock: lock, roots: roots, bin: bin, media: movie.Path, target: absPath(row.Path), commit: forget}.run(ctx)
}

// movieFileRoots returns the directories path, a file of movie, may be
// deleted from: the root folders, and the movie's own root folder, which
// stays valid after it is unregistered. A file below none of them may
// still be deleted from the movie's own folder, where an import that
// named its folder outside every root put it.
func (s *Service) movieFileRoots(ctx context.Context, movie sqlc.Movie, path string) ([]string, error) {
	roots, err := configuredRootFolders(ctx, s.store)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(movie.RootFolderPath) != "" {
		roots = append(roots, movie.RootFolderPath)
	}
	if _, _, err := importer.EnsureContainedInAny(roots, absPath(path)); errors.Is(err, importer.ErrPathOutsideAllowedRoot) && filepath.IsAbs(movie.Path) {
		roots = append(roots, movie.Path)
	}
	return roots, nil
}

// absPath returns path as an absolute path, relative to the working
// directory, as the importer stores a relative path it was given. It is not
// cleaned, so a parent step is still refused.
func absPath(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	wd, err := os.Getwd()
	if err != nil {
		return path
	}
	return wd + string(filepath.Separator) + path
}
