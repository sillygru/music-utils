package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/sillygru/music-utils/internal/db"
)

// cachedRichLyrics returns the best stored word/syllable payload for a song,
// or sql.ErrNoRows when there is none.
//
// The requested sync type wins over which row it is stored on: the track's own
// row is tried first, then any sibling row of the same song (same track and
// artist name, any album), and only then does the search widen to any sync
// type, again own row before siblings. An empty sync type means "any" from the
// start. Payloads with no timed words are skipped as if absent.
//
// Every endpoint resolves cached rich lyrics through here so a song answers
// the same way whether it is fetched with /lyrics/get or found by
// /lyrics/search.
func cachedRichLyrics(ctx context.Context, metadataDB, lyricsDB *sql.DB, trackID int64, trackName, artistName, syncType string) (*db.RichLyrics, error) {
	if lyricsDB == nil {
		return nil, sql.ErrNoRows
	}
	syncTypes := []string{syncType}
	if syncType != "" {
		syncTypes = append(syncTypes, "")
	}
	bySibling := metadataDB != nil && strings.TrimSpace(trackName) != "" && strings.TrimSpace(artistName) != ""
	for _, wanted := range syncTypes {
		if trackID > 0 {
			rich, err := db.FindRichLyrics(ctx, lyricsDB, trackID, wanted)
			if found, err := usableRich(rich, err); found || err != nil {
				return rich, err
			}
		}
		if bySibling {
			rich, err := db.FindRichLyricsByName(ctx, metadataDB, lyricsDB, trackName, artistName, wanted)
			if found, err := usableRich(rich, err); found || err != nil {
				return rich, err
			}
		}
	}
	return nil, sql.ErrNoRows
}

// usableRich classifies one lookup: found means a non-empty payload; err is
// set only for a real database failure, never for a plain miss.
func usableRich(rich *db.RichLyrics, err error) (found bool, _ error) {
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !isWordRichEmpty(rich), nil
}

// storeRichLyrics persists one provider's rich payload for a track and returns
// what the cache now serves for that sync type, which is what any later local
// hit would return. Content is compacted for storage where it can be parsed.
// It returns nil when the payload has no timed words or cannot be stored.
func storeRichLyrics(ctx context.Context, lyricsDB *sql.DB, trackID int64, content, format, syncType, source string) *db.RichLyrics {
	if trackID <= 0 || strings.TrimSpace(content) == "" {
		return nil
	}
	if compacted, compactedFormat, ok := compactRichSyncForStorage(content, format); ok {
		content, format = compacted, compactedFormat
	}
	rich := &db.RichLyrics{TrackID: trackID, Content: content, Format: format, SyncType: syncType, Source: source}
	if isWordRichEmpty(rich) {
		return nil
	}
	if err := db.UpsertRichLyrics(ctx, lyricsDB, *rich); err != nil {
		return nil
	}
	if stored, err := db.FindRichLyrics(ctx, lyricsDB, trackID, syncType); err == nil && !isWordRichEmpty(stored) {
		return stored
	}
	return rich
}
