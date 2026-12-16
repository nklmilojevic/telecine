-- TV downloads now live in download_jobs. A completed import attempt was
-- proven for its generation, so it becomes an imported job of that
-- generation, and its commits become the plan's receipts. What else the TV
-- stores knew becomes jobs of unknown generation: never removed from the
-- client by Telecine (I6). A record that cannot be read converts to nothing.

-- A completed import attempt: the newest per client item.
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, series_id,
    episode_ids, release_title, state, plan_json, added_at, created_at, updated_at, imported_at
)
SELECT a.client_id, a.download_id,
    coalesce((SELECT trim(h.download_id) FROM history h
        WHERE h.series_id = a.series_id AND upper(trim(h.download_id)) = a.download_id
        ORDER BY h.date DESC, h.id DESC LIMIT 1), ''),
    a.generation, 'grab', 'series', a.series_id,
    CASE WHEN json_valid(a.plan_json) AND json_type(a.plan_json, '$.episodeIds') = 'array'
        THEN json_extract(a.plan_json, '$.episodeIds') ELSE '[]' END,
    CASE WHEN json_valid(a.plan_json) THEN coalesce(json_extract(a.plan_json, '$.clientTitle'), '') ELSE '' END,
    'imported',
    CASE WHEN json_valid(a.plan_json) THEN json_set(a.plan_json, '$.receipts', json((
        SELECT json_group_object(source_path, json(receipt)) FROM (
            SELECT c.source_path, json_set(c.video_json, '$.episodeFileId', c.episode_file_id) AS receipt
            FROM episode_import_commits c
            WHERE c.attempt_id = a.id AND json_valid(c.video_json)
            ORDER BY c.source_path)))) ELSE '{}' END,
    a.created_at, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), a.completed_at
FROM (
    SELECT a.*, ROW_NUMBER() OVER (
        PARTITION BY client_id, download_id, generation ORDER BY completed_at DESC, id DESC) AS newest
    FROM episode_import_attempts a
    WHERE completed_at IS NOT NULL
) a
WHERE a.newest = 1;

-- An incomplete attempt that is the newest of its download: the next poll
-- finishes it from the plan and receipts so far, and the job still never
-- removes the download.
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, series_id,
    episode_ids, release_title, state, plan_json, status_messages, added_at, created_at, updated_at
)
SELECT a.client_id, a.download_id,
    coalesce((SELECT trim(h.download_id) FROM history h
        WHERE h.series_id = a.series_id AND upper(trim(h.download_id)) = a.download_id
        ORDER BY h.date DESC, h.id DESC LIMIT 1), ''),
    '', 'grab', 'series', a.series_id,
    CASE WHEN json_valid(a.plan_json) AND json_type(a.plan_json, '$.episodeIds') = 'array'
        THEN json_extract(a.plan_json, '$.episodeIds') ELSE '[]' END,
    CASE WHEN json_valid(a.plan_json) THEN coalesce(json_extract(a.plan_json, '$.clientTitle'), '') ELSE '' END,
    'import_blocked',
    CASE WHEN json_valid(a.plan_json) THEN json_set(a.plan_json, '$.receipts', json((
        SELECT json_group_object(source_path, json(receipt)) FROM (
            SELECT c.source_path, json_set(c.video_json, '$.episodeFileId', c.episode_file_id) AS receipt
            FROM episode_import_commits c
            WHERE c.attempt_id = a.id AND json_valid(c.video_json)
            ORDER BY c.source_path)))) ELSE '{}' END,
    '[{"title":"Import interrupted before the upgrade","messages":["The import is checked again on the next poll. Telecine cannot tell this download from a later one with the same ID, so it never removes it from the client."]}]',
    a.created_at, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
FROM (
    SELECT a.*, ROW_NUMBER() OVER (
        PARTITION BY client_id, download_id ORDER BY created_at DESC, id DESC) AS newest
    FROM episode_import_attempts a
) a
WHERE a.newest = 1 AND a.completed_at IS NULL;

