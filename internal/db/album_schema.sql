-- Resolved album tracklists for /api/album/get, one marshalled response per
-- canonical artist and album. The JSON value null records that no provider knew
-- the album, so repeated misses do not spend upstream budget.
CREATE TABLE IF NOT EXISTS album_cache (
    cache_key TEXT PRIMARY KEY,
    response_json TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
