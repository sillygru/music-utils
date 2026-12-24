// Package lyricsrc is the shared shape of the simpler lyrics providers.
//
// The original providers (LRCLIB, BetterLyrics, KuGou, LyricsPlus, ...) each
// grew their own Result type and their own call signature, so every one of them
// is wired into the live fan-out, the search fan-out and the backfill by hand.
// The providers added later (Limusic, LrcRed, SimpMusic, Paxsenix, NetEase,
// AMLL) all answer the same question with the same kind of answer, so they share
// one Query, one Result and one Provider interface, and the server loops over
// them instead of growing another copy of the same block for each.
package lyricsrc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/pacer"
	"github.com/sillygru/music-utils/internal/ttml"
	"github.com/sillygru/music-utils/internal/upstream"
)

// ErrNotFound is the common "this provider has no lyrics for the song" answer.
// Each provider package wraps it in its own sentinel, so errors.Is matches
// either the provider's sentinel or this one.
var ErrNotFound = errors.New("lyrics not found")

// NotFound returns a provider-specific sentinel that still matches ErrNotFound.
func NotFound(provider string) error {
	return fmt.Errorf("%s: %w", provider, ErrNotFound)
}

// Query is what the server knows about the song being looked up.
type Query struct {
	Track    string
	Artist   string
	Album    string
	Duration float64 // seconds; 0 when unknown
	VideoID  string  // YouTube video ID, for video-keyed providers
	ISRC     string
}

// Result is one provider's answer.
type Result struct {
	TrackName    string
	ArtistName   string
	AlbumName    string
	Duration     float64
	PlainLyrics  string
	SyncedLyrics string
	// TTML is a word-timed TTML document when WordSynced is true. Providers that
	// receive word timing in another shape render it to TTML so the server has
	// one rich format to store.
	TTML       string
	WordSynced bool
}

// Provider is a lyrics source the server can fan out to.
type Provider interface {
	Get(ctx context.Context, query Query) (*Result, error)
}

// FromTTML converts a TTML document into a Result.
func FromTTML(document string) (*Result, error) {
	lines, err := ttml.Parse(document)
	if err != nil {
		return nil, err
	}
	result := &Result{
		SyncedLyrics: ttml.CleanSyncedLyrics(ttml.ToLRC(lines)),
		PlainLyrics:  ttml.PlainText(document),
	}
	for _, line := range lines {
		if len(line.Words) > 0 {
			result.WordSynced = true
			result.TTML = document
			break
		}
	}
	if result.PlainLyrics == "" {
		result.PlainLyrics = ttml.ExtractPlainFromLRC(result.SyncedLyrics)
	}
	if !result.HasLyrics() {
		return nil, ErrNotFound
	}
	return result, nil
}

// FromLines builds a Result from timed lines, rendering word timing as TTML.
func FromLines(lines []ttml.Line) *Result {
	result := &Result{SyncedLyrics: ttml.ToLRC(foreground(lines))}
	result.PlainLyrics = ttml.ExtractPlainFromLRC(result.SyncedLyrics)
	for _, line := range lines {
		if len(line.Words) > 0 {
			result.WordSynced = true
			result.TTML = ttml.Build(lines)
			break
		}
	}
	return result
}

// FromLRC builds a Result from line-synced LRC text.
func FromLRC(lrc string) *Result {
	lrc = ttml.CleanSyncedLyrics(strings.TrimSpace(lrc))
	return &Result{SyncedLyrics: lrc, PlainLyrics: ttml.ExtractPlainFromLRC(lrc)}
}

// FromPlain builds a Result from untimed text.
func FromPlain(plain string) *Result {
	return &Result{PlainLyrics: strings.TrimSpace(plain)}
}

// HasLyrics reports whether the result carries any lyric text.
func (r *Result) HasLyrics() bool {
	return r != nil && (strings.TrimSpace(r.PlainLyrics) != "" || strings.TrimSpace(r.SyncedLyrics) != "")
}

// foreground drops background-vocal lines, which belong in the rich payload but
// would duplicate lead lines in plain LRC.
func foreground(lines []ttml.Line) []ttml.Line {
	out := make([]ttml.Line, 0, len(lines))
	for _, line := range lines {
		if !line.Background {
			out = append(out, line)
		}
	}
	return out
}

// HTTP is the request plumbing every provider in this family shares: pacing,
// a size-capped body, 404 as a miss, and the server's common upstream status
// classification.
type HTTP struct {
	Name      string
	UserAgent string
	Client    *http.Client
	Pace      pacer.Waiter
	NotFound  error
	MaxBytes  int64
}

// NewHTTP validates the common client settings.
func NewHTTP(name, userAgent string, timeout time.Duration, pace pacer.Waiter, interval time.Duration, notFound error) (*HTTP, error) {
	if strings.TrimSpace(userAgent) == "" || timeout <= 0 {
		return nil, fmt.Errorf("%s user agent and timeout are required", name)
	}
	return &HTTP{
		Name:      name,
		UserAgent: userAgent,
		Client:    &http.Client{Timeout: timeout, Transport: upstream.Transport(strings.ToLower(name), nil)},
		Pace:      pacer.OrDefault(pace, interval),
		NotFound:  notFound,
		MaxBytes:  8 << 20,
	}, nil
}

// BaseURL trims and validates an http(s) base URL.
func BaseURL(name, value string) (string, error) {
	value = strings.TrimRight(strings.TrimSpace(value), "/")
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("invalid %s base URL", name)
	}
	return value, nil
}

// Do sends req and returns the body of a successful response.
func (h *HTTP) Do(ctx context.Context, req *http.Request) ([]byte, error) {
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", h.UserAgent)
	}
	if err := h.Pace.Wait(ctx); err != nil {
		return nil, err
	}
	response, err := h.Client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("request %s: %w", h.Name, err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, h.NotFound
	}
	if err := upstream.CheckStatus(h.Name, response); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, h.MaxBytes))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", h.Name, err)
	}
	return body, nil
}

// Get fetches endpoint and returns its body.
func (h *HTTP) Get(ctx context.Context, endpoint string, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create %s request: %w", h.Name, err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return h.Do(ctx, req)
}

// GetJSON fetches endpoint and decodes its JSON body into target.
func (h *HTTP) GetJSON(ctx context.Context, endpoint string, target any) error {
	body, err := h.Get(ctx, endpoint, "application/json")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("decode %s response: %w", h.Name, err)
	}
	return nil
}
