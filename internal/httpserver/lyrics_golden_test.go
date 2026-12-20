package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/lrclib"
)

// The lyrics golden tests pin down what the lyrics endpoints return and how
// much upstream traffic they cause, across the local-hit, rich-enrichment and
// provider-fallback paths. Regenerate deliberately with:
//
//	go test ./internal/httpserver -run TestLyricsGolden -update
//
// and review the diff: every changed line is a behavior change.
var updateGolden = flag.Bool("update", false, "rewrite golden files")

const richOn = "RICH_LYRICS_ENABLED"

// seedTrack stores a track with lyrics and returns its id.
func seedTrack(t *testing.T, e *testEnv, track db.Track, lyrics db.Lyrics) int64 {
	t.Helper()
	if track.Source == "" {
		track.Source = "test"
	}
	id, _, err := db.InsertTrackWithLyrics(context.Background(), e.metadataDB, e.lyricsDB, track, lyrics)
	if err != nil {
		t.Fatalf("seed track: %v", err)
	}
	return id
}

// richWords builds a stored compact rich payload whose lines are the given
// texts, one word per space-separated token, one second per word.
func richWords(lines ...string) string {
	var payload compactRichSync
	at := 1.0
	for _, text := range lines {
		line := compactRichLine{Begin: at, Text: text}
		for _, word := range strings.Fields(text) {
			line.Words = append(line.Words, compactRichWord{Begin: at, End: at + 1, Text: word})
			at++
		}
		line.End = at
		payload.Lines = append(payload.Lines, line)
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

func seedRich(t *testing.T, e *testEnv, trackID int64, syncType, source string, lines ...string) {
	t.Helper()
	rich := db.RichLyrics{TrackID: trackID, Content: richWords(lines...), Format: "json", SyncType: syncType, Source: source}
	if err := db.UpsertRichLyrics(context.Background(), e.lyricsDB, rich); err != nil {
		t.Fatalf("seed rich: %v", err)
	}
}

func markProviderTried(t *testing.T, e *testEnv, trackID int64, provider string) {
	t.Helper()
	if err := db.UpsertProviderFetch(context.Background(), e.lyricsDB, trackID, provider, true); err != nil {
		t.Fatalf("mark provider: %v", err)
	}
}

const testTTML = `<tt xmlns="http://www.w3.org/ns/ttml"><body><div>` +
	`<p begin="00:01.000" end="00:03.000"><span begin="00:01.000" end="00:02.000">Upstream</span> <span begin="00:02.000" end="00:03.000">words</span></p>` +
	`<p begin="00:03.000" end="00:05.000"><span begin="00:03.000" end="00:04.000">second</span> <span begin="00:04.000" end="00:05.000">line</span></p>` +
	`</div></body></tt>`

// serveUnison makes the fake Unison answer every lookup with testTTML.
func serveUnison(e *testEnv) {
	e.upstream.handle("/lyrics", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"success": true, "data": map[string]string{"lyrics": testTTML, "format": "ttml", "syncType": "word"}})
	})
}

// serveLRCLIB makes the fake LRCLIB know exactly the given songs: /get matches
// track and artist case-insensitively, /search matches any song whose
// "track artist" contains every query word.
func serveLRCLIB(e *testEnv, songs ...lrclib.RemoteResult) {
	e.upstream.handle("/get", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for i, song := range songs {
			if strings.EqualFold(song.TrackName, q.Get("track_name")) && strings.EqualFold(song.ArtistName, q.Get("artist_name")) {
				song.ID = int64(i + 1)
				writeTestJSON(w, song)
				return
			}
		}
		http.NotFound(w, r)
	})
	e.upstream.handle("/search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		terms := strings.Fields(strings.ToLower(q.Get("q") + " " + q.Get("track_name") + " " + q.Get("artist_name")))
		results := []lrclib.RemoteResult{}
		for i, song := range songs {
			haystack := strings.ToLower(song.TrackName + " " + song.ArtistName)
			match := len(terms) > 0
			for _, term := range terms {
				match = match && strings.Contains(haystack, term)
			}
			if match {
				song.ID = int64(i + 1)
				results = append(results, song)
			}
		}
		writeTestJSON(w, results)
	})
}

func writeTestJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

type goldenEntry struct {
	Request  string          `json:"request"`
	Status   int             `json:"status"`
	Upstream map[string]int  `json:"upstream,omitempty"`
	Body     json.RawMessage `json:"body"`
}

type goldenScenario struct {
	name     string
	env      map[string]string
	seed     func(t *testing.T, e *testEnv)
	requests []string
}

func lyricsGet(params ...string) string { return "/api/lyrics/get?" + encodeParams(params) }
func lyricsSearch(params ...string) string {
	return "/api/lyrics/search?" + encodeParams(params)
}

func encodeParams(pairs []string) string {
	values := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		values.Add(pairs[i], pairs[i+1])
	}
	return values.Encode()
}

var (
	plainSong  = db.Track{Name: "Plain Song", ArtistName: "Test Artist", AlbumName: "First Album", Duration: 200}
	plainLines = db.Lyrics{PlainLyrics: "first line\nsecond line"}
	syncedLRC  = "[00:01.00]first line\n[00:05.00]second line"
)

func lyricsGoldenScenarios() []goldenScenario {
	return []goldenScenario{
		{
			name: "get_local_plain_and_synced",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				seedTrack(t, e, plainSong, db.Lyrics{PlainLyrics: plainLines.PlainLyrics, SyncedLyrics: syncedLRC})
			},
			requests: []string{
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist"),
				lyricsGet("track_name", "plain song", "artist_name", "TEST ARTIST"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "1", "sync_type", "word"),
			},
		},
		{
			name: "get_local_rich_by_id",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				id := seedTrack(t, e, plainSong, plainLines)
				seedRich(t, e, id, "word", "unison", "first line", "second line")
			},
			requests: []string{
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true", "sync_type", "word"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true", "sync_type", "syllable"),
			},
		},
		{
			name: "get_rich_disabled_still_derives_synced",
			seed: func(t *testing.T, e *testEnv) {
				id := seedTrack(t, e, plainSong, plainLines)
				seedRich(t, e, id, "word", "unison", "first line", "second line")
			},
			requests: []string{
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true"),
			},
		},
		{
			name: "get_rich_on_sibling_album",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				seedTrack(t, e, plainSong, plainLines)
				sibling := plainSong
				sibling.AlbumName = "Deluxe Edition"
				siblingID := seedTrack(t, e, sibling, plainLines)
				seedRich(t, e, siblingID, "word", "lyricsplus", "sibling first", "sibling second")
			},
			requests: []string{
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "album_name", "First Album"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "album_name", "First Album", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "album_name", "First Album", "include_rich_sync", "true", "sync_type", "word"),
			},
		},
		{
			// The track's own row holds only a "richsync" variant while a sibling
			// row of the same song holds the "word" variant the request asks for.
			name: "get_sync_type_preferred_over_own_row",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				id := seedTrack(t, e, plainSong, plainLines)
				seedRich(t, e, id, "richsync", "unison", "own richsync line")
				sibling := plainSong
				sibling.AlbumName = "Deluxe Edition"
				siblingID := seedTrack(t, e, sibling, plainLines)
				seedRich(t, e, siblingID, "word", "lyricsplus", "sibling word line")
			},
			requests: []string{
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "album_name", "First Album", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "album_name", "First Album", "include_rich_sync", "true", "sync_type", "word"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "album_name", "First Album", "include_rich_sync", "true", "sync_type", "richsync"),
			},
		},
		{
			// A recent Unison answer for the track means the local-hit path must
			// not ask Unison again; the response comes from the cache alone.
			name: "get_local_hit_unison_recently_tried",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				id := seedTrack(t, e, plainSong, plainLines)
				seedRich(t, e, id, "word", "unison", "first line", "second line")
				markProviderTried(t, e, id, "unison")
				other := db.Track{Name: "Sibling Only", ArtistName: "Test Artist", AlbumName: "First Album"}
				otherID := seedTrack(t, e, other, plainLines)
				markProviderTried(t, e, otherID, "unison")
				other.AlbumName = "Deluxe Edition"
				seedRich(t, e, seedTrack(t, e, other, plainLines), "word", "lyricsplus", "sibling first")
			},
			requests: []string{
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true", "sync_type", "word"),
				lyricsGet("track_name", "Sibling Only", "artist_name", "Test Artist", "album_name", "First Album", "include_rich_sync", "true"),
				lyricsGet("track_name", "Sibling Only", "artist_name", "Test Artist", "album_name", "First Album"),
			},
		},
		{
			// A server error is not an answer: unlike a 404 it must not stop
			// the next request from asking Unison again.
			name: "get_local_hit_unison_transient_error_not_remembered",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				seedTrack(t, e, plainSong, plainLines)
				e.upstream.handle("/lyrics", func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "unavailable", http.StatusBadGateway)
				})
			},
			requests: []string{
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "album_name", "First Album", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "album_name", "First Album", "include_rich_sync", "true", "sync_type", "word"),
			},
		},
		{
			name: "get_instrumental",
			seed: func(t *testing.T, e *testEnv) {
				seedTrack(t, e, db.Track{Name: "Quiet Piece", ArtistName: "Test Artist"}, db.Lyrics{Instrumental: true})
			},
			requests: []string{lyricsGet("track_name", "Quiet Piece", "artist_name", "Test Artist")},
		},
		{
			name: "get_filename_style_and_missing_artist",
			seed: func(t *testing.T, e *testEnv) {
				seedTrack(t, e, plainSong, db.Lyrics{PlainLyrics: plainLines.PlainLyrics, SyncedLyrics: syncedLRC})
			},
			requests: []string{
				lyricsGet("track_name", "Test Artist - Plain Song (Official Music Video)"),
				lyricsGet("track_name", "Plain Song"),
				lyricsGet("track_name", "Plain Song", "album_name", "First Album"),
			},
		},
		{
			name: "get_miss_all_providers_disabled",
			requests: []string{
				lyricsGet("track_name", "Unknown", "artist_name", "Nobody"),
				lyricsGet("track_name", "Unknown", "artist_name", "Nobody", "include_rich_sync", "true"),
			},
		},
		{
			name: "get_miss_lrclib",
			env:  map[string]string{"LRCLIB_FALLBACK_ENABLED": "true"},
			seed: func(t *testing.T, e *testEnv) {
				serveLRCLIB(e, lrclib.RemoteResult{TrackName: "Remote Song", ArtistName: "Remote Artist", AlbumName: "Remote Album", Duration: 180, PlainLyrics: "remote plain", SyncedLyrics: "[00:02.00]remote plain"})
			},
			requests: []string{
				lyricsGet("track_name", "Remote Song", "artist_name", "Remote Artist"),
				lyricsGet("track_name", "Remote Song", "artist_name", "Remote Artist"),
				lyricsGet("track_name", "Not There", "artist_name", "Remote Artist"),
				lyricsGet("track_name", "Not There", "artist_name", "Remote Artist"),
			},
		},
		{
			name: "get_miss_unison_rich",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) { serveUnison(e) },
			requests: []string{
				lyricsGet("track_name", "Rich Song", "artist_name", "Rich Artist", "include_rich_sync", "true"),
				lyricsGet("track_name", "Rich Song", "artist_name", "Rich Artist", "include_rich_sync", "true"),
				lyricsGet("track_name", "Rich Song", "artist_name", "Rich Artist"),
			},
		},
		{
			name: "get_local_hit_fills_rich_from_unison",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				seedTrack(t, e, plainSong, plainLines)
				serveUnison(e)
			},
			requests: []string{
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist"),
			},
		},
		{
			name: "search_local",
			seed: func(t *testing.T, e *testEnv) {
				seedTrack(t, e, plainSong, db.Lyrics{PlainLyrics: plainLines.PlainLyrics, SyncedLyrics: syncedLRC})
				seedTrack(t, e, db.Track{Name: "Other Song", ArtistName: "Test Artist", AlbumName: "First Album"}, db.Lyrics{PlainLyrics: "other words"})
				seedTrack(t, e, db.Track{Name: "Unrelated", ArtistName: "Someone Else"}, db.Lyrics{PlainLyrics: "nothing"})
			},
			requests: []string{
				lyricsSearch("q", "test artist"),
				lyricsSearch("q", "test artist"),
				lyricsSearch("q", "plain song", "limit", "1"),
				lyricsSearch("track_name", "Other Song", "artist_name", "Test Artist"),
				lyricsSearch("q", "nothing matches this"),
			},
		},
		{
			name: "search_local_rich",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				id := seedTrack(t, e, plainSong, plainLines)
				seedRich(t, e, id, "word", "unison", "first line", "second line")
				seedTrack(t, e, db.Track{Name: "Other Song", ArtistName: "Test Artist"}, db.Lyrics{PlainLyrics: "other words"})
			},
			requests: []string{
				lyricsSearch("q", "test artist", "include_rich_sync", "true"),
				lyricsSearch("q", "test artist", "include_rich_sync", "true"),
				lyricsSearch("q", "plain song", "include_rich_sync", "true", "sync_type", "syllable"),
			},
		},
		{
			name: "search_sync_type_preferred_over_own_row",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				id := seedTrack(t, e, plainSong, plainLines)
				seedRich(t, e, id, "richsync", "unison", "own richsync line")
				sibling := plainSong
				sibling.ArtistName = "Test Artist"
				sibling.AlbumName = "Deluxe Edition"
				siblingID := seedTrack(t, e, sibling, plainLines)
				seedRich(t, e, siblingID, "word", "lyricsplus", "sibling word line")
			},
			requests: []string{
				lyricsSearch("q", "plain song", "include_rich_sync", "true", "sync_type", "word"),
				lyricsSearch("q", "plain song", "include_rich_sync", "true", "sync_type", "word"),
			},
		},
		{
			name: "search_lrclib",
			env:  map[string]string{"LRCLIB_FALLBACK_ENABLED": "true"},
			seed: func(t *testing.T, e *testEnv) {
				serveLRCLIB(e,
					lrclib.RemoteResult{TrackName: "Remote Song", ArtistName: "Remote Artist", AlbumName: "A", Duration: 180, PlainLyrics: "remote plain"},
					lrclib.RemoteResult{TrackName: "Remote Song", ArtistName: "Remote Artist", AlbumName: "B", Duration: 181, SyncedLyrics: "[00:02.00]remote synced"},
					lrclib.RemoteResult{TrackName: "Remote Other", ArtistName: "Remote Artist", Duration: 100, Instrumental: true},
				)
			},
			requests: []string{
				lyricsSearch("q", "remote artist"),
				lyricsSearch("q", "remote artist"),
				lyricsGet("track_name", "Remote Song", "artist_name", "Remote Artist"),
			},
		},
		{
			name: "search_unison_fills_rich",
			env:  map[string]string{richOn: "true"},
			seed: func(t *testing.T, e *testEnv) {
				seedTrack(t, e, plainSong, plainLines)
				serveUnison(e)
			},
			requests: []string{
				lyricsSearch("q", "plain song", "include_rich_sync", "true"),
				lyricsSearch("q", "plain song", "include_rich_sync", "true"),
				lyricsGet("track_name", "Plain Song", "artist_name", "Test Artist", "include_rich_sync", "true"),
			},
		},
	}
}

func TestLyricsGolden(t *testing.T) {
	for _, scenario := range lyricsGoldenScenarios() {
		t.Run(scenario.name, func(t *testing.T) {
			e := newTestEnv(t, scenario.env)
			if scenario.seed != nil {
				scenario.seed(t, e)
			}
			var entries []goldenEntry
			for _, target := range scenario.requests {
				rec := get(t, e.handler, target, nil)
				e.settle(t)
				body := rec.Body.Bytes()
				if !json.Valid(body) {
					t.Fatalf("GET %s returned invalid JSON: %s", target, body)
				}
				calls := e.upstream.takeCalls()
				if len(calls) == 0 {
					calls = nil
				}
				entries = append(entries, goldenEntry{Request: target, Status: rec.Code, Upstream: calls, Body: bytes.TrimSpace(body)})
			}
			got, err := json.MarshalIndent(entries, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join("testdata", "lyrics", scenario.name+".json")
			if *updateGolden {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden (run with -update to create it): %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("response changed from %s\n--- got ---\n%s", path, got)
			}
		})
	}
}
