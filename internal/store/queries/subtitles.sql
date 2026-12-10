-- Subtitle Profiles

-- name: CreateSubtitleProfile :one
INSERT INTO subtitle_profiles (
    name, items_json, cutoff_code2, must_contain_json, must_not_contain_json
) VALUES (?, ?, ?, ?, ?)
RETURNING *;

-- name: GetSubtitleProfile :one
SELECT * FROM subtitle_profiles WHERE id = ?;

-- name: GetSubtitleProfileByName :one
SELECT * FROM subtitle_profiles WHERE name = ?;

-- name: ListSubtitleProfiles :many
SELECT * FROM subtitle_profiles ORDER BY id;

-- name: UpdateSubtitleProfile :one
UPDATE subtitle_profiles
SET name = ?, items_json = ?, cutoff_code2 = ?, must_contain_json = ?, must_not_contain_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteSubtitleProfile :exec
DELETE FROM subtitle_profiles WHERE id = ?;

-- Subtitle Providers

-- name: UpsertSubtitleProvider :one
INSERT INTO subtitle_providers (kind, name, enabled, priority, settings_json)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(kind) DO UPDATE SET
    name = excluded.name,
    enabled = excluded.enabled,
    priority = excluded.priority,
    settings_json = excluded.settings_json
RETURNING *;

-- name: GetSubtitleProviderByKind :one
SELECT * FROM subtitle_providers WHERE kind = ?;

-- name: ListSubtitleProviders :many
SELECT * FROM subtitle_providers ORDER BY priority, id;

-- Movie & Series Subtitle Profile assignment

-- name: UpdateMovieSubtitleProfile :exec
UPDATE movies SET subtitle_profile_id = ? WHERE id = ?;

-- name: UpdateSeriesSubtitleProfile :exec
UPDATE series SET subtitle_profile_id = ? WHERE id = ?;

-- Subtitle History

-- name: CreateSubtitleHistory :one
INSERT INTO subtitle_history (
    media_type, movie_id, series_id, episode_id, action, provider,
    language, forced, hi, score, subtitle_path, description, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: ListSubtitleHistory :many
SELECT * FROM subtitle_history
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountSubtitleHistory :one
SELECT COUNT(*) FROM subtitle_history;

-- name: ListSubtitleHistoryByMovie :many
SELECT * FROM subtitle_history
WHERE movie_id = ?
ORDER BY created_at DESC, id DESC
LIMIT 100;

-- name: ListSubtitleHistoryByEpisode :many
SELECT * FROM subtitle_history
WHERE episode_id = ?
ORDER BY created_at DESC, id DESC
LIMIT 100;

-- Subtitle Blocklist

-- name: CreateSubtitleBlocklist :one
INSERT INTO subtitle_blocklist (
    media_type, movie_id, episode_id, provider, provider_sub_id, language, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: ListSubtitleBlocklist :many
SELECT * FROM subtitle_blocklist
ORDER BY created_at DESC, id DESC;

-- name: ListSubtitleBlocklistPage :many
SELECT * FROM subtitle_blocklist
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountSubtitleBlocklist :one
SELECT COUNT(*) FROM subtitle_blocklist;

-- name: DeleteSubtitleBlocklist :exec
DELETE FROM subtitle_blocklist WHERE id = ?;

-- name: IsSubtitleBlocklistedForMovie :one
SELECT COUNT(*) FROM subtitle_blocklist
WHERE media_type = 'movie' AND movie_id = ? AND provider = ? AND provider_sub_id = ?;

-- name: IsSubtitleBlocklistedForEpisode :one
SELECT COUNT(*) FROM subtitle_blocklist
WHERE media_type = 'series' AND episode_id = ? AND provider = ? AND provider_sub_id = ?;
