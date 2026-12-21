package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/lrclib"
	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/ttml"
)

type lyricsSearchJob struct {
	done chan struct{}
	wake chan struct{}

	mu      sync.Mutex
	results []lyricsResponse
}

func (j *lyricsSearchJob) publish(results []lyricsResponse) {
	if len(results) == 0 {
		return
	}
	j.mu.Lock()
	j.results = results
	j.mu.Unlock()
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

func (j *lyricsSearchJob) snapshot() []lyricsResponse {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]lyricsResponse(nil), j.results...)
}

type lyricsSearchGroup struct {
	bg   *background
	mu   sync.Mutex
	jobs map[string]*lyricsSearchJob
}

func newLyricsSearchGroup(bg *background) *lyricsSearchGroup {
	return &lyricsSearchGroup{bg: bg, jobs: make(map[string]*lyricsSearchJob)}
}

// lookup waits for all results that arrive before the deadline. Unlike exact
// lookup it does not return on the first result because search should combine
// local and upstream results whenever they finish within the three-second UX
// window.
func (g *lyricsSearchGroup) lookup(ctx context.Context, key string, start func(context.Context, func([]lyricsResponse))) []lyricsResponse {
	g.mu.Lock()
	job, exists := g.jobs[key]
	if !exists {
		job = &lyricsSearchJob{done: make(chan struct{}), wake: make(chan struct{}, 1)}
		g.jobs[key] = job
		g.bg.Go("lyrics search", backgroundJobTimeout, func(ctx context.Context) {
			defer close(job.done)
			defer func() {
				g.mu.Lock()
				delete(g.jobs, key)
				g.mu.Unlock()
			}()
			start(ctx, job.publish)
		})
	}
	g.mu.Unlock()

	timer := time.NewTimer(lyricsResponseWait)
	defer timer.Stop()
	select {
	case <-job.done:
		return job.snapshot()
	case <-timer.C:
		return job.snapshot()
	case <-ctx.Done():
		return job.snapshot()
	}
}

