-- name: UpsertQualityDefinition :one
INSERT INTO quality_definitions (
    quality_id, title, group_name, weight, min_size, max_size, preferred_size
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(quality_id) DO UPDATE SET
    title = excluded.title,
    group_name = excluded.group_name,
    weight = excluded.weight,
    min_size = excluded.min_size,
    max_size = excluded.max_size,
    preferred_size = excluded.preferred_size
RETURNING *;

-- name: GetQualityDefinition :one
SELECT * FROM quality_definitions WHERE id = ?;

-- name: GetQualityDefinitionByQualityID :one
SELECT * FROM quality_definitions WHERE quality_id = ?;

-- name: ListQualityDefinitions :many
SELECT * FROM quality_definitions ORDER BY weight, quality_id;

-- name: UpdateQualityDefinition :one
UPDATE quality_definitions
SET title = ?, group_name = ?, weight = ?, min_size = ?, max_size = ?, preferred_size = ?
WHERE quality_id = ?
RETURNING *;

-- name: UpdateQualityDefinitionByID :one
UPDATE quality_definitions
SET title = ?, group_name = ?, weight = ?, min_size = ?, max_size = ?, preferred_size = ?
WHERE id = ?
RETURNING *;

-- name: CreateQualityProfile :one
INSERT INTO quality_profiles (
    name, upgrade_allowed, cutoff, items_json,
    min_format_score, cutoff_format_score, min_upgrade_format_score,
    format_items_json, language_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: InsertQualityProfileWithID :one
INSERT INTO quality_profiles (
    id, name, upgrade_allowed, cutoff, items_json,
    min_format_score, cutoff_format_score, min_upgrade_format_score,
    format_items_json, language_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: CreateQualityProfileWithMediaType :one
INSERT INTO quality_profiles (
    name, media_type, upgrade_allowed, cutoff, items_json,
    min_format_score, cutoff_format_score, min_upgrade_format_score,
    format_items_json, language_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: InsertQualityProfileWithIDAndMediaType :one
INSERT INTO quality_profiles (
    id, name, media_type, upgrade_allowed, cutoff, items_json,
    min_format_score, cutoff_format_score, min_upgrade_format_score,
    format_items_json, language_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetQualityProfile :one
SELECT * FROM quality_profiles WHERE id = ?;

-- name: GetQualityProfileByName :one
SELECT * FROM quality_profiles WHERE name = ? LIMIT 1;

-- name: GetQualityProfileByNameAndMediaType :one
SELECT * FROM quality_profiles WHERE name = ? AND media_type = ?;

-- name: ListQualityProfiles :many
SELECT * FROM quality_profiles ORDER BY id;

-- name: ListQualityProfilesByMediaType :many
SELECT * FROM quality_profiles WHERE media_type = ? ORDER BY id;

-- name: UpdateQualityProfile :one
UPDATE quality_profiles
SET name = ?, upgrade_allowed = ?, cutoff = ?, items_json = ?,
    min_format_score = ?, cutoff_format_score = ?, min_upgrade_format_score = ?,
    format_items_json = ?, language_id = ?
WHERE id = ?
RETURNING *;

-- name: DeleteQualityProfile :exec
DELETE FROM quality_profiles WHERE id = ?;

-- name: CreateCustomFormat :one
INSERT INTO custom_formats (name, include_custom_format_when_renaming, specifications_json)
VALUES (?, ?, ?)
RETURNING *;

-- name: InsertCustomFormatWithID :one
INSERT INTO custom_formats (id, name, include_custom_format_when_renaming, specifications_json)
VALUES (?, ?, ?, ?)
RETURNING *;

-- name: CreateCustomFormatWithMediaType :one
INSERT INTO custom_formats (name, media_type, include_custom_format_when_renaming, specifications_json)
VALUES (?, ?, ?, ?)
RETURNING *;

-- name: InsertCustomFormatWithIDAndMediaType :one
INSERT INTO custom_formats (id, name, media_type, include_custom_format_when_renaming, specifications_json)
VALUES (?, ?, ?, ?, ?)
RETURNING *;

-- name: GetCustomFormat :one
SELECT * FROM custom_formats WHERE id = ?;

-- name: GetCustomFormatByName :one
SELECT * FROM custom_formats WHERE name = ? LIMIT 1;

-- name: GetCustomFormatByNameAndMediaType :one
SELECT * FROM custom_formats WHERE name = ? AND media_type = ?;

-- name: ListCustomFormats :many
SELECT * FROM custom_formats ORDER BY id;

-- name: ListCustomFormatsByMediaType :many
SELECT * FROM custom_formats WHERE media_type = ? ORDER BY id;

-- name: UpdateCustomFormat :one
UPDATE custom_formats
SET name = ?, include_custom_format_when_renaming = ?, specifications_json = ?
WHERE id = ?
RETURNING *;

-- name: DeleteCustomFormat :exec
DELETE FROM custom_formats WHERE id = ?;

-- name: CreateTag :one
INSERT INTO tags (label) VALUES (?) RETURNING *;

-- name: InsertTagWithID :one
INSERT INTO tags (id, label) VALUES (?, ?) RETURNING *;

-- name: GetTag :one
SELECT * FROM tags WHERE id = ?;

-- name: GetTagByLabel :one
SELECT * FROM tags WHERE label = ?;

-- name: ListTags :many
SELECT * FROM tags ORDER BY label;

-- name: UpdateTag :one
UPDATE tags SET label = ? WHERE id = ? RETURNING *;

-- name: DeleteTag :exec
DELETE FROM tags WHERE id = ?;

-- name: AddMovieTag :exec
INSERT OR IGNORE INTO movie_tags (movie_id, tag_id) VALUES (?, ?);

-- name: RemoveMovieTag :exec
DELETE FROM movie_tags WHERE movie_id = ? AND tag_id = ?;

-- name: ClearMovieTags :exec
DELETE FROM movie_tags WHERE movie_id = ?;

-- name: ListMovieTags :many
SELECT t.*
FROM tags t
INNER JOIN movie_tags mt ON mt.tag_id = t.id
WHERE mt.movie_id = ?
ORDER BY t.label;
