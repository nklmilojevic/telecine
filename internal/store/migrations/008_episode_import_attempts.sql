CREATE TABLE episode_import_attempts (
    id INTEGER PRIMARY KEY,
    client_id INTEGER NOT NULL CHECK (client_id > 0),
    download_id TEXT NOT NULL CHECK (download_id <> ''),
    generation TEXT NOT NULL CHECK (generation <> ''),
    series_id INTEGER NOT NULL CHECK (series_id > 0),
    plan_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (client_id, download_id, generation, series_id)
);

CREATE TABLE episode_import_commits (
    attempt_id INTEGER NOT NULL REFERENCES episode_import_attempts(id) ON DELETE CASCADE,
    source_path TEXT NOT NULL,
    episode_file_id INTEGER NOT NULL CHECK (episode_file_id > 0),
    video_json TEXT NOT NULL,
    PRIMARY KEY (attempt_id, source_path)
);
