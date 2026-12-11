-- name: CreateRootFolderWithMediaType :one
INSERT INTO root_folders (path, accessible, free_space, total_space, media_type, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: ListRootFoldersByMediaType :many
SELECT * FROM root_folders
WHERE media_type = ?
ORDER BY path;

-- name: CreateSeries :one
INSERT INTO series (
    tvdb_id, tmdb_id, imdb_id, tvmaze_id, title, original_title,
    sort_title, clean_title, title_slug, year, overview, runtime,
    network, air_time, certification, status, series_type, monitored,
    season_folder, use_scene_numbering, path, root_folder_path,
    quality_profile_id, original_language_id, genres_json, ratings_json,
    images_json, first_aired, added_at, last_info_sync
) VALUES (
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?
)
RETURNING *;

-- name: InsertSeriesWithID :one
INSERT INTO series (
    id, tvdb_id, tmdb_id, imdb_id, tvmaze_id, title, original_title,
    sort_title, clean_title, title_slug, year, overview, runtime,
    network, air_time, certification, status, series_type, monitored,
    season_folder, use_scene_numbering, path, root_folder_path,
    quality_profile_id, original_language_id, genres_json, ratings_json,
    images_json, first_aired, added_at, last_info_sync
) VALUES (
    ?, ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?
)
RETURNING *;

-- name: GetSeries :one
SELECT * FROM series WHERE id = ?;

-- name: GetSeriesByTVDBID :one
SELECT * FROM series WHERE tvdb_id = ?;

-- name: GetSeriesByTMDBID :many
SELECT * FROM series WHERE tmdb_id = ? ORDER BY id;

-- name: GetSeriesByIMDbID :many
SELECT * FROM series WHERE imdb_id = ? ORDER BY id;

-- name: GetSeriesByTitleSlug :one
SELECT * FROM series WHERE title_slug = ?;

-- name: ListSeries :many
SELECT * FROM series ORDER BY sort_title, title, id;

-- name: CountSeries :one
SELECT COUNT(*) FROM series;

-- name: UpdateSeries :one
UPDATE series
SET tmdb_id = ?, imdb_id = ?, tvmaze_id = ?, title = ?, original_title = ?,
    sort_title = ?, clean_title = ?, title_slug = ?, year = ?, overview = ?,
    runtime = ?, network = ?, air_time = ?, certification = ?, status = ?,
    series_type = ?, monitored = ?, season_folder = ?, use_scene_numbering = ?,
    path = ?, root_folder_path = ?, quality_profile_id = ?, original_language_id = ?,
    genres_json = ?, ratings_json = ?, images_json = ?, first_aired = ?,
    last_info_sync = ?
WHERE id = ?
RETURNING *;

-- name: DeleteSeries :exec
DELETE FROM series WHERE id = ?;

-- name: AddSeriesAltTitle :one
INSERT INTO series_alt_titles (series_id, title, clean_title, season_number, scene_season_number)
VALUES (?, ?, ?, ?, ?)
RETURNING *;

-- name: ListSeriesAltTitles :many
SELECT * FROM series_alt_titles WHERE series_id = ? ORDER BY id;

-- name: ListAllSeriesAltTitles :many
SELECT * FROM series_alt_titles ORDER BY series_id, id;

-- name: DeleteSeriesAltTitlesBySeries :exec
DELETE FROM series_alt_titles WHERE series_id = ?;

-- name: UpsertSeason :one
INSERT INTO seasons (series_id, season_number, monitored)
VALUES (?, ?, ?)
ON CONFLICT(series_id, season_number) DO UPDATE SET
    monitored = excluded.monitored
RETURNING *;

-- name: ListSeasonsBySeries :many
SELECT * FROM seasons WHERE series_id = ? ORDER BY season_number;

-- name: ListAllSeasons :many
SELECT * FROM seasons ORDER BY series_id, season_number;

-- name: UpdateSeasonMonitored :one
UPDATE seasons
SET monitored = ?
WHERE series_id = ? AND season_number = ?
RETURNING *;

-- name: DeleteSeasonsBySeries :exec
DELETE FROM seasons WHERE series_id = ?;

-- name: CreateEpisodeFile :one
INSERT INTO episode_files (
    series_id, season_number, relative_path, path, size, date_added,
    original_file_path, scene_name, release_group, quality_json,
    languages_json, indexer_flags, media_info_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: InsertEpisodeFileWithID :one
INSERT INTO episode_files (
    id, series_id, season_number, relative_path, path, size, date_added,
    original_file_path, scene_name, release_group, quality_json,
    languages_json, indexer_flags, media_info_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetEpisodeFile :one
SELECT * FROM episode_files WHERE id = ?;

-- name: ListEpisodeFilesBySeries :many
SELECT * FROM episode_files WHERE series_id = ? ORDER BY season_number, id;

-- name: ListEpisodeFilesBySeason :many
SELECT * FROM episode_files WHERE series_id = ? AND season_number = ? ORDER BY id;

-- name: ListEpisodeFiles :many
SELECT * FROM episode_files ORDER BY id;

-- name: UpdateEpisodeFile :one
UPDATE episode_files
SET season_number = ?, relative_path = ?, path = ?, size = ?,
    original_file_path = ?, scene_name = ?, release_group = ?,
    quality_json = ?, languages_json = ?, indexer_flags = ?, media_info_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteEpisodeFile :exec
DELETE FROM episode_files WHERE id = ?;

-- name: CreateEpisode :one
INSERT INTO episodes (
    series_id, tvdb_id, season_number, episode_number,
    absolute_episode_number, scene_season_number, scene_episode_number,
    scene_absolute_episode_number, title, overview, air_date, air_date_utc,
    runtime, monitored, episode_file_id, finale_type, grabbed
) VALUES (
    ?, ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?
)
RETURNING *;

-- name: InsertEpisodeWithID :one
INSERT INTO episodes (
    id, series_id, tvdb_id, season_number, episode_number,
    absolute_episode_number, scene_season_number, scene_episode_number,
    scene_absolute_episode_number, title, overview, air_date, air_date_utc,
    runtime, monitored, episode_file_id, finale_type, grabbed
) VALUES (
    ?, ?, ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?
)
RETURNING *;

-- name: UpsertEpisode :one
INSERT INTO episodes (
    series_id, tvdb_id, season_number, episode_number,
    absolute_episode_number, scene_season_number, scene_episode_number,
    scene_absolute_episode_number, title, overview, air_date, air_date_utc,
    runtime, monitored, episode_file_id, finale_type, grabbed
) VALUES (
    ?, ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?
)
ON CONFLICT(series_id, season_number, episode_number) DO UPDATE SET
    tvdb_id = excluded.tvdb_id,
    absolute_episode_number = excluded.absolute_episode_number,
    scene_season_number = excluded.scene_season_number,
    scene_episode_number = excluded.scene_episode_number,
    scene_absolute_episode_number = excluded.scene_absolute_episode_number,
    title = excluded.title,
    overview = excluded.overview,
    air_date = excluded.air_date,
    air_date_utc = excluded.air_date_utc,
    runtime = excluded.runtime,
    monitored = excluded.monitored,
    finale_type = excluded.finale_type
RETURNING *;

-- name: GetEpisode :one
SELECT * FROM episodes WHERE id = ?;

-- name: GetEpisodeBySeriesSeasonEpisode :one
SELECT * FROM episodes WHERE series_id = ? AND season_number = ? AND episode_number = ?;

-- name: ListEpisodesBySeries :many
SELECT * FROM episodes WHERE series_id = ? ORDER BY season_number, episode_number, id;

-- name: ListEpisodesBySeason :many
SELECT * FROM episodes WHERE series_id = ? AND season_number = ? ORDER BY episode_number, id;

-- name: ListEpisodesByEpisodeFile :many
SELECT * FROM episodes WHERE episode_file_id = ? ORDER BY season_number, episode_number, id;

-- name: CountEpisodesByFile :many
SELECT episode_file_id, COUNT(*) AS episode_count
FROM episodes
WHERE episode_file_id IS NOT NULL
GROUP BY episode_file_id;

-- name: CountEpisodesByFileIDs :many
SELECT episode_file_id, COUNT(*) AS episode_count
FROM episodes
WHERE episode_file_id IN (sqlc.slice('file_ids'))
GROUP BY episode_file_id;

-- name: ListEpisodesByAirDateRange :many
SELECT * FROM episodes
WHERE air_date_utc IS NOT NULL
  AND air_date_utc >= ?
  AND air_date_utc <= ?
ORDER BY air_date_utc ASC, series_id ASC, season_number ASC, episode_number ASC;

-- name: ListMonitoredEpisodesByAirDateRange :many
SELECT e.*
FROM episodes e
INNER JOIN series s ON s.id = e.series_id
WHERE e.monitored = 1
  AND s.monitored = 1
  AND e.air_date_utc IS NOT NULL
  AND e.air_date_utc >= ?
  AND e.air_date_utc <= ?
ORDER BY e.air_date_utc ASC, e.series_id ASC, e.season_number ASC, e.episode_number ASC;

-- name: ListMissingEpisodes :many
SELECT e.*
FROM episodes e
INNER JOIN series s ON s.id = e.series_id
WHERE e.monitored = 1
  AND s.monitored = 1
  AND e.episode_file_id IS NULL
  AND e.air_date_utc IS NOT NULL
  AND e.air_date_utc <= ?
ORDER BY e.air_date_utc DESC, e.id DESC
LIMIT ? OFFSET ?;

-- name: CountMissingEpisodes :one
SELECT COUNT(*)
FROM episodes e
INNER JOIN series s ON s.id = e.series_id
WHERE e.monitored = 1
  AND s.monitored = 1
  AND e.episode_file_id IS NULL
  AND e.air_date_utc IS NOT NULL
  AND e.air_date_utc <= ?;

-- name: ListMonitoredEpisodesWithFiles :many
SELECT e.*, ef.quality_json, s.quality_profile_id
FROM episodes e
INNER JOIN series s ON s.id = e.series_id
INNER JOIN episode_files ef ON ef.id = e.episode_file_id
WHERE e.monitored = 1
  AND s.monitored = 1
  AND e.episode_file_id IS NOT NULL
ORDER BY e.air_date_utc DESC, e.id DESC
LIMIT ? OFFSET ?;

-- name: UpdateEpisode :one
UPDATE episodes
SET tvdb_id = ?, season_number = ?, episode_number = ?,
    absolute_episode_number = ?, scene_season_number = ?,
    scene_episode_number = ?, scene_absolute_episode_number = ?,
    title = ?, overview = ?, air_date = ?, air_date_utc = ?,
    runtime = ?, monitored = ?, episode_file_id = ?,
    finale_type = ?, grabbed = ?
WHERE id = ?
RETURNING *;

-- name: UpdateEpisodeMonitored :one
UPDATE episodes
SET monitored = ?
WHERE id = ?
RETURNING *;

-- name: SetEpisodeFileID :exec
UPDATE episodes
SET episode_file_id = ?
WHERE id = ?;

-- name: ClearEpisodeFileID :exec
UPDATE episodes
SET episode_file_id = NULL
WHERE episode_file_id = ?;

-- name: UpdateEpisodeGrabbed :exec
UPDATE episodes
SET grabbed = ?
WHERE id = ?;

-- name: DeleteEpisode :exec
DELETE FROM episodes WHERE id = ?;

-- name: AddSeriesTag :exec
INSERT OR IGNORE INTO series_tags (series_id, tag_id) VALUES (?, ?);

-- name: RemoveSeriesTag :exec
DELETE FROM series_tags WHERE series_id = ? AND tag_id = ?;

-- name: ClearSeriesTags :exec
DELETE FROM series_tags WHERE series_id = ?;

-- name: ListSeriesTags :many
SELECT t.*
FROM tags t
INNER JOIN series_tags st ON st.tag_id = t.id
WHERE st.series_id = ?
ORDER BY t.label;

-- name: ListAllSeriesTags :many
SELECT series_id, tag_id FROM series_tags ORDER BY series_id, tag_id;

-- name: CreateSeriesImportExclusion :one
INSERT INTO series_import_exclusions (tvdb_id, title)
VALUES (?, ?)
RETURNING *;

-- name: InsertSeriesImportExclusionWithID :one
INSERT INTO series_import_exclusions (id, tvdb_id, title)
VALUES (?, ?, ?)
RETURNING *;

-- name: GetSeriesImportExclusion :one
SELECT * FROM series_import_exclusions WHERE id = ?;

-- name: GetSeriesImportExclusionByTVDBID :one
SELECT * FROM series_import_exclusions WHERE tvdb_id = ?;

-- name: ListSeriesImportExclusions :many
SELECT * FROM series_import_exclusions ORDER BY id;

-- name: UpdateSeriesImportExclusion :one
UPDATE series_import_exclusions
SET tvdb_id = ?, title = ?
WHERE id = ?
RETURNING *;

-- name: DeleteSeriesImportExclusion :exec
DELETE FROM series_import_exclusions WHERE id = ?;

-- name: CreateSeriesHistory :one
INSERT INTO history (
    movie_id, series_id, episode_id, source_title, quality_json,
    languages_json, event_type, download_id, data_json, date
) VALUES (NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: ListHistoryBySeries :many
SELECT * FROM history
WHERE series_id = ?
ORDER BY date DESC, id DESC;

-- name: ListHistoryByEpisode :many
SELECT * FROM history
WHERE episode_id = ?
ORDER BY date DESC, id DESC;

-- name: CreateSeriesBlocklist :one
INSERT INTO series_blocklist (
    series_id, episode_ids_json, source_title, quality_json, languages_json,
    protocol, indexer, indexer_flags, torrent_infohash,
    message, published_date, date
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetSeriesBlocklistItem :one
SELECT * FROM series_blocklist WHERE id = ?;

-- name: ListSeriesBlocklist :many
SELECT * FROM series_blocklist
ORDER BY date DESC, id DESC
LIMIT ? OFFSET ?;

-- name: ListBlocklistBySeries :many
SELECT * FROM series_blocklist
WHERE series_id = ?
ORDER BY date DESC, id DESC;

-- name: DeleteSeriesBlocklistItem :exec
DELETE FROM series_blocklist WHERE id = ?;
