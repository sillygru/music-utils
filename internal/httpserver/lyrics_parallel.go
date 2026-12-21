package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/lrclib"
	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/names"
	"github.com/sillygru/music-utils/internal/richlyrics"
)

// runParallelLyricsGet starts every currently configured exact-lookup provider
// independently. The callback receives validated results as they arrive; all
// persistence happens inside the provider goroutines so results that arrive
// after the HTTP response are still cached. Slow providers can never delay the
// response: the orchestrator returns the best result so far after the
// three-second window while the remaining goroutines keep filling the cache.
// The skip set excludes providers already answered for this track (per the
// provider-fetch ledger); every outcome is written back to that ledger.
func runParallelLyricsGet(
	ctx context.Context,
	publish func(lyricsLookupResult),
	metadataDB, lyricsDB *sql.DB,
	providers *lyricsProviders,
	lyricsMisses *lyricsMissCache,
	fallbacks *fallbackGuard,
	richRequested bool,
	clientKey string,
	existingTrack *db.Track,
	trackName, artistName, albumName string,
	duration float64,
	videoID, isrc string,
	skip map[string]bool,
) {
	if providers == nil {
		return
	}
	if fallbacks != nil {
		release, status, retryAfter, ok := fallbacks.acquireFor(ctx, clientKey)
		if !ok {
			publish(lyricsLookupResult{err: &fallbackBlockedError{status: status, retryAfter: retryAfter}, status: status, retry: retryAfter})
			return
		}
		defer release()
	}

	var wg sync.WaitGroup
	// run starts one provider unless it is disabled or was answered recently.
	// fetch returns the result to publish, or nil when there is nothing to say.
	run := func(provider string, enabled bool, fetch func() *lyricsLookupResult) {
		if !enabled || skip[provider] {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logPanic("lyrics provider " + provider)
			if result := fetch(); result != nil {
				publish(*result)
			}
		}()
	}
	// miss records that provider had nothing for this identity.
	miss := func(provider string, err error) {
		recordProviderMiss(ctx, lyricsDB, trackIDOf(existingTrack), provider, artistName, albumName, err)
	}
	// stored persists a provider's ordinary lyrics under the requested
	// identity and records the hit; ok is false when nothing was stored.
	stored := func(provider string, row *lrclib.RemoteResult) (*db.Track, *db.Lyrics, bool) {
		track, lyrics, ok := persistProviderLyrics(ctx, metadataDB, lyricsDB, existingTrack, row, trackName, artistName, albumName, duration, provider)
		if ok {
			recordProviderFetch(ctx, lyricsDB, track.ID, provider, true)
		}
		return track, lyrics, ok
	}
	// storedRich is stored for a rich-only answer, which may first have to
	// create the track row.
	storedRich := func(provider string, remote *richlyrics.Result, name, artist, album string, trackDuration float64) *lyricsLookupResult {
		track, rich, ok := persistRemoteRichLyrics(ctx, metadataDB, lyricsDB, existingTrack, remote, name, artist, album, trackDuration)
		if !ok {
			return nil
		}
		recordProviderFetch(ctx, lyricsDB, track.ID, provider, true)
		return &lyricsLookupResult{track: track, rich: rich}
	}
	// textRow is the ordinary-lyrics row for a provider that only returns text
	// for the requested identity.
	textRow := func(plain, synced string) *lrclib.RemoteResult {
		return &lrclib.RemoteResult{TrackName: trackName, ArtistName: artistName, AlbumName: albumName, Duration: duration, PlainLyrics: plain, SyncedLyrics: synced}
	}

	run("lrclib", providers.lrclibEnabled && providers.lrclib != nil, func() *lyricsLookupResult {
		started := time.Now()
		remote, err := lookupRemoteLyricsBroadWithDuration(ctx, providers.lrclib, trackName, artistName, albumName, duration)
		elapsed := time.Since(started)
		if err == nil && (!remoteLyricsAvailable(remote) || !remoteLyricsMatchesInput(names.Input{TrackName: trackName, ArtistName: artistName, AlbumName: albumName}, remote)) {
			err = lrclib.ErrNotFound
			remote = nil
		} else if errors.Is(err, lrclib.ErrNotFound) && lyricsMisses != nil && artistName != "" {
			// Only a miss straight from LRCLIB is remembered; a result that
			// fails validation may still match a differently worded request.
			lyricsMisses.Set(lyricsMissKeyWithVideo(trackName, artistName, albumName, videoID), time.Now())
		}
		if err != nil {
			miss("lrclib", err)
			return &lyricsLookupResult{err: err, upstream: elapsed}
		}
		track, lyrics, ok := persistProviderLyrics(ctx, metadataDB, lyricsDB, existingTrack, remote, trackName, artistName, albumName, duration, "lrclib_fallback")
		if !ok {
			return nil
		}
		recordProviderFetch(ctx, lyricsDB, track.ID, "lrclib", true)
		return &lyricsLookupResult{track: track, lyrics: lyrics, upstream: elapsed}
	})

	run("unison", providers.richEnabled && richRequested && providers.rich != nil, func() *lyricsLookupResult {
		remote, err := providers.rich.Get(ctx, trackName, artistName, albumName)
		if err != nil {
			miss("unison", err)
			return &lyricsLookupResult{err: err}
		}
		if !validRichSyncType(remote.SyncType) {
			return nil
		}
		return storedRich("unison", remote, trackName, artistName, albumName, duration)
	})

	run("apple_music", providers.appleEnabled && providers.apple != nil, func() *lyricsLookupResult {
		track, err := providers.apple.SearchTrack(ctx, trackName, artistName, albumName)
		if err != nil {
			miss("apple_music", err)
			return nil
		}
		remote, err := providers.apple.GetLyrics(ctx, track.ID)
		if err != nil {
			miss("apple_music", err)
			return nil
		}
		result := &richlyrics.Result{Content: remote.Content, Format: remote.Format, SyncType: remote.SyncType, Source: remote.Source}
		return storedRich("apple_music", result, track.Name, track.ArtistName, track.AlbumName, track.Duration)
	})

	run("musixmatch", providers.musixEnabled && providers.musix != nil, func() *lyricsLookupResult {
		track, err := providers.musix.SearchTrack(ctx, trackName, artistName, albumName)
		if err != nil {
			miss("musixmatch", err)
			return nil
		}
		remote, err := providers.musix.GetLyrics(ctx, track.CommonTrackID, track.ISRC)
		if err != nil {
			miss("musixmatch", err)
			return nil
		}
		row := &lrclib.RemoteResult{TrackName: track.Name, ArtistName: track.ArtistName, AlbumName: track.AlbumName, Duration: track.Duration, PlainLyrics: remote.PlainLyrics}
		trackRow, lyrics, ok := stored("musixmatch", row)
		if !ok {
			return nil
		}
		return &lyricsLookupResult{track: trackRow, lyrics: lyrics}
	})

	run("betterlyrics", providers.betterEnabled && providers.better != nil, func() *lyricsLookupResult {
		started := time.Now()
		remote, err := providers.better.Get(ctx, trackName, artistName, albumName, duration)
		elapsed := time.Since(started)
		if err != nil {
			miss("betterlyrics", err)
			return nil
		}
		track, lyrics, ok := stored("betterlyrics", textRow(remote.PlainLyrics, remote.SyncedLyrics))
		if !ok {
			return nil
		}
		result := &lyricsLookupResult{track: track, lyrics: lyrics, upstream: elapsed}
		if remote.WordSynced {
			result.rich = storeRichLyrics(ctx, lyricsDB, track.ID, remote.TTML, "ttml", "word", "betterlyrics")
		}
		return result
	})

	run("kugou", providers.kugouEnabled && providers.kugou != nil, func() *lyricsLookupResult {
		started := time.Now()
		remote, err := providers.kugou.Get(ctx, trackName, artistName, albumName, duration)
		elapsed := time.Since(started)
		if err != nil {
			miss("kugou", err)
			return nil
		}
		row := &lrclib.RemoteResult{
			TrackName: firstNonEmpty(remote.TrackName, trackName), ArtistName: firstNonEmpty(remote.ArtistName, artistName),
			AlbumName: firstNonEmpty(remote.AlbumName, albumName), Duration: remote.Duration,
			PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
		}
		track, lyrics, ok := stored("kugou", row)
		if !ok {
			return nil
		}
		return &lyricsLookupResult{track: track, lyrics: lyrics, upstream: elapsed}
	})

	run("lyricsplus", providers.lyricsPlusEnabled && providers.lyricsPlus != nil, func() *lyricsLookupResult {
		started := time.Now()
		remote, err := providers.lyricsPlus.Get(ctx, trackName, artistName, albumName, duration, isrc)
		elapsed := time.Since(started)
		if err != nil {
			miss("lyricsplus", err)
			return nil
		}
		row := &lrclib.RemoteResult{
			TrackName: firstNonEmpty(remote.TrackName, trackName), ArtistName: firstNonEmpty(remote.ArtistName, artistName),
			AlbumName: firstNonEmpty(remote.AlbumName, albumName), Duration: duration,
			PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
		}
		track, lyrics, ok := stored("lyricsplus", row)
		if !ok {
			return nil
		}
		result := &lyricsLookupResult{track: track, lyrics: lyrics, upstream: elapsed}
		if remote.WordSynced {
			result.rich = storeLyricsPlusRich(ctx, lyricsDB, track.ID, remote.TTML, remote.RichJSON)
		}
		return result
	})

	// The lyricsrc-family providers all answer the same query with the same
	// shape, so they share one block. Lyrics are stored under the requested
	// identity, as BetterLyrics' are, so the next lookup of the same name hits.
	query := lyricsrc.Query{Track: trackName, Artist: artistName, Album: albumName, Duration: duration, VideoID: videoID, ISRC: isrc}
	for _, source := range providers.sources {
		if source.VideoKeyed && videoID == "" {
			continue
		}
		run(source.Name, true, func() *lyricsLookupResult {
			started := time.Now()
			remote, err := source.Provider.Get(ctx, query)
			elapsed := time.Since(started)
			if err != nil {
				miss(source.Name, err)
				return nil
			}
			track, lyrics, ok := stored(source.Name, textRow(remote.PlainLyrics, remote.SyncedLyrics))
			if !ok {
				return nil
			}
			result := &lyricsLookupResult{track: track, lyrics: lyrics, upstream: elapsed}
			if remote.WordSynced {
				result.rich = storeRichLyrics(ctx, lyricsDB, track.ID, remote.TTML, "ttml", "word", source.Name)
			}
			return result
		})
	}

	if videoID != "" && providers.tube != nil {
		run("youtube", providers.tubeLyricsEnabled, func() *lyricsLookupResult {
			remote, err := providers.tube.GetOfficialLyrics(ctx, videoID)
			if err != nil {
				miss("youtube", err)
				return nil
			}
			track, lyrics, ok := stored("youtube", textRow(remote.PlainLyrics, remote.SyncedLyrics))
			if !ok {
				return nil
			}
			return &lyricsLookupResult{track: track, lyrics: lyrics}
		})
		run("youtube_subtitle", providers.tubeSubtitleEnabled, func() *lyricsLookupResult {
			remote, err := providers.tube.GetTranscript(ctx, videoID)
			if err != nil {
				miss("youtube_subtitle", err)
				return nil
			}
			track, lyrics, ok := stored("youtube_subtitle", textRow(remote.PlainLyrics, remote.SyncedLyrics))
			if !ok {
				return nil
			}
			return &lyricsLookupResult{track: track, lyrics: lyrics}
		})
	}

	wg.Wait()
}

