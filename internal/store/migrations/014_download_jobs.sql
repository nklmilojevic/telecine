-- One row per client item behind a download ID: a generation of a download.
-- It is the only record of where a download is in its lifecycle; the queue
-- shows it, and nothing reads history to decide it. internal/jobs is the
-- only writer of state, and only through domain.DownloadJobFacts.Next.
CREATE TABLE download_jobs (
    id            INTEGER PRIMARY KEY,
    client_id     INTEGER NOT NULL CHECK (client_id > 0),
    -- normalised as the client's ID is compared: trimmed, upper-case
    download_id   TEXT    NOT NULL CHECK (download_id <> '' AND download_id = upper(trim(download_id))),
    -- the client's identity of the item behind the ID (download.Generation);
    -- '' is unknown, and such a job is never removed on an import's proof
    generation    TEXT    NOT NULL DEFAULT '',
    origin        TEXT    NOT NULL CHECK (origin IN ('grab', 'external', 'manual')),
    media_type    TEXT    NOT NULL CHECK (media_type IN ('movie', 'series')),
    movie_id      INTEGER CHECK (movie_id IS NULL OR media_type = 'movie'),
    series_id     INTEGER CHECK (series_id IS NULL OR media_type = 'series'),
    episode_ids   TEXT    NOT NULL DEFAULT '[]',
    season_number INTEGER,
    release_title TEXT    NOT NULL DEFAULT '',
    protocol      TEXT    NOT NULL DEFAULT '',
    indexer       TEXT    NOT NULL DEFAULT '',
    -- the grabbed or parsed quality, '' when none is known
    quality_json  TEXT    NOT NULL DEFAULT '',
    size          INTEGER NOT NULL DEFAULT 0,
    output_path   TEXT    NOT NULL DEFAULT '',
    -- what the grab knew about the release: guid, info hash, publish date,
    -- languages; the blocklist reads it
    grab_json     TEXT    NOT NULL DEFAULT '{}',
    state         TEXT    NOT NULL CHECK (state IN
                    ('grabbed', 'downloading', 'completed', 'importing', 'import_blocked', 'imported',
                     'removal_authorised', 'removed', 'failed', 'ignored', 'gone')),
    -- who authorised removing the item from its client: a proven import of
    -- this generation, the user, or the cleanup of a failed download
    removal       TEXT    NOT NULL DEFAULT '' CHECK (removal IN ('', 'import', 'user', 'failed')),
    -- source inventory, identities and targets of the import
    plan_json     TEXT    NOT NULL DEFAULT '{}',
    -- Telecine's own messages about the job; the client's are live data
    status_messages TEXT  NOT NULL DEFAULT '[]',
    added_at      TEXT    NOT NULL,
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL,
    imported_at   TEXT,
    removed_at    TEXT,
    -- A removal is recorded exactly while it is authorised or done.
    CHECK ((state IN ('removal_authorised', 'removed')) = (removal <> '')),
    -- I3 and I6: only the user removes an item of unknown generation.
    CHECK (generation <> '' OR removal IN ('', 'user'))
);

-- One job per known generation of a download.
CREATE UNIQUE INDEX idx_download_jobs_generation
    ON download_jobs(client_id, download_id, generation) WHERE generation <> '';

-- At most one open job waits for its generation; finished jobs of unknown
-- generation (imports from before download jobs) do not block a new grab.
CREATE UNIQUE INDEX idx_download_jobs_unbound_open
    ON download_jobs(client_id, download_id) WHERE generation = ''
    AND state IN ('grabbed', 'downloading', 'completed', 'importing', 'import_blocked');

-- The queue: every job not finished.
CREATE INDEX idx_download_jobs_live
    ON download_jobs(client_id, download_id) WHERE state NOT IN ('removed', 'ignored', 'gone');

-- file_ops.job_id gains its reference, as 010 promised. SQLite adds a
-- foreign key only by rebuilding the table; the columns keep their order.
CREATE TABLE file_ops_new (
    id           INTEGER PRIMARY KEY,
    group_id     TEXT    NOT NULL,
    seq          INTEGER NOT NULL,
    job_id       INTEGER REFERENCES download_jobs(id) ON DELETE SET NULL,
    media_type   TEXT    NOT NULL,
    media_id     INTEGER NOT NULL,
    kind         TEXT    NOT NULL CHECK (kind IN
                   ('place','retire','remove_source','rename','move_dir','remove',
                    'make_dir','remove_dir')),
    place_mode   TEXT    NOT NULL DEFAULT '' CHECK (place_mode IN ('', 'link', 'copy')),
    src          TEXT    NOT NULL DEFAULT '',
    dst          TEXT    NOT NULL DEFAULT '',
    hold_path    TEXT    NOT NULL DEFAULT '',
    recycle_to   TEXT    NOT NULL DEFAULT '',
    recycle_identity TEXT NOT NULL DEFAULT '{}',
    roots        TEXT    NOT NULL DEFAULT '[]',
    src_identity TEXT    NOT NULL DEFAULT '{}',
    dst_identity TEXT    NOT NULL DEFAULT '{}',
    status       TEXT    NOT NULL CHECK (status IN ('intent','applied','done','aborted')),
    created_at   TEXT    NOT NULL,
    finished_at  TEXT,
    UNIQUE (group_id, seq)
);

-- No op names a job yet; the foreign key check after the migration proves it.
INSERT INTO file_ops_new (
    id, group_id, seq, job_id, media_type, media_id, kind, place_mode, src, dst, hold_path,
    recycle_to, recycle_identity, roots, src_identity, dst_identity, status, created_at, finished_at
)
SELECT
    id, group_id, seq, job_id, media_type, media_id, kind, place_mode, src, dst, hold_path,
    recycle_to, recycle_identity, roots, src_identity, dst_identity, status, created_at, finished_at
FROM file_ops;

DROP TABLE file_ops;
ALTER TABLE file_ops_new RENAME TO file_ops;

CREATE INDEX idx_file_ops_open ON file_ops(media_type, media_id, group_id)
    WHERE status IN ('intent', 'applied');
CREATE INDEX idx_file_ops_refused_removals ON file_ops(media_type, media_id, id)
    WHERE kind = 'remove_source' AND status = 'aborted';
CREATE INDEX idx_file_ops_job ON file_ops(job_id) WHERE job_id IS NOT NULL;
