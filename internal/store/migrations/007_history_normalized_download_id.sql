CREATE INDEX idx_history_normalized_download_id ON history (
    UPPER(TRIM(download_id, ' ' || char(9) || char(10) || char(13))), date DESC, id DESC
);
