-- name: CreateIndexer :one
INSERT INTO indexers (
    kind, name, enabled, enable_rss, enable_automatic_search,
    enable_interactive_search, priority, settings_json, tags_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetIndexer :one
SELECT * FROM indexers WHERE id = ?;

-- name: ListIndexers :many
SELECT * FROM indexers ORDER BY priority, id;

-- name: UpdateIndexer :one
UPDATE indexers
SET kind = ?, name = ?, enabled = ?, enable_rss = ?, enable_automatic_search = ?,
    enable_interactive_search = ?, priority = ?, settings_json = ?, tags_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteIndexer :exec
DELETE FROM indexers WHERE id = ?;

-- name: CreateDownloadClient :one
INSERT INTO download_clients (
    kind, name, enabled, priority, remove_completed_downloads,
    remove_failed_downloads, settings_json, tags_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetDownloadClient :one
SELECT * FROM download_clients WHERE id = ?;

-- name: ListDownloadClients :many
SELECT * FROM download_clients ORDER BY priority, id;

-- name: UpdateDownloadClient :one
UPDATE download_clients
SET kind = ?, name = ?, enabled = ?, priority = ?, remove_completed_downloads = ?,
    remove_failed_downloads = ?, settings_json = ?, tags_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteDownloadClient :exec
DELETE FROM download_clients WHERE id = ?;

-- name: CreateNotification :one
INSERT INTO notifications (
    kind, name, enabled, media_scope, triggers_json, settings_json, tags_json
) VALUES (?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetNotification :one
SELECT * FROM notifications WHERE id = ?;

-- name: ListNotifications :many
SELECT * FROM notifications ORDER BY id;

-- name: UpdateNotification :one
UPDATE notifications
SET kind = ?, name = ?, enabled = ?, media_scope = ?, triggers_json = ?, settings_json = ?, tags_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteNotification :exec
DELETE FROM notifications WHERE id = ?;

-- name: CreateImportList :one
INSERT INTO import_lists (
    kind, name, enabled, enable_auto, quality_profile_id,
    root_folder_path, minimum_availability, search_on_add,
    settings_json, tags_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetImportList :one
SELECT * FROM import_lists WHERE id = ?;

-- name: ListImportLists :many
SELECT * FROM import_lists ORDER BY id;

-- name: UpdateImportList :one
UPDATE import_lists
SET kind = ?, name = ?, enabled = ?, enable_auto = ?, quality_profile_id = ?,
    root_folder_path = ?, minimum_availability = ?, search_on_add = ?,
    settings_json = ?, tags_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteImportList :exec
DELETE FROM import_lists WHERE id = ?;