// trackIDOf returns the persisted row ID of an existing track, or zero when
// the track is not yet stored. Ledger writes for unpersisted tracks are
// dropped: the row may not exist to attach to.
func trackIDOf(track *db.Track) int64 {
	if track == nil {
		return 0
	}
	return track.ID
}

func lookupRemoteLyricsBroadWithDuration(ctx context.Context, client *lrclib.Client, trackName, artistName, albumName string, duration float64) (*lrclib.RemoteResult, error) {
	remote, err := lookupRemoteLyricsWithDuration(ctx, client, trackName, artistName, albumName, duration)
	if err == nil || !errors.Is(err, lrclib.ErrNotFound) || artistName == "" || albumName == "" {
		return remote, err
	}
	results, searchErr := client.Search(ctx, strings.Join(nonEmpty(trackName, artistName), " "))
	if searchErr != nil {
		return nil, searchErr
	}
	if match := matchingLyricsResult(results, trackName, artistName); match != nil {
		return match, nil
	}
	return nil, lrclib.ErrNotFound
}

// persistProviderLyrics stores one provider's result under the requested
// identity, tagging both rows with the provider source.
func persistProviderLyrics(ctx context.Context, metadataDB, lyricsDB *sql.DB, existing *db.Track, remote *lrclib.RemoteResult, trackName, artistName, albumName string, duration float64, source string) (*db.Track, *db.Lyrics, bool) {
	if remote == nil {
		return nil, nil, false
	}
	track := db.Track{
		Name:       firstNonEmpty(remote.TrackName, trackName),
		ArtistName: firstNonEmpty(remote.ArtistName, artistName),
		AlbumName:  firstNonEmpty(remote.AlbumName, albumName),
		Duration:   remote.Duration,
		Source:     source,
	}
	if track.Duration <= 0 {
		track.Duration = duration
	}
	if existing != nil {
		track = *existing
		track.Source = source
	}
	trackID, _, err := db.InsertTrackWithLyrics(ctx, metadataDB, lyricsDB, track, db.Lyrics{
		PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
		Instrumental: remote.Instrumental, Source: source,
	})
	if err != nil {
		return nil, nil, false
	}
	track.ID = trackID
	return &track, &db.Lyrics{PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics, Instrumental: remote.Instrumental}, true
}

