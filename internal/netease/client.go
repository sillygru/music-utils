// Package netease searches the NetEase Cloud Music catalogue and fetches its
// line-synced LRC. Coverage is strongest for Chinese-language music.
package netease

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/names"
	"github.com/sillygru/music-utils/internal/pacer"
)

// ErrNotFound reports that NetEase has no lyrics for the song.
var ErrNotFound = lyricsrc.NotFound("netease")

// RequestInterval is the default spacing between NetEase requests.
const RequestInterval = 500 * time.Millisecond

// LeaseName is the upstream's name on the shared pacing lease.
const LeaseName = "netease"

const (
	maxCandidates  = 2
	minLyricLines  = 6
	durationSlack  = 3.0
	searchPageSize = "10"
)

var (
	// [00:12.34-1] style stamps carry a suffix the LRC parser does not accept.
	stampSuffix = regexp.MustCompile(`\[(\d+:\d+(?:\.\d+)?)-\d+\]`)
	timedLine   = regexp.MustCompile(`^\[\d+:\d+(?:\.\d+)?\]\s*(.*)$`)
	creditLine  = regexp.MustCompile(`(?i)^\s*(作词|作曲|编曲|制作人|混音|母带|和声|吉他|贝斯|鼓|录音|监制|出品|发行|词|曲|lyrics?\s*by|composed\s*by|written\s*by|arranged\s*by|produced\s*by|composer|lyricist|producer)\s*[:：]`)
)

// Client talks to music.163.com.
type Client struct {
	baseURL string
	http    *lyricsrc.HTTP
}

// NewWithPacer creates a NetEase client.
func NewWithPacer(baseURL, userAgent string, timeout time.Duration, pace pacer.Waiter) (*Client, error) {
	base, err := lyricsrc.BaseURL("NetEase", baseURL)
	if err != nil {
		return nil, err
	}
	h, err := lyricsrc.NewHTTP("NetEase", userAgent, timeout, pace, RequestInterval, ErrNotFound)
	if err != nil {
		return nil, err
	}
	return &Client{baseURL: base, http: h}, nil
}

type song struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Artists []struct {
		Name string `json:"name"`
	} `json:"ar"`
	Album struct {
		Name string `json:"name"`
	} `json:"al"`
	DurationMS float64 `json:"dt"`
}

func (s song) artist() string {
	parts := make([]string, 0, len(s.Artists))
	for _, a := range s.Artists {
		parts = append(parts, a.Name)
	}
	return strings.Join(parts, ", ")
}

// Get searches, ranks, and tries the top two candidates' lyrics.
func (c *Client) Get(ctx context.Context, query lyricsrc.Query) (*lyricsrc.Result, error) {
	input := names.Normalize(query.Track, query.Artist, query.Album)
	if input.TrackName == "" {
		return nil, ErrNotFound
	}
	query.Track, query.Artist, query.Album = input.TrackName, input.ArtistName, input.AlbumName
	songs, err := c.search(ctx, strings.TrimSpace(query.Track+" "+query.Artist))
	if err != nil {
		return nil, err
	}
	candidates := make([]lyricsrc.Candidate[song], 0, len(songs))
	for _, s := range songs {
		seconds := s.DurationMS / 1000
		if query.Duration > 0 && seconds > query.Duration+durationSlack {
			continue
		}
		candidates = append(candidates, lyricsrc.Candidate[song]{Title: s.Name, Artist: s.artist(), Duration: seconds, Value: s})
	}
	var lastErr error = ErrNotFound
	for i, candidate := range lyricsrc.Rank(query, candidates, 0) {
		if i >= maxCandidates {
			break
		}
		result, err := c.lyric(ctx, candidate.Value)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !errors.Is(err, lyricsrc.ErrNotFound) {
			break
		}
	}
	return nil, lastErr
}

func (c *Client) search(ctx context.Context, keywords string) ([]song, error) {
	form := url.Values{}
	form.Set("s", keywords)
	form.Set("type", "1")
	form.Set("limit", searchPageSize)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/cloudsearch/pc", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "https://music.163.com/")
	req.Header.Set("Accept", "application/json")
	body, err := c.http.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Result struct {
			Songs []song `json:"songs"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	return payload.Result.Songs, nil
}

func (c *Client) lyric(ctx context.Context, s song) (*lyricsrc.Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/song/lyric?lv=-1&id="+strconv.FormatInt(s.ID, 10), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Referer", "https://music.163.com/")
	req.Header.Set("Accept", "application/json")
	body, err := c.http.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	var payload struct {
		LRC struct {
			Lyric string `json:"lyric"`
		} `json:"lrc"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	lrc, lines := Clean(payload.LRC.Lyric)
	if lines < minLyricLines {
		return nil, ErrNotFound
	}
	result := lyricsrc.FromLRC(lrc)
	result.TrackName, result.ArtistName, result.AlbumName, result.Duration = s.Name, s.artist(), s.Album.Name, s.DurationMS/1000
	return result, nil
}

// Clean normalizes NetEase LRC: suffix stamps are repaired, metadata tags and
// credit lines dropped. It returns the LRC and how many real lyric lines it has.
func Clean(lrc string) (string, int) {
	lrc = stampSuffix.ReplaceAllString(lrc, "[$1]")
	var b strings.Builder
	count := 0
	for _, raw := range strings.Split(lrc, "\n") {
		raw = strings.TrimSpace(raw)
		match := timedLine.FindStringSubmatch(raw)
		if match == nil {
			continue
		}
		text := strings.TrimSpace(match[1])
		if text == "" || creditLine.MatchString(text) {
			continue
		}
		b.WriteString(raw)
		b.WriteByte('\n')
		count++
	}
	return b.String(), count
}
