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

-- The repairs are fixed before any job changes: a repaired job no longer
-- matches the import it is repaired from.
CREATE TEMP TABLE m023_repairs (
    job_id       INTEGER PRIMARY KEY,
    movie_id     INTEGER NOT NULL,
    source_title TEXT    NOT NULL,
    date         TEXT    NOT NULL
);

INSERT OR IGNORE INTO m023_repairs (job_id, movie_id, source_title, date)
SELECT job_id, movie_id, source_title, date FROM legacy_movie_job_repairs;

DROP VIEW legacy_movie_job_repairs;
DROP VIEW legacy_movie_imports;

-- What 020 took for the job's grab was the older movie's, in that movie's
-- time: it goes with the movie, and the grab is looked for again below.
UPDATE download_jobs
SET movie_id = (SELECT r.movie_id FROM m023_repairs r WHERE r.job_id = download_jobs.id),
    release_title = (SELECT r.source_title FROM m023_repairs r WHERE r.job_id = download_jobs.id),
    added_at = (SELECT r.date FROM m023_repairs r WHERE r.job_id = download_jobs.id),
    imported_at = (SELECT r.date FROM m023_repairs r WHERE r.job_id = download_jobs.id),
    indexer = '', protocol = '', quality_json = '', grab_json = '{}'
WHERE id IN (SELECT job_id FROM m023_repairs);

-- A repaired job's grab, as 020 takes it: the newest grabbed history row of
-- its download, movie and client after the import of an earlier job of its
-- client download ID and no later than its own import. None leaves the
-- grab unknown, so blocklisting reads the corrected release.
CREATE TEMP TABLE m023_grabs (
    history_id   INTEGER PRIMARY KEY,
    download_key TEXT    NOT NULL,
    movie_id     INTEGER,
    client_id    INTEGER,
    at           TEXT    NOT NULL
);

INSERT INTO m023_grabs (history_id, download_key, movie_id, client_id, at)
SELECT h.id, upper(trim(h.download_id, ' ' || char(9) || char(10) || char(13))), h.movie_id,
    CASE
        WHEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER) > 0
            THEN CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER)
        ELSE (SELECT c.id FROM download_clients c WHERE c.name = json_extract(h.data_json, '$.downloadClient'))
    END,
    CASE WHEN substr(h.date, 20, 1) = '.'
        THEN substr(h.date, 1, 19) || '.' || substr(substr(h.date, 21, length(h.date) - 21) || '000000000', 1, 9)
        ELSE substr(h.date, 1, 19) || '.000000000'
    END
FROM history h
WHERE h.event_type = 'grabbed' AND json_valid(h.data_json) AND h.movie_id IN (SELECT movie_id FROM m023_repairs);

CREATE TEMP TABLE m023_jobs (
    job_id      INTEGER PRIMARY KEY,
    client_id   INTEGER NOT NULL,
    download_id TEXT    NOT NULL,
    movie_id    INTEGER,
    until_at    TEXT,
    after       TEXT,
    history_id  INTEGER
);

INSERT INTO m023_jobs (job_id, client_id, download_id, movie_id, until_at)
SELECT j.id, j.client_id, j.download_id, j.movie_id,
    CASE WHEN substr(j.imported_at, 20, 1) = '.'
        THEN substr(j.imported_at, 1, 19) || '.' || substr(substr(j.imported_at, 21, length(j.imported_at) - 21) || '000000000', 1, 9)
        ELSE substr(j.imported_at, 1, 19) || '.000000000' END
FROM download_jobs j
WHERE j.id IN (SELECT job_id FROM m023_repairs);

-- Every spelling of each client download ID, by its key: a job's
-- earlier generation may be spelled with a tab or newline it lacks, or
-- the other way round.
CREATE TEMP TABLE m023_spellings (
    client_id    INTEGER NOT NULL,
    download_key TEXT    NOT NULL,
    download_id  TEXT    NOT NULL,
    PRIMARY KEY (client_id, download_key, download_id)
);

