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

// CheckRemovals reports I3 for removals with no proof of a complete import of
// the same client generation, and I6 for removals of an unknown generation.
// The proof is checked against live state: the imported files must be in the
// catalog and on disk, and no cleanup for the download may be pending. Call it
// at the moment of removal; later upgrades, deletions or a reused download id
// legitimately change that state without retracting a removal that was proven.
func CheckRemovals(ctx context.Context, db *sql.DB, removals []ClientRemoval) ([]Violation, error) {
	var out []Violation
	for _, r := range removals {
		id := strings.ToUpper(strings.TrimSpace(r.DownloadID))
		subject := fmt.Sprintf("client %d download %s", r.ClientID, id)
		if r.Generation == "" {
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
			out = append(out, Violation{I3RemovalProof, subject, "removed from the client without a complete import of generation " + r.Generation})
		}
	}
	sortViolations(out)
	return out, nil
}

// sameGeneration compares generations as the times they name, so a record
// written with another RFC 3339 precision still matches.
func sameGeneration(recorded, gen string) bool {
	a, errA := time.Parse(time.RFC3339Nano, recorded)
	b, errB := time.Parse(time.RFC3339Nano, gen)
	return errA == nil && errB == nil && a.Equal(b)
}

// movieRemovalProven: a completion marker for this generation, a catalogued
// file for its movie that is on disk, and no cleanup pending for the download.
func movieRemovalProven(ctx context.Context, db *sql.DB, clientID int64, downloadID, gen string) (bool, error) {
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
		ClientID      int64  `json:"clientId"`
		MovieID       int64  `json:"movieId"`
		DownloadID    string `json:"downloadId"`
		ItemTimestamp string `json:"itemTimestamp"`
	}
	// An undecodable marker, or one whose payload names another client or
	// download than its key (the scheduler rejects those too), proves nothing.
	decoded := json.Unmarshal([]byte(raw), &marker) == nil
	if !decoded || marker.MovieID <= 0 || marker.ClientID != clientID ||
		!strings.EqualFold(strings.TrimSpace(marker.DownloadID), downloadID) || !sameGeneration(marker.ItemTimestamp, gen) {
		return false, nil
	}
	files, err := liveCatalogFiles(ctx, db, "movie_files", `SELECT id FROM movie_files WHERE movie_id = ?`, marker.MovieID)
	if err != nil || files == 0 {
		return false, err
	}
	pending, err := cleanupPendingFor(ctx, db, fmt.Sprintf("importer:pending_cleanup:movie:%d", marker.MovieID), downloadID)
	return !pending, err
}

// episodeRemovalProven: a completed import attempt for this generation in
// which every planned video has a commit whose episode file is catalogued,
// on disk and linked to every episode the plan recorded for that video, with
// no cleanup pending for the download.
func episodeRemovalProven(ctx context.Context, db *sql.DB, clientID int64, downloadID, gen string) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, generation, plan_json, series_id FROM episode_import_attempts
WHERE client_id = ? AND download_id = ? AND completed_at IS NOT NULL`, clientID, downloadID)
	if err != nil {
		return false, fmt.Errorf("list import attempts for %s: %w", downloadID, err)
	}
	type attempt struct {
		id, series int64
		plan       string
	}
	var candidates []attempt
	for rows.Next() {
		var a attempt
		var g string
		if err := rows.Scan(&a.id, &g, &a.plan, &a.series); err != nil {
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
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		pending, err := cleanupPendingFor(ctx, db, fmt.Sprintf("importer:pending_cleanup:series:%d", a.series), downloadID)
		if err != nil || !pending {
			return !pending, err
		}
	}
	return false, nil
}

func attemptFullyCommitted(ctx context.Context, db *sql.DB, attemptID int64, planJSON string) (bool, error) {
	var plan struct {
		Videos map[string][]int64 `json:"videos"`
	}
	// An undecodable plan proves nothing.
	decoded := json.Unmarshal([]byte(planJSON), &plan) == nil
	if !decoded || len(plan.Videos) == 0 {
		return false, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT source_path, episode_file_id FROM episode_import_commits WHERE attempt_id = ?`, attemptID)
	if err != nil {
		return false, fmt.Errorf("list import commits for attempt %d: %w", attemptID, err)
	}
	committed := make(map[string]int64)
	for rows.Next() {
		var src string
		var fileID int64
		if err := rows.Scan(&src, &fileID); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan import commit: %w", err)
		}
		committed[filepath.Clean(src)] = fileID
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for src, episodeIDs := range plan.Videos {
		fileID, ok := committed[filepath.Clean(src)]
		if !ok || len(episodeIDs) == 0 {
			return false, nil
		}
		live, err := liveCatalogFiles(ctx, db, "episode_files", `SELECT id FROM episode_files WHERE id = ?`, fileID)
		if err != nil || live == 0 {
			return false, err
		}
		for _, episodeID := range episodeIDs {
			var linked bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM episodes WHERE id = ? AND episode_file_id = ?)`, episodeID, fileID).Scan(&linked); err != nil {
				return false, fmt.Errorf("check episode %d link: %w", episodeID, err)
			}
			if !linked {
				return false, nil
			}
		}
	}
	return true, nil
}

// liveCatalogFiles counts the catalog rows of table selected by query (which
// returns ids) whose file is on disk as a regular file with the recorded size.
func liveCatalogFiles(ctx context.Context, db *sql.DB, table, query string, arg int64) (int, error) {
	ids := make(map[int64]struct{})
	rows, err := db.QueryContext(ctx, query, arg)
	if err != nil {
		return 0, fmt.Errorf("select %s: %w", table, err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids[id] = struct{}{}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ids) == 0 {
		return 0, err
	}
	catalog, err := loadCatalog(ctx, db)
	if err != nil {
		return 0, err
	}
	live := 0
	for _, f := range catalog {
		if _, ok := ids[f.id]; ok && f.table == table && len(checkCatalog([]catalogFile{f})) == 0 {
			live++
		}
	}
	return live, nil
}

// cleanupPendingFor reports whether the pending cleanup stored under key has
// an action for downloadID.
func cleanupPendingFor(ctx context.Context, db *sql.DB, key, downloadID string) (bool, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value_json FROM settings WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read pending cleanup %s: %w", key, err)
	}
	var actions []struct {
		DownloadID string `json:"downloadId"`
	}
	// Undecodable cleanup state counts as pending: it may name the download.
	if decoded := json.Unmarshal([]byte(raw), &actions) == nil; !decoded {
		return true, nil
	}
	for _, a := range actions {
		if strings.EqualFold(strings.TrimSpace(a.DownloadID), downloadID) {
			return true, nil
		}
	}
	return false, nil
}
