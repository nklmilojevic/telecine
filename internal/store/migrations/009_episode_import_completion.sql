-- A completed attempt is the only record that authorizes automatic removal of
-- a TV download. It is written after every targeted episode has a verified
-- commit receipt; legacy markers and history never set it.
ALTER TABLE episode_import_attempts ADD COLUMN completed_at TEXT;
