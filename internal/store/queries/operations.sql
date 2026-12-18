-- name: CreateHistoryEvent :one
INSERT INTO history (
    movie_id, source_title, quality_json, languages_json,
    event_type, download_id, data_json, date
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetHistoryEvent :one
SELECT * FROM history WHERE id = ?;

-- name: ListHistory :many
SELECT * FROM history
ORDER BY date DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountHistory :one
SELECT COUNT(*) FROM history;

-- name: ListAllHistory :many
SELECT * FROM history ORDER BY date DESC, id DESC;

-- name: ListHistoryByMovie :many
SELECT * FROM history
WHERE movie_id = ?
ORDER BY date DESC, id DESC;

-- name: ListHistoryByDownloadID :many
SELECT * FROM history
WHERE download_id = ?
ORDER BY date DESC, id DESC;

-- name: DeleteHistoryEvent :exec
DELETE FROM history WHERE id = ?;

-- name: CreateBlocklistItem :one
INSERT INTO blocklist (
    movie_id, source_title, quality_json, languages_json,
    protocol, indexer, indexer_flags, torrent_infohash,
    message, published_date, date
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetBlocklistItem :one
SELECT * FROM blocklist WHERE id = ?;

-- name: ListBlocklist :many
SELECT * FROM blocklist
ORDER BY date DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountBlocklist :one
SELECT COUNT(*) FROM blocklist;

-- name: ListAllBlocklist :many
SELECT * FROM blocklist ORDER BY date DESC, id DESC;

-- name: ListBlocklistByMovie :many
SELECT * FROM blocklist
WHERE movie_id = ?
ORDER BY date DESC, id DESC;

-- name: DeleteBlocklistItem :exec
DELETE FROM blocklist WHERE id = ?;

-- name: CreateCommand :one
INSERT INTO commands (
    name, body_json, priority, status, trigger_source,
    deduplication_key, message, exception, queued_at, started_at, ended_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetCommand :one
SELECT * FROM commands WHERE id = ?;

-- name: GetActiveCommandByDedupKey :one
SELECT * FROM commands
WHERE deduplication_key = ? AND status IN ('queued', 'started')
ORDER BY id DESC
LIMIT 1;

-- name: ListCommands :many
SELECT * FROM commands
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: ListActiveCommands :many
SELECT * FROM commands
WHERE status IN ('queued', 'started')
ORDER BY priority DESC, id ASC;

-- name: ListRecentAndActiveCommands :many
SELECT * FROM commands
WHERE id IN (SELECT recent.id FROM commands recent ORDER BY recent.id DESC LIMIT ?)
   OR status IN ('queued', 'started')
ORDER BY id DESC;

-- name: UpdateCommandStatus :one
UPDATE commands
SET status = ?, message = ?, exception = ?, started_at = ?, ended_at = ?
WHERE id = ?
RETURNING *;

-- name: PruneCompletedCommands :execrows
DELETE FROM commands
WHERE status IN ('completed', 'failed', 'aborted')
  AND ended_at IS NOT NULL
  AND ended_at <= ?;

-- name: DeleteCommand :exec
DELETE FROM commands WHERE id = ?;

-- name: GetMetadataCache :one
SELECT * FROM metadata_cache WHERE cache_key = ?;

-- name: UpsertMetadataCache :one
INSERT INTO metadata_cache (cache_key, payload_json, etag, fetched_at, expires_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(cache_key) DO UPDATE SET
    payload_json = excluded.payload_json,
    etag = excluded.etag,
    fetched_at = excluded.fetched_at,
    expires_at = excluded.expires_at
RETURNING *;

-- name: ListMetadataCacheByKeyRange :many
SELECT * FROM metadata_cache WHERE cache_key >= sqlc.arg(start_key) AND cache_key < sqlc.arg(end_key) ORDER BY cache_key;

-- name: DeleteMetadataCache :exec
DELETE FROM metadata_cache WHERE cache_key = ?;

-- name: DeleteExpiredMetadataCache :execrows
DELETE FROM metadata_cache WHERE expires_at <= ?;

-- name: TouchMetadataCache :one
UPDATE metadata_cache
SET etag = ?, fetched_at = ?, expires_at = ?
WHERE cache_key = ?
RETURNING *;
