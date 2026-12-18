package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/radarrimport/sqlitesnap"
	"github.com/nklmilojevic/telecine/internal/sqliteuri"
)

// HasQualityProfileInFile reports whether the database at dbPath has a
// quality profile for mediaType, as Open would find it after migrating. It
// reads the file without creating or migrating it; a missing file has none.
func HasQualityProfileInFile(ctx context.Context, dbPath string, mediaType domain.MediaType) (bool, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(absPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	// SQLite keeps the sidecars of a symlinked database beside the file
	// the link names, so they are looked for there.
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}
	// SQLite opens a WAL database's -shm even read-only, so the file is
	// read through a VFS that refuses to create its sidecars. An offline
	// WAL database that cannot be read that way is read in place while
	// locked if its WAL holds nothing, else from a private copy.
	db, guard, unregister, err := sqlitesnap.OpenLiveReadOnly(absPath)
	if err != nil {
		return false, err
	}
	has, err := hasQualityProfileIn(ctx, db, mediaType)
	_ = db.Close()
	unregister()
	if err == nil || !guard.WasSidecarBlocked() {
		return has, err
	}
	if has, ok, err := hasQualityProfileInCheckpointed(ctx, absPath, mediaType); ok || err != nil {
		return has, err
	}
	tmpDir, err := os.MkdirTemp("", "telecine-profile-probe-*")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }() //nolint:forbidigo // the probe's own temp dir
	copyPath := filepath.Join(tmpDir, "telecine.db")
	if err := sqlitesnap.SnapshotConsistent(ctx, absPath, copyPath); err != nil {
		return false, err
	}
	copyDB, err := sql.Open("sqlite", buildSQLiteDSN(copyPath, false))
	if err != nil {
		return false, err
	}
	defer func() { _ = copyDB.Close() }()
	return hasQualityProfileIn(ctx, copyDB, mediaType)
}

// hasQualityProfileInCheckpointed reads an offline database whose WAL is
// absent or empty in place, under SQLite's exclusive lock, as immutable:
// its main file then holds all of it. ok is false when it is not offline
// or its WAL holds frames.
func hasQualityProfileInCheckpointed(ctx context.Context, absPath string, mediaType domain.MediaType) (has, ok bool, err error) {
	lock, err := sqlitesnap.OpenAndLockSource(absPath)
	if err != nil {
		return false, false, nil
	}
	defer func() { _ = lock.Close() }()
	for _, sidecar := range []string{absPath + "-wal", absPath + "-shm"} {
		if fi, err := os.Stat(sidecar); err == nil && fi.Size() > 0 {
			return false, false, nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, false, err
		}
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("immutable", "1")
	q.Add("_pragma", "query_only(1)")
	db, err := sql.Open("sqlite", sqliteuri.File(absPath, q))
	if err != nil {
		return false, false, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	has, err = hasQualityProfileIn(ctx, db, mediaType)
	return has, err == nil, err
}

func hasQualityProfileIn(ctx context.Context, db *sql.DB, mediaType domain.MediaType) (bool, error) {
	hasTable := func(name string) (bool, error) {
		var ok bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ? COLLATE NOCASE)`, name).Scan(&ok)
		return ok, err
	}
	profiles, err := hasTable("quality_profiles")
	if err != nil || !profiles {
		return false, err
	}
	var scoped bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('quality_profiles') WHERE name = 'media_type')`).Scan(&scoped); err != nil {
		return false, err
	}
	var query string
	args := []any{}
	switch {
	case scoped:
		query = `SELECT EXISTS(SELECT 1 FROM quality_profiles WHERE media_type = ?)`
		args = append(args, string(mediaType))
	default:
		// Before profiles were scoped, migration 004 scopes to series the
		// profiles that only series use, and the rest to movies.
		series, err := hasTable("series")
		if err != nil {
			return false, err
		}
		switch {
		case !series && mediaType == domain.MediaTypeSeries:
			return false, nil
		case !series:
			query = `SELECT EXISTS(SELECT 1 FROM quality_profiles)`
		case mediaType == domain.MediaTypeSeries:
			query = `SELECT EXISTS(SELECT 1 FROM quality_profiles WHERE id IN (SELECT quality_profile_id FROM series) AND id NOT IN (SELECT quality_profile_id FROM movies))`
		default:
			query = `SELECT EXISTS(SELECT 1 FROM quality_profiles WHERE id NOT IN (SELECT quality_profile_id FROM series) OR id IN (SELECT quality_profile_id FROM movies))`
		}
	}
	var has bool
	if err := db.QueryRowContext(ctx, query, args...).Scan(&has); err != nil {
		return false, fmt.Errorf("read %s quality profiles: %w", mediaType, err)
	}
	return has, nil
}
