-- name: GetSetting :one
SELECT key, value_json, updated_at
FROM settings
WHERE key = ?;

-- name: ListSettings :many
SELECT key, value_json, updated_at
FROM settings
ORDER BY key;

-- name: UpsertSetting :one
INSERT INTO settings (key, value_json, updated_at)
VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET
    value_json = excluded.value_json,
    updated_at = excluded.updated_at
RETURNING key, value_json, updated_at;

-- name: DeleteSetting :exec
DELETE FROM settings
WHERE key = ?;
