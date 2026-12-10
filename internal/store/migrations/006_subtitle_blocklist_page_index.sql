CREATE INDEX IF NOT EXISTS idx_subtitle_blocklist_page
    ON subtitle_blocklist(created_at DESC, id DESC);
