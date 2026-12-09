CREATE TABLE settings (
    key TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE root_folders (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    path TEXT NOT NULL UNIQUE,
    accessible INTEGER NOT NULL DEFAULT 1,
    free_space INTEGER,
    total_space INTEGER,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE quality_definitions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    quality_id INTEGER NOT NULL UNIQUE,
    title TEXT NOT NULL,
    group_name TEXT NOT NULL DEFAULT '',
    weight INTEGER NOT NULL DEFAULT 0,
    min_size REAL NOT NULL DEFAULT 0,
    max_size REAL,
    preferred_size REAL
);

CREATE TABLE quality_profiles (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    upgrade_allowed INTEGER NOT NULL DEFAULT 1,
    cutoff INTEGER NOT NULL,
    items_json TEXT NOT NULL,
    min_format_score INTEGER NOT NULL DEFAULT 0,
    cutoff_format_score INTEGER NOT NULL DEFAULT 0,
    min_upgrade_format_score INTEGER NOT NULL DEFAULT 0,
    format_items_json TEXT NOT NULL DEFAULT '[]',
    language_id INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE custom_formats (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    include_custom_format_when_renaming INTEGER NOT NULL DEFAULT 0,
    specifications_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE movies (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tmdb_id INTEGER NOT NULL UNIQUE,
    imdb_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    original_title TEXT NOT NULL DEFAULT '',
    sort_title TEXT NOT NULL DEFAULT '',
    clean_title TEXT NOT NULL DEFAULT '',
    year INTEGER NOT NULL DEFAULT 0,
    secondary_year INTEGER,
    overview TEXT NOT NULL DEFAULT '',
    runtime INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'tba',
    minimum_availability TEXT NOT NULL DEFAULT 'announced',
    monitored INTEGER NOT NULL DEFAULT 1,
    path TEXT NOT NULL DEFAULT '',
    root_folder_path TEXT NOT NULL DEFAULT '',
    quality_profile_id INTEGER NOT NULL REFERENCES quality_profiles(id),
    collection_tmdb_id INTEGER,
    collection_title TEXT NOT NULL DEFAULT '',
    original_language_id INTEGER NOT NULL DEFAULT 1,
    genres_json TEXT NOT NULL DEFAULT '[]',
    certification TEXT NOT NULL DEFAULT '',
    studio TEXT NOT NULL DEFAULT '',
    website TEXT NOT NULL DEFAULT '',
    youtube_trailer_id TEXT NOT NULL DEFAULT '',
    popularity REAL NOT NULL DEFAULT 0,
    ratings_json TEXT NOT NULL DEFAULT '{}',
    images_json TEXT NOT NULL DEFAULT '[]',
    in_cinemas TEXT,
    physical_release TEXT,
    digital_release TEXT,
    added_at TEXT NOT NULL,
    last_info_sync TEXT,
    last_search_time TEXT
);

CREATE INDEX idx_movies_imdb_id ON movies(imdb_id);
CREATE INDEX idx_movies_quality_profile_id ON movies(quality_profile_id);
CREATE INDEX idx_movies_status ON movies(status);

CREATE TABLE movie_alt_titles (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    movie_id INTEGER NOT NULL REFERENCES movies(id) ON DELETE CASCADE,
    source_type TEXT NOT NULL DEFAULT 'tmdb',
    title TEXT NOT NULL,
    clean_title TEXT NOT NULL
);

CREATE INDEX idx_movie_alt_titles_movie_id ON movie_alt_titles(movie_id);
CREATE INDEX idx_movie_alt_titles_clean_title ON movie_alt_titles(clean_title);

CREATE TABLE movie_files (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    movie_id INTEGER NOT NULL REFERENCES movies(id) ON DELETE CASCADE,
    relative_path TEXT NOT NULL,
    path TEXT NOT NULL DEFAULT '',
    size INTEGER NOT NULL DEFAULT 0,
    date_added TEXT NOT NULL,
    original_file_path TEXT NOT NULL DEFAULT '',
    scene_name TEXT NOT NULL DEFAULT '',
    release_group TEXT NOT NULL DEFAULT '',
    edition TEXT NOT NULL DEFAULT '',
    quality_json TEXT NOT NULL,
    languages_json TEXT NOT NULL DEFAULT '[]',
    indexer_flags INTEGER NOT NULL DEFAULT 0,
    media_info_json TEXT
);

CREATE INDEX idx_movie_files_movie_id ON movie_files(movie_id);

CREATE TABLE tags (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    label TEXT NOT NULL UNIQUE
);

CREATE TABLE movie_tags (
    movie_id INTEGER NOT NULL REFERENCES movies(id) ON DELETE CASCADE,
    tag_id INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    PRIMARY KEY (movie_id, tag_id)
);

CREATE INDEX idx_movie_tags_tag_id ON movie_tags(tag_id);

CREATE TABLE indexers (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    enabled INTEGER NOT NULL DEFAULT 1,
    enable_rss INTEGER NOT NULL DEFAULT 1,
    enable_automatic_search INTEGER NOT NULL DEFAULT 1,
    enable_interactive_search INTEGER NOT NULL DEFAULT 1,
    priority INTEGER NOT NULL DEFAULT 25,
    settings_json TEXT NOT NULL DEFAULT '{}',
    tags_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE download_clients (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    enabled INTEGER NOT NULL DEFAULT 1,
    priority INTEGER NOT NULL DEFAULT 1,
    remove_completed_downloads INTEGER NOT NULL DEFAULT 1,
    remove_failed_downloads INTEGER NOT NULL DEFAULT 1,
    settings_json TEXT NOT NULL DEFAULT '{}',
    tags_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE notifications (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    enabled INTEGER NOT NULL DEFAULT 1,
    triggers_json TEXT NOT NULL DEFAULT '{}',
    settings_json TEXT NOT NULL DEFAULT '{}',
    tags_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE import_lists (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    name TEXT NOT NULL UNIQUE,
    enabled INTEGER NOT NULL DEFAULT 1,
    enable_auto INTEGER NOT NULL DEFAULT 1,
    quality_profile_id INTEGER NOT NULL REFERENCES quality_profiles(id),
    root_folder_path TEXT NOT NULL,
    minimum_availability TEXT NOT NULL DEFAULT 'announced',
    search_on_add INTEGER NOT NULL DEFAULT 0,
    settings_json TEXT NOT NULL DEFAULT '{}',
    tags_json TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE remote_path_mappings (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    host TEXT NOT NULL,
    remote_path TEXT NOT NULL,
    local_path TEXT NOT NULL,
    UNIQUE (host, remote_path, local_path)
);

CREATE TABLE history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    movie_id INTEGER REFERENCES movies(id) ON DELETE CASCADE,
    source_title TEXT NOT NULL,
    quality_json TEXT NOT NULL,
    languages_json TEXT NOT NULL DEFAULT '[]',
    event_type TEXT NOT NULL,
    download_id TEXT NOT NULL DEFAULT '',
    data_json TEXT NOT NULL DEFAULT '{}',
    date TEXT NOT NULL
);

CREATE INDEX idx_history_movie_id ON history(movie_id);
CREATE INDEX idx_history_download_id ON history(download_id);
CREATE INDEX idx_history_date ON history(date DESC);

CREATE TABLE blocklist (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    movie_id INTEGER NOT NULL REFERENCES movies(id) ON DELETE CASCADE,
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

CREATE INDEX idx_blocklist_movie_id ON blocklist(movie_id);
CREATE INDEX idx_blocklist_infohash ON blocklist(torrent_infohash);

CREATE TABLE commands (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    body_json TEXT NOT NULL DEFAULT '{}',
    priority INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'queued',
    trigger_source TEXT NOT NULL DEFAULT 'manual',
    deduplication_key TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT '',
    exception TEXT NOT NULL DEFAULT '',
    queued_at TEXT NOT NULL,
    started_at TEXT,
    ended_at TEXT
);

CREATE INDEX idx_commands_status ON commands(status);
CREATE INDEX idx_commands_dedup_key ON commands(deduplication_key);

CREATE TABLE metadata_cache (
    cache_key TEXT PRIMARY KEY,
    payload_json TEXT NOT NULL,
    etag TEXT NOT NULL DEFAULT '',
    fetched_at TEXT NOT NULL,
    expires_at TEXT NOT NULL
);

CREATE INDEX idx_metadata_cache_expires_at ON metadata_cache(expires_at);

CREATE TABLE import_exclusions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tmdb_id INTEGER NOT NULL UNIQUE,
    movie_title TEXT NOT NULL,
    movie_year INTEGER NOT NULL DEFAULT 0
);