func runParallelLyricsSearch(
	ctx context.Context,
	publish func([]lyricsResponse),
	metadataDB, lyricsDB *sql.DB,
	providers *lyricsProviders,
	fallbacks *fallbackGuard,
	richRequested bool,
	syncType string,
	skipRemote bool,
	clientKey, query string,
	hintTrack, hintArtist, hintAlbum, videoID string,
	limit int,
	cacheKey string,
) {
	var remoteAllowed = true
	var fallbackRelease func()
	if fallbacks != nil && (!skipRemote || (richRequested && providers.richEnabled && providers.rich != nil)) {
		var ok bool
		fallbackRelease, _, _, ok = fallbacks.acquireFor(ctx, clientKey)
		if !ok {
			remoteAllowed = false
		} else {
			defer fallbackRelease()
		}
	}

	var ordinaryWG sync.WaitGroup
	var mu sync.Mutex
	results := make([]lyricsResponse, 0, limit)

	merge := func(incoming []lyricsResponse) {
		mu.Lock()
		defer mu.Unlock()
		seen := make(map[string]struct{}, len(results)+len(incoming))
		for _, result := range results {
			seen[searchLyricsIdentity(result.TrackName, result.ArtistName)] = struct{}{}
		}
		for _, result := range incoming {
			identity := searchLyricsIdentity(result.TrackName, result.ArtistName)
			if index, ok := findLyricsResponse(results, identity); ok {
				mergeSearchResponse(&results[index], &result)
				continue
			}
			if _, ok := seen[identity]; ok {
				continue
			}
			seen[identity] = struct{}{}
			results = append(results, result)
		}
		sort.SliceStable(results, func(i, j int) bool {
			return searchResponseScore(results[i]) > searchResponseScore(results[j])
		})
		if len(results) > limit {
			results = results[:limit]
		}
		if encoded, err := json.Marshal(results); err == nil {
			_ = db.UpsertLyricsSearchCache(ctx, lyricsDB, cacheKey, encoded)
		}
		publish(append([]lyricsResponse(nil), results...))
	}

	ordinaryWG.Add(1)
	go func() {
		defer ordinaryWG.Done()
		defer logPanic("lyrics provider fan-out")
		tracks, err := db.SearchTracks(ctx, metadataDB, lyricsDB, query, limit)
		if err != nil {
			return
		}
		local := make([]lyricsResponse, 0, len(tracks))
		for i := range tracks {
			response := toLyricsResponse(&tracks[i].Track, &tracks[i].Lyrics)
			appendLyricsVariant(&response, &response)
			if richRequested && response.ID > 0 {
				if rich, err := cachedRichLyrics(ctx, metadataDB, lyricsDB, response.ID, response.TrackName, response.ArtistName, syncType); err == nil {
					setRichOnlyResponse(&response, rich)
				}
			}
			local = append(local, response)
		}
		merge(local)
	}()

	if providers.lrclibEnabled && providers.lrclib != nil && !skipRemote && remoteAllowed {
		ordinaryWG.Add(1)
		go func() {
			defer ordinaryWG.Done()
			defer logPanic("lyrics provider fan-out")
			remote, err := providers.lrclib.Search(ctx, query)
			if err != nil {
				return
			}
			// Generic dedup: LRCLIB returns near-duplicate release variants for
			// the same song (different album/duration). Persist only first per
			// normalized track+artist to avoid cache pollution.
			seenRemote := make(map[string]struct{}, len(remote))
			remoteResults := make([]lyricsResponse, 0, len(remote))
			for _, result := range remote {
				if synthesizedLyricsResult(result) || !remoteLyricsAvailable(&result) {
					continue
				}
				identity := searchLyricsIdentity(result.TrackName, result.ArtistName)
				if _, ok := seenRemote[identity]; ok {
					continue
				}
				seenRemote[identity] = struct{}{}
				remoteResults = append(remoteResults, searchPersistResponse(ctx, metadataDB, lyricsDB, result, "lrclib_fallback"))
			}
			merge(remoteResults)
		}()
	}

	// Metadata-matched providers fan out on the structured hints (or the
	// free-text query as title). Each persists its own hits, which are merged
	// into the same ranked set.
	title := searchProviderTitle(hintTrack, query)
	allowMetadataRich := richRequested
	if title != "" && (!skipRemote || allowMetadataRich) && remoteAllowed {
		if providers.betterEnabled && providers.better != nil && hintArtist != "" {
			ordinaryWG.Add(1)
			go func() {
				defer ordinaryWG.Done()
				defer logPanic("lyrics provider fan-out")
				remote, err := providers.better.Get(ctx, title, hintArtist, hintAlbum, 0)
				if err != nil {
					return
				}
				resp := searchPersistResponse(ctx, metadataDB, lyricsDB, lrclib.RemoteResult{
					TrackName: title, ArtistName: hintArtist, AlbumName: hintAlbum,
					PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
				}, "betterlyrics")
				if remote.WordSynced && strings.TrimSpace(remote.TTML) != "" {
					if rich := storeRichLyrics(ctx, lyricsDB, resp.ID, remote.TTML, "ttml", "word", "betterlyrics"); rich != nil {
						setRichOnlyResponse(&resp, rich)
					}
				}
				merge([]lyricsResponse{resp})
			}()
		}
		if providers.kugouEnabled && providers.kugou != nil {
			ordinaryWG.Add(1)
			go func() {
				defer ordinaryWG.Done()
				defer logPanic("lyrics provider fan-out")
				remote, err := providers.kugou.Get(ctx, title, hintArtist, hintAlbum, 0)
				if err != nil {
					return
				}
				merge([]lyricsResponse{searchPersistResponse(ctx, metadataDB, lyricsDB, lrclib.RemoteResult{
					TrackName: firstNonEmpty(remote.TrackName, title), ArtistName: firstNonEmpty(remote.ArtistName, hintArtist),
					AlbumName: firstNonEmpty(remote.AlbumName, hintAlbum), Duration: remote.Duration,
					PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
				}, "kugou")})
			}()
		}
		if providers.lyricsPlusEnabled && providers.lyricsPlus != nil {
			ordinaryWG.Add(1)
			go func() {
				defer ordinaryWG.Done()
				defer logPanic("lyrics provider fan-out")
				remote, err := providers.lyricsPlus.Get(ctx, title, hintArtist, hintAlbum, 0, "")
				if err != nil {
					return
				}
				resp := searchPersistResponse(ctx, metadataDB, lyricsDB, lrclib.RemoteResult{
					TrackName: firstNonEmpty(remote.TrackName, title), ArtistName: firstNonEmpty(remote.ArtistName, hintArtist),
					AlbumName:   firstNonEmpty(remote.AlbumName, hintAlbum),
					PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
				}, "lyricsplus")
				if remote.WordSynced {
					if rich := storeLyricsPlusRich(ctx, lyricsDB, resp.ID, remote.TTML, remote.RichJSON); rich != nil {
						setRichOnlyResponse(&resp, rich)
					}
				}
				merge([]lyricsResponse{resp})
			}()
		}
	}

	// The lyricsrc-family providers: name-keyed ones on the structured hints,
	// video-keyed ones only when a video ID was supplied.
	if title != "" && (!skipRemote || allowMetadataRich) && remoteAllowed {
		query := lyricsrc.Query{Track: title, Artist: hintArtist, Album: hintAlbum, VideoID: videoID}
		for _, source := range providers.sources {
			if source.VideoKeyed && (videoID == "" || skipRemote) {
				continue
			}
			ordinaryWG.Add(1)
			go func() {
				defer ordinaryWG.Done()
				defer logPanic("lyrics provider fan-out")
				remote, err := source.Provider.Get(ctx, query)
				if err != nil {
					return
				}
				resp := searchPersistResponse(ctx, metadataDB, lyricsDB, lrclib.RemoteResult{
					TrackName: firstNonEmpty(remote.TrackName, title), ArtistName: firstNonEmpty(remote.ArtistName, hintArtist),
					AlbumName: firstNonEmpty(remote.AlbumName, hintAlbum), Duration: remote.Duration,
					PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
				}, source.Name)
				if remote.WordSynced && strings.TrimSpace(remote.TTML) != "" {
					if rich := storeRichLyrics(ctx, lyricsDB, resp.ID, remote.TTML, "ttml", "word", source.Name); rich != nil {
						setRichOnlyResponse(&resp, rich)
					}
				}
				merge([]lyricsResponse{resp})
			}()
		}
	}

	// Video-keyed providers resolve exactly one video and merge it when found.
	if videoID != "" && !skipRemote && remoteAllowed {
		if providers.tube != nil && (providers.tubeLyricsEnabled || providers.tubeSubtitleEnabled) {
			ordinaryWG.Add(1)
			go func() {
				defer ordinaryWG.Done()
				defer logPanic("lyrics provider fan-out")
				if providers.tubeLyricsEnabled {
					if remote, err := providers.tube.GetOfficialLyrics(ctx, videoID); err == nil {
						merge([]lyricsResponse{searchPersistResponse(ctx, metadataDB, lyricsDB, lrclib.RemoteResult{
							TrackName: title, ArtistName: hintArtist, AlbumName: hintAlbum,
							PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
						}, "youtube")})
					}
				}
				if providers.tubeSubtitleEnabled {
					if remote, err := providers.tube.GetTranscript(ctx, videoID); err == nil {
						merge([]lyricsResponse{searchPersistResponse(ctx, metadataDB, lyricsDB, lrclib.RemoteResult{
							TrackName: title, ArtistName: hintArtist, AlbumName: hintAlbum,
							PlainLyrics: remote.PlainLyrics, SyncedLyrics: remote.SyncedLyrics,
						}, "youtube_subtitle")})
					}
				}
			}()
		}
	}

	ordinaryWG.Wait()
	if providers.richEnabled && richRequested && providers.rich != nil && remoteAllowed {
		var richWG sync.WaitGroup
		mu.Lock()
		current := append([]lyricsResponse(nil), results...)
		mu.Unlock()
		for i := range current {
			if current[i].ID <= 0 {
				continue
			}
			// Prefer cached rich so a warm entry costs no upstream request.
			if rich, err := cachedRichLyrics(ctx, metadataDB, lyricsDB, current[i].ID, current[i].TrackName, current[i].ArtistName, syncType); err == nil {
				setRichOnlyResponse(&current[i], rich)
				continue
			}
			richWG.Add(1)
			go func(index int) {
				defer richWG.Done()
				defer logPanic("lyrics provider fan-out")
				remote, err := providers.rich.Get(ctx, current[index].TrackName, current[index].ArtistName, current[index].AlbumName)
				if err != nil || !validRichSyncType(remote.SyncType) {
					return
				}
				if rich := storeRichLyrics(ctx, lyricsDB, current[index].ID, remote.Content, remote.Format, remote.SyncType, remote.Source); rich != nil {
					setRichOnlyResponse(&current[index], rich)
				}
			}(i)
		}
		richWG.Wait()
		// Merge back handles both cached-sync and live-fetched results.
		merge(current)
	}
}

