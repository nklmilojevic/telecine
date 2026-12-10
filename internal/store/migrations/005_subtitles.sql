-- Built-in Subtitles (Bazarr-style) tables and movie/series profile links.

CREATE TABLE subtitle_profiles (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    items_json TEXT NOT NULL DEFAULT '[]',
    cutoff_code2 TEXT NOT NULL DEFAULT '',
    must_contain_json TEXT NOT NULL DEFAULT '[]',
    must_not_contain_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE subtitle_providers (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 0,
    priority INTEGER NOT NULL DEFAULT 1,
    settings_json TEXT NOT NULL DEFAULT '{}'
);

CREATE TABLE subtitle_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    media_type TEXT NOT NULL,
    movie_id INTEGER REFERENCES movies(id) ON DELETE CASCADE,
    series_id INTEGER REFERENCES series(id) ON DELETE CASCADE,
    episode_id INTEGER REFERENCES episodes(id) ON DELETE CASCADE,
    action TEXT NOT NULL,
    provider TEXT NOT NULL DEFAULT '',
    language TEXT NOT NULL,
    forced INTEGER NOT NULL DEFAULT 0,
    hi INTEGER NOT NULL DEFAULT 0,
    score REAL NOT NULL DEFAULT 0,
    subtitle_path TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX idx_subtitle_history_created_at ON subtitle_history(created_at DESC);
CREATE INDEX idx_subtitle_history_movie_id ON subtitle_history(movie_id);
CREATE INDEX idx_subtitle_history_episode_id ON subtitle_history(episode_id);

CREATE TABLE subtitle_blocklist (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    media_type TEXT NOT NULL,
    movie_id INTEGER REFERENCES movies(id) ON DELETE CASCADE,
    episode_id INTEGER REFERENCES episodes(id) ON DELETE CASCADE,
    provider TEXT NOT NULL,
    provider_sub_id TEXT NOT NULL,
    language TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_subtitle_blocklist_lookup ON subtitle_blocklist(provider, provider_sub_id);

ALTER TABLE movies ADD COLUMN subtitle_profile_id INTEGER REFERENCES subtitle_profiles(id) ON DELETE SET NULL;
ALTER TABLE series ADD COLUMN subtitle_profile_id INTEGER REFERENCES subtitle_profiles(id) ON DELETE SET NULL;
