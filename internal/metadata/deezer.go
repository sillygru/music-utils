package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/names"
	"github.com/sillygru/music-utils/internal/pacer"
	"github.com/sillygru/music-utils/internal/upstream"
)

type deezerAlbum struct {
	Title    string `json:"title"`
	CoverBig string `json:"cover_big"`
}

type deezerTrack struct {
	ID          int64                 `json:"id"`
	Title       string                `json:"title"`
	Artist      struct{ Name string } `json:"artist"`
	Album       deezerAlbum           `json:"album"`
	Duration    float64               `json:"duration"`
	ISRC        string                `json:"isrc"`
	ReleaseDate string                `json:"release_date"`
}

type deezerSearchResponse struct {
	Data []deezerTrack `json:"data"`
}

// Deezer queries the public Deezer API, which exposes metadata, ISRC, and a
// cover URL without authentication. Requests are paced to one every 2 seconds:
// Deezer permits roughly 50 per 5s, but it is the secondary provider, so
// conservatism costs nothing.
type Deezer struct {
	baseURL   string
	userAgent string
	client    *http.Client
	pace      pacer.Waiter
}

// NewDeezer builds a Deezer metadata provider. pace spaces requests; when nil a
// fresh 2-second pacer is used. Pass a shared pacer so live traffic and
// background jobs take turns on the same upstream budget.
func NewDeezer(baseURL, userAgent string, timeout time.Duration, pace pacer.Waiter) (*Deezer, error) {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.deezer.com"
	}
	if strings.TrimSpace(userAgent) == "" {
		return nil, errors.New("Deezer user agent is empty")
	}
	if timeout <= 0 {
		return nil, errors.New("Deezer timeout must be positive")
	}
	if pace == nil {
		pace = pacer.New(2 * time.Second)
	}
	return &Deezer{
		baseURL:   strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		userAgent: userAgent,
		client:    &http.Client{Timeout: timeout, Transport: upstream.Transport("deezer", nil)},
		pace:      pace,
	}, nil
}

func (c *Deezer) Name() string { return "deezer" }

// Search returns up to limit song results from Deezer in its native ranking.
func (c *Deezer) Search(ctx context.Context, query string, limit int) ([]*db.Track, error) {
	query = names.CleanSearch(query)
	if limit < 1 {
		return []*db.Track{}, nil
	}
	if limit > 50 {
		limit = 50
	}
	endpoint, err := url.Parse(c.baseURL + "/search")
	if err != nil {
		return nil, fmt.Errorf("build Deezer URL: %w", err)
	}
	params := endpoint.Query()
	params.Set("q", strings.TrimSpace(query))
	params.Set("limit", strconv.Itoa(limit))
	endpoint.RawQuery = params.Encode()

	var response deezerSearchResponse
	if err := c.do(ctx, endpoint.String(), &response); err != nil {
		return nil, err
	}
	tracks := make([]*db.Track, 0, len(response.Data))
	for i := range response.Data {
		tracks = append(tracks, trackFromDeezer(&response.Data[i], Input{}))
	}
	return tracks, nil
}

func (c *Deezer) Lookup(ctx context.Context, input Input) (*db.Track, error) {
	input = normalizeInput(input)
	endpoint, err := url.Parse(c.baseURL + "/search")
	if err != nil {
		return nil, fmt.Errorf("build Deezer URL: %w", err)
	}
	query := endpoint.Query()
	query.Set("q", deezerQuery(input))
	endpoint.RawQuery = query.Encode()

	var response deezerSearchResponse
	if err := c.do(ctx, endpoint.String(), &response); err != nil {
		return nil, err
	}
	candidate := bestDeezer(response.Data, input)
	if candidate == nil {
		return nil, ErrNotFound
	}
	return trackFromDeezer(candidate, input), nil
}

// deezerQuery builds the search terms for a Deezer lookup.
//
// Deezer's /search is plain full-text, not the field-qualified grammar of
// Last.fm or MusicBrainz. It tolerates track:"..." but silently returns an
// empty set for artist:"...", which is why this is bare terms. bestDeezer
// already rejects candidates whose title or artist do not match.
func deezerQuery(input Input) string {
	var terms []string
	if track := strings.TrimSpace(input.TrackName); track != "" {
		terms = append(terms, track)
	}
	if artist := strings.TrimSpace(input.ArtistName); artist != "" {
		terms = append(terms, artist)
	}
	return strings.Join(terms, " ")
}

