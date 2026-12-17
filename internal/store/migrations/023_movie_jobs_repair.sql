-- Repairs the movie jobs an earlier release's 015 converted, where history
-- still tells what that conversion got wrong. 015 deleted the markers it
-- read, so what only they knew stays as it converted: a pending marker it
-- took as settled by any job of the same ID, and a reused ID's later import
-- converted as a grab. On a database 015 converts now, this changes nothing.
--
-- The rows: movie jobs of unknown generation that still carry a message 015
-- wrote.

-- 015 trimmed only spaces from a download ID: one ending in a tab or a
-- newline never matched the client's ID. Unless the trimmed ID is taken,
-- or nothing is left of it, or another job of the client trims to it too:
-- the statement sees the table as it was, so two would both take it.
UPDATE download_jobs
SET download_id = upper(trim(download_id, ' ' || char(9) || char(10) || char(13))),
    client_download_id = trim(client_download_id, ' ' || char(9) || char(10) || char(13))
WHERE generation = '' AND media_type = 'movie'
  AND (status_messages LIKE '%"Imported before the upgrade"%' OR status_messages LIKE '%"Import interrupted before the upgrade"%')
  AND download_id <> upper(trim(download_id, ' ' || char(9) || char(10) || char(13)))
  AND trim(download_id, ' ' || char(9) || char(10) || char(13)) <> ''
  AND NOT EXISTS (
      SELECT 1 FROM download_jobs o
      WHERE o.client_id = download_jobs.client_id AND o.id <> download_jobs.id
        AND upper(trim(o.download_id, ' ' || char(9) || char(10) || char(13))) = upper(trim(download_jobs.download_id, ' ' || char(9) || char(10) || char(13))));

-- The client's spelling of the ID is its own import record's, newest
-- first; else the converted one, unless it is the upper-cased ID the old
-- marker writer stored, which is no spelling and stays unknown until a
-- listing gives it.
UPDATE download_jobs
SET client_download_id = coalesce(
    (SELECT trim(h.download_id, ' ' || char(9) || char(10) || char(13)) FROM history h
     WHERE h.event_type = 'imported' AND h.movie_id = download_jobs.movie_id
       AND upper(trim(h.download_id, ' ' || char(9) || char(10) || char(13))) = download_jobs.download_id
       -- Only the job's client's own record gives its spelling.
       AND (CASE
            WHEN json_valid(h.data_json) AND CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER) > 0
                THEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER)
            WHEN json_valid(h.data_json)
                THEN (SELECT dc.id FROM download_clients dc WHERE dc.name = json_extract(h.data_json, '$.downloadClient'))
          END) = download_jobs.client_id
     ORDER BY rtrim(h.date, 'Z') DESC, h.id DESC LIMIT 1),
    CASE WHEN client_download_id = upper(client_download_id) THEN '' ELSE client_download_id END)
WHERE generation = '' AND media_type = 'movie'
  AND (status_messages LIKE '%"Imported before the upgrade"%' OR status_messages LIKE '%"Import interrupted before the upgrade"%');
