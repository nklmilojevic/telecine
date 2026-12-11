-- A completed attempt is the only record that authorizes automatic removal of
-- a TV download. It is written after every targeted episode has a verified
-- commit receipt; legacy markers and history never set it.
ALTER TABLE episode_import_attempts ADD COLUMN completed_at TEXT;

-- Import records describe one series and one download client; drop them with
-- either. Triggers, not foreign keys, so imports from clients that were never
-- saved (manual and test imports) still record attempts.
CREATE TRIGGER episode_import_attempts_series_deleted
AFTER DELETE ON series
BEGIN
    DELETE FROM episode_import_attempts WHERE series_id = OLD.id;
END;

CREATE TRIGGER episode_import_attempts_client_deleted
AFTER DELETE ON download_clients
BEGIN
    DELETE FROM episode_import_attempts WHERE client_id = OLD.id;
END;
