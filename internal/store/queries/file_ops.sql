-- name: InsertFileOp :one
INSERT INTO file_ops (
    group_id, seq, job_id, media_type, media_id, kind, place_mode,
    src, dst, hold_path, recycle_to, roots, src_identity, dst_identity, ancillary, status, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'intent', ?)
RETURNING *;

-- name: ListOpenFileOps :many
SELECT * FROM file_ops
WHERE status IN ('intent', 'applied')
ORDER BY group_id, seq;

-- name: ListOpenFileOpsForMedia :many
SELECT * FROM file_ops
WHERE media_type = ? AND media_id = ? AND status IN ('intent', 'applied')
ORDER BY group_id, seq;

-- name: ListFileOpsByGroup :many
SELECT * FROM file_ops WHERE group_id = ? ORDER BY seq;

-- name: CommitFileOpGroup :execrows
UPDATE file_ops SET status = 'applied'
WHERE group_id = ? AND status = 'intent';

-- name: SetFileOpDstIdentity :execrows
UPDATE file_ops SET dst_identity = ? WHERE id = ? AND status = 'intent';

-- name: SetFileOpRecycleIdentity :execrows
UPDATE file_ops SET recycle_identity = ? WHERE id = ? AND status = 'applied';

-- name: ListOpenRecycleTargets :many
-- Recycle targets of open ops of any group. The journal compares them
-- with the names it chooses without case, as a bin on a case-insensitive
-- filesystem has one entry for names that differ only in case.
SELECT recycle_to FROM file_ops
WHERE status IN ('intent', 'applied') AND recycle_to <> '';

-- name: SetFileOpRecycleTarget :execrows
-- Points a committed recycle at a new free name after another file took
-- its target; the copy recorded for the old target no longer applies.
UPDATE file_ops SET recycle_to = ?, recycle_identity = '{}'
WHERE id = ? AND status = 'applied';

-- name: MarkFileOpDone :execrows
UPDATE file_ops SET status = 'done', finished_at = ?
WHERE id = ? AND status = 'applied';

-- name: AbortFileOp :execrows
UPDATE file_ops SET status = 'aborted', finished_at = ?
WHERE id = ? AND status IN ('intent', 'applied');

-- name: ListCommittedFileOpsForMedia :many
SELECT * FROM file_ops
WHERE media_type = ? AND media_id = ? AND status IN ('applied', 'done')
ORDER BY group_id, seq;

-- name: CountOpenFileOpsForMedia :one
SELECT COUNT(*) FROM file_ops
WHERE media_type = ? AND media_id = ? AND status IN ('intent', 'applied');

-- name: CountOpenFileOpsForJob :one
SELECT COUNT(*) FROM file_ops
WHERE job_id = ? AND status IN ('intent', 'applied');

-- name: InsertFileOpLeftover :exec
INSERT INTO file_op_leftovers (group_id, path, identity) VALUES (?, ?, ?);

-- name: ListFileOpLeftovers :many
SELECT * FROM file_op_leftovers WHERE group_id = ? ORDER BY path;

-- name: ListRefusedSourceRemovalsForMedia :many
-- Source removals recovery refused in groups that committed or were adopted;
-- a group that rolled back aborted its placements too.
SELECT * FROM file_ops f
WHERE f.media_type = sqlc.arg(media_type) AND f.media_id = sqlc.arg(media_id)
  AND f.kind = 'remove_source' AND f.status = 'aborted'
  AND NOT EXISTS (
    SELECT 1 FROM file_ops p
    WHERE p.group_id = f.group_id AND p.kind = 'place' AND p.status = 'aborted'
  )
ORDER BY f.id;

-- name: CountRefusedRemovalsOfPath :one
-- Retirements and removals of the file at src that the journal did not do.
SELECT COUNT(*) FROM file_ops
WHERE src = ? AND kind IN ('retire', 'remove') AND status = 'aborted';

-- name: CountCommittedRemovalsOfPath :one
-- Committed removals and retirements of the file at src that have not run
-- yet: the journal deletes that file once it finishes or replays them. A
-- retirement in place (src = dst) moved the old file aside before its
-- commit and only ever removes it from there: the file at src now is its
-- keeper.
SELECT COUNT(*) FROM file_ops
WHERE src = ? AND kind IN ('retire', 'remove', 'remove_source') AND status = 'applied'
  AND NOT (kind = 'retire' AND src = dst);

-- name: CountUndoableOpsCoveringPath :one
-- Ops of groups that have not committed which published a file at path or
-- moved a folder holding it: if the group rolls back, undo removes or
-- renames that file away from path.
SELECT COUNT(*) FROM file_ops
WHERE status = 'intent' AND kind IN ('place', 'rename', 'move_dir') AND (
  dst = sqlc.arg(path)
  OR (kind = 'move_dir' AND substr(sqlc.arg(path), 1, length(dst) + 1) = dst || '/')
);

-- name: ListKeptByLegacyRecovery :many
-- Every path recovery kept in a group where it kept a folder naming a
-- catalog folder of the media type as its keeper, and that keeper for the
-- kept folders: the folder the catalog row named when it was kept, with
-- the media it was kept for. Any media's: two catalog rows may name one
-- folder. The journal's own folder removals name no keeper.
SELECT f.src, f.kind, f.dst, f.media_id FROM file_ops f
WHERE f.status = 'aborted' AND f.group_id IN (
  SELECT k.group_id FROM file_ops k
  WHERE k.media_type = sqlc.arg(media_type)
    AND k.kind = 'remove_dir' AND k.status = 'aborted' AND k.dst <> ''
)
ORDER BY f.group_id, f.seq;

-- name: ListCommittedPlacesForJob :many
SELECT * FROM file_ops
WHERE job_id = ? AND kind = 'place' AND status IN ('applied', 'done')
ORDER BY id;

-- name: ListFileOpLeftoversForMedia :many
-- Files left by the committed groups of a media that placed a file.
SELECT l.* FROM file_op_leftovers l
WHERE l.group_id IN (
  SELECT f.group_id FROM file_ops f
  WHERE f.media_type = sqlc.arg(media_type) AND f.media_id = sqlc.arg(media_id)
    AND f.kind = 'place' AND f.status IN ('applied', 'done')
)
ORDER BY l.group_id, l.path;
