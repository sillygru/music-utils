package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/lrclib"
	"github.com/sillygru/music-utils/internal/names"
	"github.com/sillygru/music-utils/internal/richlyrics"
	"github.com/sillygru/music-utils/internal/ttml"
)

const (
	defaultSearchLimit   = 20
	maxSearchLimit       = 50
	lyricsSearchCacheTTL = 24 * time.Hour
)

type fallbackBlockedError struct {
	status     int
	retryAfter int
}

func (e *fallbackBlockedError) Error() string { return "upstream fallback unavailable" }

// lyricsResponse is the public lyrics response. Rich responses contain only
// RichSync; ordinary responses contain the available LRCLIB text fields. The
// legacy generated lyricsfile YAML payload is intentionally not exposed.
type lyricsResponse struct {
	ID           int64           `json:"id"`
	Name         string          `json:"name"`
	TrackName    string          `json:"trackName"`
	ArtistName   string          `json:"artistName"`
	AlbumName    string          `json:"albumName"`
	Duration     float64         `json:"duration"`
	Instrumental bool            `json:"instrumental"`
	Confidence   *float64        `json:"confidence,omitempty"`
	PlainLyrics  string          `json:"plainLyrics,omitempty"`
	SyncedLyrics string          `json:"syncedLyrics,omitempty"`
	RichSync     *richSyncResult `json:"richSync,omitempty"`
	Variants     []lyricsVariant `json:"variants,omitempty"`
	Copyright    string          `json:"copyright,omitempty"`
}

type lyricsVariant struct {
	Provider     string          `json:"provider"`
	SyncType     string          `json:"syncType"`
	Format       string          `json:"format"`
	RichSync     *richSyncResult `json:"richSync,omitempty"`
	PlainLyrics  string          `json:"plainLyrics,omitempty"`
	SyncedLyrics string          `json:"syncedLyrics,omitempty"`
}