func (c *Deezer) do(ctx context.Context, endpoint string, value any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("create Deezer request: %w", err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")
	if err := c.pace.Wait(ctx); err != nil {
		return err
	}
	response, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("request Deezer: %w", err)
	}
	defer response.Body.Close()
	if err := upstream.CheckStatus(c.Name(), response); err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("read Deezer response: %w", err)
	}
	if err := deezerError(body); err != nil {
		return err
	}
	if err := json.Unmarshal(body, value); err != nil {
		return fmt.Errorf("decode Deezer response: %w", err)
	}
	return nil
}

// deezerError returns the failure Deezer reported in the body. It does so with
// HTTP 200, so an exceeded quota would otherwise read as an empty result and be
// remembered as a song that does not exist.
func deezerError(body []byte) error {
	var failure struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &failure) != nil || failure.Error.Code == 0 {
		return nil
	}
	switch failure.Error.Code {
	case 800: // no data
		return ErrNotFound
	case 4, 700: // quota, service busy
		return &upstream.RateLimitError{Provider: "deezer", Status: http.StatusTooManyRequests}
	}
	return fmt.Errorf("Deezer error %d: %s", failure.Error.Code, failure.Error.Message)
}

// LookupISRC resolves the exact recording an ISRC identifies.
func (c *Deezer) LookupISRC(ctx context.Context, isrc string) (*db.Track, error) {
	var response deezerTrack
	if err := c.do(ctx, c.baseURL+"/track/isrc:"+url.PathEscape(isrc), &response); err != nil {
		return nil, err
	}
	if response.ID == 0 || strings.TrimSpace(response.Title) == "" {
		return nil, ErrNotFound
	}
	track := trackFromDeezer(&response, Input{})
	// Deezer may answer with an equivalent recording under another ISRC. The
	// one asked for is kept, so the next request for it is a local hit.
	track.ISRC = isrc
	return track, nil
}

func bestDeezer(tracks []deezerTrack, input Input) *deezerTrack {
	if len(tracks) == 0 {
		return nil
	}
	best := &tracks[0]
	bestScore := deezerScore(*best, input)
	for i := 1; i < len(tracks); i++ {
		score := deezerScore(tracks[i], input)
		if score > bestScore {
			best = &tracks[i]
			bestScore = score
		}
	}
	if bestScore < 0 {
		return nil
	}
	return best
}

func deezerScore(candidate deezerTrack, input Input) int {
	score := 0
	title, artist := normalize(candidate.Title), normalize(candidate.Artist.Name)
	inputTrack, inputArtist := normalize(input.TrackName), normalize(input.ArtistName)
	if title == inputTrack {
		score += 100
	} else if !strings.Contains(title, inputTrack) && !strings.Contains(inputTrack, title) {
		score -= 100
	}
	if artist == inputArtist {
		score += 100
	} else if !strings.Contains(artist, inputArtist) && !strings.Contains(inputArtist, artist) {
		score -= 100
	}
	if input.Duration > 0 && candidate.Duration > 0 && abs(candidate.Duration-input.Duration) <= 2 {
		score += 20
	}
	return score
}

func trackFromDeezer(candidate *deezerTrack, input Input) *db.Track {
	track := &db.Track{
		Name:            firstNonEmpty(candidate.Title, input.TrackName),
		ArtistName:      firstNonEmpty(candidate.Artist.Name, input.ArtistName),
		Duration:        input.Duration,
		ISRC:            candidate.ISRC,
		MetadataSource:  "deezer",
		Source:          "deezer",
		MetadataChecked: true,
		CoverURLChecked: true,
	}
	if candidate.Duration > 0 {
		track.Duration = candidate.Duration
	}
	track.AlbumName = candidate.Album.Title
	track.ReleaseDate = releaseDateOnly(candidate.ReleaseDate)
	track.Year = releaseYear(candidate.ReleaseDate)
	if strings.TrimSpace(candidate.Album.CoverBig) != "" {
		track.CoverURL = candidate.Album.CoverBig
		track.CoverURLSource = "deezer"
	}
	return track
}
