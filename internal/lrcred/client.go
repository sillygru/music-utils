// Package lrcred searches lrc.red and fetches the winning Apple-style TTML
// document.
package lrcred

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/names"
	"github.com/sillygru/music-utils/internal/pacer"
)

// ErrNotFound reports that lrc.red has no lyrics for the song.
var ErrNotFound = lyricsrc.NotFound("lrcred")

// RequestInterval is the default spacing between lrc.red requests.
const RequestInterval = 250 * time.Millisecond

// LeaseName is the upstream's name on the shared pacing lease.
const LeaseName = "lrcred"

// durationSlack is how much longer than the requested song a hit may be before
// it is treated as a different (extended) recording.
const durationSlack = 3.0

// Client searches lrc.red.
type Client struct {
	baseURL string
	http    *lyricsrc.HTTP
}

// NewWithPacer creates an lrc.red client.
func NewWithPacer(baseURL, userAgent string, timeout time.Duration, pace pacer.Waiter) (*Client, error) {
	base, err := lyricsrc.BaseURL("LrcRed", baseURL)
	if err != nil {
		return nil, err
	}
	h, err := lyricsrc.NewHTTP("LrcRed", userAgent, timeout, pace, RequestInterval, ErrNotFound)
	if err != nil {
		return nil, err
	}
	return &Client{baseURL: base, http: h}, nil
}

type hit struct {
	Track      string  `json:"track_name"`
	Artist     string  `json:"artist_name"`
	Album      string  `json:"album_name"`
	Duration   float64 `json:"duration"`
	TimingType string  `json:"timing_type"`
	LyricsURL  string  `json:"lyricsUrl"`
}

// Get searches by structured fields, then by free text, and fetches the best
// hit's TTML. Only the winning document is downloaded.
func (c *Client) Get(ctx context.Context, query lyricsrc.Query) (*lyricsrc.Result, error) {
	input := names.Normalize(query.Track, query.Artist, query.Album)
	if input.TrackName == "" {
		return nil, ErrNotFound
	}
	query.Track, query.Artist, query.Album = input.TrackName, input.ArtistName, input.AlbumName

	structured := url.Values{}
	structured.Set("track", query.Track)
	if query.Artist != "" {
		structured.Set("artist", query.Artist)
	}
	if query.Album != "" {
		structured.Set("album", query.Album)
	}
	if query.Duration > 0 {
		structured.Set("duration", strconv.Itoa(int(query.Duration+0.5)))
	}
	freeText := url.Values{}
	if query.Artist != "" {
		freeText.Set("q", query.Artist+" - "+query.Track)
	} else {
		freeText.Set("q", query.Track)
	}

	var lastErr error = ErrNotFound
	for _, params := range []url.Values{structured, freeText} {
		var payload struct {
			Results []hit `json:"results"`
		}
		if err := c.http.GetJSON(ctx, c.baseURL+"/api/v1?"+params.Encode(), &payload); err != nil {
			lastErr = err
			continue
		}
		best, ok := pick(query, payload.Results)
		if !ok {
			continue
		}
		document, err := c.http.Get(ctx, best.LyricsURL, "application/ttml+xml, application/xml, text/xml, */*")
		if err != nil {
			return nil, err
		}
		result, err := lyricsrc.FromTTML(string(document))
		if err != nil {
			return nil, ErrNotFound
		}
		result.TrackName, result.ArtistName, result.AlbumName, result.Duration = best.Track, best.Artist, best.Album, best.Duration
		return result, nil
	}
	return nil, lastErr
}

// pick ranks hits by name and duration and prefers word timing among equals.
func pick(query lyricsrc.Query, hits []hit) (hit, bool) {
	candidates := make([]lyricsrc.Candidate[hit], 0, len(hits))
	for _, h := range hits {
		if !strings.HasPrefix(h.LyricsURL, "https://") {
			continue
		}
		if query.Duration > 0 && h.Duration > query.Duration+durationSlack {
			continue
		}
		candidates = append(candidates, lyricsrc.Candidate[hit]{Title: h.Track, Artist: h.Artist, Duration: h.Duration, Value: h})
	}
	ranked := lyricsrc.Rank(query, candidates, 0)
	if len(ranked) == 0 {
		return hit{}, false
	}
	for _, candidate := range ranked {
		if strings.EqualFold(candidate.Value.TimingType, "word") {
			return candidate.Value, true
		}
	}
	return ranked[0].Value, true
}
