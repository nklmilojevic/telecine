-- Jobs converted from the movie and TV stores (015, 016) as grabs kept no
-- record of the grab: the grabbed release's title, info hash, publish date,
-- indexer and quality, which the blocklist needs to refuse that release
-- again. Each takes them from the newest grabbed history row of its
-- download, media and client. A job that already has its grab, or no grab
-- history that can be read, is left as it is.
UPDATE download_jobs
SET indexer = CASE WHEN indexer = '' THEN coalesce((SELECT json_extract(h.data_json, '$.indexer') FROM history h WHERE h.event_type = 'grabbed' AND json_valid(h.data_json)
            AND upper(trim(h.download_id)) = download_jobs.download_id
            AND (h.movie_id = download_jobs.movie_id OR h.series_id = download_jobs.series_id)
            AND coalesce(CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER), download_jobs.client_id) = download_jobs.client_id
        ORDER BY h.date DESC, h.id DESC LIMIT 1), '') ELSE indexer END,
    protocol = CASE WHEN protocol = '' THEN coalesce((SELECT json_extract(h.data_json, '$.protocol') FROM history h WHERE h.event_type = 'grabbed' AND json_valid(h.data_json)
            AND upper(trim(h.download_id)) = download_jobs.download_id
            AND (h.movie_id = download_jobs.movie_id OR h.series_id = download_jobs.series_id)
            AND coalesce(CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER), download_jobs.client_id) = download_jobs.client_id
        ORDER BY h.date DESC, h.id DESC LIMIT 1), '') ELSE protocol END,
    quality_json = CASE WHEN quality_json = '' THEN coalesce((SELECT CASE WHEN json_valid(h.quality_json) THEN h.quality_json END FROM history h WHERE h.event_type = 'grabbed' AND json_valid(h.data_json)
            AND upper(trim(h.download_id)) = download_jobs.download_id
            AND (h.movie_id = download_jobs.movie_id OR h.series_id = download_jobs.series_id)
            AND coalesce(CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER), download_jobs.client_id) = download_jobs.client_id
        ORDER BY h.date DESC, h.id DESC LIMIT 1), '') ELSE quality_json END,
    grab_json = (SELECT json_object(
        'title', h.source_title,
        'guid', coalesce(json_extract(h.data_json, '$.guid'), ''),
        'infoHash', upper(coalesce(json_extract(h.data_json, '$.torrentInfoHash'), '')),
        'publishedDate', coalesce(json_extract(h.data_json, '$.publishedDate'), ''),
        'languages', CASE WHEN json_valid(h.languages_json) AND json_type(h.languages_json) = 'array'
            THEN json(h.languages_json) ELSE json('[]') END) FROM history h WHERE h.event_type = 'grabbed' AND json_valid(h.data_json)
            AND upper(trim(h.download_id)) = download_jobs.download_id
            AND (h.movie_id = download_jobs.movie_id OR h.series_id = download_jobs.series_id)
            AND coalesce(CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER), download_jobs.client_id) = download_jobs.client_id
        ORDER BY h.date DESC, h.id DESC LIMIT 1)
WHERE origin = 'grab' AND grab_json IN ('', '{}')
  AND EXISTS (SELECT 1 FROM history h WHERE h.event_type = 'grabbed' AND json_valid(h.data_json)
            AND upper(trim(h.download_id)) = download_jobs.download_id
            AND (h.movie_id = download_jobs.movie_id OR h.series_id = download_jobs.series_id)
            AND coalesce(CAST(json_extract(h.data_json, '$.downloadClientId') AS INTEGER), download_jobs.client_id) = download_jobs.client_id
        ORDER BY h.date DESC, h.id DESC LIMIT 1);
