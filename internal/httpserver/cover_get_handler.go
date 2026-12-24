package httpserver

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/cover"
	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/names"
)

func getCoverTopHandler(metadataDB, coverDB *sql.DB, resolver *cover.Resolver, fallbacks *fallbackGuard, fallbackEnabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		kind := cover.Song
		var err error
		if strings.TrimSpace(query.Get("type")) != "" {
			kind, err = coverSearchKind(query.Get("type"))
		}
		if err != nil {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "type must be artist, album, or song"})
			return
		}
		candidates := names.Candidates(query.Get("track_name"), query.Get("artist_name"), query.Get("album_name"))
		cleaned := candidates[0]
		input := cover.Input{
			TrackName: cleaned.TrackName, ArtistName: cleaned.ArtistName, AlbumName: cleaned.AlbumName,
		}
		rawInput := cover.Input{
			TrackName: query.Get("track_name"), ArtistName: query.Get("artist_name"), AlbumName: query.Get("album_name"),
		}
		switch kind {
		case cover.Artist:
			if input.ArtistName == "" {
				setOutcome(r, "bad_request")
				writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "artist_name is required for artist covers"})
				return
			}
		case cover.Album:
			if input.AlbumName == "" {
				setOutcome(r, "bad_request")
				writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "album_name is required for album covers"})
				return
			}
		default:
			if input.TrackName == "" {
				setOutcome(r, "bad_request")
				writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "track_name is required for song covers"})
				return
			}
		}

		// A song get first uses the existing metadata cache, which is cheaper
		// and preserves the exact cover URL chosen during metadata enrichment.
		if (kind == cover.Artist || kind == cover.Album) && coverDB != nil {
			entity := coverEntityForKind(kind)
			cacheStart := time.Now()
			cached, lookupErr := db.FindCoverArt(r.Context(), coverDB, entity, input.ArtistName, input.AlbumName)
			setCacheDuration(r, time.Since(cacheStart))
			if lookupErr == nil && cached.CoverURL != "" {
				setOutcome(r, "local_hit")
				// Variants are best-effort: a variant read failure still serves
				// the cached winner.
				variants, _ := db.FindCoverVariants(r.Context(), coverDB, cached.ID)
				writeJSON(w, http.StatusOK, coverTopResponse{
					coverSearchResponse: coverSearchResponse{EntityType: kind.String(), ArtistName: input.ArtistName, AlbumName: input.AlbumName, CoverURL: cached.CoverURL, CoverSource: cached.CoverSource},
					Results:             coverVariantResults(kind.String(), input.ArtistName, input.AlbumName, variants),
				})
				return
			}
			if lookupErr == nil && cached.CoverURL == "" && checkedRecently(cached.CheckedAt) {
				// Fresh negative cache: do not spend upstream budget again.
				setOutcome(r, "miss")
				writeJSON(w, http.StatusNotFound, apiError{Code: http.StatusNotFound, Message: "Cover not found"})
				return
			}
			if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
				setOutcome(r, "error")
				writeJSON(w, http.StatusInternalServerError, apiError{Code: http.StatusInternalServerError, Message: "Internal server error"})
				return
			}
		}

		if kind == cover.Song && metadataDB != nil {
			cacheStart := time.Now()
			var track *db.Track
			var lookupErr error
			for _, candidate := range candidates {
				track, lookupErr = db.FindTrackMetadataExact(r.Context(), metadataDB, candidate.TrackName, candidate.ArtistName, candidate.AlbumName, 0)
				if lookupErr == nil || !errors.Is(lookupErr, sql.ErrNoRows) {
					break
				}
			}
			setCacheDuration(r, time.Since(cacheStart))
			if lookupErr == nil && track.CoverURL != "" {
				setOutcome(r, "local_hit")
				writeJSON(w, http.StatusOK, coverSearchResponse{EntityType: kind.String(), TrackName: track.Name, ArtistName: track.ArtistName, AlbumName: track.AlbumName, CoverURL: track.CoverURL, CoverSource: track.CoverURLSource,
					Confidence: trackConfidence(query, songMatch{title: track.Name, artist: track.ArtistName, album: track.AlbumName})})
				return
			}
			if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
				setOutcome(r, "error")
				writeJSON(w, http.StatusInternalServerError, apiError{Code: http.StatusInternalServerError, Message: "Internal server error"})
				return
			}
		}
		if !fallbackEnabled || resolver == nil {
			setOutcome(r, "miss")
			writeJSON(w, http.StatusNotFound, apiError{Code: http.StatusNotFound, Message: "Cover not found"})
			return
		}
		release, ok := fallbacks.enter(r, w)
		if !ok {
			return
		}
		defer release()
		started := time.Now()
		var result *cover.Result
		var lookupErr error
		variants := make([]db.CoverVariant, 0, 3)
		if kind == cover.Song {
			result, lookupErr = resolver.Lookup(r.Context(), kind, rawInput)
		} else {
			// Album and artist names can be ambiguous, so gather every provider's
			// candidates and keep the first that plausibly matches the request
			// instead of trusting each provider's single top result.
			results, err := resolver.Search(r.Context(), kind, input, 50)
			lookupErr = err
			if err == nil {
				results = filterCoverResults(kind, input, results)
				// Persist every plausible provider URL, not just the winner, so
				// the cache can serve alternates (or promote a live one) later.
				for i := range results {
					variants = append(variants, db.CoverVariant{URL: results[i].URL, Source: results[i].Source})
				}
			}
			if len(results) > 0 {
				top := results[0]
				result = &top
			}
		}
		setUpstreamDuration(r, time.Since(started))
		if lookupErr != nil || result == nil || result.URL == "" {
			if kind != cover.Song && coverDB != nil {
				_ = db.UpsertCoverArtVariants(r.Context(), coverDB, coverEntityForKind(kind), input.ArtistName, input.AlbumName, nil)
			}
			setOutcome(r, "miss")
			writeJSON(w, http.StatusNotFound, apiError{Code: http.StatusNotFound, Message: "Cover not found"})
			return
		}
		if kind != cover.Song && coverDB != nil {
			_ = db.UpsertCoverArtVariants(r.Context(), coverDB, coverEntityForKind(kind), input.ArtistName, input.AlbumName, variants)
		}
		setOutcome(r, "provider_fallback_hit")
		if kind == cover.Song {
			writeJSON(w, http.StatusOK, coverSearchResponse{EntityType: kind.String(), TrackName: result.TrackName, ArtistName: result.ArtistName, AlbumName: result.AlbumName, CoverURL: result.URL, CoverSource: result.Source,
				Confidence: trackConfidence(query, songMatch{title: result.TrackName, artist: result.ArtistName, album: result.AlbumName})})
			return
		}
		writeJSON(w, http.StatusOK, coverTopResponse{
			coverSearchResponse: coverSearchResponse{EntityType: kind.String(), TrackName: result.TrackName, ArtistName: result.ArtistName, AlbumName: result.AlbumName, CoverURL: result.URL, CoverSource: result.Source},
			Results:             coverVariantResults(kind.String(), input.ArtistName, input.AlbumName, variants),
		})
	}
}
