-- name: CreateDownloadJob :one
INSERT INTO download_jobs (
    client_id, download_id, client_download_id, generation, origin, media_type, movie_id, series_id,
    episode_ids, season_number, release_title, protocol, indexer, quality_json,
    size, output_path, grab_json, state, added_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetDownloadJob :one
SELECT * FROM download_jobs WHERE id = ?;

-- name: GetDownloadJobByGeneration :one
SELECT * FROM download_jobs
WHERE client_id = ? AND download_id = ? AND generation = ? AND generation <> '';

-- name: GetOpenUnboundDownloadJob :one
SELECT * FROM download_jobs
WHERE client_id = ? AND download_id = ? AND generation = ''
  AND state IN ('grabbed', 'downloading', 'completed', 'importing', 'import_blocked');

-- name: GetNewestKnownUnboundDownloadJob :one
-- The newest job of unknown generation under the ID. A failed one is the
-- item's only while the client still names no generation: once it names
-- one, that item gets its own job, and an older job under the ID, which
-- came before the failed one, is not it either.
SELECT j.* FROM download_jobs j
WHERE j.id = (
    SELECT n.id FROM download_jobs n
    WHERE n.client_id = sqlc.arg(client_id) AND n.download_id = sqlc.arg(download_id) AND n.generation = ''
      AND n.state NOT IN ('removed', 'gone')
    ORDER BY n.id DESC
    LIMIT 1)
  AND NOT (j.state = 'failed' AND sqlc.arg(listed_generation) <> '');

-- name: ListLiveDownloadJobs :many
-- Oldest first. added_at is RFC 3339 UTC with as many fractional digits
-- as it needs, so a whole second sorts before its fractions only without
-- the trailing Z.
SELECT * FROM download_jobs
WHERE state NOT IN ('removed', 'ignored', 'gone')
ORDER BY rtrim(added_at, 'Z'), id;

-- name: ListQueueDownloadJobs :many
SELECT * FROM download_jobs
WHERE state NOT IN ('removed', 'ignored', 'gone')
ORDER BY added_at, id;

-- name: ListDownloadJobsWithoutQueueID :many
-- The jobs not yet given a queue ID, oldest first, each with the first
-- job ever made for its client download ID. Jobs are never deleted, so a
-- download's first job never changes.
SELECT j.id, j.client_id, j.download_id, CAST((SELECT MIN(f.id) FROM download_jobs f
    WHERE f.client_id = j.client_id AND f.download_id = j.download_id) AS INTEGER) AS first_id
FROM download_jobs j
WHERE j.queue_id IS NULL
ORDER BY j.id;

-- name: ListDownloadJobsWithoutWireID :many
SELECT id, client_id, download_id FROM download_jobs WHERE wire_id IS NULL ORDER BY id;

-- name: SetDownloadJobWireID :exec
UPDATE download_jobs SET wire_id = sqlc.arg(wire_id) WHERE id = sqlc.arg(id) AND wire_id IS NULL;

-- name: ListDownloadJobsByWireID :many
-- The jobs whose wire ID is wire_id, in the order the v0.4.0 queue listed
-- live jobs (ListLiveDownloadJobs).
SELECT id, client_id, download_id, state FROM download_jobs
WHERE wire_id = sqlc.arg(wire_id)
ORDER BY rtrim(added_at, 'Z'), id;

-- name: DownloadJobQueueIDTaken :one
SELECT EXISTS (SELECT 1 FROM download_jobs WHERE queue_id = sqlc.arg(queue_id)) AS taken;

-- name: SetDownloadJobQueueID :exec
UPDATE download_jobs SET queue_id = sqlc.arg(queue_id) WHERE id = sqlc.arg(id) AND queue_id IS NULL;

-- name: TransitionDownloadJob :execrows
-- The only statement that changes a job's state. It writes what
-- domain.DownloadJobFacts.Next decided, if the job is still as it was read.
UPDATE download_jobs
SET state = sqlc.arg(to_state), generation = sqlc.arg(to_generation), removal = sqlc.arg(to_removal),
    updated_at = sqlc.arg(updated_at),
    imported_at = COALESCE(imported_at, sqlc.narg(imported_at)),
    removed_at = COALESCE(sqlc.narg(removed_at), removed_at)
WHERE id = sqlc.arg(id) AND state = sqlc.arg(from_state)
  AND generation = sqlc.arg(from_generation) AND removal = sqlc.arg(from_removal);

-- name: DownloadHasFileOps :one
-- Whether an import read the files of any generation of a client download:
-- one recorded its plan, which it does before anything can stop it, or had
-- a file operation.
SELECT EXISTS (
    SELECT 1 FROM file_ops f JOIN download_jobs j ON j.id = f.job_id
    WHERE j.client_id = sqlc.arg(client_id) AND j.download_id = sqlc.arg(download_id)
) OR EXISTS (
    SELECT 1 FROM download_jobs
    WHERE client_id = sqlc.arg(client_id) AND download_id = sqlc.arg(download_id) AND plan_json <> '{}'
);

-- name: DownloadJobHasFileOps :one
-- Whether an import read a job's files: it recorded its plan or had a file
-- operation.
SELECT EXISTS (SELECT 1 FROM file_ops WHERE job_id = sqlc.arg(job_id))
    OR EXISTS (SELECT 1 FROM download_jobs WHERE id = sqlc.arg(job_id) AND plan_json <> '{}');

-- name: SetDownloadJobDetails :execrows
-- What a job shows, never its lifecycle: state, generation and removal
-- change only through TransitionDownloadJob.
UPDATE download_jobs
SET client_download_id = ?, movie_id = ?, series_id = ?, episode_ids = ?, season_number = ?,
    release_title = ?, protocol = ?, indexer = ?,
    quality_json = ?, size = ?, output_path = ?, status_messages = ?, updated_at = ?
WHERE id = ?;

-- name: CountKeptUnknownGenerationDownloads :one
-- Imported downloads Telecine never removes because their client gave no
-- generation, on enabled clients that otherwise remove completed
-- downloads. A disabled client is never listed, so a job there is a stored
-- record, not a download known to be in the client; on an enabled one, a
-- job whose item the listings stop showing leaves 'imported' for 'gone'.
SELECT COUNT(*) FROM download_jobs j
JOIN download_clients c ON c.id = j.client_id
WHERE j.generation = '' AND j.state = 'imported' AND c.remove_completed_downloads = 1 AND c.enabled = 1;

-- name: SetDownloadJobPlan :execrows
-- The import plan a job froze: sources, targets and their inventory.
UPDATE download_jobs SET plan_json = ?, updated_at = ? WHERE id = ?;

-- name: AdoptExternalDownloadJobAsGrab :one
-- A grab whose item a poll began tracking before the grab was recorded:
-- the job the poll created becomes the grab's. Its state, generation and
-- removal stay as the poll left them. Only a job no import has started
-- on, with no plan, whose movie and series are unknown or the grab's own,
-- is adopted: anything else returns no row, and the grab is checked as a
-- conflict. Episodes and season are not compared here: the caller checks
-- them first, in the same transaction. A job blocked before its import for
-- want of a target, with no file operation of its own, is adopted too: the
-- grab supplies the target.
UPDATE download_jobs
SET origin = 'grab', movie_id = sqlc.narg(movie_id), series_id = sqlc.narg(series_id),
    episode_ids = sqlc.arg(episode_ids), season_number = sqlc.narg(season_number),
    release_title = sqlc.arg(release_title), indexer = sqlc.arg(indexer), quality_json = sqlc.arg(quality_json),
    grab_json = sqlc.arg(grab_json), updated_at = sqlc.arg(updated_at)
WHERE download_jobs.id = sqlc.arg(id) AND origin = 'external'
    AND (state IN ('grabbed', 'downloading', 'completed')
        OR (state = 'import_blocked' AND movie_id IS NULL AND series_id IS NULL
            AND NOT EXISTS (SELECT 1 FROM file_ops WHERE file_ops.job_id = download_jobs.id)))
    AND plan_json = '{}'
    AND (movie_id IS NULL OR movie_id IS sqlc.narg(movie_id))
    AND (series_id IS NULL OR series_id IS sqlc.narg(series_id))
RETURNING *;
