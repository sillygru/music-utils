package httpserver

import (
	"compress/gzip"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/metadata"
)

const testISRC = "GBAYE9200070"

func serveDeezerISRC(e *testEnv) {
	e.upstream.handle("/track/isrc:"+testISRC, func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{
			"id": 1, "title": "Creep", "isrc": "XXOTHER00000", "duration": 238,
			"artist": map[string]string{"name": "Radiohead"},
			"album":  map[string]string{"title": "Pablo Honey", "cover_big": "https://img.example/c.jpg"},
		})
	})
}

func TestMetadataByISRC(t *testing.T) {
	e := newTestEnv(t, map[string]string{"METADATA_FALLBACK_ENABLED": "true"})
	serveDeezerISRC(e)
	for i, isrc := range []string{testISRC, "gb-aye-92-00070"} {
		rec := get(t, e.handler, "/api/metadata/get?isrc="+isrc, nil)
		var body metadataResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusOK || body.TrackName != "Creep" || body.ISRC != testISRC {
			t.Fatalf("lookup %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	if hits := e.upstream.hits.Load(); hits != 1 {
		t.Errorf("upstream hits = %d, want the second lookup to be local", hits)
	}
	if rec := get(t, e.handler, "/api/metadata/get?isrc=nope", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("malformed ISRC = %d", rec.Code)
	}
}

func TestUnknownISRCFallsBackToNames(t *testing.T) {
	e := newTestEnv(t, nil)
	seedTrack(t, e, db.Track{Name: "Alpha", ArtistName: "Band", MetadataChecked: true}, db.Lyrics{PlainLyrics: "la"})
	if rec := get(t, e.handler, "/api/metadata/get?isrc="+testISRC, nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown ISRC = %d", rec.Code)
	}
	if rec := get(t, e.handler, "/api/metadata/get?track_name=Alpha&artist_name=Band&isrc="+testISRC, nil); rec.Code != http.StatusOK {
		t.Errorf("unknown ISRC with names = %d", rec.Code)
	}
}

func TestBatchByISRCAlone(t *testing.T) {
	e := newTestEnv(t, map[string]string{"METADATA_FALLBACK_ENABLED": "true"})
	serveDeezerISRC(e)
	seedTrack(t, e, db.Track{Name: "Creep", ArtistName: "Radiohead", AlbumName: "Pablo Honey", Duration: 238}, db.Lyrics{PlainLyrics: "when you were here"})
	body := `{"include":["metadata","cover","lyrics"],"tracks":[{"isrc":"` + testISRC + `"}]}`
	postBatch(t, e.handler, body)
	e.settle(t)
	_, got := postBatch(t, e.handler, body)
	result := got.Results[0]
	if result.Metadata.Status != "ok" || result.Cover.Status != "ok" || result.Lyrics.Status != "ok" {
		t.Fatalf("metadata %+v cover %+v lyrics %+v", result.Metadata, result.Cover, result.Lyrics)
	}
	if hits := e.upstream.hits.Load(); hits != 1 {
		t.Errorf("upstream hits = %d, want 1", hits)
	}
}

func TestLyricsFormats(t *testing.T) {
	e := newTestEnv(t, map[string]string{"RICH_LYRICS_ENABLED": "true"})
	seedTrack(t, e, db.Track{Name: "What/Ever", ArtistName: "Bänd"}, db.Lyrics{PlainLyrics: "one\ntwo & three", SyncedLyrics: "[00:01.00]one\n[01:02.50]two & three"})
	seedTrack(t, e, db.Track{Name: "Plain", ArtistName: "Band"}, db.Lyrics{PlainLyrics: "just text"})
	word := seedTrack(t, e, db.Track{Name: "Word", ArtistName: "Band"}, db.Lyrics{SyncedLyrics: "[00:01.00]hello world"})
	seedRich(t, e, word, "word", "unison", "hello world")

	url := "/api/lyrics/get?track_name=What/Ever&artist_name=B%C3%A4nd&format="
	for format, want := range map[string]string{
		"lrc": "[ti:What/Ever]\n[ar:Bänd]\n[00:01.00]one\n[01:02.50]two & three\n",
		"txt": "one\ntwo & three\n",
		"SRT": "1\n00:00:01,000 --> 00:01:02,500\none\n\n2\n00:01:02,500 --> 00:01:07,500\ntwo & three\n\n",
	} {
		rec := get(t, e.handler, url+format, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s = %d %q", format, rec.Code, rec.Body)
		}
		if got := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "attachment; filename") || strings.Contains(got, "/") {
			t.Errorf("%s disposition = %q", format, got)
		}
	}
	rec := get(t, e.handler, url+"ttml", nil)
	if err := xml.Unmarshal(rec.Body.Bytes(), new(struct{})); err != nil || !strings.Contains(rec.Body.String(), `begin="62.500"`) {
		t.Errorf("ttml = %v %s", err, rec.Body)
	}
	if rec := get(t, e.handler, "/api/lyrics/get?track_name=Word&artist_name=Band&format=ttml", nil); !strings.Contains(rec.Body.String(), "<span ") {
		t.Errorf("ttml lost the word timing: %d %s", rec.Code, rec.Body)
	}
	if rec := get(t, e.handler, "/api/lyrics/get?track_name=Plain&artist_name=Band&format=lrc", nil); rec.Code != http.StatusNotFound {
		t.Errorf("untimed lyrics as lrc = %d", rec.Code)
	}
	if rec := get(t, e.handler, url+"pdf", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown format = %d", rec.Code)
	}
}

func TestAlbumTracklist(t *testing.T) {
	e := newTestEnv(t, map[string]string{"METADATA_FALLBACK_ENABLED": "true"})
	artist := map[string]string{"name": "Band"}
	e.upstream.handle("/search/album", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"data": []map[string]any{
			{"id": 1, "title": "LP", "record_type": "single", "artist": artist},
			{"id": 2, "title": "LP", "record_type": "album", "artist": artist},
		}})
	})
	e.upstream.handle("/album/2", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"id": 2, "title": "LP", "artist": artist, "release_date": "1999-05-01", "cover_big": "https://img.example/lp.jpg",
			"genres": map[string]any{"data": []map[string]string{{"name": "Rock"}}}})
	})
	e.upstream.handle("/album/2/tracks", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"total": 2, "data": []map[string]any{
			{"id": 11, "title": "Second", "duration": 20, "track_position": 2, "disk_number": 1, "artist": artist},
			{"id": 10, "title": "First", "duration": 10, "track_position": 1, "disk_number": 1, "isrc": testISRC, "artist": artist},
		}})
	})
	var album metadata.Album
	for range 2 {
		rec := get(t, e.handler, "/api/album/get?artist_name=Band&album_name=LP", nil)
		if err := json.Unmarshal(rec.Body.Bytes(), &album); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("album = %d %s", rec.Code, rec.Body)
		}
		if album.TrackCount != 2 || album.Duration != 30 || album.Year != 1999 || album.Tracks[0].TrackName != "First" || album.Tracks[0].ISRC != testISRC || !strings.Contains(rec.Body.String(), `"confidence":1}`) {
			t.Fatalf("album = %+v", album)
		}
	}
	// Its tracks are now local, by name and by ISRC.
	for _, query := range []string{"isrc=" + testISRC, "track_name=Second&artist_name=Band"} {
		if rec := get(t, e.handler, "/api/metadata/get?"+query, nil); rec.Code != http.StatusOK {
			t.Errorf("%s = %d", query, rec.Code)
		}
	}
	if hits := e.upstream.hits.Load(); hits != 3 {
		t.Errorf("upstream hits = %d, want 3 for the one resolve", hits)
	}
	if rec := get(t, e.handler, "/api/album/get?artist_name=Band", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("no album_name = %d", rec.Code)
	}
}

