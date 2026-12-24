package httpserver

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/metadata"
	"github.com/sillygru/music-utils/internal/names"
)

// getAlbumHandler serves an album's tracklist, local-first. Resolving one also
// stores its tracks, so looking them up afterwards is a local hit.
func getAlbumHandler(database *sql.DB, resolver *metadata.Resolver, fallbacks *fallbackGuard, fallbackEnabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		artist := names.CleanArtist(r.URL.Query().Get("artist_name"))
		album := names.CleanAlbum(r.URL.Query().Get("album_name"))
		if album == "" {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "album_name is required"})
			return
		}
		notFound := func() {
			setOutcome(r, "miss")
			writeJSON(w, http.StatusNotFound, apiError{Code: http.StatusNotFound, Message: "Album not found"})
		}
		respond := func(found *metadata.Album) {
			writeJSON(w, http.StatusOK, struct {
				*metadata.Album
				Confidence *float64 `json:"confidence"`
			}{found, albumConfidence(artist, album, found.ArtistName, found.AlbumName)})
		}
		key := canonicalPart(artist) + "\x00" + canonicalPart(album)

		started := time.Now()
		cached, err := db.FindAlbum(r.Context(), database, key)
		setCacheDuration(r, time.Since(started))
		switch {
		case err == nil && cached == nil:
			notFound()
			return
		case err == nil:
			var stored metadata.Album
			if err := json.Unmarshal(cached, &stored); err == nil {
				setOutcome(r, "local_hit")
				respond(&stored)
				return
			}
			// Unreadable, so it is resolved again and replaced.
		case !errors.Is(err, sql.ErrNoRows):
			setRequestIssue(r, slog.LevelError, err.Error())
			setOutcome(r, "error")
			writeJSON(w, http.StatusInternalServerError, apiError{Code: http.StatusInternalServerError, Message: "Internal server error"})
			return
		}
		if !fallbackEnabled || resolver == nil {
			notFound()
			return
		}

		release, ok := fallbacks.enter(r, w)
		if !ok {
			return
		}
		defer release()
		started = time.Now()
		found, err := resolver.LookupAlbum(r.Context(), artist, album)
		setUpstreamDuration(r, time.Since(started))
		if errors.Is(err, metadata.ErrNotFound) && !errors.Is(err, metadata.ErrInconclusive) {
			if err := db.UpsertAlbum(r.Context(), database, key, nil); err != nil {
				setRequestIssue(r, slog.LevelWarn, err.Error())
			}
			notFound()
			return
		}
		if err != nil {
			// A provider failed, so whether the album exists is unknown.
			setRequestIssue(r, slog.LevelWarn, err.Error())
			writeUpstreamBlocked(w, r, http.StatusServiceUnavailable, int(upstreamQueueRetryAfter))
			return
		}

		// Storing is best-effort: the answer is already in hand.
		if encoded, err := json.Marshal(found); err == nil {
			err = db.UpsertAlbum(r.Context(), database, key, encoded)
			for i := 0; err == nil && i < len(found.Tracks); i++ {
				_, err = db.UpsertTrackMetadata(r.Context(), database, albumTrackRow(found, found.Tracks[i]))
			}
			if err != nil {
				setRequestIssue(r, slog.LevelWarn, err.Error())
			}
		}
		setOutcome(r, "provider_fallback_hit")
		respond(found)
	}
}

func albumTrackRow(album *metadata.Album, track metadata.AlbumTrack) db.Track {
	row := db.Track{
		Name: track.TrackName, ArtistName: track.ArtistName, AlbumName: album.AlbumName,
		Duration: track.Duration, ISRC: track.ISRC, Genre: album.Genre,
		Year: album.Year, ReleaseDate: album.ReleaseDate,
		MetadataSource: album.Source, Source: album.Source,
		MetadataChecked: true, CoverURLChecked: true,
	}
	if album.CoverURL != "" {
		row.CoverURL, row.CoverURLSource = album.CoverURL, album.Source
	}
	return row
}
