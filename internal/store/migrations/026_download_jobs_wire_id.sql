-- A job's wire ID: the queue ID v0.4.0 showed it under, QueueIDFor of its
-- client and download ID. It depends only on those, which never change, so
-- it is a key computed once, not state: jobs.AssignQueueIDs fills it in
-- for each job that lacks it, in Go (the hash is FNV-1a), and looks a
-- candidate queue ID up by it rather than hashing every job ever made.
ALTER TABLE download_jobs ADD COLUMN wire_id INTEGER;
CREATE INDEX idx_download_jobs_wire_id ON download_jobs (wire_id) WHERE wire_id IS NOT NULL;
CREATE INDEX idx_download_jobs_wire_id_missing ON download_jobs (id) WHERE wire_id IS NULL;
