package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/sillygru/music-utils/internal/db"
)

func findByLyrics(t *testing.T, e *testEnv, q string) []lyricsFindResult {
	t.Helper()
	rec := get(t, e.handler, "/api/lyrics/find?q="+url.QueryEscape(q), nil)
	var results []lyricsFindResult
	if err := json.Unmarshal(rec.Body.Bytes(), &results); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("find %q = %d %s", q, rec.Code, rec.Body)
	}
	return results
}

func TestFindLyrics(t *testing.T) {
	e := newTestEnv(t, nil)
	plain := db.Lyrics{PlainLyrics: "The river kept my secret\nDon't tell the morning train\n\nWe danced till the lanterns died"}
	seedTrack(t, e, db.Track{Name: "Lanterns", ArtistName: "Band", AlbumName: "LP"}, plain)
	seedTrack(t, e, db.Track{Name: "Lanterns", ArtistName: "Band", AlbumName: "Best Of"}, plain)
	seedTrack(t, e, db.Track{Name: "Other", ArtistName: "Band"}, db.Lyrics{PlainLyrics: "Nine little sparrows sat along a rusty wire singing\nThe train was late\nmy river ran dry\nand nothing here is secret"})
	seedTrack(t, e, db.Track{Name: "Synced", ArtistName: "Band"}, db.Lyrics{SyncedLyrics: "[00:01.00]Un été sans fin\n[00:04.00]sous la pluie"})

	for _, tc := range []struct {
		q, title, lines string
		exact           bool
	}{
		{"river kept my secret", "Lanterns", "The river kept my secret", true},
		{"MY SECRET, don’t tell", "Lanterns", "The river kept my secret\nDon't tell the morning train", true},
		{"the river kept a secret", "Lanterns", "The river kept my secret", false},
		{"danced till lanterns died", "Lanterns", "We danced till the lanterns died", false},
		{"nine little sparrows sat upon a rusty wire singing", "Other", "Nine little sparrows sat along a rusty wire singing", false},
		{"un ete sans fin", "Synced", "Un été sans fin", true},
	} {
		results := findByLyrics(t, e, tc.q)
		if len(results) != 1 || results[0].TrackName != tc.title || results[0].MatchedLyrics != tc.lines || results[0].ExactMatch != tc.exact {
			t.Errorf("%q = %+v", tc.q, results)
		}
	}
	if results := findByLyrics(t, e, `nothing" OR "train`); len(results) != 0 {
		t.Errorf("query syntax was interpreted: %+v", results)
	}
	for _, target := range []string{"/api/lyrics/find", "/api/lyrics/find?q=%22%20*", "/api/lyrics/find?q=train&limit=99"} {
		if rec := get(t, e.handler, target, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d", target, rec.Code)
		}
	}
}

// An upgraded database has lyrics from before the index. Each has to end up in
// it exactly once, also when new ones arrive before the backfill is done.
func TestLyricsTextBackfill(t *testing.T) {
	e := newTestEnv(t, nil)
	e.settle(t)
	ctx := context.Background()
	exec := func(query string) {
		t.Helper()
		if _, err := e.lyricsDB.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DROP TRIGGER lyrics_text_ai`)
	exec(`DROP TABLE lyrics_text_fts`)
	exec(`DROP TABLE lyrics_text_backfill`)
	const old = 1203 // more than two batches
	exec(fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < %d)
INSERT INTO lyrics (track_id, plain_lyrics, content_hash) SELECT i, 'stored line number' || i, 'hash' || i FROM n`, old))
	for range 2 {
		if err := db.MigrateLyrics(ctx, e.lyricsDB); err != nil {
			t.Fatal(err)
		}
	}
	seedTrack(t, e, db.Track{Name: "New", ArtistName: "Band"}, db.Lyrics{PlainLyrics: "stored line fresh"})
	count := func() (n int) {
		t.Helper()
		if err := e.lyricsDB.QueryRow(`SELECT COUNT(*) FROM lyrics_text_fts WHERE lyrics_text_fts MATCH '"stored line"'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count(); got != 1 {
		t.Fatalf("before backfill = %d rows, want only the new one", got)
	}
	if done, err := db.BackfillLyricsText(ctx, e.lyricsDB); err != nil || done != old {
		t.Fatalf("backfill = %d, %v", done, err)
	}
	if done, err := db.BackfillLyricsText(ctx, e.lyricsDB); err != nil || done != 0 {
		t.Fatalf("second backfill = %d, %v", done, err)
	}
	if got := count(); got != old+1 {
		t.Fatalf("after backfill = %d rows, want %d", got, old+1)
	}
}
