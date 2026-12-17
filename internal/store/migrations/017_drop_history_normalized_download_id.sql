-- Runtime history queries no longer look up normalised download IDs: jobs
-- are the authority, and exact-ID history queries use
-- idx_history_download_id. Migration backfills (020) normalise with a
-- different expression, which this index never served.
DROP INDEX IF EXISTS idx_history_normalized_download_id;
