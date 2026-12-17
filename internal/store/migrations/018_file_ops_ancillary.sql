-- An ancillary file op renames a file the catalog does not name, such as a
-- subtitle beside a video. A rollback that cannot put it back because
-- another file took its name leaves it where the group put it and reports
-- it, rather than holding the whole group, and startup, open.
ALTER TABLE file_ops ADD COLUMN ancillary INTEGER NOT NULL DEFAULT 0 CHECK (ancillary IN (0, 1));
