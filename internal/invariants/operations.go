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

	"github.com/nklmilojevic/telecine/internal/importer"
)

// Legacy stores for unfinished file operations, which an upgraded database
// may still hold; the journal's own are the file_ops rows still in intent
// or applied.
const (
	pendingCleanupPrefix   = "importer:pending_cleanup:"
	pendingMovieMovePrefix = "pending_movie_move:"
	pendingSidecarsPrefix  = "tv:pending_sidecars:"
)

type pendingCleanup struct {
	key  string
	id   string
	kind string
	path string
	keep string
	// keepIdentity is the keeper's recorded identity, nil when none was recorded.
	keepIdentity json.RawMessage
	// identity is the recorded identity of the file the action removes.
	identity json.RawMessage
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
	if err := rows.Err(); err != nil {
		return ops, err
	}
	return ops, loadOpenJournalOps(ctx, db, ops.open)
}

// loadOpenJournalOps adds every journal operation recovery has not finished
// or rolled back, keyed by its id.
func loadOpenJournalOps(ctx context.Context, db *sql.DB, open map[string]string) error {
	rows, err := db.QueryContext(ctx, `SELECT id, group_id, kind, status, src, dst FROM file_ops WHERE status IN ('intent', 'applied') ORDER BY id`)
	if err != nil {
		return fmt.Errorf("list open journal operations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id                            int64
			group, kind, status, src, dst string
		)
		if err := rows.Scan(&id, &group, &kind, &status, &src, &dst); err != nil {
			return fmt.Errorf("scan open journal operation: %w", err)
		}
		open[fmt.Sprintf("file_ops %d %s", id, kind)] = fmt.Sprintf("journal operation of group %s still %s: %q -> %q", group, status, src, dst)
	}
	return rows.Err()
}

func decodePendingCleanup(key, raw string) ([]pendingCleanup, error) {
	var actions []struct {
		ID           string          `json:"id"`
		Kind         string          `json:"kind"`
		Path         string          `json:"path"`
		KeepPath     string          `json:"keepPath"`
		KeepIdentity json.RawMessage `json:"keepIdentity"`
		Identity     json.RawMessage `json:"identity"`
	}
	if err := json.Unmarshal([]byte(raw), &actions); err != nil {
		return nil, fmt.Errorf("undecodable pending cleanup: %v", err)
	}
	out := make([]pendingCleanup, 0, len(actions))
	for _, a := range actions {
		pc := pendingCleanup{key: key, id: a.ID, kind: a.Kind, path: a.Path, keep: a.KeepPath}
		if len(a.KeepIdentity) > 0 && string(a.KeepIdentity) != "null" {
			pc.keepIdentity = a.KeepIdentity
		}
		if len(a.Identity) > 0 && string(a.Identity) != "null" {
			pc.identity = a.Identity
		}
		out = append(out, pc)
	}
	return out, nil
}

// checkPendingCleanupKeepers reports I2 for cleanup actions whose destructive
// step already happened: the file they name is gone and not parked in its
// source hold, so the file kept in its place must match its recorded identity.
func checkPendingCleanupKeepers(ctx context.Context, actions []pendingCleanup) []Violation {
	var out []Violation
	for _, a := range actions {
		if a.path == "" || a.keep == "" {
			continue
		}
		if exists(a.path) || (a.id != "" && exists(importer.SourceHoldPath(a.id, a.path))) {
			continue
		}
		// A replace journals its backup before moving the old file there; until
		// it does, the old file is still at the keeper path and nothing is gone.
		if a.identity != nil {
			if still, err := importer.MatchesRecordedIdentity(ctx, a.keep, a.identity); err == nil && still {
				continue
			}
		}
		subject := a.key + " " + a.path
		if a.keepIdentity == nil {
			out = append(out, Violation{I2VerifiedKeeper, subject, fmt.Sprintf("%s file removed but its keeper %q has no recorded identity", a.kind, a.keep)})
			continue
		}
		ok, err := importer.MatchesRecordedIdentity(ctx, a.keep, a.keepIdentity)
		switch {
		case err != nil:
			out = append(out, Violation{I2VerifiedKeeper, subject, fmt.Sprintf("%s file removed but its keeper %q cannot be verified: %v", a.kind, a.keep, err)})
		case !ok:
			out = append(out, Violation{I2VerifiedKeeper, subject, fmt.Sprintf("%s file removed but its keeper %q does not match its recorded identity", a.kind, a.keep)})
		}
	}
	return out
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return !errors.Is(err, fs.ErrNotExist)
}
