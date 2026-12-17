-- The queue looks up the first job of each live job's client download ID
-- among every job, live or not.
CREATE INDEX idx_download_jobs_download ON download_jobs (client_id, download_id, id);
