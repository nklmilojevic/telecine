package invariants

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// Today's stores for unfinished file operations. Phase 4 moves all of them
// into file_ops.
const (
	pendingCleanupPrefix   = "importer:pending_cleanup:"
	pendingMovieMovePrefix = "pending_movie_move:"
	pendingSidecarsPrefix  = "tv:pending_sidecars:"
)

type pendingCleanup struct {
	key  string
	kind string
	path string
	keep string
	// keepSize is the keeper's recorded size, or -1 when none was recorded.
	keepSize int64
}

type openOperations struct {
	cleanups []pendingCleanup
	// open maps a setting or cache key to a description of what is unfinished.
	open map[string]string
}

func (o openOperations) violations() []Violation {
	out := make([]Violation, 0, len(o.open))
	for key, what := range o.open {
		out = append(out, Violation{I4RecoveryComplete, key, what})
	}
	return out
}

func loadOpenOperations(ctx context.Context, db *sql.DB) (openOperations, error) {
	ops := openOperations{open: make(map[string]string)}
	rows, err := db.QueryContext(ctx, `
SELECT key, value_json FROM settings WHERE key LIKE 'importer:pending_cleanup:%' OR key LIKE 'pending_movie_move:%'
UNION ALL
SELECT cache_key, payload_json FROM metadata_cache WHERE cache_key LIKE 'tv:pending_sidecars:%'`)
	if err != nil {
		return ops, fmt.Errorf("list open file operations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return ops, fmt.Errorf("scan open file operation: %w", err)
		}
		switch {
		case strings.HasPrefix(key, pendingCleanupPrefix):
			actions, err := decodePendingCleanup(key, raw)
			if err != nil {
				ops.open[key] = err.Error()
				continue
			}
			if len(actions) > 0 {
				ops.open[key] = fmt.Sprintf("%d pending cleanup action(s)", len(actions))
				ops.cleanups = append(ops.cleanups, actions...)
			}
		case strings.HasPrefix(key, pendingMovieMovePrefix):
			ops.open[key] = "unfinished movie folder move"
		case strings.HasPrefix(key, pendingSidecarsPrefix):
			if strings.TrimSpace(raw) != "" && raw != "[]" && raw != "null" {
				ops.open[key] = "unfinished sidecar transfer"
			}
		}
	}
	return ops, rows.Err()
}

func decodePendingCleanup(key, raw string) ([]pendingCleanup, error) {
	var actions []struct {
		Kind         string `json:"kind"`
		Path         string `json:"path"`
		KeepPath     string `json:"keepPath"`
		KeepIdentity *struct {
			Size int64 `json:"size"`
		} `json:"keepIdentity"`
	}
	if err := json.Unmarshal([]byte(raw), &actions); err != nil {
		return nil, fmt.Errorf("undecodable pending cleanup: %v", err)
	}
	out := make([]pendingCleanup, 0, len(actions))
	for _, a := range actions {
		pc := pendingCleanup{key: key, kind: a.Kind, path: a.Path, keep: a.KeepPath, keepSize: -1}
		if a.KeepIdentity != nil {
			pc.keepSize = a.KeepIdentity.Size
		}
		out = append(out, pc)
	}
	return out, nil
}

// checkPendingCleanupKeepers reports I2 for cleanup actions whose destructive
// step already happened: the file they name is gone, so the file kept in its
// place must be there with its recorded size.
func checkPendingCleanupKeepers(actions []pendingCleanup) []Violation {
	var out []Violation
	for _, a := range actions {
		if a.path == "" || a.keep == "" {
			continue
		}
		if _, err := os.Lstat(a.path); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		subject := a.key + " " + a.path
		info, err := os.Stat(a.keep)
		switch {
		case err != nil:
			out = append(out, Violation{I2VerifiedKeeper, subject, fmt.Sprintf("%s file removed but its keeper %q is unavailable: %v", a.kind, a.keep, err)})
		case a.keepSize >= 0 && info.Size() != a.keepSize:
			out = append(out, Violation{I2VerifiedKeeper, subject, fmt.Sprintf("%s file removed but its keeper %q has size %d, recorded %d", a.kind, a.keep, info.Size(), a.keepSize)})
		}
	}
	return out
}
