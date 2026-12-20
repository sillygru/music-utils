package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/lrclib"
	"github.com/sillygru/music-utils/internal/names"
	"github.com/sillygru/music-utils/internal/ttml"
)

func searchLyricsHandler(bg *background, metadataDB, lyricsDB *sql.DB, providers *lyricsProviders, fallbacks *fallbackGuard) http.HandlerFunc {
	group := newLyricsSearchGroup(bg)
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		searchQuery := names.CleanSearch(query.Get("q"))
		if searchQuery == "" {
			searchQuery = names.CleanSearch(strings.Join(nonEmpty(query.Get("track_name"), query.Get("artist_name"), query.Get("album_name")), " "))
		}
		if searchQuery == "" {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "q or track_name, artist_name, or album_name is required"})
			return
		}
		limit, err := searchLimit(query.Get("limit"))
		if err != nil {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "limit must be an integer between 1 and 50"})
			return
		}
		includeRich := includeRichSync(r)
		syncType := requestedRichSyncType(r)
		videoID := sanitizeVideoID(query.Get("video_id"))
		hintTrack := strings.TrimSpace(query.Get("track_name"))
		hintArtist := strings.TrimSpace(query.Get("artist_name"))
		hintAlbum := strings.TrimSpace(query.Get("album_name"))
		cacheKey := lyricsSearchCacheKeyWithVideo(searchQuery, limit, includeRich, syncType, videoID)

		if cached, cacheErr := db.FindLyricsSearchCache(r.Context(), lyricsDB, cacheKey, lyricsSearchCacheTTL); cacheErr == nil {
			var cachedResults []lyricsResponse
			if json.Unmarshal(cached, &cachedResults) == nil {
				setOutcome(r, "local_hit")
				for i := range cachedResults {
					if includeRich && cachedResults[i].ID > 0 {
						if rich, err := cachedRichLyrics(r.Context(), metadataDB, lyricsDB, cachedResults[i].ID, cachedResults[i].TrackName, cachedResults[i].ArtistName, syncType); err == nil {
							setRichOnlyResponse(&cachedResults[i], rich)
						}
					}
					finalizeSearchResult(&cachedResults[i])
				}
				writeJSON(w, http.StatusOK, cachedResults)
				return
			}
		} else if !errors.Is(cacheErr, sql.ErrNoRows) {
			setRequestIssue(r, slog.LevelWarn, cacheErr.Error())
		}

		cacheStart := time.Now()
		localTracks, localErr := db.SearchTracks(r.Context(), metadataDB, lyricsDB, searchQuery, limit)
		setCacheDuration(r, time.Since(cacheStart))
		if localErr != nil {
			setOutcome(r, "error")
			writeJSON(w, http.StatusInternalServerError, apiError{Code: http.StatusInternalServerError, Message: "Internal server error"})
			return
		}
		skipRemote := includeRich && isExactLocalLyricsHit(localTracks, searchQuery, hintTrack, hintArtist)
		results := group.lookup(r.Context(), cacheKey, func(ctx context.Context, publish func([]lyricsResponse)) {
			runParallelLyricsSearch(ctx, publish, metadataDB, lyricsDB, providers, fallbacks, includeRich, syncType, skipRemote, fallbacks.clientKey(r), searchQuery, hintTrack, hintArtist, hintAlbum, videoID, limit, cacheKey)
		})
		if results == nil {
			results = []lyricsResponse{}
		}
		for i := range results {
			finalizeSearchResult(&results[i])
		}
		sort.SliceStable(results, func(i, j int) bool {
			return searchResponseScore(results[i]) > searchResponseScore(results[j])
		})
		if len(results) > limit {
			results = results[:limit]
		}
		if encoded, marshalErr := json.Marshal(results); marshalErr == nil {
			if cacheErr := db.UpsertLyricsSearchCache(r.Context(), lyricsDB, cacheKey, encoded); cacheErr != nil {
				setRequestIssue(r, slog.LevelWarn, cacheErr.Error())
			}
		}
		if len(results) == 0 {
			setOutcome(r, "miss")
		} else if len(localTracks) > 0 {
			setOutcome(r, "local_hit")
		} else {
			setOutcome(r, "lrclib_fallback_hit")
		}
		writeJSON(w, http.StatusOK, results)
	}
}

func lyricsSearchCacheKeyWithVideo(query string, limit int, includeRich bool, syncType, videoID string) string {
	return lyricsSearchCacheKey(query, limit, includeRich, syncType) + "\x00" + canonicalPart(videoID)
}

// searchProviderTitle resolves the title hint for metadata providers: an
// explicit track_name wins, otherwise the free-text query is used as-is.
func searchProviderTitle(hintTrack, query string) string {
	if hintTrack != "" {
		return hintTrack
	}
	return query
}