type richSyncResult struct {
	Content  any    `json:"content"`
	Format   string `json:"format"`
	SyncType string `json:"syncType"`
	Source   string `json:"source"`
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func getLyricsHandler(bg *background, metadataDB, lyricsDB *sql.DB, providers *lyricsProviders, lyricsMisses *lyricsMissCache, fallbacks *fallbackGuard) http.HandlerFunc {
	lookupGroup := newLyricsLookupGroup(bg)
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		candidates := names.Candidates(query.Get("track_name"), query.Get("artist_name"), query.Get("album_name"))
		input := candidates[0]
		if input.TrackName == "" {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "track_name is required"})
			return
		}
		// video_id is an optional hint forwarded only to video-keyed providers
		// (YouTube official lyrics, YouTube subtitles). An invalid value is
		// ignored rather than rejected so older clients keep working.
		videoID := sanitizeVideoID(query.Get("video_id"))
		duration, err := optionalDuration(query.Get("duration"))
		if err != nil {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "duration must be a non-negative number"})
			return
		}
		format, ok := parseLyricsFormat(query.Get("format"))
		if !ok {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "format must be json, lrc, srt, ttml, or txt"})
			return
		}
		respond := func(response lyricsResponse) {
			response.Confidence = trackConfidence(query, songMatch{title: response.TrackName, artist: response.ArtistName, album: response.AlbumName, duration: response.Duration})
			writeLyrics(w, r, format, response)
		}
		richRequested := includeRichSync(r)
		cacheState := func(track, artist, album string) (*lyricsCacheState, error) {
			return resolveLyricsCacheState(r.Context(), metadataDB, lyricsDB, track, artist, album, duration)
		}
		serveLocal := func(state *lyricsCacheState) {
			setOutcome(r, "local_hit")
			// A provider tried within the ledger TTL cannot have new data, so a
			// recently asked Unison is not asked again: the cache answers alone.
			allowUpstream := !state.providerRecentlyTried("unison")
			respond(enrichLyricsResponse(r, state.track, state.lyrics, metadataDB, lyricsDB, providers, fallbacks, allowUpstream))
		}
		serverError := func() {
			setOutcome(r, "error")
			writeJSON(w, http.StatusInternalServerError, apiError{Code: http.StatusInternalServerError, Message: "Internal server error"})
		}

		// Local lookup: the first name candidate that has lyrics wins; with
		// none, the primary candidate's state drives the upstream lookup.
		cacheStart := time.Now()
		trackName, artistName, albumName := input.TrackName, input.ArtistName, input.AlbumName
		var state *lyricsCacheState
		for _, cand := range candidates {
			if state, err = cacheState(cand.TrackName, cand.ArtistName, cand.AlbumName); err != nil || state.hasLyrics() {
				trackName, artistName, albumName = cand.TrackName, cand.ArtistName, cand.AlbumName
				break
			}
		}
		if err == nil && !state.hasLyrics() {
			trackName, artistName, albumName = input.TrackName, input.ArtistName, input.AlbumName
			state, err = cacheState(trackName, artistName, albumName)
		}
		setCacheDuration(r, time.Since(cacheStart))
		if err != nil {
			serverError()
			return
		}
		if state.hasLyrics() {
			serveLocal(state)
			return
		}

		// resolveUpstream runs the miss path for one identity, used exactly as
		// given: callers pass strictly user-provided values first and only
		// retry with cached artist/album when that fails. It reports whether a
		// response was written (a hit, or a terminal rate-limit/busy answer).
		resolveUpstream := func(lookupTrack, lookupArtist, lookupAlbum string, cacheState *lyricsCacheState) bool {
			existing := cacheState.track
			missKey := lyricsMissKeyWithVideo(lookupTrack, lookupArtist, lookupAlbum, videoID)
			if lyricsMisses.Has(missKey, time.Now()) || !providers.anyEnabled(richRequested) {
				richResponse, ok := tryRichOnlyResponse(r, metadataDB, lyricsDB, providers, fallbacks, existing, lookupTrack, lookupArtist, lookupAlbum, duration)
				if ok {
					setOutcome(r, "rich_lyrics_fallback_hit")
					respond(richResponse)
				}
				return ok
			}
			isrc := ""
			if existing != nil {
				isrc = existing.ISRC
			}
			skip := cacheState.skipSet()
			clientKey := fallbacks.clientKey(r)
			guard := fallbacks
			if batchLookupFrom(r.Context()) != nil {
				// A batch lookup can queue for longer than the fan-out may run,
				// so it is admitted here, before the fan-out's clock starts.
				release, status, retryAfter, ok := fallbacks.acquire(r)
				if !ok {
					writeUpstreamBlocked(w, r, status, retryAfter)
					return true
				}
				defer release()
				guard = nil
			}
			result := lookupGroup.lookup(r.Context(), missKey, func(ctx context.Context, publish func(lyricsLookupResult)) {
				runParallelLyricsGet(ctx, publish, metadataDB, lyricsDB, providers, lyricsMisses, guard, richRequested, clientKey, existing, lookupTrack, lookupArtist, lookupAlbum, duration, videoID, isrc, skip)
			})
			if result.upstream > 0 {
				setUpstreamDuration(r, result.upstream)
			}
			if result.status == http.StatusTooManyRequests || result.status == http.StatusServiceUnavailable {
				writeUpstreamBlocked(w, r, result.status, result.retry)
				return true
			}
			response, ok := responseFromParallelLookup(result, richRequested)
			if !ok {
				return false
			}
			if result.rich != nil && richRequested {
				setOutcome(r, "rich_lyrics_fallback_hit")
			} else {
				setOutcome(r, "lrclib_fallback_hit")
			}
			respond(response)
			return true
		}

		if resolveUpstream(trackName, artistName, albumName, state) {
			return
		}
		if len(candidates) > 1 {
			alt := candidates[1]
			if alt.TrackName != trackName || alt.ArtistName != artistName || alt.AlbumName != albumName {
				if altState, altErr := cacheState(alt.TrackName, alt.ArtistName, alt.AlbumName); altErr == nil && resolveUpstream(alt.TrackName, alt.ArtistName, alt.AlbumName, altState) {
					return
				}
			}
		}

		// Strict user-only lookup failed. Retry once with artist/album
		// backfilled from cached metadata (blanks only; user values win).
		// Duration is never backfilled and never sent upstream.
		fbArtist, fbAlbum, ok := fallbackLyricsIdentity(r.Context(), metadataDB, trackName, artistName, albumName, state.track)
		if !ok {
			writeLyricsNotFound(w, r)
			return
		}
		setRequestIssue(r, slog.LevelInfo, "lyrics retry with cached artist/album")
		cacheStart = time.Now()
		fbState, err := cacheState(trackName, fbArtist, fbAlbum)
		setCacheDuration(r, time.Since(cacheStart))
		if err != nil {
			serverError()
			return
		}
		if fbState.hasLyrics() {
			serveLocal(fbState)
			return
		}
		if fbState.track == nil {
			fbState.track = state.track
		}
		if resolveUpstream(trackName, fbArtist, fbAlbum, fbState) {
			return
		}
		writeLyricsNotFound(w, r)
	}
}

