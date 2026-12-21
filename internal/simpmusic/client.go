// Package simpmusic reads crowd-sourced lyrics keyed by YouTube video ID from
// api-lyrics.simpmusic.org.
package simpmusic

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/pacer"
	"github.com/sillygru/music-utils/internal/ttml"
)

// ErrNotFound reports that SimpMusic has no lyrics for the video.
var ErrNotFound = lyricsrc.NotFound("simpmusic")

// RequestInterval is the default spacing between SimpMusic requests.
const RequestInterval = 250 * time.Millisecond

// LeaseName is the upstream's name on the shared pacing lease.
const LeaseName = "simpmusic"

// DefaultUserAgent is the only User-Agent the API accepts; a generic one gets 403.
const DefaultUserAgent = "SimpMusicLyrics/1.0"

// durationTolerance is how far (seconds) a row's duration may be from the
// requested one.
const durationTolerance = 10.0

var videoIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// Client fetches lyrics by video ID.
type Client struct {
	baseURL string
	http    *lyricsrc.HTTP
}

// NewWithPacer creates a SimpMusic client.
func NewWithPacer(baseURL, userAgent string, timeout time.Duration, pace pacer.Waiter) (*Client, error) {
	base, err := lyricsrc.BaseURL("SimpMusic", baseURL)
	if err != nil {
		return nil, err
	}
	h, err := lyricsrc.NewHTTP("SimpMusic", userAgent, timeout, pace, RequestInterval, ErrNotFound)
	if err != nil {
		return nil, err
	}
	return &Client{baseURL: base, http: h}, nil
}

type row struct {
	SongTitle       string  `json:"songTitle"`
	ArtistName      string  `json:"artistName"`
	AlbumName       string  `json:"albumName"`
	DurationSeconds float64 `json:"durationSeconds"`
	PlainLyric      string  `json:"plainLyric"`
	PlainLyrics     string  `json:"plainLyrics"`
	SyncedLyrics    string  `json:"syncedLyrics"`
	RichSyncLyrics  string  `json:"richSyncLyrics"`
	Vote            float64 `json:"vote"`
}

// Get fetches lyrics for query.VideoID. Text-only queries are a miss.
func (c *Client) Get(ctx context.Context, query lyricsrc.Query) (*lyricsrc.Result, error) {
	videoID := strings.TrimSpace(query.VideoID)
	if !videoIDPattern.MatchString(videoID) {
		return nil, ErrNotFound
	}
	var payload struct {
		Type string `json:"type"`
		Data []row  `json:"data"`
	}
	if err := c.http.GetJSON(ctx, c.baseURL+"/v1/"+videoID, &payload); err != nil {
		return nil, err
	}
	if payload.Type != "success" {
		return nil, ErrNotFound
	}
	for _, candidate := range selectRows(payload.Data, query.Duration) {
		if result := convert(candidate); result != nil {
			result.TrackName, result.ArtistName, result.AlbumName, result.Duration = candidate.SongTitle, candidate.ArtistName, candidate.AlbumName, candidate.DurationSeconds
			return result, nil
		}
	}
	return nil, ErrNotFound
}

// selectRows keeps rows within the duration tolerance, nearest duration first,
// then highest vote.
func selectRows(rows []row, duration float64) []row {
	kept := make([]row, 0, len(rows))
	for _, r := range rows {
		if duration > 0 && r.DurationSeconds > 0 && math.Abs(r.DurationSeconds-duration) > durationTolerance {
			continue
		}
		kept = append(kept, r)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if duration > 0 {
			di, dj := math.Abs(kept[i].DurationSeconds-duration), math.Abs(kept[j].DurationSeconds-duration)
			if di != dj {
				return di < dj
			}
		}
		return kept[i].Vote > kept[j].Vote
	})
	return kept
}

