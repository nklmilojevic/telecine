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

-- 015 took a history-only import, the newest of its client's ID, by the
-- raw date, which sorts a whole second after its own fractions: of two
-- imports in one second it could take the earlier, another movie's. A job
-- still as 015 wrote it from such a record (its title, its date, its
-- movie, never updated since) becomes the newest import's, as 015 takes it
-- now. A job from a marker has no title and is left as it is.
CREATE TEMP VIEW legacy_movie_imports AS
    SELECT h.id, h.movie_id, h.source_title, h.date,
        upper(trim(h.download_id, ' ' || char(9) || char(10) || char(13))) AS norm_id,
        CASE
            WHEN json_valid(h.data_json) AND CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER) > 0
                THEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER)
            WHEN json_valid(h.data_json)
                THEN (SELECT c.id FROM download_clients c WHERE c.name = json_extract(h.data_json, '$.downloadClient'))
        END AS client_id
    FROM history h
    WHERE h.event_type = 'imported' AND h.movie_id IS NOT NULL AND h.series_id IS NULL
      AND trim(h.download_id, ' ' || char(9) || char(10) || char(13)) <> '';

CREATE TEMP VIEW legacy_movie_job_repairs AS
    SELECT j.id AS job_id, n.movie_id, n.source_title, n.date
    FROM download_jobs j
    JOIN legacy_movie_imports o ON o.client_id = j.client_id AND o.norm_id = j.download_id
        AND o.date = j.imported_at AND o.source_title = j.release_title AND o.movie_id = j.movie_id
    JOIN legacy_movie_imports n ON n.client_id = j.client_id AND n.norm_id = j.download_id
    WHERE j.generation = '' AND j.media_type = 'movie' AND j.origin = 'grab' AND j.state = 'imported'
      AND j.release_title <> '' AND j.added_at = j.imported_at AND j.updated_at = j.created_at
      AND j.status_messages LIKE '%"Imported before the upgrade"%'
      -- o is the import the released 015 took,
      AND NOT EXISTS (
          SELECT 1 FROM legacy_movie_imports r WHERE r.client_id = o.client_id AND r.norm_id = o.norm_id
            AND (r.date > o.date OR (r.date = o.date AND r.id > o.id)))
      -- n the one it takes now, another.
      AND NOT EXISTS (
          SELECT 1 FROM legacy_movie_imports r WHERE r.client_id = n.client_id AND r.norm_id = n.norm_id
            AND (rtrim(r.date, 'Z') > rtrim(n.date, 'Z') OR (rtrim(r.date, 'Z') = rtrim(n.date, 'Z') AND r.id > n.id)))
      AND n.id <> o.id;

UPDATE download_jobs
SET movie_id = (SELECT r.movie_id FROM legacy_movie_job_repairs r WHERE r.job_id = download_jobs.id LIMIT 1),
    release_title = (SELECT r.source_title FROM legacy_movie_job_repairs r WHERE r.job_id = download_jobs.id LIMIT 1),
    added_at = (SELECT r.date FROM legacy_movie_job_repairs r WHERE r.job_id = download_jobs.id LIMIT 1),
    imported_at = (SELECT r.date FROM legacy_movie_job_repairs r WHERE r.job_id = download_jobs.id LIMIT 1)
WHERE id IN (SELECT job_id FROM legacy_movie_job_repairs);

DROP VIEW legacy_movie_job_repairs;
DROP VIEW legacy_movie_imports;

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