// searchPersistResponse stores one provider result and converts it, tagging
// the variant with the provider source for future provenance use.
func searchPersistResponse(ctx context.Context, metadataDB, lyricsDB *sql.DB, result lrclib.RemoteResult, source string) lyricsResponse {
	track := db.Track{Name: result.TrackName, ArtistName: result.ArtistName, AlbumName: result.AlbumName, Duration: result.Duration, Source: source}
	cleanSynced := ttml.CleanSyncedLyrics(result.SyncedLyrics)
	plain := result.PlainLyrics
	if plain == "" && cleanSynced != "" {
		plain = ttml.ExtractPlainFromLRC(cleanSynced)
	}
	lyrics := db.Lyrics{PlainLyrics: plain, SyncedLyrics: cleanSynced, Instrumental: result.Instrumental, Source: source}
	trackID, _, persistErr := db.InsertTrackWithLyrics(ctx, metadataDB, lyricsDB, track, lyrics)
	if persistErr == nil {
		track.ID = trackID
	}
	response := toLyricsResponse(&track, &lyrics)
	appendLyricsVariant(&response, &response)
	return response
}

// finalizeSearchResult normalizes one search result for the response: drops
// a rich payload with no timed words, repairs synced timings, and fills
// whichever of plain and synced text is missing from the result's variants.
func finalizeSearchResult(result *lyricsResponse) {
	if isWordRichEmptyRichSyncResult(result.RichSync) {
		result.RichSync = nil
	}
	// lyricsResponse carries no per-result source, so the time-unit guard logs
	// an empty one here; the repair itself is what matters.
	result.SyncedLyrics = normalizeStoredSyncedLyrics(result.SyncedLyrics, "")
	fillTextFromVariants(result)
}

// fillTextFromVariants completes a response whose plain or synced text is
// missing, first from its own synced text and then from its variants.
func fillTextFromVariants(result *lyricsResponse) {
	if result.PlainLyrics == "" && result.SyncedLyrics != "" {
		result.PlainLyrics = ttml.ExtractPlainFromLRC(result.SyncedLyrics)
	}
	if result.PlainLyrics != "" && result.SyncedLyrics != "" {
		return
	}
	for _, v := range result.Variants {
		if result.PlainLyrics == "" && v.PlainLyrics != "" {
			result.PlainLyrics = v.PlainLyrics
		}
		if result.SyncedLyrics == "" && v.SyncedLyrics != "" {
			result.SyncedLyrics = ttml.CleanSyncedLyrics(v.SyncedLyrics)
		}
	}
	if result.PlainLyrics == "" && result.SyncedLyrics != "" {
		result.PlainLyrics = ttml.ExtractPlainFromLRC(result.SyncedLyrics)
	}
}

func isExactLocalLyricsHit(localTracks []db.TrackSearchResult, searchQuery, hintTrack, hintArtist string) bool {
	if len(localTracks) == 0 {
		return false
	}
	cleanHintTrack := strings.ToLower(names.CleanSearch(hintTrack))
	cleanHintArtist := strings.ToLower(names.CleanSearch(hintArtist))
	cleanQ := strings.ToLower(names.CleanSearch(searchQuery))

	for _, lt := range localTracks {
		hasLyrics := lt.Lyrics.PlainLyrics != "" || lt.Lyrics.SyncedLyrics != "" || lt.Track.LastLyricsID > 0
		if !hasLyrics {
			continue
		}

		cleanTrackName := strings.ToLower(names.CleanSearch(lt.Track.Name))
		cleanArtistName := strings.ToLower(names.CleanSearch(lt.Track.ArtistName))

		if cleanHintTrack != "" {
			if cleanTrackName == cleanHintTrack ||
				strings.HasPrefix(cleanTrackName, cleanHintTrack+" ") ||
				strings.HasPrefix(cleanHintTrack, cleanTrackName+" ") {
				if cleanHintArtist == "" || cleanArtistName == cleanHintArtist {
					return true
				}
			}
			continue
		}

		if cleanQ != "" {
			cleanFull := strings.ToLower(names.CleanSearch(lt.Track.Name + " " + lt.Track.ArtistName))
			cleanFullRev := strings.ToLower(names.CleanSearch(lt.Track.ArtistName + " " + lt.Track.Name))

			matchTitle := cleanTrackName == cleanQ ||
				strings.HasPrefix(cleanTrackName, cleanQ+" ") ||
				strings.HasPrefix(cleanQ, cleanTrackName+" ")

			matchFull := cleanFull == cleanQ ||
				strings.HasPrefix(cleanQ, cleanFull+" ")

			matchFullRev := cleanFullRev == cleanQ ||
				strings.HasPrefix(cleanQ, cleanFullRev+" ")

			if matchTitle || matchFull || matchFullRev {
				return true
			}
		}
	}
	return false
}
