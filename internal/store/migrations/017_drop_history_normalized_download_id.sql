-- Nothing looks history up by a normalised download ID any more: jobs are
-- the authority, and the one remaining lookup is by the exact ID, which
-- idx_history_download_id serves.
DROP INDEX IF EXISTS idx_history_normalized_download_id;
