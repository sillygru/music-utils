package metadata

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Album is a release with its tracks in playing order. It doubles as the
// public /api/album/get response.
type Album struct {
	AlbumName   string       `json:"albumName"`
	ArtistName  string       `json:"artistName"`
	ReleaseDate string       `json:"releaseDate,omitempty"`
	Year        int          `json:"year,omitempty"`
	Genre       string       `json:"genre,omitempty"`
	Duration    float64      `json:"duration"`
	CoverURL    string       `json:"coverUrl,omitempty"`
	Source      string       `json:"source"`
	TrackCount  int          `json:"trackCount"`
	Tracks      []AlbumTrack `json:"tracks"`
}

// AlbumTrack is one song on an Album. TrackNumber restarts on every disc.
type AlbumTrack struct {
	DiscNumber  int     `json:"discNumber"`
	TrackNumber int     `json:"trackNumber"`
	TrackName   string  `json:"trackName"`
	ArtistName  string  `json:"artistName"`
	Duration    float64 `json:"duration"`
	ISRC        string  `json:"isrc,omitempty"`
}

// AlbumProvider resolves an album tracklist. artist may be empty.
type AlbumProvider interface {
	LookupAlbum(ctx context.Context, artist, album string) (*Album, error)
}

type albumCall struct {
	done  chan struct{}
	album *Album
	err   error
}

// LookupAlbum asks the providers in reverse order: Deezer lists an ISRC for
// every track and iTunes lists none, and those are what make the tracks
// unambiguous in later lookups. Errors carry the same meaning as Lookup's.
// Concurrent lookups of one album share the work.
func (r *Resolver) LookupAlbum(ctx context.Context, artist, album string) (*Album, error) {
	key := normalize(artist) + "\x00" + normalize(album)
	r.mu.Lock()
	if call, ok := r.albums[key]; ok {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.album, call.err
		case <-ctx.Done():
			return nil, errors.Join(ErrInconclusive, ctx.Err())
		}
	}
	call := &albumCall{done: make(chan struct{}), err: ErrInconclusive}
	r.albums[key] = call
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.albums, key)
		r.mu.Unlock()
		close(call.done)
	}()

	call.album, call.err = r.walkAlbumProviders(ctx, artist, album)
	return call.album, call.err
}

func (r *Resolver) walkAlbumProviders(ctx context.Context, artist, album string) (*Album, error) {
	var inconclusive error
	for _, provider := range slices.Backward(r.providers) {
		albums, ok := provider.(AlbumProvider)
		if !ok {
			continue
		}
		found, err := albums.LookupAlbum(ctx, artist, album)
		if err == nil {
			finishAlbum(found)
			return found, nil
		}
		if !errors.Is(err, ErrNotFound) {
			inconclusive = errors.Join(ErrInconclusive, err)
		}
	}
	if inconclusive != nil {
		return nil, inconclusive
	}
	return nil, ErrNotFound
}

func finishAlbum(album *Album) {
	slices.SortStableFunc(album.Tracks, func(a, b AlbumTrack) int {
		return cmp.Or(cmp.Compare(a.DiscNumber, b.DiscNumber), cmp.Compare(a.TrackNumber, b.TrackNumber))
	})
	album.TrackCount = len(album.Tracks)
	album.Duration = 0
	for _, track := range album.Tracks {
		album.Duration += track.Duration
	}
}

// albumMatch scores a candidate against the requested names; zero means it is
// a different album. An exact title beats an edition of it ("Title (Deluxe)",
// "Title - EP"), which only counts when the artist is known to agree.
func albumMatch(title, titleArtist, artist, album string) int {
	title, titleArtist, artist, album = albumText(title), albumText(titleArtist), albumText(artist), albumText(album)
	score := 0
	if title == album {
		score = 100
	} else if rest, ok := strings.CutPrefix(title, album); ok && artist != "" {
		if rest = strings.TrimSpace(rest); rest != "" && strings.ContainsRune("([-:", rune(rest[0])) {
			score = 50
		}
	}
	if score == 0 || artist == "" {
		return score
	}
	switch {
	case titleArtist == artist:
		return score + 20
	case titleArtist != "" && (strings.Contains(titleArtist, artist) || strings.Contains(artist, titleArtist)):
		return score
	}
	return 0
}

func albumText(value string) string {
	return normalize(strings.NewReplacer("’", "'", "‘", "'").Replace(value))
}

type deezerAlbumResult struct {
	ID          int64                 `json:"id"`
	Title       string                `json:"title"`
	CoverBig    string                `json:"cover_big"`
	ReleaseDate string                `json:"release_date"`
	RecordType  string                `json:"record_type"`
	Artist      struct{ Name string } `json:"artist"`
	Genres      struct {
		Data []struct{ Name string } `json:"data"`
	} `json:"genres"`
}

type deezerAlbumTracks struct {
	Total int `json:"total"`
	Data  []struct {
		deezerTrack
		TrackPosition int `json:"track_position"`
		DiskNumber    int `json:"disk_number"`
	} `json:"data"`
}

const (
	deezerAlbumPage     = 100
	deezerAlbumMaxPages = 5
)

