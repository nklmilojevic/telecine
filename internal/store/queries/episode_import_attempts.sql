-- name: CreateEpisodeImportAttempt :one
INSERT INTO episode_import_attempts (client_id, download_id, generation, series_id, plan_json, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (client_id, download_id, generation, series_id) DO NOTHING
RETURNING *;

-- name: GetEpisodeImportAttempt :one
SELECT * FROM episode_import_attempts
WHERE client_id = ? AND download_id = ? AND generation = ? AND series_id = ?;

-- name: CreateEpisodeImportCommit :exec
INSERT INTO episode_import_commits (attempt_id, source_path, episode_file_id, video_json)
VALUES (?, ?, ?, ?);

-- name: GetEpisodeImportCommit :one
SELECT * FROM episode_import_commits WHERE attempt_id = ? AND source_path = ?;

-- name: ListEpisodeImportCommits :many
SELECT * FROM episode_import_commits WHERE attempt_id = ? ORDER BY source_path;

-- name: CompleteEpisodeImportAttempt :exec
UPDATE episode_import_attempts SET completed_at = ?
WHERE id = ? AND completed_at IS NULL;

-- name: ListEpisodeImportAttemptsForDownload :many
SELECT generation, created_at FROM episode_import_attempts
WHERE client_id = ? AND download_id = ? AND series_id = ?;

-- name: UpdateEpisodeImportAttemptPlan :exec
UPDATE episode_import_attempts SET plan_json = ? WHERE id = ?;

-- name: HasEpisodeImportAttemptForDownloadID :one
SELECT EXISTS (SELECT 1 FROM episode_import_attempts WHERE client_id = ? AND download_id = ?);

-- name: HasEpisodeImportAttemptForGeneration :one
SELECT EXISTS (SELECT 1 FROM episode_import_attempts WHERE client_id = ? AND download_id = ? AND generation = ?);