INSERT OR IGNORE INTO m023_spellings (client_id, download_key, download_id)
SELECT client_id, upper(trim(download_id, ' ' || char(9) || char(10) || char(13))), download_id FROM download_jobs
WHERE client_id IN (SELECT DISTINCT client_id FROM m023_jobs);

UPDATE m023_jobs SET after = (
    SELECT max(o.imported) FROM (
        SELECT CASE WHEN substr(d.imported_at, 20, 1) = '.'
                THEN substr(d.imported_at, 1, 19) || '.' || substr(substr(d.imported_at, 21, length(d.imported_at) - 21) || '000000000', 1, 9)
                ELSE substr(d.imported_at, 1, 19) || '.000000000' END AS imported
        FROM download_jobs d
        WHERE d.client_id = m023_jobs.client_id AND d.id <> m023_jobs.job_id
          AND d.download_id IN (SELECT s.download_id FROM m023_spellings s
              WHERE s.client_id = m023_jobs.client_id AND s.download_key = upper(trim(m023_jobs.download_id, ' ' || char(9) || char(10) || char(13))))
          AND d.imported_at IS NOT NULL AND d.imported_at <> ''
    ) o
    WHERE o.imported < m023_jobs.until_at
);

UPDATE m023_jobs SET history_id = (
    SELECT g.history_id FROM m023_grabs g
    WHERE g.download_key = upper(trim(m023_jobs.download_id, ' ' || char(9) || char(10) || char(13))) AND g.client_id = m023_jobs.client_id
      AND g.movie_id = m023_jobs.movie_id
      AND (m023_jobs.after IS NULL OR g.at > m023_jobs.after)
      AND g.at <= m023_jobs.until_at
    ORDER BY g.at DESC, g.history_id DESC LIMIT 1
);

UPDATE download_jobs
SET indexer = coalesce((SELECT json_extract(h.data_json, '$.indexer') FROM history h
            WHERE h.id = (SELECT m.history_id FROM m023_jobs m WHERE m.job_id = download_jobs.id)), ''),
    protocol = coalesce((SELECT
            CASE lower(trim(CAST(json_extract(h.data_json, '$.protocol') AS TEXT)))
                WHEN 'usenet' THEN 'usenet' WHEN '1' THEN 'usenet'
                WHEN 'torrent' THEN 'torrent' WHEN '2' THEN 'torrent'
            END FROM history h
            WHERE h.id = (SELECT m.history_id FROM m023_jobs m WHERE m.job_id = download_jobs.id)), ''),
    quality_json = coalesce((SELECT
            CASE WHEN json_valid(h.quality_json) AND coalesce(json_extract(h.quality_json, '$.quality.id'), 0) > 0 THEN h.quality_json END FROM history h
            WHERE h.id = (SELECT m.history_id FROM m023_jobs m WHERE m.job_id = download_jobs.id)), ''),
    grab_json = (SELECT json_object(
        'title', h.source_title,
        'guid', coalesce(json_extract(h.data_json, '$.guid'), ''),
        'infoHash', upper(coalesce(json_extract(h.data_json, '$.torrentInfoHash'), '')),
        'publishedDate', coalesce(json_extract(h.data_json, '$.publishedDate'), ''),
        'languages', CASE WHEN json_valid(h.languages_json) AND json_type(h.languages_json) = 'array'
            THEN json(h.languages_json) ELSE json('[]') END) FROM history h
        WHERE h.id = (SELECT m.history_id FROM m023_jobs m WHERE m.job_id = download_jobs.id))
WHERE id IN (SELECT m.job_id FROM m023_jobs m WHERE m.history_id IS NOT NULL);

DROP TABLE m023_jobs;
DROP TABLE m023_spellings;
DROP TABLE m023_grabs;
DROP TABLE m023_repairs;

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