func persistRemoteRichLyrics(ctx context.Context, metadataDB, lyricsDB *sql.DB, existing *db.Track, remote *richlyrics.Result, trackName, artistName, albumName string, duration float64) (*db.Track, *db.RichLyrics, bool) {
	if remote == nil || strings.TrimSpace(remote.Content) == "" {
		return nil, nil, false
	}
	track := db.Track{Name: trackName, ArtistName: artistName, AlbumName: albumName, Duration: duration, Source: "unison_rich_fallback"}
	if existing != nil {
		track = *existing
		track.Source = "unison_rich_fallback"
	}
	trackID := track.ID
	if trackID <= 0 {
		var err error
		trackID, _, err = db.InsertTrackWithLyrics(ctx, metadataDB, lyricsDB, track, db.Lyrics{Source: "unison_rich_fallback"})
		if err != nil {
			return nil, nil, false
		}
	}
	rich := storeRichLyrics(ctx, lyricsDB, trackID, remote.Content, remote.Format, remote.SyncType, remote.Source)
	if rich == nil {
		return nil, nil, false
	}
	track.ID = trackID
	return &track, rich, true
}

func responseFromParallelLookup(result lyricsLookupResult, richRequested bool) (lyricsResponse, bool) {
	track := result.track
	if track == nil {
		return lyricsResponse{}, false
	}
	lyrics := result.lyrics
	rich := result.rich
	response := toLyricsResponse(track, lyrics)
	if richRequested && rich != nil {
		setRichOnlyResponse(&response, rich)
	}
	return response, response.RichSync != nil || lyricsAvailable(lyrics)
}
