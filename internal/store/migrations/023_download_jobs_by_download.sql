-- Every job of a client's download ID, in any state and generation:
-- whether an import ever read a download (failed cleanup, resume) and the
-- fallback that finds a job of unknown generation look jobs up this way,
-- and finished jobs stay in the table.
CREATE INDEX idx_download_jobs_download ON download_jobs(client_id, download_id);
