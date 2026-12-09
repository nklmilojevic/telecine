-- Phase S1: TV Series, Episodes, Episode Files, Prowlarr Indexer Proxies & Stats,
-- and additive TV support columns on root_folders, history, and blocklist.

CREATE TABLE series (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tvdb_id INTEGER NOT NULL UNIQUE,
    tmdb_id INTEGER NOT NULL DEFAULT 0,
    imdb_id TEXT NOT NULL DEFAULT '',
    tvmaze_id INTEGER NOT NULL DEFAULT 0,
    title TEXT NOT NULL,
    original_title TEXT NOT NULL DEFAULT '',
    sort_title TEXT NOT NULL DEFAULT '',
    clean_title TEXT NOT NULL DEFAULT '',
    title_slug TEXT NOT NULL DEFAULT '',
    year INTEGER NOT NULL DEFAULT 0,
    overview TEXT NOT NULL DEFAULT '',
    runtime INTEGER NOT NULL DEFAULT 0,
    network TEXT NOT NULL DEFAULT '',
    air_time TEXT NOT NULL DEFAULT '',
    certification TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'continuing',
    series_type TEXT NOT NULL DEFAULT 'standard',
    monitored INTEGER NOT NULL DEFAULT 1,
    season_folder INTEGER NOT NULL DEFAULT 1,
    use_scene_numbering INTEGER NOT NULL DEFAULT 0,
    path TEXT NOT NULL DEFAULT '',
    root_folder_path TEXT NOT NULL DEFAULT '',
    quality_profile_id INTEGER NOT NULL REFERENCES quality_profiles(id),
    original_language_id INTEGER NOT NULL DEFAULT 1,
    genres_json TEXT NOT NULL DEFAULT '[]',
    ratings_json TEXT NOT NULL DEFAULT '{}',
    images_json TEXT NOT NULL DEFAULT '[]',
    first_aired TEXT,
    added_at TEXT NOT NULL,
    last_info_sync TEXT
);

CREATE INDEX idx_series_tmdb_id ON series(tmdb_id);
CREATE INDEX idx_series_imdb_id ON series(imdb_id);
CREATE INDEX idx_series_status ON series(status);
CREATE INDEX idx_series_quality_profile_id ON series(quality_profile_id);

CREATE TABLE series_alt_titles (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    title TEXT NOT NULL,
    clean_title TEXT NOT NULL,
    season_number INTEGER,
    scene_season_number INTEGER
);

CREATE INDEX idx_series_alt_titles_series_id ON series_alt_titles(series_id);
CREATE INDEX idx_series_alt_titles_clean_title ON series_alt_titles(clean_title);

CREATE TABLE seasons (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    season_number INTEGER NOT NULL,
    monitored INTEGER NOT NULL DEFAULT 1,
    UNIQUE (series_id, season_number)
);

CREATE INDEX idx_seasons_series_id ON seasons(series_id);

CREATE TABLE episode_files (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    season_number INTEGER NOT NULL,
    relative_path TEXT NOT NULL,
    path TEXT NOT NULL DEFAULT '',
    size INTEGER NOT NULL DEFAULT 0,
    date_added TEXT NOT NULL,
    original_file_path TEXT NOT NULL DEFAULT '',
    scene_name TEXT NOT NULL DEFAULT '',
    release_group TEXT NOT NULL DEFAULT '',
    quality_json TEXT NOT NULL,
    languages_json TEXT NOT NULL DEFAULT '[]',
    indexer_flags INTEGER NOT NULL DEFAULT 0,
    media_info_json TEXT
);

CREATE INDEX idx_episode_files_series_id ON episode_files(series_id);
CREATE INDEX idx_episode_files_season_number ON episode_files(series_id, season_number);

