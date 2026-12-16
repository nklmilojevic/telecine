package invariants

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// catalogFile is one movie_files or episode_files row resolved to a disk path.
type catalogFile struct {
	table string
	id    int64
	path  string
	size  int64
}

func (f catalogFile) subject() string {
	return fmt.Sprintf("%s/%d %s", f.table, f.id, f.path)
}

const catalogQuery = `
SELECT 'movie_files', mf.id, mf.path, mf.relative_path, mf.size, m.path
FROM movie_files mf JOIN movies m ON m.id = mf.movie_id
UNION ALL
SELECT 'episode_files', ef.id, ef.path, ef.relative_path, ef.size, s.path
FROM episode_files ef JOIN series s ON s.id = ef.series_id
ORDER BY 1, 2`

func loadCatalog(ctx context.Context, db *sql.DB) ([]catalogFile, error) {
	rows, err := db.QueryContext(ctx, catalogQuery)
	if err != nil {
		return nil, fmt.Errorf("list catalog files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []catalogFile
	for rows.Next() {
		var f catalogFile
		var rel, mediaPath string
		if err := rows.Scan(&f.table, &f.id, &f.path, &rel, &f.size, &mediaPath); err != nil {
			return nil, fmt.Errorf("scan catalog file: %w", err)
		}
		if f.path == "" {
			f.path = filepath.Join(mediaPath, filepath.FromSlash(rel))
		}
		f.path = filepath.Clean(f.path)
		out = append(out, f)
	}
	return out, rows.Err()
}

// checkCatalog reports I1: rows whose file is missing, is not a regular file,
// has a different size, or is claimed by another row too.
func checkCatalog(files []catalogFile) []Violation {
	var out []Violation
	owner := make(map[string]catalogFile, len(files))
	for _, f := range files {
		if prior, ok := owner[f.path]; ok {
			out = append(out, Violation{I1CatalogMatchesDisk, f.subject(), "file is also claimed by " + prior.subject()})
		}
		owner[f.path] = f

		info, err := os.Lstat(f.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			out = append(out, Violation{I1CatalogMatchesDisk, f.subject(), "file does not exist"})
		case err != nil:
			out = append(out, Violation{I1CatalogMatchesDisk, f.subject(), "cannot stat file: " + err.Error()})
		case !info.Mode().IsRegular():
			out = append(out, Violation{I1CatalogMatchesDisk, f.subject(), "not a regular file: " + info.Mode().Type().String()})
		case f.size > 0 && info.Size() != f.size:
			out = append(out, Violation{I1CatalogMatchesDisk, f.subject(), fmt.Sprintf("size is %d, catalog records %d", info.Size(), f.size)})
		}
	}
	return out
}
