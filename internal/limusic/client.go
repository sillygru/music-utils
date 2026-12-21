// Package limusic reads word-timed lyrics keyed by YouTube video ID from
// lyrics.limusic.app.
package limusic

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/pacer"
	"github.com/sillygru/music-utils/internal/ttml"
)

// ErrNotFound reports that Limusic has no lyrics for the video.
var ErrNotFound = lyricsrc.NotFound("limusic")

// RequestInterval is the default spacing between Limusic requests.
const RequestInterval = 250 * time.Millisecond

// LeaseName is the upstream's name on the shared pacing lease.
const LeaseName = "limusic"

var videoIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// Client fetches lyrics by video ID.
type Client struct {
	baseURL string
	http    *lyricsrc.HTTP
}

// NewWithPacer creates a Limusic client.
func NewWithPacer(baseURL, userAgent string, timeout time.Duration, pace pacer.Waiter) (*Client, error) {
	base, err := lyricsrc.BaseURL("Limusic", baseURL)
	if err != nil {
		return nil, err
	}
	h, err := lyricsrc.NewHTTP("Limusic", userAgent, timeout, pace, RequestInterval, ErrNotFound)
	if err != nil {
		return nil, err
	}
	return &Client{baseURL: base, http: h}, nil
}

type response struct {
	VideoID      string `json:"video_id"`
	Instrumental bool   `json:"instrumental"`
	Lines        []struct {
		TimeMS    *float64 `json:"time_ms"`
		EndTimeMS float64  `json:"end_time_ms"`
		Text      string   `json:"text"`
		Agent     string   `json:"agent"`
		Words     []struct {
			Text    string  `json:"text"`
			StartMS float64 `json:"start_ms"`
			EndMS   float64 `json:"end_ms"`
			BG      bool    `json:"bg"`
		} `json:"words"`
	} `json:"lines"`
}

// Get fetches lyrics for query.VideoID. Text-only queries are a miss.
func (c *Client) Get(ctx context.Context, query lyricsrc.Query) (*lyricsrc.Result, error) {
	videoID := strings.TrimSpace(query.VideoID)
	if !videoIDPattern.MatchString(videoID) {
		return nil, ErrNotFound
	}
	body, err := c.http.Get(ctx, c.baseURL+"/v1/lyrics/"+videoID, "application/json")
	if err != nil {
		return nil, err
	}
	var payload response
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.VideoID != videoID || payload.Instrumental || len(payload.Lines) == 0 {
		return nil, ErrNotFound
	}
	return convert(payload)
}

func convert(payload response) (*lyricsrc.Result, error) {
	timed := false
	lines := make([]ttml.Line, 0, len(payload.Lines))
	var plain []string
	for _, line := range payload.Lines {
		text := strings.TrimSpace(line.Text)
		if text != "" {
			plain = append(plain, text)
		}
		if line.TimeMS == nil {
			continue
		}
		timed = true
		lead := ttml.Line{Start: *line.TimeMS / 1000, End: line.EndTimeMS / 1000, Text: text, Agent: line.Agent}
		background := ttml.Line{Start: -1, Background: true, Agent: line.Agent}
		for _, word := range line.Words {
			w := ttml.Word{Start: word.StartMS / 1000, End: word.EndMS / 1000, Text: strings.TrimSpace(word.Text)}
			if w.Text == "" {
				continue
			}
			if word.BG {
				if background.Start < 0 || w.Start < background.Start {
					background.Start = w.Start
				}
				background.End = max(background.End, w.End)
				background.Words = append(background.Words, w)
				continue
			}
			lead.Words = append(lead.Words, w)
		}
		if len(lead.Words) > 0 {
			lead.Text = joinWords(lead.Words)
		}
		lines = append(lines, lead)
		if len(background.Words) > 0 {
			background.Text = joinWords(background.Words)
			lines = append(lines, background)
		}
	}
	if !timed {
		result := lyricsrc.FromPlain(strings.Join(plain, "\n"))
		if !result.HasLyrics() {
			return nil, ErrNotFound
		}
		return result, nil
	}
	result := lyricsrc.FromLines(lines)
	if !result.HasLyrics() {
		return nil, ErrNotFound
	}
	return result, nil
}

func joinWords(words []ttml.Word) string {
	parts := make([]string, len(words))
	for i, word := range words {
		parts[i] = word.Text
	}
	return strings.Join(parts, " ")
}