func writeLyricsNotFound(w http.ResponseWriter, r *http.Request) {
	setOutcome(r, "miss")
	writeJSON(w, http.StatusNotFound, apiError{Code: http.StatusNotFound, Message: "Track not found"})
}

// fallbackLyricsIdentity backfills artist/album the user did not provide from
// cached metadata. It never overwrites user-provided values and never touches
// any other field (in particular duration). The exact-match metadata row is
// preferred when it carries the missing fields; otherwise the local catalog
// is searched by track name only. ok is true only when at least one blank
// field gained a value worth retrying.
func fallbackLyricsIdentity(ctx context.Context, metadataDB *sql.DB, trackName, artistName, albumName string, existing *db.Track) (fbArtist, fbAlbum string, ok bool) {
	fbArtist, fbAlbum = strings.TrimSpace(artistName), strings.TrimSpace(albumName)
	fill := func(artist, album string) {
		if fbArtist == "" {
			fbArtist = strings.TrimSpace(artist)
		}
		if fbAlbum == "" {
			fbAlbum = strings.TrimSpace(album)
		}
	}
	if existing != nil {
		fill(existing.ArtistName, existing.AlbumName)
	}
	if fbArtist == "" && metadataDB != nil && strings.TrimSpace(trackName) != "" {
		if tracks, err := db.SearchTracks(ctx, metadataDB, nil, trackName, 1); err == nil {
			for i := range tracks {
				fill(tracks[i].Track.ArtistName, tracks[i].Track.AlbumName)
			}
		}
	} else if fbAlbum == "" && fbArtist != "" && metadataDB != nil && strings.TrimSpace(trackName) != "" {
		if tracks, err := db.SearchTracks(ctx, metadataDB, nil, trackName+" "+fbArtist, 1); err == nil {
			for i := range tracks {
				if strings.EqualFold(tracks[i].Track.ArtistName, fbArtist) {
					fill(tracks[i].Track.ArtistName, tracks[i].Track.AlbumName)
				}
			}
		}
	}
	ok = fbArtist != strings.TrimSpace(artistName) || fbAlbum != strings.TrimSpace(albumName)
	return fbArtist, fbAlbum, ok
}

func lyricsSearchCacheKey(query string, limit int, includeRich bool, syncType string) string {
	return lyricsCachePolicyVersion + "\x00search\x00" + canonicalPart(query) + "\x00" + strconv.Itoa(limit) + "\x00" + cacheBoolString(includeRich) + "\x00" + canonicalPart(syncType)
}

func searchLyricsIdentity(trackName, artistName string) string {
	return strings.ToLower(strings.TrimSpace(trackName)) + "\x00" + strings.ToLower(strings.TrimSpace(artistName))
}

func remoteLyricsAvailable(result *lrclib.RemoteResult) bool {
	if result == nil {
		return false
	}
	return result.Instrumental || result.PlainLyrics != "" || result.SyncedLyrics != ""
}