// Deezer has nothing, so iTunes answers.
func TestAlbumFallsBackToITunesAndRemembersMisses(t *testing.T) {
	e := newTestEnv(t, map[string]string{"METADATA_FALLBACK_ENABLED": "true"})
	e.upstream.handle("/search/album", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"data": []any{}})
	})
	e.upstream.handle("/search", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"results": []map[string]any{{"wrapperType": "collection", "collectionId": 7, "collectionName": "LP", "artistName": "Band"}}})
	})
	e.upstream.handle("/lookup", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"results": []map[string]any{
			{"wrapperType": "collection", "collectionId": 7, "collectionName": "LP", "artistName": "Band"},
			{"wrapperType": "track", "trackName": "Only", "artistName": "Band", "trackTimeMillis": 61500, "trackNumber": 1, "discNumber": 1},
		}})
	})
	rec := get(t, e.handler, "/api/album/get?artist_name=Band&album_name=LP", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"duration":61.5`) || !strings.Contains(rec.Body.String(), `"source":"itunes"`) {
		t.Fatalf("album = %d %s", rec.Code, rec.Body)
	}
	if rec := get(t, e.handler, "/api/album/get?artist_name=Band&album_name=Nope", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown album = %d", rec.Code)
	}
	before := e.upstream.hits.Load()
	// Other spelling, so the short replay cache is not what answers.
	if rec := get(t, e.handler, "/api/album/get?artist_name=band&album_name=nope", nil); rec.Code != http.StatusNotFound || e.upstream.hits.Load() != before {
		t.Errorf("repeated miss = %d with %d more upstream calls", rec.Code, e.upstream.hits.Load()-before)
	}
}

func TestAlbumProviderFailureIsNotAMiss(t *testing.T) {
	e := newTestEnv(t, map[string]string{"METADATA_FALLBACK_ENABLED": "true"})
	broken := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }
	e.upstream.handle("/search/album", broken)
	e.upstream.handle("/search", broken)
	rec := get(t, e.handler, "/api/album/get?artist_name=Band&album_name=LP", nil)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("broken providers = %d %s", rec.Code, rec.Body)
	}
}

func TestGzip(t *testing.T) {
	e := newTestEnv(t, nil)
	seedTrack(t, e, db.Track{Name: "Long", ArtistName: "Band"}, db.Lyrics{PlainLyrics: strings.Repeat("la la la\n", 500)})
	target := "/api/lyrics/get?track_name=Long&artist_name=Band"

	// The same URL within the replay window, so the later answers are replays.
	zipped := get(t, e.handler, target, map[string]string{"Accept-Encoding": "br, gzip;q=0.8"})
	plain := get(t, e.handler, target, nil)
	again := get(t, e.handler, target, map[string]string{"Accept-Encoding": "gzip"})
	refused := get(t, e.handler, target, map[string]string{"Accept-Encoding": "gzip;q=0"})
	if plain.Header().Get("Content-Encoding") != "" || !json.Valid(plain.Body.Bytes()) || refused.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain response = %v", plain.Header())
	}
	want := plain.Body.String()
	if zipped.Body.Len() >= len(want)/2 {
		t.Errorf("compressed %d bytes to %d", len(want), zipped.Body.Len())
	}
	if refused.Body.String() != want {
		t.Error("q=0 response differs from plain response")
	}
	for name, rec := range map[string]io.Reader{"first": zipped.Body, "replay": again.Body} {
		reader, err := gzip.NewReader(rec)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, err := io.ReadAll(reader); err != nil || string(got) != want {
			t.Errorf("%s decompresses to something else (%v)", name, err)
		}
	}
	small := get(t, e.handler, "/api/version", map[string]string{"Accept-Encoding": "gzip"})
	if small.Header().Get("Content-Encoding") != "" || !json.Valid(small.Body.Bytes()) {
		t.Errorf("small response = %v %s", small.Header(), small.Body)
	}
}

func TestStatsProviders(t *testing.T) {
	e := newTestEnv(t, map[string]string{"STATS_ENDPOINTS": "providers", "METADATA_FALLBACK_ENABLED": "true"})
	serveDeezerISRC(e)
	get(t, e.handler, "/api/metadata/get?isrc="+testISRC, nil)
	rec := get(t, e.handler, "/api/stats/providers", nil)
	var body struct {
		Providers []struct {
			Name     string
			Requests int
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("providers = %d %s", rec.Code, rec.Body)
	}
	for _, provider := range body.Providers {
		if provider.Name == "deezer" && provider.Requests > 0 {
			return
		}
	}
	t.Fatalf("deezer's request was not counted: %s", rec.Body)
}
