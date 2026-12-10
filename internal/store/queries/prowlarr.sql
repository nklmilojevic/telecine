-- name: InsertIndexerWithID :one
INSERT INTO indexers (
    id, kind, name, enabled, enable_rss, enable_automatic_search,
    enable_interactive_search, priority, settings_json, tags_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: CreateIndexerProxy :one
INSERT INTO indexer_proxies (kind, name, settings_json, tags_json)
VALUES (?, ?, ?, ?)
RETURNING *;

-- name: InsertIndexerProxyWithID :one
INSERT INTO indexer_proxies (id, kind, name, settings_json, tags_json)
VALUES (?, ?, ?, ?, ?)
RETURNING *;

-- name: GetIndexerProxy :one
SELECT * FROM indexer_proxies WHERE id = ?;

-- name: GetIndexerProxyByName :one
SELECT * FROM indexer_proxies WHERE name = ?;

-- name: ListIndexerProxies :many
SELECT * FROM indexer_proxies ORDER BY id;

-- name: ListIndexerProxyTags :many
SELECT id, tags_json FROM indexer_proxies ORDER BY id;

-- name: UpdateIndexerProxy :one
UPDATE indexer_proxies
SET kind = ?, name = ?, settings_json = ?, tags_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteIndexerProxy :exec
DELETE FROM indexer_proxies WHERE id = ?;

-- name: CreateIndexerStat :one
INSERT INTO indexer_stats (
    indexer_id, event_type, query, categories_json,
    successful, elapsed_ms, result_count, error_message, date
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: ListIndexerStatsByIndexer :many
SELECT * FROM indexer_stats
WHERE indexer_id = ?
ORDER BY date DESC, id DESC
LIMIT ? OFFSET ?;

-- name: ListRecentIndexerStats :many
SELECT * FROM indexer_stats
WHERE date >= ?
ORDER BY date DESC, id DESC
LIMIT ?;

-- name: DeleteIndexerStatsBefore :execrows
DELETE FROM indexer_stats
WHERE date < ?;

-- name: SummarizeIndexerStats :many
SELECT
    i.id AS indexer_id,
    i.name AS indexer_name,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'query' AND s.successful = 1 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_queries,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'grab' AND s.successful = 1 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_grabs,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'rss' AND s.successful = 1 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_rss_queries,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'query' AND s.successful = 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_failed_queries,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'grab' AND s.successful = 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_failed_grabs,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'rss' AND s.successful = 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_failed_rss_queries,
    CAST(COALESCE(AVG(s.elapsed_ms), 0) AS REAL) AS average_response_time_ms
FROM indexers i
LEFT JOIN indexer_stats s
    ON s.indexer_id = i.id
   AND s.date >= ?
GROUP BY i.id, i.name
ORDER BY i.id;

-- name: GetIndexerStatsSummaryByIndexer :one
SELECT
    i.id AS indexer_id,
    i.name AS indexer_name,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'query' AND s.successful = 1 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_queries,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'grab' AND s.successful = 1 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_grabs,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'rss' AND s.successful = 1 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_rss_queries,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'query' AND s.successful = 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_failed_queries,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'grab' AND s.successful = 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_failed_grabs,
    CAST(COALESCE(SUM(CASE WHEN s.event_type = 'rss' AND s.successful = 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS number_of_failed_rss_queries,
    CAST(COALESCE(AVG(s.elapsed_ms), 0) AS REAL) AS average_response_time_ms
FROM indexers i
LEFT JOIN indexer_stats s
    ON s.indexer_id = i.id
   AND s.date >= ?
WHERE i.id = ?
GROUP BY i.id, i.name;