// remoteLyricsMatchesInput validates the identity returned by LRCLIB before
// its content is cached. Album names are allowed to differ because LRCLIB may
// resolve the same recording on a different release, but track and artist must
// match the requested candidate.
func remoteLyricsMatchesInput(input names.Input, result *lrclib.RemoteResult) bool {
	if result == nil {
		return false
	}
	actual := names.Normalize(result.TrackName, result.ArtistName, result.AlbumName)
	if !strings.EqualFold(strings.TrimSpace(actual.TrackName), strings.TrimSpace(input.TrackName)) {
		return false
	}
	if strings.TrimSpace(input.ArtistName) != "" &&
		!strings.EqualFold(strings.TrimSpace(actual.ArtistName), strings.TrimSpace(input.ArtistName)) {
		return false
	}
	return true
}

// lookupRemoteLyricsWithDuration is lookupRemoteLyrics plus the local duration
// hint used by the multi-strategy fallback chain (±2s strict, ±5s relaxed).
func lookupRemoteLyricsWithDuration(ctx context.Context, client *lrclib.Client, trackName, artistName, albumName string, duration float64) (*lrclib.RemoteResult, error) {
	var lastErr error
	for _, candidate := range names.Candidates(trackName, artistName, albumName) {
		if candidate.ArtistName == "" {
			searchResults, err := client.Search(ctx, strings.Join(nonEmpty(candidate.TrackName, candidate.AlbumName), " "))
			if err != nil {
				lastErr = err
				continue
			}
			if remote := matchLyricsByName(searchResults, candidate.TrackName, candidate.AlbumName); remote != nil {
				return remote, nil
			}
			lastErr = lrclib.ErrNotFound
			continue
		}
		remote, err := client.GetExact(ctx, candidate.TrackName, candidate.ArtistName, candidate.AlbumName)
		if err == nil {
			if remoteLyricsMatchesInput(candidate, remote) && remoteLyricsAvailable(remote) {
				return remote, nil
			}
			// A successful HTTP response is not necessarily the requested
			// recording. Fall through to the multi-strategy search before
			// treating this as a miss.
			err = lrclib.ErrNotFound
		}
		if err != nil && !errors.Is(err, lrclib.ErrNotFound) {
			lastErr = err
			continue
		}
		if fallback, fallbackErr := client.GetWithFallbacks(ctx, candidate.TrackName, candidate.ArtistName, candidate.AlbumName, duration); fallbackErr == nil {
			if remoteLyricsMatchesInput(candidate, fallback) && remoteLyricsAvailable(fallback) {
				return fallback, nil
			}
			err = lrclib.ErrNotFound
		} else if !errors.Is(fallbackErr, lrclib.ErrNotFound) {
			lastErr = fallbackErr
			continue
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = lrclib.ErrNotFound
	}
	return nil, lastErr
}

// matchLyricsByName selects the best search result for an artist-less request:
// a result whose track name contains the requested track, preferring one that
// also matches the album hint. Synthesized rows (where LRCLIB fills every
// field with the query) are never selected.
func matchLyricsByName(results []lrclib.RemoteResult, trackName, albumName string) *lrclib.RemoteResult {
	var best *lrclib.RemoteResult
	for i := range results {
		result := &results[i]
		if synthesizedLyricsResult(*result) || !remoteLyricsAvailable(result) {
			continue
		}
		if !lyricsNameContains(result.TrackName, trackName) {
			continue
		}
		if best == nil {
			best = result
		}
		if albumName != "" && lyricsNameContains(result.AlbumName, albumName) {
			return result
		}
	}
	return best
}

// lyricsNameContains reports whether candidate contains want after
// normalization, requiring every requested token to appear as a whole token or
// a prefix of one. This matches "radiohead - creep" for "creep" without
// matching "creeper".
func lyricsNameContains(candidate, want string) bool {
	candidate = strings.ToLower(strings.TrimSpace(candidate))
	want = strings.ToLower(strings.TrimSpace(want))
	if candidate == "" || want == "" {
		return false
	}
	candidateTokens := strings.Fields(candidate)
	for _, token := range strings.Fields(want) {
		found := false
		for _, candidateToken := range candidateTokens {
			if candidateToken == token || strings.HasPrefix(candidateToken, token) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// synthesizedLyricsResult reports whether LRCLIB filled every identity field
// with the same value, which is the signature of a synthesized placeholder row
// whose metadata cannot be trusted. Rows without a track name are treated the
// same way.
func synthesizedLyricsResult(result lrclib.RemoteResult) bool {
	track := strings.ToLower(strings.TrimSpace(result.TrackName))
	if track == "" {
		return true
	}
	return track == strings.ToLower(strings.TrimSpace(result.ArtistName)) &&
		track == strings.ToLower(strings.TrimSpace(result.AlbumName))
}

func matchingLyricsResult(results []lrclib.RemoteResult, trackName, artistName string) *lrclib.RemoteResult {
	for i := range results {
		result := &results[i]
		if strings.EqualFold(strings.TrimSpace(result.TrackName), strings.TrimSpace(trackName)) &&
			strings.EqualFold(strings.TrimSpace(result.ArtistName), strings.TrimSpace(artistName)) &&
			remoteLyricsAvailable(result) {
			return result
		}
	}
	return nil
}

// tryRichOnlyResponse answers with rich lyrics alone when ordinary providers
// cannot help (all disabled, or the identity is a remembered miss): from the
// cache when the track already has a rich payload, otherwise from Unison.
func tryRichOnlyResponse(r *http.Request, metadataDB, lyricsDB *sql.DB, providers *lyricsProviders, fallbacks *fallbackGuard, existingTrack *db.Track, trackName, artistName, albumName string, duration float64) (lyricsResponse, bool) {
	if !providers.richEnabled || providers.rich == nil || !includeRichSync(r) {
		return lyricsResponse{}, false
	}
	ctx := r.Context()
	if existingTrack != nil && existingTrack.ID > 0 {
		if cached, err := cachedRichLyrics(ctx, metadataDB, lyricsDB, existingTrack.ID, existingTrack.Name, existingTrack.ArtistName, requestedRichSyncType(r)); err == nil {
			response := toLyricsResponse(existingTrack, &db.Lyrics{})
			setRichOnlyResponse(&response, cached)
			return response, true
		}
	}
	if fallbacks == nil {
		return lyricsResponse{}, false
	}
	release, _, _, ok := fallbacks.acquire(r)
	if !ok {
		return lyricsResponse{}, false
	}
	defer release()
	started := time.Now()
	// Strictly what the caller passed: no auto-fill from the cached metadata
	// row here. The handler retries with cached artist/album only after this
	// strict attempt misses, and duration is never sent upstream.
	remote, err := providers.rich.Get(ctx, strings.TrimSpace(trackName), strings.TrimSpace(artistName), strings.TrimSpace(albumName))
	setUpstreamDuration(r, time.Since(started))
	if err != nil {
		if !errors.Is(err, richlyrics.ErrNotFound) {
			setRequestIssue(r, slog.LevelWarn, err.Error())
		}
		return lyricsResponse{}, false
	}
	if !validRichSyncType(remote.SyncType) {
		return lyricsResponse{}, false
	}
	track := db.Track{Name: strings.TrimSpace(trackName), ArtistName: artistName, AlbumName: albumName, Duration: duration}
	if existingTrack != nil {
		track = *existingTrack
	}
	track.Source = "unison_rich_fallback"
	if strings.TrimSpace(track.Name) == "" {
		return lyricsResponse{}, false
	}
	trackID, _, err := db.InsertTrackWithLyrics(ctx, metadataDB, lyricsDB, track, db.Lyrics{Source: "unison_rich_fallback"})
	if err != nil {
		setRequestIssue(r, slog.LevelWarn, err.Error())
		return lyricsResponse{}, false
	}
	track.ID = trackID
	rich := storeRichLyrics(ctx, lyricsDB, trackID, remote.Content, remote.Format, remote.SyncType, remote.Source)
	if rich == nil {
		return lyricsResponse{}, false
	}
	response := toLyricsResponse(&track, &db.Lyrics{})
	setRichOnlyResponse(&response, rich)
	return response, true
}

// enrichLyricsResponse builds the response for a cached track. Missing synced
// lyrics are derived from a cached rich payload. When the request asks for
// rich sync it is served from the cache, and only on a cache miss, with
// allowUpstream set, fetched live from Unison and LyricsPlus in parallel.
func enrichLyricsResponse(r *http.Request, track *db.Track, lyrics *db.Lyrics, metadataDB, lyricsDB *sql.DB, providers *lyricsProviders, fallbacks *fallbackGuard, allowUpstream bool) lyricsResponse {
	ctx := r.Context()
	response := toLyricsResponse(track, lyrics)
	if track.ID > 0 && response.SyncedLyrics == "" {
		if cached, err := cachedRichLyrics(ctx, metadataDB, lyricsDB, track.ID, track.Name, track.ArtistName, ""); err == nil {
			response.SyncedLyrics = compactRichSyncToLRC(cached)
		}
	}
	response.SyncedLyrics = ttml.CleanSyncedLyrics(response.SyncedLyrics)
	if response.PlainLyrics == "" && response.SyncedLyrics != "" {
		response.PlainLyrics = ttml.ExtractPlainFromLRC(response.SyncedLyrics)
	}
	if !providers.richEnabled || providers.rich == nil || !includeRichSync(r) || track.ID <= 0 {
		return response
	}
	cached, err := cachedRichLyrics(ctx, metadataDB, lyricsDB, track.ID, track.Name, track.ArtistName, requestedRichSyncType(r))
	if err == nil {
		setRichOnlyResponse(&response, cached)
		return response
	}
	if !errors.Is(err, sql.ErrNoRows) {
		setRequestIssue(r, slog.LevelWarn, err.Error())
		return response
	}
	if !allowUpstream || fallbacks == nil {
		return response
	}
	release, _, _, ok := fallbacks.acquire(r)
	if !ok {
		return response
	}
	defer release()
	started := time.Now()
	if fetched := fetchLiveRichLyrics(r, lyricsDB, providers, track); fetched != nil {
		setRichOnlyResponse(&response, fetched)
	}
	setUpstreamDuration(r, time.Since(started))
	return response
}

// fetchLiveRichLyrics asks Unison and LyricsPlus for a cached track's rich
// lyrics in parallel, stores whatever they return, and picks the better
// answer: LyricsPlus word sync when it has it, otherwise Unison.
func fetchLiveRichLyrics(r *http.Request, lyricsDB *sql.DB, providers *lyricsProviders, track *db.Track) *db.RichLyrics {
	ctx := r.Context()
	query := r.URL.Query()
	input := names.Candidates(query.Get("track_name"), query.Get("artist_name"), query.Get("album_name"))[0]
	lookupTrack := firstNonEmpty(input.TrackName, track.Name)

	var unison, lyricsPlus *db.RichLyrics
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer logPanic("lyrics provider fan-out")
		remote, err := providers.rich.Get(ctx, lookupTrack, input.ArtistName, input.AlbumName)
		// Strict user values first; on a miss, retry once with blanks filled
		// from the cached row.
		artist, album := input.ArtistName, input.AlbumName
		if err != nil {
			fbArtist := firstNonEmpty(input.ArtistName, track.ArtistName)
			fbAlbum := firstNonEmpty(input.AlbumName, track.AlbumName)
			if fbArtist != strings.TrimSpace(input.ArtistName) || fbAlbum != strings.TrimSpace(input.AlbumName) {
				artist, album = fbArtist, fbAlbum
				remote, err = providers.rich.Get(ctx, lookupTrack, artist, album)
			}
		}
		// Record the answer the same way the miss path does, so a local hit
		// stops asking Unison about a track it was just asked about.
		if err != nil {
			recordProviderMiss(ctx, lyricsDB, track.ID, "unison", artist, album, err)
			return
		}
		if !validRichSyncType(remote.SyncType) {
			return
		}
		unison = storeRichLyrics(ctx, lyricsDB, track.ID, remote.Content, remote.Format, remote.SyncType, remote.Source)
		if unison != nil {
			recordProviderFetch(ctx, lyricsDB, track.ID, "unison", true)
		}
	}()
	if providers.lyricsPlusEnabled && providers.lyricsPlus != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logPanic("lyrics provider fan-out")
			remote, err := providers.lyricsPlus.Get(ctx, lookupTrack, input.ArtistName, input.AlbumName, track.Duration, track.ISRC)
			if err != nil || !remote.WordSynced {
				return
			}
			lyricsPlus = storeLyricsPlusRich(ctx, lyricsDB, track.ID, remote.TTML, remote.RichJSON)
		}()
	}
	wg.Wait()
	if lyricsPlus != nil {
		return lyricsPlus
	}
	return unison
}

// storeLyricsPlusRich stores a LyricsPlus word-synced answer, which arrives
// either as TTML or as LyricsPlus's own JSON.
func storeLyricsPlusRich(ctx context.Context, lyricsDB *sql.DB, trackID int64, ttmlContent, richJSON string) *db.RichLyrics {
	if strings.TrimSpace(ttmlContent) != "" {
		return storeRichLyrics(ctx, lyricsDB, trackID, ttmlContent, "ttml", "word", "lyricsplus")
	}
	return storeRichLyrics(ctx, lyricsDB, trackID, richJSON, "json", "word", "lyricsplus")
}

// includeRichSync reports whether the request wants word timing. TTML is the one
// download format that can carry it.
func includeRichSync(r *http.Request) bool {
	if format, _ := parseLyricsFormat(r.URL.Query().Get("format")); format == lyricsTTML {
		return true
	}
	value := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("include_rich_sync")))
	return value == "1" || value == "true" || value == "yes"
}

