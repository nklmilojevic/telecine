-- Scope quality_profiles and custom_formats by media_type ('movie' vs 'series')
-- so Radarr and Sonarr profiles/CFs with identical names (e.g. HD-1080p, LQ)
-- never overwrite each other on migration or Recyclarr sync.

CREATE TABLE quality_profiles_new (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    media_type TEXT NOT NULL DEFAULT 'movie',
    upgrade_allowed INTEGER NOT NULL DEFAULT 1,
    cutoff INTEGER NOT NULL,
    items_json TEXT NOT NULL,
    min_format_score INTEGER NOT NULL DEFAULT 0,
    cutoff_format_score INTEGER NOT NULL DEFAULT 0,
    min_upgrade_format_score INTEGER NOT NULL DEFAULT 0,
    format_items_json TEXT NOT NULL DEFAULT '[]',
    language_id INTEGER NOT NULL DEFAULT 1,
    UNIQUE (name, media_type)
);

INSERT INTO quality_profiles_new (
    id, name, media_type, upgrade_allowed, cutoff, items_json,
    min_format_score, cutoff_format_score, min_upgrade_format_score,
    format_items_json, language_id
)
SELECT
    id, name, 'movie', upgrade_allowed, cutoff, items_json,
    min_format_score, cutoff_format_score, min_upgrade_format_score,
    format_items_json, language_id
FROM quality_profiles;

DROP TABLE quality_profiles;
ALTER TABLE quality_profiles_new RENAME TO quality_profiles;

UPDATE quality_profiles
SET media_type = 'series'
WHERE id IN (SELECT DISTINCT quality_profile_id FROM series)
  AND id NOT IN (SELECT DISTINCT quality_profile_id FROM movies);

CREATE INDEX idx_quality_profiles_media_type ON quality_profiles(media_type);

CREATE TABLE custom_formats_new (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    media_type TEXT NOT NULL DEFAULT 'movie',
    include_custom_format_when_renaming INTEGER NOT NULL DEFAULT 0,
    specifications_json TEXT NOT NULL DEFAULT '[]',
    UNIQUE (name, media_type)
);

INSERT INTO custom_formats_new (
    id, name, media_type, include_custom_format_when_renaming, specifications_json
)
SELECT
    id, name, 'movie', include_custom_format_when_renaming, specifications_json
FROM custom_formats;

DROP TABLE custom_formats;
ALTER TABLE custom_formats_new RENAME TO custom_formats;

CREATE INDEX idx_custom_formats_media_type ON custom_formats(media_type);
