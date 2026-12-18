-- Corrected after v0.4.0 shipped an earlier text. It is the only migration
-- that reads the movie markers, so an upgrade that still has them converts
-- them correctly here; 023 repairs what history can on a database the
-- earlier text converted.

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
    upper(trim(json_extract(payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13))),
    coalesce(
        (SELECT trim(h.download_id, ' ' || char(9) || char(10) || char(13)) FROM history h
         WHERE h.event_type = 'imported' AND h.movie_id = CAST(json_extract(payload_json, '$.movieId') AS INTEGER)
           AND upper(trim(h.download_id, ' ' || char(9) || char(10) || char(13))) = upper(trim(json_extract(payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
           -- Only the marker's client's own record gives its spelling.
           AND (CASE
                WHEN json_valid(h.data_json) AND CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER) > 0
                    THEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER)
                WHEN json_valid(h.data_json)
                    THEN (SELECT dc.id FROM download_clients dc WHERE dc.name = json_extract(h.data_json, '$.downloadClient'))
              END) = CAST(json_extract(payload_json, '$.clientId') AS INTEGER)
         ORDER BY rtrim(h.date, 'Z') DESC, h.id DESC LIMIT 1),
        -- The old marker writer upper-cased the ID: that is not the
        -- client's spelling, which stays unknown until a listing gives it.
        CASE WHEN trim(json_extract(payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)) = upper(trim(json_extract(payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
            THEN '' ELSE trim(json_extract(payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)) END),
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
  AND trim(coalesce(json_extract(payload_json, '$.downloadId'), ''), ' ' || char(9) || char(10) || char(13)) <> '';

-- A movie import that committed but whose completion was never recorded:
-- the next poll finishes it, and the job still never removes the download.
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, movie_id,
    state, status_messages, added_at, created_at, updated_at
)
SELECT
    CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER),
    upper(trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13))),
    coalesce(
        (SELECT trim(h.download_id, ' ' || char(9) || char(10) || char(13)) FROM history h
         WHERE h.event_type = 'imported' AND h.movie_id = CAST(json_extract(m.payload_json, '$.movieId') AS INTEGER)
           AND upper(trim(h.download_id, ' ' || char(9) || char(10) || char(13))) = upper(trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
           AND (CASE
                WHEN json_valid(h.data_json) AND CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER) > 0
                    THEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER)
                WHEN json_valid(h.data_json)
                    THEN (SELECT dc.id FROM download_clients dc WHERE dc.name = json_extract(h.data_json, '$.downloadClient'))
              END) = CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER)
         ORDER BY rtrim(h.date, 'Z') DESC, h.id DESC LIMIT 1),
        -- The old marker writer upper-cased the ID: that is not the
        -- client's spelling, which stays unknown until a listing gives it.
        CASE WHEN trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)) = upper(trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
            THEN '' ELSE trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)) END),
    '',
    -- A marker written after a completion of the same ID is a reused ID:
    -- what the client lists under it now may be yet another download, so
    -- it imports as one Telecine did not grab, replacing a file only as an
    -- upgrade.
    CASE WHEN EXISTS (
        SELECT 1 FROM metadata_cache c
        WHERE c.cache_key = 'movie:download_import_complete:' || CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER) || ':' || upper(trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
          AND json_valid(c.payload_json) AND CAST(json_extract(c.payload_json, '$.movieId') AS INTEGER) > 0)
        THEN 'external' ELSE 'grab' END,
    'movie',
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
  AND trim(coalesce(json_extract(m.payload_json, '$.downloadId'), ''), ' ' || char(9) || char(10) || char(13)) <> ''
  -- A completion of the same download settles a pending marker, unless
  -- the marker was written after it: completing cleared pending, so such a
  -- marker is a later import, of a reused ID, that did not finish.
  AND NOT EXISTS (
      SELECT 1 FROM metadata_cache c
      -- The writer keyed a marker by its client and normalised ID.
      WHERE c.cache_key = 'movie:download_import_complete:' || CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER) || ':' || upper(trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
        AND json_valid(c.payload_json)
        -- Only a completion that converted settles the marker.
        AND CAST(json_extract(c.payload_json, '$.movieId') AS INTEGER) > 0
        AND CAST(json_extract(c.payload_json, '$.clientId') AS INTEGER) = CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER)
        AND upper(trim(json_extract(c.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13))) = upper(trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
        AND NOT (rtrim(coalesce(json_extract(m.payload_json, '$.completedAt'), ''), 'Z') > rtrim(coalesce(json_extract(c.payload_json, '$.completedAt'), ''), 'Z')))
  -- The newest import attempt of the same client download, incomplete, is
  -- the open TV job 016 makes: the ID's one open job is that one, and the
  -- marker stays unconverted, for inspection.
  AND NOT EXISTS (
      SELECT 1 FROM episode_import_attempts a
      WHERE a.client_id = CAST(json_extract(m.payload_json, '$.clientId') AS INTEGER)
        AND a.download_id = upper(trim(json_extract(m.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
        AND a.completed_at IS NULL
        AND NOT EXISTS (
            SELECT 1 FROM episode_import_attempts b
            WHERE b.client_id = a.client_id AND b.download_id = a.download_id
              AND (b.created_at > a.created_at OR (b.created_at = a.created_at AND b.id > a.id))));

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
    SELECT h.*, ROW_NUMBER() OVER (PARTITION BY client_id, norm_id ORDER BY rtrim(h.date, 'Z') DESC, h.id DESC) AS newest
    FROM (
        SELECT h.id, h.movie_id, h.source_title, h.date,
            upper(trim(h.download_id, ' ' || char(9) || char(10) || char(13))) AS norm_id, trim(h.download_id, ' ' || char(9) || char(10) || char(13)) AS raw_id,
            CASE
                WHEN json_valid(h.data_json) AND CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER) > 0
                    THEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER)
                WHEN json_valid(h.data_json)
                    THEN (SELECT c.id FROM download_clients c WHERE c.name = json_extract(h.data_json, '$.downloadClient'))
            END AS client_id
        FROM history h
        WHERE h.event_type = 'imported' AND h.movie_id IS NOT NULL AND h.series_id IS NULL
          AND trim(h.download_id, ' ' || char(9) || char(10) || char(13)) <> ''
    ) h
    WHERE h.client_id > 0
) imports
WHERE newest = 1
  AND NOT EXISTS (
      SELECT 1 FROM download_jobs j WHERE j.client_id = imports.client_id AND j.download_id = imports.norm_id);

