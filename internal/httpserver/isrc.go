package httpserver

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/metadata"
)

// requestedISRC reads the optional isrc parameter in canonical form. ok is
// false when it was malformed, in which case the 400 has been written.
func requestedISRC(w http.ResponseWriter, r *http.Request) (isrc string, ok bool) {
	value := strings.TrimSpace(r.URL.Query().Get("isrc"))
	if value == "" {
		return "", true
	}
	isrc, ok = metadata.NormalizeISRC(value)
	if !ok {
		setOutcome(r, "bad_request")
		writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "isrc must be 12 characters, such as GBAYE9200070"})
	}
	return isrc, ok
}

// findByISRC resolves a recording from the local catalog, then upstream, and
// stores what it finds. track is nil when nobody knows the ISRC. answered means
// the lookup could not go ahead and a response has been written.
func findByISRC(w http.ResponseWriter, r *http.Request, database *sql.DB, resolver *metadata.Resolver, fallbacks *fallbackGuard, fallbackEnabled bool, isrc string) (track *db.Track, answered bool) {
	fail := func(err error) (*db.Track, bool) {
		setRequestIssue(r, slog.LevelError, err.Error())
		setOutcome(r, "error")
		writeJSON(w, http.StatusInternalServerError, apiError{Code: http.StatusInternalServerError, Message: "Internal server error"})
		return nil, true
	}
	started := time.Now()
	track, err := db.FindTrackByISRC(r.Context(), database, isrc)
	setCacheDuration(r, time.Since(started))
	if err == nil {
		setOutcome(r, "local_hit")
		return track, false
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fail(err)
	}
	if !fallbackEnabled || resolver == nil {
		return nil, false
	}
	release, ok := fallbacks.enter(r, w)
	if !ok {
		return nil, true
	}
	defer release()
	started = time.Now()
	track, err = resolver.LookupISRC(r.Context(), isrc)
	setUpstreamDuration(r, time.Since(started))
	if err != nil {
		if !errors.Is(err, metadata.ErrNotFound) || errors.Is(err, metadata.ErrInconclusive) {
			setRequestIssue(r, slog.LevelWarn, err.Error())
		}
		return nil, false
	}
	track.MetadataChecked = true
	if track.ID, err = db.UpsertTrackMetadata(r.Context(), database, *track); err != nil {
		return fail(err)
	}
	setOutcome(r, "provider_fallback_hit")
	return track, false
}

// resolveISRC lets a handler that works by name be asked by ISRC alone. When
// the request has an isrc and no track_name, it fills in the names of the
// recording before calling next.
func resolveISRC(next http.Handler, database *sql.DB, resolver *metadata.Resolver, fallbacks *fallbackGuard, fallbackEnabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		isrc, ok := requestedISRC(w, r)
		if !ok {
			return
		}
		query := r.URL.Query()
		if isrc == "" || strings.TrimSpace(query.Get("track_name")) != "" {
			next.ServeHTTP(w, r)
			return
		}
		track, answered := findByISRC(w, r, database, resolver, fallbacks, fallbackEnabled, isrc)
		if answered {
			return
		}
		if track == nil {
			setOutcome(r, "miss")
			writeJSON(w, http.StatusNotFound, apiError{Code: http.StatusNotFound, Message: trackNotFoundMessage})
			return
		}
		query.Set("track_name", track.Name)
		for name, value := range map[string]string{"artist_name": track.ArtistName, "album_name": track.AlbumName} {
			if strings.TrimSpace(query.Get(name)) == "" {
				query.Set(name, value)
			}
		}
		// A shallow copy keeps the original query for the request log.
		named := r.WithContext(r.Context())
		target := *r.URL
		target.RawQuery = query.Encode()
		named.URL = &target
		next.ServeHTTP(w, named)
	}
}
