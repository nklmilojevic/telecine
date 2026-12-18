-- Jobs converted from the movie and TV stores (015, 016) as grabs kept no
-- record of the grab: the grabbed release's title, info hash, publish date,
-- indexer and quality, which the blocklist needs to refuse that release
-- again. Each takes them from the newest grabbed history row of its
-- download, media and client within its own generation's time: after the
-- import of an earlier job of the same client download ID, and no later
-- than its own import or, for one never imported, than its added time.
-- Every conversion added its job at or after the job's grab: at its import,
-- or at the start of an import attempt interrupted before the upgrade. A
-- job that already has its grab, or no grab history that can be told to
-- be its own, is left as it is. A protocol is taken only when it names one
-- (Radarr's history names it by number: 1 usenet, 2 torrent), and a quality
-- only when it names one; otherwise both stay unknown (''), so the job reads
-- them from the client and the release title.

-- Every grab in history with a download ID once (one of only blanks ties
-- it to no job), with its client resolved (a positive stored
-- ID, else the client of that exact name; a grab of no known client is
-- nobody's) and its time in a fixed-width form that sorts as it reads:
-- history writes RFC 3339 with the fraction's trailing zeros dropped.
CREATE TEMP TABLE m020_grabs (
    history_id   INTEGER PRIMARY KEY,
    download_key TEXT    NOT NULL,
    movie_id     INTEGER,
    series_id    INTEGER,
    client_id    INTEGER,
    at           TEXT    NOT NULL
);

INSERT INTO m020_grabs (history_id, download_key, movie_id, series_id, client_id, at)
SELECT h.id, upper(trim(h.download_id, ' ' || char(9) || char(10) || char(13))), h.movie_id, h.series_id,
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
WHERE h.event_type = 'grabbed' AND json_valid(h.data_json)
  AND trim(h.download_id, ' ' || char(9) || char(10) || char(13)) <> '';

CREATE INDEX m020_grabs_key ON m020_grabs (download_key, client_id, at);

-- The converted grab jobs without their grab, with the bounds of their
-- generation's time in the same form: until_at is the job's import, else
-- its added time when that is a timestamp.
CREATE TEMP TABLE m020_jobs (
    job_id      INTEGER PRIMARY KEY,
    client_id   INTEGER NOT NULL,
    download_id TEXT    NOT NULL,
    movie_id    INTEGER,
    series_id   INTEGER,
    until_at    TEXT,
    after       TEXT,
    history_id  INTEGER
);

INSERT INTO m020_jobs (job_id, client_id, download_id, movie_id, series_id, until_at)
SELECT j.id, j.client_id, j.download_id, j.movie_id, j.series_id,
    CASE
        WHEN j.imported_at IS NOT NULL AND j.imported_at <> '' THEN
            CASE WHEN substr(j.imported_at, 20, 1) = '.'
                THEN substr(j.imported_at, 1, 19) || '.' || substr(substr(j.imported_at, 21, length(j.imported_at) - 21) || '000000000', 1, 9)
                ELSE substr(j.imported_at, 1, 19) || '.000000000' END
        WHEN j.added_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]*' THEN
            CASE WHEN substr(j.added_at, 20, 1) = '.'
                THEN substr(j.added_at, 1, 19) || '.' || substr(substr(j.added_at, 21, length(j.added_at) - 21) || '000000000', 1, 9)
                ELSE substr(j.added_at, 1, 19) || '.000000000' END
    END
FROM download_jobs j
WHERE j.origin = 'grab' AND j.grab_json IN ('', '{}');

-- A job's generation starts after the latest import of another job of its
-- client download ID imported before its until_at (or at all, for a job
-- without one).
-- Every spelling of each client download ID, by its key: a job's
-- earlier generation may be spelled with a tab or newline it lacks, or
-- the other way round.
CREATE TEMP TABLE m020_spellings (
    client_id    INTEGER NOT NULL,
    download_key TEXT    NOT NULL,
    download_id  TEXT    NOT NULL,
    PRIMARY KEY (client_id, download_key, download_id)
);

INSERT OR IGNORE INTO m020_spellings (client_id, download_key, download_id)
SELECT client_id, upper(trim(download_id, ' ' || char(9) || char(10) || char(13))), download_id FROM download_jobs;

UPDATE m020_jobs SET after = (
    SELECT max(o.imported) FROM (
        SELECT CASE WHEN substr(d.imported_at, 20, 1) = '.'
                THEN substr(d.imported_at, 1, 19) || '.' || substr(substr(d.imported_at, 21, length(d.imported_at) - 21) || '000000000', 1, 9)
                ELSE substr(d.imported_at, 1, 19) || '.000000000' END AS imported
        FROM download_jobs d
        WHERE d.client_id = m020_jobs.client_id AND d.id <> m020_jobs.job_id
          AND d.download_id IN (SELECT s.download_id FROM m020_spellings s
              WHERE s.client_id = m020_jobs.client_id AND s.download_key = upper(trim(m020_jobs.download_id, ' ' || char(9) || char(10) || char(13))))
          AND d.imported_at IS NOT NULL AND d.imported_at <> ''
    ) o
    WHERE m020_jobs.until_at IS NULL OR o.imported < m020_jobs.until_at
);

UPDATE m020_jobs SET history_id = (
    SELECT g.history_id FROM m020_grabs g
    WHERE g.download_key = upper(trim(m020_jobs.download_id, ' ' || char(9) || char(10) || char(13))) AND g.client_id = m020_jobs.client_id
      AND (g.movie_id = m020_jobs.movie_id OR g.series_id = m020_jobs.series_id)
      AND (m020_jobs.after IS NULL OR g.at > m020_jobs.after)
      AND (m020_jobs.until_at IS NULL OR g.at <= m020_jobs.until_at)
    ORDER BY g.at DESC, g.history_id DESC LIMIT 1
);

UPDATE download_jobs
SET indexer = CASE WHEN indexer = '' THEN coalesce((SELECT json_extract(h.data_json, '$.indexer') FROM history h
            WHERE h.id = (SELECT m.history_id FROM m020_jobs m WHERE m.job_id = download_jobs.id)), '') ELSE indexer END,
    protocol = CASE WHEN protocol = '' THEN coalesce((SELECT
            CASE lower(trim(CAST(json_extract(h.data_json, '$.protocol') AS TEXT)))
                WHEN 'usenet' THEN 'usenet' WHEN '1' THEN 'usenet'
                WHEN 'torrent' THEN 'torrent' WHEN '2' THEN 'torrent'
            END FROM history h
            WHERE h.id = (SELECT m.history_id FROM m020_jobs m WHERE m.job_id = download_jobs.id)), '') ELSE protocol END,
    quality_json = CASE WHEN quality_json = '' THEN coalesce((SELECT
            CASE WHEN json_valid(h.quality_json) AND coalesce(json_extract(h.quality_json, '$.quality.id'), 0) > 0 THEN h.quality_json END FROM history h
            WHERE h.id = (SELECT m.history_id FROM m020_jobs m WHERE m.job_id = download_jobs.id)), '') ELSE quality_json END,
    grab_json = (SELECT json_object(
        'title', h.source_title,
        'guid', coalesce(json_extract(h.data_json, '$.guid'), ''),
        'infoHash', upper(coalesce(json_extract(h.data_json, '$.torrentInfoHash'), '')),
        'publishedDate', coalesce(json_extract(h.data_json, '$.publishedDate'), ''),
        'languages', CASE WHEN json_valid(h.languages_json) AND json_type(h.languages_json) = 'array'
            THEN json(h.languages_json) ELSE json('[]') END) FROM history h
        WHERE h.id = (SELECT m.history_id FROM m020_jobs m WHERE m.job_id = download_jobs.id))
WHERE id IN (SELECT m.job_id FROM m020_jobs m WHERE m.history_id IS NOT NULL);

DROP TABLE m020_jobs;
DROP TABLE m020_spellings;
DROP TABLE m020_grabs;
