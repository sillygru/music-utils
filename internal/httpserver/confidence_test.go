package httpserver

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/sillygru/music-utils/internal/db"
)

func TestTrackConfidence(t *testing.T) {
	creep := songMatch{title: "Creep", artist: "Radiohead", album: "Pablo Honey", duration: 238}
	for _, tc := range []struct {
		name     string
		query    []string
		found    songMatch
		min, max float64
	}{
		{"exact", []string{"track_name", "Creep", "artist_name", "radiohead", "album_name", "Pablo Honey", "duration", "239"}, creep, 1, 1},
		{"messy filename", []string{"track_name", "Radiohead - Creep (Official Music Video).mp3"}, creep, 1, 1},
		{"reversed filename", []string{"track_name", "Creep - Radiohead"}, creep, 1, 1},
		{"typo", []string{"track_name", "Crep", "artist_name", "Radiohead"}, creep, 0.7, 0.9},
		{"featured artist", []string{"track_name", "Song", "artist_name", "A"}, songMatch{title: "Song (feat. B)", artist: "A, B"}, 0.9, 0.95},
		{"remaster", []string{"track_name", "Song", "artist_name", "A"}, songMatch{title: "Song - 2011 Remaster", artist: "A"}, 0.95, 0.95},
		{"no artist", []string{"track_name", "Creep"}, creep, 0.6, 0.7},
		{"no artist, same length", []string{"track_name", "Creep", "duration", "238"}, creep, 0.75, 0.8},
		{"wrong artist", []string{"track_name", "Creep", "artist_name", "TLC"}, creep, 0, 0.5},
		{"wrong song", []string{"track_name", "Karma Police", "artist_name", "Radiohead"}, creep, 0, 0.3},
		{"wrong length", []string{"track_name", "Creep", "artist_name", "Radiohead", "duration", "300"}, creep, 0.8, 0.8},
		{"nightcore of the original", []string{"track_name", "Creep (Nightcore)", "artist_name", "Radiohead"}, creep, 0.6, 0.6},
		{"live instead of studio", []string{"track_name", "Creep", "artist_name", "Radiohead"}, songMatch{title: "Creep (Live)", artist: "Radiohead"}, 0.5, 0.6},
		{"live from a live album", []string{"track_name", "Creep (Live)", "artist_name", "Radiohead"}, songMatch{title: "Creep", artist: "Radiohead", album: "Live in Oslo"}, 1, 1},
		{"live in the real title", []string{"track_name", "Live Forever", "artist_name", "Oasis"}, songMatch{title: "Live Forever", artist: "Oasis"}, 1, 1},
		{"not latin", []string{"track_name", "夜に駆ける", "artist_name", "YOASOBI"}, songMatch{title: "夜に駆ける", artist: "YOASOBI"}, 1, 1},
	} {
		query := url.Values{}
		for i := 0; i < len(tc.query); i += 2 {
			query.Set(tc.query[i], tc.query[i+1])
		}
		if got := *trackConfidence(query, tc.found); got < tc.min || got > tc.max {
			t.Errorf("%s = %v, want %v to %v", tc.name, got, tc.min, tc.max)
		}
	}
}

func TestConfidenceInResponses(t *testing.T) {
	e := newTestEnv(t, nil)
	seedTrack(t, e, db.Track{Name: "Creep", ArtistName: "Radiohead", ISRC: testISRC, CoverURL: "https://img.example/c.jpg", MetadataChecked: true}, db.Lyrics{PlainLyrics: "la"})
	seedTrack(t, e, db.Track{Name: "Unsettled", ArtistName: "Someone"}, db.Lyrics{PlainLyrics: "la"})
	for target, want := range map[string]any{
		"/api/metadata/get?track_name=Creep&artist_name=Radiohead":   1.0,
		"/api/metadata/get?track_name=Creep":                         0.65,
		"/api/metadata/get?isrc=" + testISRC:                         1.0,
		"/api/metadata/get?track_name=Unsettled&artist_name=Someone": confidenceUnverified,
		"/api/cover/get?track_name=Creep&artist_name=Radiohead":      1.0,
		"/api/lyrics/get?track_name=Creep&artist_name=Radiohead":     1.0,
		"/api/lyrics/get?isrc=" + testISRC:                           1.0,
	} {
		rec := get(t, e.handler, target, nil)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || body["confidence"] != want {
			t.Errorf("%s = %d %v, want %v", target, rec.Code, body["confidence"], want)
		}
	}
	// A list has no single request identity to compare each song with.
	var list []map[string]any
	_ = json.Unmarshal(get(t, e.handler, "/api/metadata/search?q=creep", nil).Body.Bytes(), &list)
	if len(list) == 0 || list[0]["confidence"] != nil {
		t.Errorf("search = %v", list)
	}
}
