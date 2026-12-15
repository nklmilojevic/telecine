-- The client's own spelling of a download ID. download_id is normalised for
-- matching; the client is addressed, and the queue shows the ID, as the
-- client spells it (SABnzbd IDs are case-sensitive). '' when unknown.
ALTER TABLE download_jobs ADD COLUMN client_download_id TEXT NOT NULL DEFAULT '';

-- Movie downloads now live in download_jobs. What the movie stores knew
-- becomes jobs of unknown generation: shown as imported, imported again
-- never, and never removed from the client by Telecine (I6). A record that
-- cannot be read converts to nothing and stays for doctor to report.

-- A movie download recorded imported.
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, movie_id,
    state, status_messages, added_at, created_at, updated_at, imported_at
)
SELECT
    CAST(json_extract(payload_json, '$.clientId') AS INTEGER),
    upper(trim(json_extract(payload_json, '$.downloadId'))),
    trim(json_extract(payload_json, '$.downloadId')),
    '', 'grab', 'movie',
    CAST(json_extract(payload_json, '$.movieId') AS INTEGER),
    'imported',
    '[{"title":"Imported before the upgrade","messages":["Telecine cannot tell this download from a later one with the same ID, so it never removes it from the client. Remove it there once it is no longer needed."]}]',
    coalesce(json_extract(payload_json, '$.completedAt'), fetched_at),
    strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    coalesce(json_extract(payload_json, '$.completedAt'), fetched_at)
FROM metadata_cache
WHERE cache_key LIKE 'movie:download_import_complete:%'
  AND json_valid(payload_json)
  AND CAST(json_extract(payload_json, '$.clientId') AS INTEGER) > 0
  AND CAST(json_extract(payload_json, '$.movieId') AS INTEGER) > 0
  AND trim(coalesce(json_extract(payload_json, '$.downloadId'), '')) <> '';

-- A movie import that committed but whose completion was never recorded:
-- the next poll finishes it, and the job still never removes the download.
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, movie_id,
    state, status_messages, added_at, created_at, updated_at
)
SELECT
    CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER),
    upper(trim(json_extract(m.payload_json, '$.downloadId'))),
    trim(json_extract(m.payload_json, '$.downloadId')),
    '', 'grab', 'movie',
    CAST(json_extract(m.payload_json, '$.movieId') AS INTEGER),
    'import_blocked',
    '[{"title":"Import interrupted before the upgrade","messages":["The import is checked again on the next poll."]}]',
    coalesce(json_extract(m.payload_json, '$.completedAt'), m.fetched_at),
    strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
FROM metadata_cache m
WHERE m.cache_key LIKE 'movie:download_import_pending:%'
  AND json_valid(m.payload_json)
  AND CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER) > 0
  AND CAST(json_extract(m.payload_json, '$.movieId') AS INTEGER) > 0
  AND trim(coalesce(json_extract(m.payload_json, '$.downloadId'), '')) <> ''
  AND NOT EXISTS (
      SELECT 1 FROM download_jobs j
      WHERE j.client_id = CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER)
        AND j.download_id = upper(trim(json_extract(m.payload_json, '$.downloadId'))));

-- A movie import only history knows of: the newest per client download.
-- The client is the one the row names by ID, else by name; a row naming
-- neither belongs to no client and converts to nothing.
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, movie_id,
    release_title, state, status_messages, added_at, created_at, updated_at, imported_at
)
SELECT client_id, norm_id, raw_id, '', 'grab', 'movie', movie_id, source_title, 'imported',
    '[{"title":"Imported before the upgrade","messages":["Telecine cannot tell this download from a later one with the same ID, so it never removes it from the client. Remove it there once it is no longer needed."]}]',
    date, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), date
FROM (
    SELECT h.*, ROW_NUMBER() OVER (PARTITION BY client_id, norm_id ORDER BY h.date DESC, h.id DESC) AS newest
    FROM (
        SELECT h.id, h.movie_id, h.source_title, h.date,
            upper(trim(h.download_id)) AS norm_id, trim(h.download_id) AS raw_id,
            CASE
                WHEN json_valid(h.data_json) AND CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER) > 0
                    THEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER)
                WHEN json_valid(h.data_json)
                    THEN (SELECT c.id FROM download_clients c WHERE c.name = json_extract(h.data_json, '$.downloadClient'))
            END AS client_id
        FROM history h
        WHERE h.event_type = 'imported' AND h.movie_id IS NOT NULL AND h.series_id IS NULL
          AND trim(h.download_id) <> ''
    ) h
    WHERE h.client_id > 0
) imports
WHERE newest = 1
  AND NOT EXISTS (
      SELECT 1 FROM download_jobs j WHERE j.client_id = imports.client_id AND j.download_id = imports.norm_id);

-- The markers that converted are gone; an unreadable one stays.
DELETE FROM metadata_cache
WHERE (cache_key LIKE 'movie:download_import_complete:%' OR cache_key LIKE 'movie:download_import_pending:%')
  AND json_valid(payload_json)
  AND CAST(json_extract(payload_json, '$.clientId') AS INTEGER) > 0
  AND CAST(json_extract(payload_json, '$.movieId') AS INTEGER) > 0
  AND trim(coalesce(json_extract(payload_json, '$.downloadId'), '')) <> '';
