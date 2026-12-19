-- name: CreateRootFolder :one
INSERT INTO root_folders (path, accessible, free_space, total_space, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetRootFolder :one
SELECT * FROM root_folders WHERE id = ?;

-- name: GetRootFolderByPath :one
SELECT * FROM root_folders WHERE path = ?;

-- name: ListRootFolders :many
SELECT * FROM root_folders ORDER BY path;

-- name: UpdateRootFolder :one
UPDATE root_folders
SET path = ?, accessible = ?, free_space = ?, total_space = ?, updated_at = ?
WHERE id = ?
RETURNING *;

-- name: DeleteRootFolder :exec
DELETE FROM root_folders WHERE id = ?;

-- name: CreateMovie :one
INSERT INTO movies (
    tmdb_id, imdb_id, title, original_title, sort_title, clean_title,
    year, secondary_year, overview, runtime, status, minimum_availability,
    monitored, path, root_folder_path, quality_profile_id,
    collection_tmdb_id, collection_title, original_language_id,
    genres_json, certification, studio, website, youtube_trailer_id,
    popularity, ratings_json, images_json,
    in_cinemas, physical_release, digital_release,
    added_at, last_info_sync, last_search_time
) VALUES (
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?
)
RETURNING *;

-- name: InsertMovieWithID :one
INSERT INTO movies (
    id, tmdb_id, imdb_id, title, original_title, sort_title, clean_title,
    year, secondary_year, overview, runtime, status, minimum_availability,
    monitored, path, root_folder_path, quality_profile_id,
    collection_tmdb_id, collection_title, original_language_id,
    genres_json, certification, studio, website, youtube_trailer_id,
    popularity, ratings_json, images_json,
    in_cinemas, physical_release, digital_release,
    added_at, last_info_sync, last_search_time
) VALUES (
    ?, ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?,
    ?, ?, ?
)
RETURNING *;

-- name: GetMovie :one
SELECT * FROM movies WHERE id = ?;

-- name: GetMovieByTMDBID :one
SELECT * FROM movies WHERE tmdb_id = ?;

-- name: GetMovieByIMDbID :many
SELECT * FROM movies WHERE imdb_id = ? ORDER BY id;

-- name: ListMovies :many
SELECT * FROM movies ORDER BY sort_title, title, id;

-- name: CountMovies :one
SELECT COUNT(*) FROM movies;

-- name: UpdateMovie :one
UPDATE movies
SET imdb_id = ?, title = ?, original_title = ?, sort_title = ?, clean_title = ?,
    year = ?, secondary_year = ?, overview = ?, runtime = ?, status = ?,
    minimum_availability = ?, monitored = ?, path = ?, root_folder_path = ?,
    quality_profile_id = ?, collection_tmdb_id = ?, collection_title = ?,
    original_language_id = ?, genres_json = ?, certification = ?, studio = ?,
    website = ?, youtube_trailer_id = ?, popularity = ?, ratings_json = ?,
    images_json = ?, in_cinemas = ?, physical_release = ?, digital_release = ?,
    last_info_sync = ?, last_search_time = ?
WHERE id = ?
RETURNING *;

-- name: DeleteMovie :exec
DELETE FROM movies WHERE id = ?;

-- name: UpdateMovieLastSearchTime :exec
UPDATE movies
SET last_search_time = ?
WHERE id = ?;

-- name: AddMovieAltTitle :one
INSERT INTO movie_alt_titles (movie_id, source_type, title, clean_title)
VALUES (?, ?, ?, ?)
RETURNING *;

-- name: ListMovieAltTitles :many
SELECT * FROM movie_alt_titles WHERE movie_id = ? ORDER BY id;

-- name: DeleteMovieAltTitlesByMovie :exec
DELETE FROM movie_alt_titles WHERE movie_id = ?;

-- name: ListAllMovieAltTitles :many
SELECT * FROM movie_alt_titles ORDER BY movie_id, id;

-- name: ListAllMovieTags :many
SELECT movie_id, tag_id FROM movie_tags ORDER BY movie_id, tag_id;

-- name: CreateMovieFile :one
INSERT INTO movie_files (
    movie_id, relative_path, path, size, date_added,
    original_file_path, scene_name, release_group, edition,
    quality_json, languages_json, indexer_flags, media_info_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetMovieFile :one
SELECT * FROM movie_files WHERE id = ?;

-- name: GetMovieFileByMovieID :one
SELECT * FROM movie_files WHERE movie_id = ? ORDER BY id DESC LIMIT 1;

-- name: ListMovieFilesByMovie :many
SELECT * FROM movie_files WHERE movie_id = ? ORDER BY id;

-- name: ListMovieFiles :many
SELECT * FROM movie_files ORDER BY id;

-- name: UpdateMovieFile :one
UPDATE movie_files
SET relative_path = ?, path = ?, size = ?, original_file_path = ?,
    scene_name = ?, release_group = ?, edition = ?, quality_json = ?,
    languages_json = ?, indexer_flags = ?, media_info_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteMovieFile :exec
DELETE FROM movie_files WHERE id = ?;

-- name: CreateImportExclusion :one
INSERT INTO import_exclusions (tmdb_id, movie_title, movie_year)
VALUES (?, ?, ?)
RETURNING *;

-- name: GetImportExclusion :one
SELECT * FROM import_exclusions WHERE id = ?;

-- name: GetImportExclusionByTMDBID :one
SELECT * FROM import_exclusions WHERE tmdb_id = ?;

-- name: ListImportExclusions :many
SELECT * FROM import_exclusions ORDER BY id;

-- name: UpdateImportExclusion :one
UPDATE import_exclusions
SET tmdb_id = ?, movie_title = ?, movie_year = ?
WHERE id = ?
RETURNING *;

-- name: DeleteImportExclusion :exec
DELETE FROM import_exclusions WHERE id = ?;

-- name: CreateRemotePathMapping :one
INSERT INTO remote_path_mappings (host, remote_path, local_path)
VALUES (?, ?, ?)
RETURNING *;

-- name: GetRemotePathMapping :one
SELECT * FROM remote_path_mappings WHERE id = ?;

-- name: ListRemotePathMappings :many
SELECT * FROM remote_path_mappings ORDER BY id;

-- name: UpdateRemotePathMapping :one
UPDATE remote_path_mappings
SET host = ?, remote_path = ?, local_path = ?
WHERE id = ?
RETURNING *;

-- name: DeleteRemotePathMapping :exec
DELETE FROM remote_path_mappings WHERE id = ?;

-- name: ListCatalogFileFolders :many
-- The folders the catalog's movie and episode files are in, wherever their
-- movie or series has moved to since. A bare file name is in the working
-- directory it is relative to.
SELECT DISTINCT CAST(CASE WHEN instr(path, '/') = 0 THEN '.' ELSE rtrim(path, replace(path, '/', '')) END AS TEXT) AS folder FROM (
    SELECT path FROM movie_files WHERE path <> ''
    UNION ALL
    SELECT path FROM episode_files WHERE path <> ''
)
ORDER BY 1;

-- name: ListCatalogMediaFolders :many
-- The folders the catalog's movies and series name, whatever they hold.
SELECT path FROM movies WHERE path <> ''
UNION
SELECT path FROM series WHERE path <> ''
ORDER BY 1;

-- name: ListCatalogRootFolderPaths :many
-- The root folders the catalog's movies and series still name, registered
-- or not.
SELECT root_folder_path FROM movies WHERE root_folder_path <> ''
UNION
SELECT root_folder_path FROM series WHERE root_folder_path <> ''
ORDER BY 1;