// convert prefers word sync, then line sync, then plain text. When rich sync
// is present its own text is used for every form, because rows have been seen
// whose synced/plain fields are a translation of the rich lyrics.
func convert(r row) *lyricsrc.Result {
	if lines := parseRich(r.RichSyncLyrics); len(lines) > 0 {
		if result := lyricsrc.FromLines(lines); result.HasLyrics() {
			return result
		}
	}
	if strings.TrimSpace(r.SyncedLyrics) != "" {
		if result := lyricsrc.FromLRC(r.SyncedLyrics); result.HasLyrics() {
			return result
		}
	}
	plain := r.PlainLyrics
	if strings.TrimSpace(plain) == "" {
		plain = r.PlainLyric
	}
	if result := lyricsrc.FromPlain(plain); result.HasLyrics() {
		return result
	}
	return nil
}

func parseRich(content string) []ttml.Line {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}
	if strings.HasPrefix(content, "[{") || strings.HasPrefix(content, "[ {") {
		return parseRichJSON(content)
	}
	return parseEnhancedLRC(content)
}

// richJSONLine is [{"ts":1.23,"te":5.67,"l":[{"c":"word","o":0.0}],"x":"full line"}].
type richJSONLine struct {
	TS    float64 `json:"ts"`
	TE    float64 `json:"te"`
	Text  string  `json:"x"`
	Words []struct {
		C string  `json:"c"`
		O float64 `json:"o"`
	} `json:"l"`
}

func parseRichJSON(content string) []ttml.Line {
	var raw []richJSONLine
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		return nil
	}
	// Values are seconds or milliseconds depending on who contributed the row.
	scale := 1.0
	for _, line := range raw {
		if line.TE > 3600 || line.TS > 3600 {
			scale = 1.0 / 1000
			break
		}
	}
	lines := make([]ttml.Line, 0, len(raw))
	for _, line := range raw {
		start, end := line.TS*scale, line.TE*scale
		out := ttml.Line{Start: start, End: end, Text: strings.TrimSpace(line.Text)}
		for i, word := range line.Words {
			text := strings.TrimSpace(word.C)
			if text == "" {
				continue
			}
			wordStart := start + word.O*scale
			wordEnd := end
			if i+1 < len(line.Words) {
				wordEnd = start + line.Words[i+1].O*scale
			}
			out.Words = append(out.Words, ttml.Word{Start: wordStart, End: wordEnd, Text: text})
		}
		if out.Text == "" && len(out.Words) == 0 {
			continue
		}
		lines = append(lines, out)
	}
	return lines
}

var (
	lineTag = regexp.MustCompile(`^\[(\d+):(\d+(?:\.\d+)?)\]`)
	wordTag = regexp.MustCompile(`<(\d+):(\d+(?:\.\d+)?)>`)
)

// parseEnhancedLRC reads "[mm:ss.xx] <mm:ss.xx> word <mm:ss.xx> ..." where each
// word sits between its start and end stamps.
func parseEnhancedLRC(content string) []ttml.Line {
	var lines []ttml.Line
	for _, raw := range strings.Split(content, "\n") {
		raw = strings.TrimSpace(raw)
		match := lineTag.FindStringSubmatch(raw)
		if match == nil {
			continue
		}
		line := ttml.Line{Start: clock(match[1], match[2])}
		body := raw[len(match[0]):]
		stamps := wordTag.FindAllStringSubmatchIndex(body, -1)
		for i, stamp := range stamps {
			textEnd := len(body)
			if i+1 < len(stamps) {
				textEnd = stamps[i+1][0]
			}
			text := strings.TrimSpace(body[stamp[1]:textEnd])
			if text == "" || i+1 >= len(stamps) {
				continue
			}
			next := stamps[i+1]
			line.Words = append(line.Words, ttml.Word{
				Start: clock(body[stamp[2]:stamp[3]], body[stamp[4]:stamp[5]]),
				End:   clock(body[next[2]:next[3]], body[next[4]:next[5]]),
				Text:  text,
			})
		}
		if len(stamps) == 0 {
			line.Text = strings.TrimSpace(body)
		} else {
			parts := make([]string, len(line.Words))
			for i, word := range line.Words {
				parts[i] = word.Text
			}
			line.Text = strings.Join(parts, " ")
		}
		if n := len(line.Words); n > 0 {
			line.End = line.Words[n-1].End
		}
		if line.Text != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func clock(minutes, seconds string) float64 {
	m, _ := strconv.ParseFloat(minutes, 64)
	s, _ := strconv.ParseFloat(seconds, 64)
	return m*60 + s
}
