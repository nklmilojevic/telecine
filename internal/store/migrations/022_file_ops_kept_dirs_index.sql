-- Folders legacy move recovery kept: every movie delete or move with files
-- looks them up, so on a long journal history the lookup must seek.
CREATE INDEX idx_file_ops_kept_dirs ON file_ops(media_type, group_id)
    WHERE kind = 'remove_dir' AND status = 'aborted' AND dst <> '';
