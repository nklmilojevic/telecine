package invariants

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// Snapshot is the lifecycle-relevant state of the database and the managed
// roots at one moment. Two snapshots around a recovery run show whether that
// run changed anything (I5).
type Snapshot struct {
	Files map[string]string
	Rows  map[string]string
}

// snapshotQueries select the rows recovery may touch. Metadata cache entries
// other than lifecycle markers are fetched data and are left out.
var snapshotQueries = map[string]string{
	"movie_files":   `SELECT * FROM movie_files ORDER BY id`,
	"episode_files": `SELECT * FROM episode_files ORDER BY id`,
	"episodes":      `SELECT id, episode_file_id FROM episodes ORDER BY id`,
	"movies":        `SELECT id, path FROM movies ORDER BY id`,
	"series":        `SELECT id, path FROM series ORDER BY id`,
	"settings": `SELECT * FROM settings
WHERE key LIKE 'importer:pending_cleanup:%' OR key LIKE 'pending_movie_move:%'
ORDER BY key`,
	"history":                 `SELECT * FROM history ORDER BY id`,
	"episode_import_attempts": `SELECT * FROM episode_import_attempts ORDER BY id`,
	"episode_import_commits":  `SELECT * FROM episode_import_commits ORDER BY attempt_id, source_path`,
	"metadata_cache": `SELECT cache_key, payload_json FROM metadata_cache
WHERE cache_key LIKE 'movie:download_%' OR cache_key LIKE 'tv:download_%' OR cache_key LIKE 'tv:pending_%'
ORDER BY cache_key`,
}

// TakeSnapshot records the lifecycle tables and every entry under the roots
// (the extra roots plus those configured in the database).
func TakeSnapshot(ctx context.Context, db *sql.DB, extraRoots []string) (Snapshot, error) {
	s := Snapshot{Files: make(map[string]string), Rows: make(map[string]string)}
	for table, q := range snapshotQueries {
		rows, err := dumpRows(ctx, db, q)
		if err != nil {
			return Snapshot{}, fmt.Errorf("snapshot %s: %w", table, err)
		}
		for _, r := range rows {
			sum := sha256.Sum256([]byte(r))
			s.Rows[table+" "+hex.EncodeToString(sum[:8])] = r
		}
	}
	roots, err := configuredRoots(ctx, db, extraRoots)
	if err != nil {
		return Snapshot{}, err
	}
	for _, root := range roots {
		if err := walkEntries(root, func(p string, info fs.FileInfo) error {
			d, err := describeEntry(p, info)
			s.Files[p] = d
			return err
		}); err != nil {
			return Snapshot{}, err
		}
	}
	return s, nil
}

// Diff reports every difference between two snapshots as an I5 violation.
func Diff(before, after Snapshot) []Violation {
	var out []Violation
	diffMaps := func(kind string, a, b map[string]string) {
		keys := slices.Sorted(maps.Keys(a))
		for k := range b {
			if _, ok := a[k]; !ok {
				keys = append(keys, k)
			}
		}
		for _, k := range keys {
			av, aok := a[k]
			bv, bok := b[k]
			switch {
			case !bok:
				out = append(out, Violation{I5RecoveryIdempotent, k, kind + " removed by a repeated recovery: " + av})
			case !aok:
				out = append(out, Violation{I5RecoveryIdempotent, k, kind + " added by a repeated recovery: " + bv})
			case av != bv:
				out = append(out, Violation{I5RecoveryIdempotent, k, fmt.Sprintf("%s changed by a repeated recovery: %s -> %s", kind, av, bv)})
			}
		}
	}
	diffMaps("file", before.Files, after.Files)
	diffMaps("row", before.Rows, after.Rows)
	// Rows are keyed by a digest of their content, so a changed row shows as
	// one removed and one added. Only lifecycle rows are snapshotted, so the
	// details carry no host settings or credentials.
	sortViolations(out)
	return out
}

func dumpRows(ctx context.Context, db *sql.DB, q string) ([]string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		var b strings.Builder
		for i, c := range cols {
			if i > 0 {
				b.WriteString(" ")
			}
			v := vals[i]
			if bs, ok := v.([]byte); ok {
				v = string(bs)
			}
			fmt.Fprintf(&b, "%s=%v", c, v)
		}
		out = append(out, b.String())
	}
	return out, rows.Err()
}

// describeEntry records what a repeated recovery must not change. A
// directory's size and times follow its entries, so only its presence counts.
func describeEntry(p string, info fs.FileInfo) (string, error) {
	if info.IsDir() {
		return "directory mode=" + info.Mode().Perm().String(), nil
	}
	d := fmt.Sprintf("%s mode=%s size=%d mtime=%d", info.Mode().Type(), info.Mode().Perm(), info.Size(), info.ModTime().UnixNano())
	if !info.Mode().IsRegular() {
		return d, nil
	}
	sum, err := hashFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return d + " (vanished)", nil
	}
	if err != nil {
		return "", err
	}
	return d + " sha256=" + sum, nil
}

// walkEntries calls fn for every entry below root, skipping a missing root.
func walkEntries(root string, fn func(string, fs.FileInfo) error) error {
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipDir
			}
			return err
		}
		if p == root {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return fn(p, info)
	})
	if err != nil {
		return fmt.Errorf("walk %q: %w", root, err)
	}
	return nil
}
