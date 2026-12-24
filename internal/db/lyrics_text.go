package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const (
	lyricsTextBatch = 500
	// lyricsTextPause is left between batches so that indexing a large catalog
	// does not keep requests from writing.
	lyricsTextPause = 100 * time.Millisecond
)

// BackfillLyricsText indexes the lyrics that were stored before the text index
// existed, and returns how many ids it went through. Progress is saved with
// every batch, so an interrupted run continues where it stopped.
func BackfillLyricsText(ctx context.Context, database *sql.DB) (int, error) {
	total := 0
	for {
		count, err := backfillLyricsTextBatch(ctx, database)
		total += count
		if err != nil || count == 0 {
			return total, err
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(lyricsTextPause):
		}
	}
}

func backfillLyricsTextBatch(ctx context.Context, database *sql.DB) (int, error) {
	var position, target int64
	const pending = `SELECT position, target FROM lyrics_text_backfill WHERE id = 1`
	if err := database.QueryRowContext(ctx, pending).Scan(&position, &target); err != nil {
		return 0, fmt.Errorf("read lyrics text progress: %w", err)
	}
	if position >= target {
		return 0, nil
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin lyrics text batch: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Writing first takes the write lock, so another process cannot index the
	// same rows between the read and the update.
	if _, err = tx.ExecContext(ctx, `UPDATE lyrics_text_backfill SET position = position WHERE id = 1`); err != nil {
		return 0, fmt.Errorf("lock lyrics text progress: %w", err)
	}
	if err = tx.QueryRowContext(ctx, pending).Scan(&position, &target); err != nil {
		return 0, fmt.Errorf("read lyrics text progress: %w", err)
	}
	var count int
	var end int64
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(id), 0) FROM
(SELECT id FROM lyrics WHERE id > ? AND id <= ? ORDER BY id LIMIT ?)`, position, target, lyricsTextBatch).Scan(&count, &end); err != nil {
		return 0, fmt.Errorf("select lyrics text batch: %w", err)
	}
	if count == 0 {
		end = target
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO lyrics_text_fts(rowid, text)
SELECT id, COALESCE(NULLIF(plain_lyrics, ''), synced_lyrics) FROM lyrics
WHERE id > ? AND id <= ? AND COALESCE(plain_lyrics, synced_lyrics, '') <> ''`, position, end); err != nil {
		return 0, fmt.Errorf("index lyrics text: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE lyrics_text_backfill SET position = ? WHERE id = 1`, end); err != nil {
		return 0, fmt.Errorf("save lyrics text progress: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit lyrics text batch: %w", err)
	}
	return count, nil
}

// LyricsTextMatch is one song whose lyrics matched a text search.
type LyricsTextMatch struct {
	Track Track
	// Text is the lyrics that matched: plain, or LRC when that is all there is.
	Text string
}

// MatchLyricsPhrase finds songs whose lyrics contain words next to each other
// and in order.
func MatchLyricsPhrase(ctx context.Context, metadataDB, lyricsDB *sql.DB, words []string, limit int) ([]LyricsTextMatch, error) {
	return matchLyricsText(ctx, metadataDB, lyricsDB, `"`+strings.Join(words, " ")+`"`, limit)
}

const (
	// nearWords bounds the extra words between the ones searched for.
	nearWords = 4
	// nearMaxWords bounds the size of the near query.
	nearMaxWords = 12
	// nearMinWords is the fewest words of which one may be wrong.
	nearMinWords = 4
)

// MatchLyricsNear finds songs whose lyrics contain words close together, in any
// order. When there are enough of them, one may be missing, which forgives a
// misremembered or misspelled word.
func MatchLyricsNear(ctx context.Context, metadataDB, lyricsDB *sql.DB, words []string, limit int) ([]LyricsTextMatch, error) {
	words = words[:min(len(words), nearMaxWords)]
	near := func(skip int) string {
		var b strings.Builder
		// FTS5 counts everything between the first and the last word, which
		// includes the other searched ones.
		distance := nearWords + len(words) - 2
		if skip >= 0 {
			distance--
		}
		b.WriteString("NEAR(")
		for i, word := range words {
			if i != skip {
				b.WriteString(`"` + word + `" `)
			}
		}
		fmt.Fprintf(&b, ", %d)", distance)
		return b.String()
	}
	if len(words) < nearMinWords {
		return matchLyricsText(ctx, metadataDB, lyricsDB, near(-1), limit)
	}
	queries := make([]string, len(words))
	for i := range words {
		queries[i] = near(i)
	}
	return matchLyricsText(ctx, metadataDB, lyricsDB, strings.Join(queries, " OR "), limit)
}

// matchLyricsText runs one FTS5 query. limit bounds the lyrics rows; one row can
// belong to several tracks.
func matchLyricsText(ctx context.Context, metadataDB, lyricsDB *sql.DB, match string, limit int) ([]LyricsTextMatch, error) {
	rows, err := lyricsDB.QueryContext(ctx, `WITH hits AS MATERIALIZED (
  SELECT rowid AS id FROM lyrics_text_fts WHERE lyrics_text_fts MATCH ? LIMIT ?
)
SELECT l.id, COALESCE(NULLIF(l.plain_lyrics, ''), l.synced_lyrics, ''), COALESCE(lt.track_id, l.track_id)
FROM hits JOIN lyrics l ON l.id = hits.id LEFT JOIN lyrics_tracks lt ON lt.lyrics_id = l.id
ORDER BY l.id, lt.track_id`, match, limit)
	if err != nil {
		return nil, fmt.Errorf("match lyrics text: %w", err)
	}
	defer rows.Close()
	type link struct {
		trackID int64
		text    string
	}
	var links []link
	for rows.Next() {
		var lyricsID int64
		var l link
		if err := rows.Scan(&lyricsID, &l.text, &l.trackID); err != nil {
			return nil, fmt.Errorf("scan lyrics text match: %w", err)
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("match lyrics text: %w", err)
	}
	ids := make([]int64, len(links))
	for i := range links {
		ids[i] = links[i].trackID
	}
	tracks, err := tracksByID(ctx, metadataDB, ids)
	if err != nil {
		return nil, err
	}
	matches := make([]LyricsTextMatch, 0, len(links))
	for _, l := range links {
		if track, ok := tracks[l.trackID]; ok {
			matches = append(matches, LyricsTextMatch{Track: track, Text: l.text})
		}
	}
	return matches, nil
}

func tracksByID(ctx context.Context, database *sql.DB, ids []int64) (map[int64]Track, error) {
	tracks := make(map[int64]Track, len(ids))
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		part := ids[start:min(start+chunk, len(ids))]
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		if err := func() error {
			rows, err := database.QueryContext(ctx, "SELECT "+trackColumns("tracks")+" FROM tracks WHERE id IN (?"+strings.Repeat(",?", len(part)-1)+")", args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var track Track
				if err := rows.Scan(trackScanArgs(&track)...); err != nil {
					return err
				}
				tracks[track.ID] = track
			}
			return rows.Err()
		}(); err != nil {
			return nil, fmt.Errorf("load matched tracks: %w", err)
		}
	}
	return tracks, nil
}
