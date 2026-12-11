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
