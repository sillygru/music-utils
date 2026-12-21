// Package amll searches the AMLL TTML database (api.amll.dev) and fetches the
// matching word-timed TTML.
package amll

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

// ErrNotFound reports that AMLL has no lyrics for the song.
var ErrNotFound = lyricsrc.NotFound("amll")

// RequestInterval is the default spacing between AMLL requests.
const RequestInterval = 250 * time.Millisecond

// LeaseName is the upstream's name on the shared pacing lease.
const LeaseName = "amll"

// Client talks to the AMLL API.
type Client struct {
	baseURL string
	http    *lyricsrc.HTTP
}

// NewWithPacer creates an AMLL client.
func NewWithPacer(baseURL, userAgent string, timeout time.Duration, pace pacer.Waiter) (*Client, error) {
	base, err := lyricsrc.BaseURL("AMLL", baseURL)
	if err != nil {
		return nil, err
	}
	h, err := lyricsrc.NewHTTP("AMLL", userAgent, timeout, pace, RequestInterval, ErrNotFound)
	if err != nil {
		return nil, err
	}
	return &Client{baseURL: base, http: h}, nil
}

type item struct {
	ID          int64    `json:"id"`
	MusicNames  []string `json:"musicNames"`
	ArtistNames []string `json:"artistNames"`
	AlbumNames  []string `json:"albumNames"`
}

// Get searches by title and artist, then fetches the first entry whose names
// match.
func (c *Client) Get(ctx context.Context, query lyricsrc.Query) (*lyricsrc.Result, error) {
	input := names.Normalize(query.Track, query.Artist, query.Album)
	if input.TrackName == "" {
		return nil, ErrNotFound
	}
	params := url.Values{}
	params.Set("musicName", input.TrackName)
	if input.ArtistName != "" {
		params.Set("artistName", input.ArtistName)
	}
	var search struct {
		Data struct {
			Items []item `json:"items"`
		} `json:"data"`
	}
	if err := c.http.GetJSON(ctx, c.baseURL+"/v1/lyrics/search?"+params.Encode(), &search); err != nil {
		return nil, err
	}
	match, title, ok := pick(input, search.Data.Items)
	if !ok {
		return nil, ErrNotFound
	}
	var got struct {
		Data struct {
			Lyrics string `json:"lyrics"`
		} `json:"data"`
	}
	if err := c.http.GetJSON(ctx, c.baseURL+"/v1/lyrics/get?format=ttml&id="+strconv.FormatInt(match.ID, 10), &got); err != nil {
		return nil, err
	}
	result, err := lyricsrc.FromTTML(got.Data.Lyrics)
	if err != nil {
		return nil, ErrNotFound
	}
	result.TrackName = title
	result.ArtistName = strings.Join(match.ArtistNames, ", ")
	if input.AlbumName != "" {
		for _, album := range match.AlbumNames {
			if lyricsrc.Fold(album) == lyricsrc.Fold(input.AlbumName) {
				result.AlbumName = album
				break
			}
		}
	}
	return result, nil
}

// pick returns the first item with any title matching and any artist matching.
func pick(input names.Input, items []item) (item, string, bool) {
	for _, it := range items {
		artistOK := input.ArtistName == ""
		for _, artist := range it.ArtistNames {
			if lyricsrc.ArtistMatches(input.ArtistName, artist) {
				artistOK = true
				break
			}
		}
		if !artistOK {
			continue
		}
		for _, title := range it.MusicNames {
			if lyricsrc.TitleMatches(input.TrackName, title) {
				return it, title, true
			}
		}
	}
	return item{}, "", false
}