CREATE TABLE episodes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    tvdb_id INTEGER NOT NULL DEFAULT 0,
    season_number INTEGER NOT NULL,
    episode_number INTEGER NOT NULL,
    absolute_episode_number INTEGER,
    scene_season_number INTEGER,
    scene_episode_number INTEGER,
    scene_absolute_episode_number INTEGER,
    title TEXT NOT NULL DEFAULT '',
    overview TEXT NOT NULL DEFAULT '',
    air_date TEXT NOT NULL DEFAULT '',
    air_date_utc TEXT,
    runtime INTEGER NOT NULL DEFAULT 0,
    monitored INTEGER NOT NULL DEFAULT 1,
    episode_file_id INTEGER REFERENCES episode_files(id) ON DELETE SET NULL,
    finale_type TEXT NOT NULL DEFAULT '',
    grabbed INTEGER NOT NULL DEFAULT 0,
    UNIQUE (series_id, season_number, episode_number)
);

CREATE INDEX idx_episodes_series_id ON episodes(series_id);
CREATE INDEX idx_episodes_air_date_utc ON episodes(air_date_utc);
CREATE INDEX idx_episodes_episode_file_id ON episodes(episode_file_id);

CREATE TABLE series_tags (
    series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    tag_id INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    PRIMARY KEY (series_id, tag_id)
);

CREATE INDEX idx_series_tags_tag_id ON series_tags(tag_id);

CREATE TABLE series_import_exclusions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tvdb_id INTEGER NOT NULL UNIQUE,
    title TEXT NOT NULL
);

-- Dedicated TV blocklist table: blocklist.movie_id in 001_initial.sql is NOT NULL REFERENCES movies(id),
-- so TV-only blocklist entries live here while blocklist also gains additive series_id/episode_ids_json columns.
CREATE TABLE series_blocklist (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    series_id INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    episode_ids_json TEXT NOT NULL DEFAULT '[]',
    source_title TEXT NOT NULL,
    quality_json TEXT NOT NULL,
    languages_json TEXT NOT NULL DEFAULT '[]',
    protocol TEXT NOT NULL,
    indexer TEXT NOT NULL DEFAULT '',
    indexer_flags INTEGER NOT NULL DEFAULT 0,
    torrent_infohash TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT '',
    published_date TEXT,
    date TEXT NOT NULL
);

CREATE INDEX idx_series_blocklist_series_id ON series_blocklist(series_id);
CREATE INDEX idx_series_blocklist_infohash ON series_blocklist(torrent_infohash);

CREATE TABLE indexer_proxies (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    settings_json TEXT NOT NULL DEFAULT '{}',
    tags_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE indexer_stats (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    indexer_id INTEGER NOT NULL REFERENCES indexers(id) ON DELETE CASCADE,
    event_type TEXT NOT NULL,
    query TEXT NOT NULL DEFAULT '',
    categories_json TEXT NOT NULL DEFAULT '[]',
    successful INTEGER NOT NULL DEFAULT 1,
    elapsed_ms INTEGER NOT NULL DEFAULT 0,
    result_count INTEGER NOT NULL DEFAULT 0,
    error_message TEXT NOT NULL DEFAULT '',
    date TEXT NOT NULL
);

CREATE INDEX idx_indexer_stats_indexer_date ON indexer_stats(indexer_id, date DESC);

-- Additive columns on existing v1 tables (safe for existing movie databases).
ALTER TABLE root_folders ADD COLUMN media_type TEXT NOT NULL DEFAULT 'movie';
ALTER TABLE history ADD COLUMN series_id INTEGER REFERENCES series(id) ON DELETE CASCADE;
ALTER TABLE history ADD COLUMN episode_id INTEGER REFERENCES episodes(id) ON DELETE CASCADE;
ALTER TABLE blocklist ADD COLUMN series_id INTEGER REFERENCES series(id) ON DELETE CASCADE;
ALTER TABLE blocklist ADD COLUMN episode_ids_json TEXT NOT NULL DEFAULT '[]';

CREATE INDEX idx_root_folders_media_type ON root_folders(media_type);
CREATE INDEX idx_history_series_id ON history(series_id);
CREATE INDEX idx_history_episode_id ON history(episode_id);
CREATE INDEX idx_blocklist_series_id ON blocklist(series_id);
