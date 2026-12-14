CREATE INDEX idx_file_ops_refused_removals ON file_ops(media_type, media_id, id)
    WHERE kind = 'remove_source' AND status = 'aborted';
