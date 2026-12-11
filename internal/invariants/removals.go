package invariants

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const movieCompletePrefix = "movie:download_import_complete:"

// checkRemovals reports I3 for removals with no proof of a complete import of
// the same client generation, and I6 for removals of an unknown generation.
func checkRemovals(ctx context.Context, db *sql.DB, removals []ClientRemoval) ([]Violation, error) {
	var out []Violation
	for _, r := range removals {
		id := strings.ToUpper(strings.TrimSpace(r.DownloadID))
		subject := fmt.Sprintf("client %d download %s", r.ClientID, id)
		if r.Generation.IsZero() {
			out = append(out, Violation{I6AmbiguityKeeps, subject, "removed from the client although its generation is unknown"})
			continue
		}
		movie, err := movieRemovalProven(ctx, db, r.ClientID, id, r.Generation)
		if err != nil {
			return nil, err
		}
		if movie {
			continue
		}
		tv, err := episodeRemovalProven(ctx, db, r.ClientID, id, r.Generation)
		if err != nil {
			return nil, err
		}
		if !tv {
			out = append(out, Violation{I3RemovalProof, subject, "removed from the client without a complete import of generation " + r.Generation.UTC().Format(time.RFC3339Nano)})
		}
	}
	return out, nil
}

func sameGeneration(recorded string, gen time.Time) bool {
	t, err := time.Parse(time.RFC3339Nano, recorded)
	return err == nil && t.Equal(gen)
}

// movieRemovalProven: a completion marker for this generation and a catalogued file for its movie.
func movieRemovalProven(ctx context.Context, db *sql.DB, clientID int64, downloadID string, gen time.Time) (bool, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT payload_json FROM metadata_cache WHERE cache_key = ?`,
		fmt.Sprintf("%s%d:%s", movieCompletePrefix, clientID, downloadID)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read movie completion for %s: %w", downloadID, err)
	}
	var marker struct {
		MovieID       int64  `json:"movieId"`
		ItemTimestamp string `json:"itemTimestamp"`
	}
	// An undecodable marker proves nothing.
	decoded := json.Unmarshal([]byte(raw), &marker) == nil
	if !decoded || !sameGeneration(marker.ItemTimestamp, gen) {
		return false, nil
	}
	var files int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM movie_files WHERE movie_id = ?`, marker.MovieID).Scan(&files); err != nil {
		return false, fmt.Errorf("count movie files for %d: %w", marker.MovieID, err)
	}
	return files > 0, nil
}

// episodeRemovalProven: a completed import attempt for this generation in
// which every planned video has a commit whose episode file still exists.
func episodeRemovalProven(ctx context.Context, db *sql.DB, clientID int64, downloadID string, gen time.Time) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, generation, plan_json FROM episode_import_attempts
WHERE client_id = ? AND download_id = ? AND completed_at IS NOT NULL`, clientID, downloadID)
	if err != nil {
		return false, fmt.Errorf("list import attempts for %s: %w", downloadID, err)
	}
	type attempt struct {
		id   int64
		plan string
	}
	var candidates []attempt
	for rows.Next() {
		var a attempt
		var g string
		if err := rows.Scan(&a.id, &g, &a.plan); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan import attempt: %w", err)
		}
		if sameGeneration(g, gen) {
			candidates = append(candidates, a)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for _, a := range candidates {
		ok, err := attemptFullyCommitted(ctx, db, a.id, a.plan)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

func attemptFullyCommitted(ctx context.Context, db *sql.DB, attemptID int64, planJSON string) (bool, error) {
	var plan struct {
		Videos map[string][]int64 `json:"videos"`
	}
	if json.Unmarshal([]byte(planJSON), &plan) != nil || len(plan.Videos) == 0 {
		return false, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT c.source_path FROM episode_import_commits c
JOIN episode_files f ON f.id = c.episode_file_id WHERE c.attempt_id = ?`, attemptID)
	if err != nil {
		return false, fmt.Errorf("list import commits for attempt %d: %w", attemptID, err)
	}
	defer func() { _ = rows.Close() }()
	committed := make(map[string]struct{})
	for rows.Next() {
		var src string
		if err := rows.Scan(&src); err != nil {
			return false, fmt.Errorf("scan import commit: %w", err)
		}
		committed[filepath.Clean(src)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for src := range plan.Videos {
		if _, ok := committed[filepath.Clean(src)]; !ok {
			return false, nil
		}
	}
	return true, nil
}