// LookupAlbum finds the album, then reads its details and its tracks.
func (c *Deezer) LookupAlbum(ctx context.Context, artist, album string) (*Album, error) {
	var search struct {
		Data []deezerAlbumResult `json:"data"`
	}
	query := url.Values{"q": {strings.TrimSpace(artist + " " + album)}, "limit": {"25"}}
	if err := c.do(ctx, c.baseURL+"/search/album?"+query.Encode(), &search); err != nil {
		return nil, err
	}
	var best *deezerAlbumResult
	bestScore := 0
	for i := range search.Data {
		candidate := &search.Data[i]
		score := albumMatch(candidate.Title, candidate.Artist.Name, artist, album)
		// A single often shares its name with the album it is from.
		if score > 0 && candidate.RecordType == "album" {
			score += 10
		}
		if score > bestScore {
			best, bestScore = candidate, score
		}
	}
	if best == nil {
		return nil, ErrNotFound
	}

	base := c.baseURL + "/album/" + strconv.FormatInt(best.ID, 10)
	var detail deezerAlbumResult
	if err := c.do(ctx, base, &detail); err != nil {
		return nil, err
	}
	result := &Album{
		AlbumName:   firstNonEmpty(detail.Title, best.Title),
		ArtistName:  firstNonEmpty(detail.Artist.Name, best.Artist.Name),
		ReleaseDate: releaseDateOnly(detail.ReleaseDate),
		Year:        releaseYear(detail.ReleaseDate),
		CoverURL:    firstNonEmpty(detail.CoverBig, best.CoverBig),
		Source:      c.Name(),
	}
	if len(detail.Genres.Data) > 0 {
		result.Genre = detail.Genres.Data[0].Name
	}
	for range deezerAlbumMaxPages {
		var page deezerAlbumTracks
		query := url.Values{"limit": {strconv.Itoa(deezerAlbumPage)}, "index": {strconv.Itoa(len(result.Tracks))}}
		if err := c.do(ctx, base+"/tracks?"+query.Encode(), &page); err != nil {
			return nil, err
		}
		for _, track := range page.Data {
			isrc, _ := NormalizeISRC(track.ISRC)
			result.Tracks = append(result.Tracks, AlbumTrack{
				DiscNumber: max(track.DiskNumber, 1), TrackNumber: track.TrackPosition,
				TrackName: track.Title, ArtistName: firstNonEmpty(track.Artist.Name, result.ArtistName),
				Duration: track.Duration, ISRC: isrc,
			})
		}
		if len(page.Data) == 0 || len(result.Tracks) >= page.Total {
			break
		}
	}
	if len(result.Tracks) == 0 {
		return nil, ErrNotFound
	}
	return result, nil
}

type iTunesAlbumItem struct {
	iTunesResult
	WrapperType  string `json:"wrapperType"`
	CollectionID int64  `json:"collectionId"`
	DiscNumber   int    `json:"discNumber"`
	TrackNumber  int    `json:"trackNumber"`
}

// LookupAlbum finds the album, then reads its songs.
func (c *ITunes) LookupAlbum(ctx context.Context, artist, album string) (*Album, error) {
	var response struct {
		Results []iTunesAlbumItem `json:"results"`
	}
	query := url.Values{"media": {"music"}, "entity": {"album"}, "limit": {"25"}, "country": {"US"},
		"term": {strings.TrimSpace(artist + " " + album)}}
	if err := c.do(ctx, c.baseURL+"/search?"+query.Encode(), &response); err != nil {
		return nil, err
	}
	var best *iTunesAlbumItem
	bestScore := 0
	for i := range response.Results {
		candidate := &response.Results[i]
		if score := albumMatch(candidate.CollectionName, candidate.ArtistName, artist, album); score > bestScore {
			best, bestScore = candidate, score
		}
	}
	if best == nil || best.CollectionID == 0 {
		return nil, ErrNotFound
	}
	cover, _ := coverFromITunes(&best.iTunesResult)
	result := &Album{
		AlbumName: best.CollectionName, ArtistName: best.ArtistName, Genre: best.PrimaryGenreName,
		ReleaseDate: releaseDateOnly(best.ReleaseDate), Year: releaseYear(best.ReleaseDate),
		CoverURL: cover, Source: c.Name(),
	}

	response.Results = nil
	query = url.Values{"id": {strconv.FormatInt(best.CollectionID, 10)}, "entity": {"song"}, "limit": {"200"}, "country": {"US"}}
	if err := c.do(ctx, c.baseURL+"/lookup?"+query.Encode(), &response); err != nil {
		return nil, err
	}
	for _, item := range response.Results {
		// The album itself comes back as the first result.
		if item.WrapperType != "track" || item.TrackName == "" {
			continue
		}
		result.Tracks = append(result.Tracks, AlbumTrack{
			DiscNumber: max(item.DiscNumber, 1), TrackNumber: item.TrackNumber,
			TrackName: item.TrackName, ArtistName: firstNonEmpty(item.ArtistName, result.ArtistName),
			Duration: float64(item.TrackTimeMillis) / 1000,
		})
	}
	if len(result.Tracks) == 0 {
		return nil, ErrNotFound
	}
	return result, nil
}