func requestedRichSyncType(r *http.Request) string {
	value := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sync_type")))
	if validRichSyncType(value) {
		return value
	}
	return ""
}

func validRichSyncType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "word", "syllable", "richsync":
		return true
	default:
		return false
	}
}

func setRichOnlyResponse(response *lyricsResponse, rich *db.RichLyrics) {
	if response == nil || rich == nil || isWordRichEmpty(rich) {
		return
	}
	content := compactRichSyncContent(rich.Content, rich.Format, rich.Source)
	if content == nil {
		return
	}
	format := rich.Format
	if _, ok := content.(compactRichSync); ok {
		format = "json"
	}
	response.RichSync = &richSyncResult{Content: content, Format: format, SyncType: rich.SyncType, Source: rich.Source}
	if strings.TrimSpace(response.SyncedLyrics) == "" {
		response.SyncedLyrics = compactRichSyncToLRC(rich)
	}
	response.SyncedLyrics = normalizeStoredSyncedLyrics(response.SyncedLyrics, rich.Source)
	if strings.TrimSpace(response.PlainLyrics) == "" {
		if crs, ok := content.(compactRichSync); ok && len(crs.Lines) > 0 {
			var b strings.Builder
			for _, l := range crs.Lines {
				txt := strings.TrimSpace(l.Text)
				if txt != "" {
					if b.Len() > 0 {
						b.WriteByte('\n')
					}
					b.WriteString(txt)
				}
			}
			response.PlainLyrics = b.String()
		}
	}
	if strings.TrimSpace(response.PlainLyrics) == "" && strings.TrimSpace(response.SyncedLyrics) != "" {
		response.PlainLyrics = ttml.ExtractPlainFromLRC(response.SyncedLyrics)
	}
}

func lyricsAvailable(lyrics *db.Lyrics) bool {
	if lyrics == nil {
		return false
	}
	return lyrics.Instrumental || lyrics.PlainLyrics != "" || lyrics.SyncedLyrics != ""
}

func toLyricsResponse(track *db.Track, lyrics *db.Lyrics) lyricsResponse {
	response := lyricsResponse{
		ID:         track.ID,
		Name:       track.Name,
		TrackName:  track.Name,
		ArtistName: track.ArtistName,
		AlbumName:  track.AlbumName,
		Duration:   track.Duration,
	}
	if lyrics != nil {
		response.Instrumental = lyrics.Instrumental
		response.PlainLyrics = lyrics.PlainLyrics
		response.SyncedLyrics = normalizeStoredSyncedLyrics(lyrics.SyncedLyrics, lyrics.Source)
		if response.PlainLyrics == "" && response.SyncedLyrics != "" {
			response.PlainLyrics = ttml.ExtractPlainFromLRC(response.SyncedLyrics)
		}
	}
	return response
}

func searchLimit(value string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultSearchLimit, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 1 || limit > maxSearchLimit {
		return 0, errors.New("invalid limit")
	}
	return limit, nil
}

func nonEmpty(values ...string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
