-- name: InsertFileOp :one
INSERT INTO file_ops (
    group_id, seq, job_id, media_type, media_id, kind, place_mode,
    src, dst, hold_path, recycle_to, roots, src_identity, dst_identity, status, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'intent', ?)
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

-- name: ListRefusedDirRemovalsForMedia :many
-- Folders the journal kept rather than removed, which recovery could not
-- verify; a group that rolled back aborted its other removals too.
SELECT f.src FROM file_ops f
WHERE f.media_type = sqlc.arg(media_type) AND f.media_id = sqlc.arg(media_id)
  AND f.kind = 'remove_dir' AND f.status = 'aborted'
  AND NOT EXISTS (
    SELECT 1 FROM file_ops o
    WHERE o.group_id = f.group_id AND o.kind <> 'remove_dir' AND o.status = 'aborted'
  );
