-- The queue looks up the first job of each live job's client download ID
-- among every job, live or not, and 020 and 023 look up the earlier
-- imports of each job's client download ID. A database that ran this as
-- 024 already has the index.
CREATE INDEX IF NOT EXISTS idx_download_jobs_download ON download_jobs (client_id, download_id, id);
