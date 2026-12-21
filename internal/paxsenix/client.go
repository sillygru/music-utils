// Package paxsenix resolves an Apple Music track through the public iTunes
// search API and fetches its lyrics from the lyrics.paxsenix.org proxy.
package paxsenix

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/names"
	"github.com/sillygru/music-utils/internal/pacer"
)

// ErrNotFound reports that Paxsenix has no lyrics for the song.
var ErrNotFound = lyricsrc.NotFound("paxsenix")

// RequestInterval is the default spacing between Paxsenix requests. The proxy
// answers 429 under load, so it is asked more gently than the others.
const RequestInterval = 500 * time.Millisecond

// LeaseName is the upstream's name on the shared pacing lease.
const LeaseName = "paxsenix"

const (
	durationTolerance = 5.0
	maxLyricFetches   = 3
)

// Client looks up lyrics through iTunes search and the Paxsenix proxy.
type Client struct {
	proxyBaseURL  string
	searchBaseURL string
	http          *lyricsrc.HTTP
}

// NewWithPacer creates a Paxsenix client. searchBaseURL is the iTunes search
// host (normally https://itunes.apple.com).
func NewWithPacer(proxyBaseURL, searchBaseURL, userAgent string, timeout time.Duration, pace pacer.Waiter) (*Client, error) {
	proxy, err := lyricsrc.BaseURL("Paxsenix", proxyBaseURL)
	if err != nil {
		return nil, err
	}
	search, err := lyricsrc.BaseURL("Paxsenix search", searchBaseURL)
	if err != nil {
		return nil, err
	}
	h, err := lyricsrc.NewHTTP("Paxsenix", userAgent, timeout, pace, RequestInterval, ErrNotFound)
	if err != nil {
		return nil, err
	}
	return &Client{proxyBaseURL: proxy, searchBaseURL: search, http: h}, nil
}

type track struct {
	ID         int64   `json:"trackId"`
	Name       string  `json:"trackName"`
	Artist     string  `json:"artistName"`
	Album      string  `json:"collectionName"`
	DurationMS float64 `json:"trackTimeMillis"`
}

type lyricsResponse struct {
	Type        string `json:"type"`
	TTMLContent string `json:"ttmlContent"`
	LRC         string `json:"lrc"`
	Plain       string `json:"plain"`
}

// Get searches iTunes, then fetches lyrics for the best few matches, stopping
// at the first word-synced answer.
func (c *Client) Get(ctx context.Context, query lyricsrc.Query) (*lyricsrc.Result, error) {
	input := names.Normalize(query.Track, query.Artist, query.Album)
	if input.TrackName == "" {
		return nil, ErrNotFound
	}
	query.Track, query.Artist, query.Album = input.TrackName, input.ArtistName, input.AlbumName
	tracks, err := c.search(ctx, query)
	if err != nil {
		return nil, err
	}
	candidates := make([]lyricsrc.Candidate[track], 0, len(tracks))
	for _, t := range tracks {
		candidates = append(candidates, lyricsrc.Candidate[track]{Title: t.Name, Artist: t.Artist, Duration: t.DurationMS / 1000, Value: t})
	}
	ranked := lyricsrc.Rank(query, candidates, durationTolerance)
	var best *lyricsrc.Result
	var lastErr error = ErrNotFound
	for i, candidate := range ranked {
		if i >= maxLyricFetches {
			break
		}
		result, err := c.lyrics(ctx, candidate.Value)
		if err != nil {
			lastErr = err
			if !errors.Is(err, lyricsrc.ErrNotFound) {
				break // busy or rate limited: do not keep hammering the proxy
			}
			continue
		}
		if result.WordSynced {
			return result, nil
		}
		if best == nil {
			best = result
		}
	}
	if best != nil {
		return best, nil
	}
	return nil, lastErr
}

func (c *Client) search(ctx context.Context, query lyricsrc.Query) ([]track, error) {
	params := url.Values{}
	params.Set("term", strings.TrimSpace(query.Artist+" "+query.Track))
	params.Set("media", "music")
	params.Set("entity", "song")
	params.Set("limit", "25")
	var payload struct {
		Results []track `json:"results"`
	}
	if err := c.http.GetJSON(ctx, c.searchBaseURL+"/search?"+params.Encode(), &payload); err != nil {
		return nil, err
	}
	return payload.Results, nil
}

func (c *Client) lyrics(ctx context.Context, t track) (*lyricsrc.Result, error) {
	body, err := c.http.Get(ctx, c.proxyBaseURL+"/apple-music/lyrics?id="+strconv.FormatInt(t.ID, 10), "application/json")
	if err != nil {
		return nil, err
	}
	var payload lyricsResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	var result *lyricsrc.Result
	if strings.TrimSpace(payload.TTMLContent) != "" {
		result, _ = lyricsrc.FromTTML(payload.TTMLContent)
	}
	if !result.HasLyrics() && strings.TrimSpace(payload.LRC) != "" {
		result = lyricsrc.FromLRC(payload.LRC)
	}
	if !result.HasLyrics() && strings.TrimSpace(payload.Plain) != "" {
		result = lyricsrc.FromPlain(payload.Plain)
	}
	if !result.HasLyrics() {
		return nil, ErrNotFound
	}
	result.TrackName, result.ArtistName, result.AlbumName, result.Duration = t.Name, t.Artist, t.Album, t.DurationMS/1000
	return result, nil
}
