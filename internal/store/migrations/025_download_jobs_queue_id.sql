-- A job's queue ID is allocated once, when the job is created, and kept:
-- unique among every job ever made, ended ones too, so a request naming an
-- ended job's queue entry never reaches another job. Jobs made before this
-- migration get theirs, oldest first, before any new one is allocated
-- (jobs.AssignQueueIDs).
ALTER TABLE download_jobs ADD COLUMN queue_id INTEGER;
CREATE UNIQUE INDEX idx_download_jobs_queue_id ON download_jobs (queue_id) WHERE queue_id IS NOT NULL;
CREATE INDEX idx_download_jobs_queue_id_missing ON download_jobs (id) WHERE queue_id IS NULL;
