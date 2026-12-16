-- One row per filesystem step of a journaled group (an import, move, rename
-- or delete). internal/fsjournal is the only writer. job_id gains its
-- reference to download_jobs when that table exists.
CREATE TABLE file_ops (
    id           INTEGER PRIMARY KEY,
    group_id     TEXT    NOT NULL,
    seq          INTEGER NOT NULL,
    job_id       INTEGER,
    media_type   TEXT    NOT NULL,
    media_id     INTEGER NOT NULL,
    kind         TEXT    NOT NULL CHECK (kind IN
                   ('place','retire','remove_source','rename','move_dir','remove',
                    'make_dir','remove_dir')),
    -- How a place op creates its destination; recovery needs it to tell
    -- the op's own hard link from someone else's.
    place_mode   TEXT    NOT NULL DEFAULT '' CHECK (place_mode IN ('', 'link', 'copy')),
    src          TEXT    NOT NULL DEFAULT '',
    dst          TEXT    NOT NULL DEFAULT '',
    hold_path    TEXT    NOT NULL DEFAULT '',
    -- set on retire and remove ops that move the file to the recycle bin
    recycle_to   TEXT    NOT NULL DEFAULT '',
    -- the copy a recycle across filesystems published at recycle_to,
    -- recorded before it was published, so a retry can verify it
    recycle_identity TEXT NOT NULL DEFAULT '{}',
    -- the configured roots the group's paths were under when it was intended,
    -- as a JSON array of {path, real}: each prefix and the directory it
    -- resolved to then; recovery stays confined to them and refuses a root
    -- that now resolves elsewhere
    roots        TEXT    NOT NULL DEFAULT '[]',
    src_identity TEXT    NOT NULL DEFAULT '{}',
    dst_identity TEXT    NOT NULL DEFAULT '{}',
    status       TEXT    NOT NULL CHECK (status IN ('intent','applied','done','aborted')),
    created_at   TEXT    NOT NULL,
    finished_at  TEXT,
    UNIQUE (group_id, seq)
);

CREATE INDEX idx_file_ops_open ON file_ops(media_type, media_id, group_id)
    WHERE status IN ('intent', 'applied');