-- The markers that converted are gone; an unreadable one stays, and so
-- does a pending one whose ID an incomplete TV attempt took.
DELETE FROM metadata_cache
WHERE (cache_key LIKE 'movie:download_import_complete:%' OR cache_key LIKE 'movie:download_import_pending:%')
  AND json_valid(payload_json)
  AND CAST(json_extract(payload_json, '$.clientId') AS INTEGER) > 0
  AND CAST(json_extract(payload_json, '$.movieId') AS INTEGER) > 0
  AND trim(coalesce(json_extract(payload_json, '$.downloadId'), ''), ' ' || char(9) || char(10) || char(13)) <> ''
  AND NOT (cache_key LIKE 'movie:download_import_pending:%' AND EXISTS (
      SELECT 1 FROM episode_import_attempts a
      WHERE a.client_id = CAST(json_extract(metadata_cache.payload_json, '$.clientId') AS INTEGER)
        AND a.download_id = upper(trim(json_extract(metadata_cache.payload_json, '$.downloadId'), ' ' || char(9) || char(10) || char(13)))
        AND a.completed_at IS NULL
        AND NOT EXISTS (
            SELECT 1 FROM episode_import_attempts b
            WHERE b.client_id = a.client_id AND b.download_id = a.download_id
              AND (b.created_at > a.created_at OR (b.created_at = a.created_at AND b.id > a.id)))));
