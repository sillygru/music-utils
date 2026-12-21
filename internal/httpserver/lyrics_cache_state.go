package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/sillygru/music-utils/internal/applemusic"
	"github.com/sillygru/music-utils/internal/betterlyrics"
	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/innertube"
	"github.com/sillygru/music-utils/internal/kugou"
	"github.com/sillygru/music-utils/internal/lrclib"
	"github.com/sillygru/music-utils/internal/lyricsplus"
	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/musixmatch"
	"github.com/sillygru/music-utils/internal/richlyrics"
)

// providerFetchLedgerTTL is how long a recorded provider attempt (success or
// miss) keeps the fan-out from re-asking that provider for the same track.
const providerFetchLedgerTTL = db.ProviderFetchStaleTTL

// lyricsCacheState is what the local cache knows about one lookup identity:
// the stored track and lyrics, and which providers were asked about it
// recently enough that asking again is pointless.
type lyricsCacheState struct {
	// track is the locally-resolved row, or nil on a full miss.
	track *db.Track
	// lyrics is the locally-stored lyrics row, or nil.
	lyrics *db.Lyrics
	// recentFetches holds every provider attempted within
	// providerFetchLedgerTTL, mapped to whether that attempt succeeded. Both
	// outcomes mean "skip": a success is already cached, a miss is memoized.
	recentFetches map[string]bool
}

// hasLyrics reports whether the local row already answers the ordinary
// (non-rich) part of a request.
func (s *lyricsCacheState) hasLyrics() bool {
	return s.lyrics != nil && lyricsAvailable(s.lyrics)
}

// providerRecentlyTried reports whether provider was attempted within the
// ledger TTL.
func (s *lyricsCacheState) providerRecentlyTried(provider string) bool {
	_, ok := s.recentFetches[provider]
	return ok
}

// skipSet is the set of fan-out providers not worth asking for this identity.
func (s *lyricsCacheState) skipSet() map[string]bool {
	skip := make(map[string]bool, len(s.recentFetches))
	for provider := range s.recentFetches {
		skip[provider] = true
	}
	return skip
}

// resolveLyricsCacheState reads the local cache for one lookup identity: one
// exact track lookup plus, for a stored track, one provider-ledger read.
func resolveLyricsCacheState(ctx context.Context, metadataDB, lyricsDB *sql.DB, trackName, artistName, albumName string, duration float64) (*lyricsCacheState, error) {
	state := &lyricsCacheState{recentFetches: map[string]bool{}}
	track, lyrics, err := db.FindTrackExact(ctx, metadataDB, lyricsDB, trackName, artistName, albumName, duration)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	state.track, state.lyrics = track, lyrics
	if track.ID > 0 && lyricsDB != nil {
		// A ledger read failure only costs redundant upstream asks.
		if fetches, err := db.ListRecentProviderFetches(ctx, lyricsDB, track.ID, providerFetchLedgerTTL); err == nil {
			state.recentFetches = fetches
		}
	}
	return state, nil
}

// recordProviderFetch persists a fan-out outcome to the ledger so later
// requests skip the provider for the TTL window. It is fire-and-forget: a
// failed write never fails the request.
func recordProviderFetch(ctx context.Context, lyricsDB *sql.DB, trackID int64, provider string, success bool) {
	if lyricsDB == nil || trackID <= 0 {
		return
	}
	_ = db.UpsertProviderFetch(ctx, lyricsDB, trackID, provider, success)
}

// recordProviderMiss remembers that a provider had nothing for a track, so
// the next lookups skip it for providerFetchLedgerTTL. Only a definitive "not
// found" counts: a timeout or server error says nothing about the track, and
// remembering it would hide a provider that has the lyrics for a whole day.
// Partial identities (no artist or album) are not recorded either, since a
// fuller request may still match.
func recordProviderMiss(ctx context.Context, lyricsDB *sql.DB, trackID int64, provider, artistName, albumName string, err error) {
	if !definitiveMiss(err) || strings.TrimSpace(artistName) == "" || strings.TrimSpace(albumName) == "" {
		return
	}
	recordProviderFetch(ctx, lyricsDB, trackID, provider, false)
}

// definitiveMiss reports whether err is a provider answering that it has no
// lyrics, as opposed to failing to answer at all.
func definitiveMiss(err error) bool {
	for _, notFound := range []error{
		lrclib.ErrNotFound, richlyrics.ErrNotFound, applemusic.ErrNotFound, musixmatch.ErrNotFound,
		betterlyrics.ErrNotFound, kugou.ErrNotFound, lyricsplus.ErrNotFound, innertube.ErrNotFound,
		lyricsrc.ErrNotFound,
	} {
		if errors.Is(err, notFound) {
			return true
		}
	}
	return false
}
