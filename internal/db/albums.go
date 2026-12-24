package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	// AlbumCacheTTL is long because a released album's tracklist rarely
	// changes; AlbumMissTTL is short because a missing album may appear.
	AlbumCacheTTL = 30 * 24 * time.Hour
	AlbumMissTTL  = 24 * time.Hour

	albumMissJSON = "null"
)

// FindAlbum returns the cached tracklist response for key. It returns
// sql.ErrNoRows when nothing fresh is stored, and a nil response with no error
// when the album is a remembered miss.
func FindAlbum(ctx context.Context, database *sql.DB, key string) ([]byte, error) {
	if database == nil {
		return nil, errors.New("metadata database is nil")
	}
	now := time.Now()
	var response string
	err := database.QueryRowContext(ctx, `SELECT response_json FROM album_cache
WHERE cache_key = ? AND updated_at >= CASE response_json WHEN 'null' THEN ? ELSE ? END`,
		key, sqlTime(now.Add(-AlbumMissTTL)), sqlTime(now.Add(-AlbumCacheTTL))).Scan(&response)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, fmt.Errorf("find album: %w", err)
	}
	if response == albumMissJSON {
		return nil, nil
	}
	return []byte(response), nil
}

// UpsertAlbum stores a tracklist response, or a miss when response is nil.
func UpsertAlbum(ctx context.Context, database *sql.DB, key string, response []byte) error {
	if database == nil {
		return errors.New("metadata database is nil")
	}
	if response == nil {
		response = []byte(albumMissJSON)
	}
	_, err := database.ExecContext(ctx, `INSERT INTO album_cache (cache_key,response_json,updated_at)
VALUES (?,?,CURRENT_TIMESTAMP)
ON CONFLICT(cache_key) DO UPDATE SET response_json=excluded.response_json, updated_at=CURRENT_TIMESTAMP`, key, string(response))
	if err != nil {
		return fmt.Errorf("upsert album: %w", err)
	}
	return nil
}