-- A TV download recorded imported by its completion marker.
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, series_id,
    state, status_messages, added_at, created_at, updated_at, imported_at
)
SELECT
    CAST(json_extract(payload_json, '$.clientId') AS INTEGER),
    upper(trim(json_extract(payload_json, '$.downloadId'))),
    trim(json_extract(payload_json, '$.downloadId')),
    '', 'grab', 'series',
    CAST(json_extract(payload_json, '$.seriesId') AS INTEGER),
    'imported',
    '[{"title":"Imported before the upgrade","messages":["Telecine cannot tell this download from a later one with the same ID, so it never removes it from the client. Remove it there once it is no longer needed."]}]',
    coalesce(json_extract(payload_json, '$.completedAt'), fetched_at),
    strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    coalesce(json_extract(payload_json, '$.completedAt'), fetched_at)
FROM metadata_cache m
WHERE cache_key LIKE 'tv:download_import_complete:%'
  AND json_valid(payload_json)
  AND CAST(json_extract(payload_json, '$.clientId') AS INTEGER) > 0
  AND CAST(json_extract(payload_json, '$.seriesId') AS INTEGER) > 0
  AND trim(coalesce(json_extract(payload_json, '$.downloadId'), '')) <> ''
  AND NOT EXISTS (
      SELECT 1 FROM download_jobs j
      WHERE j.client_id = CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER)
        AND j.download_id = upper(trim(json_extract(m.payload_json, '$.downloadId'))));

-- A TV import only history knows of, per client download, with every
-- episode it imported. The client is the one the rows name by ID, else by
-- name; a row naming neither belongs to no client and converts to nothing.
WITH tv_imports AS (
    SELECT * FROM (
        SELECT h.id, h.series_id, h.episode_id, h.source_title, h.date,
            upper(trim(h.download_id)) AS norm_id, trim(h.download_id) AS raw_id,
            CASE
                WHEN json_valid(h.data_json) AND CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER) > 0
                    THEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER)
                WHEN json_valid(h.data_json)
                    THEN (SELECT c.id FROM download_clients c WHERE c.name = json_extract(h.data_json, '$.downloadClient'))
            END AS client_id
        FROM history h
        WHERE h.event_type = 'imported' AND h.series_id IS NOT NULL AND trim(h.download_id) <> ''
    )
    WHERE client_id > 0
)
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, series_id,
    episode_ids, release_title, state, status_messages, added_at, created_at, updated_at, imported_at
)
SELECT client_id, norm_id, raw_id, '', 'grab', 'series', series_id,
    (SELECT json_group_array(episode_id) FROM (
        SELECT DISTINCT i.episode_id FROM tv_imports i
        WHERE i.client_id = newest.client_id AND i.norm_id = newest.norm_id AND i.episode_id IS NOT NULL
        ORDER BY i.episode_id)),
    source_title, 'imported',
    '[{"title":"Imported before the upgrade","messages":["Telecine cannot tell this download from a later one with the same ID, so it never removes it from the client. Remove it there once it is no longer needed."]}]',
    date, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), date
FROM (
    SELECT i.*, ROW_NUMBER() OVER (PARTITION BY client_id, norm_id ORDER BY date DESC, id DESC) AS rn
    FROM tv_imports i
) newest
WHERE rn = 1
  AND NOT EXISTS (
      SELECT 1 FROM download_jobs j WHERE j.client_id = newest.client_id AND j.download_id = newest.norm_id);

-- The markers that converted are gone; an unreadable one stays.
DELETE FROM metadata_cache
WHERE cache_key LIKE 'tv:download_import_complete:%'
  AND json_valid(payload_json)
  AND CAST(json_extract(payload_json, '$.clientId') AS INTEGER) > 0
  AND CAST(json_extract(payload_json, '$.seriesId') AS INTEGER) > 0
  AND trim(coalesce(json_extract(payload_json, '$.downloadId'), '')) <> '';

DROP TRIGGER episode_import_attempts_series_deleted;
DROP TRIGGER episode_import_attempts_client_deleted;
DROP TABLE episode_import_commits;
DROP TABLE episode_import_attempts;