func findLyricsResponse(results []lyricsResponse, identity string) (int, bool) {
	for i := range results {
		if searchLyricsIdentity(results[i].TrackName, results[i].ArtistName) == identity {
			return i, true
		}
	}
	return 0, false
}

func mergeSearchResponse(existing, incoming *lyricsResponse) {
	if existing == nil || incoming == nil {
		return
	}
	mergeLyricsVariants(existing, incoming)
	if incoming.RichSync != nil && !isWordRichEmptyRichSyncResult(incoming.RichSync) {
		existing.RichSync = incoming.RichSync
		appendLyricsVariant(existing, incoming)
	}
	if existing.PlainLyrics == "" {
		existing.PlainLyrics = incoming.PlainLyrics
	}
	if existing.SyncedLyrics == "" {
		existing.SyncedLyrics = incoming.SyncedLyrics
	}
	if existing.SyncedLyrics != "" {
		existing.SyncedLyrics = ttml.CleanSyncedLyrics(existing.SyncedLyrics)
	}
	fillTextFromVariants(existing)
	if isWordRichEmptyRichSyncResult(existing.RichSync) {
		existing.RichSync = nil
	}
	if existing.Instrumental {
		return
	}
	existing.Instrumental = incoming.Instrumental
}

func searchResponseScore(result lyricsResponse) int {
	if result.RichSync != nil {
		return 3
	}
	if result.SyncedLyrics != "" {
		return 2
	}
	if result.PlainLyrics != "" || result.Instrumental {
		return 1
	}
	return 0
}
