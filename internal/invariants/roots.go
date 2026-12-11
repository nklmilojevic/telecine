package invariants

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// IsTransientName reports whether a file or directory name is one telecine
// creates only for the duration of an operation: temp copies, backups,
// staging and hold directories.
func IsTransientName(name string) bool {
	return strings.HasPrefix(name, ".telecine-") || strings.Contains(name, ".telecine.")
}

// rootScan is what a walk of the managed directories found.
type rootScan struct {
	roots     []string
	files     []string // every regular file, including those inside transient directories
	transient []string // outermost transient entries
}

func (r rootScan) insideTransient(p string) bool {
	for _, t := range r.transient {
		if strings.HasPrefix(p, t+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (r rootScan) leftovers() []Violation {
	out := make([]Violation, 0, len(r.transient))
	for _, p := range r.transient {
		out = append(out, Violation{I4RecoveryComplete, p, "transient file left under a managed root"})
	}
	return out
}

// configuredRoots returns the extra roots plus every root folder and recycle
// bin recorded in the database, cleaned and deduplicated.
func configuredRoots(ctx context.Context, db *sql.DB, extra []string) ([]string, error) {
	roots := slices.Clone(extra)
	rows, err := db.QueryContext(ctx, `SELECT path FROM root_folders`)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan root folder: %w", err)
		}
		roots = append(roots, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	bins, err := recycleBins(ctx, db)
	if err != nil {
		return nil, err
	}
	roots = append(roots, bins...)

	out := roots[:0]
	for _, r := range roots {
		if strings.TrimSpace(r) == "" {
			continue
		}
		out = append(out, filepath.Clean(r))
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func recycleBins(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT value_json FROM settings WHERE key IN ('mediamanagement', 'tv_mediamanagement')`)
	if err != nil {
		return nil, fmt.Errorf("read media management settings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan media management settings: %w", err)
		}
		var mm struct {
			RecycleBinPath *string `json:"recycleBinPath"`
			RecycleBin     *string `json:"recycleBin"`
		}
		if json.Unmarshal([]byte(raw), &mm) != nil {
			continue
		}
		for _, p := range []*string{mm.RecycleBinPath, mm.RecycleBin} {
			if p != nil && strings.TrimSpace(*p) != "" {
				out = append(out, strings.TrimSpace(*p))
			}
		}
	}
	return out, rows.Err()
}

func scanRoots(ctx context.Context, db *sql.DB, extra []string) (rootScan, error) {
	roots, err := configuredRoots(ctx, db, extra)
	if err != nil {
		return rootScan{}, err
	}
	scan := rootScan{roots: roots}
	seen := make(map[string]struct{})
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p == root && errors.Is(err, fs.ErrNotExist) {
					return fs.SkipDir
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, dup := seen[p]; dup {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			seen[p] = struct{}{}
			if p != root && IsTransientName(d.Name()) && !scan.insideTransient(p) {
				scan.transient = append(scan.transient, p)
			}
			if d.Type().IsRegular() {
				scan.files = append(scan.files, p)
			}
			return nil
		})
		if err != nil {
			return rootScan{}, fmt.Errorf("scan root %q: %w", root, err)
		}
	}
	return scan, nil
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
