package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	batchPath = "/api/batch"

	// batchMaxTracks caps one batch; batchMaxBodySize caps its JSON.
	batchMaxTracks   = 50
	batchMaxBodySize = 256 << 10

	// batchWait bounds how long a batch waits for its local lookups. Lookups
	// that turn out to need a provider stop being waited for as soon as they
	// say so, after batchGrace: just long enough for an answer that is already
	// memoized in a resolver to make it into this response.
	batchWait  = lyricsResponseWait
	batchGrace = 300 * time.Millisecond

	// batchLookupTimeout bounds one lookup including its time in the batch
	// lane, which for a full batch of misses is most of it.
	batchLookupTimeout = 5 * time.Minute

	// batchUpstreamSlots is how many batch lookups, across all clients, may be
	// inside the provider layer at once. It is kept far below the shared queue
	// so a playlist full of misses cannot fill it and lock out single requests.
	batchUpstreamSlots = 4

	// Finished answers are kept briefly so a client asking again for its
	// pending tracks gets them, including misses and song covers that no
	// database row records. Larger answers are lyrics, which are stored.
	batchResultTTL     = 2 * time.Minute
	batchResultMaxSize = 4 << 10
	batchResultMaxKept = 4096

	// batchRetryAfter is the suggested wait before asking for pending tracks.
	batchRetryAfter = 5
)

type batchRequest struct {
	Include         []string     `json:"include"`
	IncludeRichSync bool         `json:"include_rich_sync"`
	SyncType        string       `json:"sync_type"`
	Tracks          []batchTrack `json:"tracks"`
}

type batchTrack struct {
	ID         string  `json:"id"`
	ISRC       string  `json:"isrc"`
	TrackName  string  `json:"track_name"`
	ArtistName string  `json:"artist_name"`
	AlbumName  string  `json:"album_name"`
	Duration   float64 `json:"duration"`
	VideoID    string  `json:"video_id"`
}

type batchResponse struct {
	// Pending counts the lookups still running; RetryAfter is set with it.
	Pending    int           `json:"pending"`
	RetryAfter int           `json:"retryAfter,omitempty"`
	Results    []batchResult `json:"results"`
}

type batchResult struct {
	ID       string     `json:"id,omitempty"`
	Metadata *batchPart `json:"metadata,omitempty"`
	Cover    *batchPart `json:"cover,omitempty"`
	Lyrics   *batchPart `json:"lyrics,omitempty"`
}

// batchPart is the outcome of one lookup for one track. Data is exactly the
// body the matching single-track endpoint returns.
type batchPart struct {
	Status     string          `json:"status"`
	Data       json.RawMessage `json:"data,omitempty"`
	Message    string          `json:"message,omitempty"`
	RetryAfter int             `json:"retryAfter,omitempty"`
}

// batchLookup is one lookup, shared by every batch that asks for it while it
// runs. queued closes when it needs a provider, done when part is final.
type batchLookup struct {
	queued    chan struct{}
	queueOnce sync.Once
	done      chan struct{}
	part      *batchPart
	expiry    time.Time // zero while running; guarded by batchLookups.mu
}

func newBatchLookup() *batchLookup {
	return &batchLookup{queued: make(chan struct{}), done: make(chan struct{})}
}

func (l *batchLookup) markQueued() { l.queueOnce.Do(func() { close(l.queued) }) }

type batchLookupKey struct{}

// batchLookupFrom returns the batch lookup ctx belongs to, or nil for an
// ordinary request.
func batchLookupFrom(ctx context.Context) *batchLookup {
	lookup, _ := ctx.Value(batchLookupKey{}).(*batchLookup)
	return lookup
}

// batchLookups runs batch lookups detached from the request that started them,
// so a miss keeps resolving after the batch was answered with "pending".
type batchLookups struct {
	bg     *background
	logger *slog.Logger

	mu   sync.Mutex
	jobs map[string]*batchLookup
}

// start returns the running or recently finished lookup for target, or runs
// handler for it. When after is given, the lookup waits for it first.
func (b *batchLookups) start(r *http.Request, handler http.Handler, target *url.URL, after *batchLookup) *batchLookup {
	key := target.String()
	b.mu.Lock()
	defer b.mu.Unlock()
	if lookup, ok := b.jobs[key]; ok && (lookup.expiry.IsZero() || time.Now().Before(lookup.expiry)) {
		return lookup
	}
	lookup := newBatchLookup()
	b.jobs[key] = lookup

	// Only what identifies the client is carried over: the lookup is charged to
	// the same upstream budget as a single request from that client.
	header := http.Header{}
	if forwarded := r.Header.Values("X-Forwarded-For"); len(forwarded) > 0 {
		header["X-Forwarded-For"] = append([]string(nil), forwarded...)
	}
	remoteAddr := r.RemoteAddr

	b.bg.Go("batch lookup", batchLookupTimeout, func(ctx context.Context) {
		keep := false
		// Runs during a panic as well, so nobody is left waiting on done.
		defer func() {
			if lookup.part == nil {
				lookup.part = &batchPart{Status: "error", Message: "Internal server error"}
			}
			b.finish(key, lookup, keep)
		}()
		if after != nil {
			select {
			case <-after.done:
			case <-after.queued:
				lookup.markQueued()
				select {
				case <-after.done:
				case <-ctx.Done():
				}
			case <-ctx.Done():
			}
		}
		state := &requestState{}
		ctx = context.WithValue(ctx, batchLookupKey{}, lookup)
		ctx = context.WithValue(ctx, requestStateKey{}, state)
		sub := (&http.Request{Method: http.MethodGet, URL: target, Header: header, RemoteAddr: remoteAddr}).WithContext(ctx)
		rec := &batchRecorder{header: http.Header{}}
		handler.ServeHTTP(rec, sub)
		if ctx.Err() != nil {
			// Whatever the handler concluded came from being cut off.
			lookup.part = &batchPart{Status: "busy", Message: "Lookup timed out, try again shortly", RetryAfter: batchRetryAfter}
			return
		}
		if state.level >= slog.LevelWarn {
			b.logger.Log(ctx, state.level, "batch lookup", "path", target.Path, "status", rec.status, "outcome", state.outcome, "detail", state.detail)
		}
		lookup.part = rec.part()
		keep = replayableStatus(rec.status) && rec.body.Len() <= batchResultMaxSize
	})
	return lookup
}

func (b *batchLookups) finish(key string, lookup *batchLookup, keep bool) {
	b.mu.Lock()
	if keep && len(b.jobs) <= batchResultMaxKept {
		lookup.expiry = time.Now().Add(batchResultTTL)
	} else {
		delete(b.jobs, key)
	}
	b.mu.Unlock()
	close(lookup.done)
}

func (b *batchLookups) dropExpired(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, lookup := range b.jobs {
		if !lookup.expiry.IsZero() && !now.Before(lookup.expiry) {
			delete(b.jobs, key)
		}
	}
}

// batchRecorder captures a single-track handler's response in memory.
type batchRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *batchRecorder) Header() http.Header { return w.header }

func (w *batchRecorder) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *batchRecorder) Write(body []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(body)
}

func (w *batchRecorder) part() *batchPart {
	if w.status == http.StatusOK {
		return &batchPart{Status: "ok", Data: w.body.Bytes()}
	}
	part := &batchPart{Status: "error"}
	switch w.status {
	case http.StatusBadRequest:
		part.Status = "invalid"
	case http.StatusNotFound:
		part.Status = "not_found"
	case http.StatusTooManyRequests:
		part.Status = "rate_limited"
	case http.StatusServiceUnavailable:
		part.Status = "busy"
	}
	var failure apiError
	if json.Unmarshal(w.body.Bytes(), &failure) == nil {
		part.Message = failure.Message
	}
	part.RetryAfter, _ = strconv.Atoi(w.header.Get("Retry-After"))
	return part
}

// batchHandler answers many track lookups at once through the same handlers
// that serve the single-track endpoints. Cached tracks are answered in the
// response; the rest are reported as pending and keep resolving, so the client
// asks again for those. It charges the rate limiter itself, one request per
// track, which is why the limiter's middleware lets this path through.
func batchHandler(bg *background, logger *slog.Logger, limiter *rateLimiter, metadataGet, coverGet, lyricsGet http.Handler) http.HandlerFunc {
	lookups := &batchLookups{bg: bg, logger: logger, jobs: make(map[string]*batchLookup)}
	// A batch larger than the per-minute allowance could never be admitted.
	maxTracks := min(batchMaxTracks, limiter.config.RateLimitPerMin)
	return func(w http.ResponseWriter, r *http.Request) {
		request, include, status, err := decodeBatch(w, r, maxTracks)
		// A rejected batch still costs one request.
		cost := 1
		if err == nil {
			cost = len(request.Tracks)
		}
		if allowed, retryAfter := limiter.allowN(clientIP(r, limiter.config.TrustProxy), cost); !allowed {
			setOutcome(r, "rate_limited")
			writeRateLimitResponse(w, retryAfter)
			return
		}
		if err != nil {
			setOutcome(r, "bad_request")
			writeJSON(w, status, apiError{Code: status, Message: err.Error()})
			return
		}

		lookups.dropExpired(time.Now())
		type trackLookups struct{ metadata, cover, lyrics *batchLookup }
		started := make([]trackLookups, len(request.Tracks))
		var all []*batchLookup
		for i, track := range request.Tracks {
			t := &started[i]
			if include["metadata"] {
				t.metadata = lookups.start(r, metadataGet, track.metadataTarget(), nil)
				all = append(all, t.metadata)
			}
			if include["cover"] {
				// Metadata usually brings the cover along, so waiting for it
				// saves asking the same providers twice.
				t.cover = lookups.start(r, coverGet, track.target("/api/cover/get", false), t.metadata)
				all = append(all, t.cover)
			}
			if include["lyrics"] {
				// Without a name the ISRC has to be resolved first, which the
				// metadata lookup is already doing.
				var after *batchLookup
				if strings.TrimSpace(track.TrackName) == "" {
					after = t.metadata
				}
				t.lyrics = lookups.start(r, lyricsGet, track.lyricsTarget(request), after)
				all = append(all, t.lyrics)
			}
		}
		awaitBatch(r.Context(), all)

		response := batchResponse{Results: make([]batchResult, len(started))}
		part := func(lookup *batchLookup) *batchPart {
			if lookup == nil {
				return nil
			}
			select {
			case <-lookup.done:
				return lookup.part
			default:
				response.Pending++
				response.RetryAfter = batchRetryAfter
				return &batchPart{Status: "pending"}
			}
		}
		for i, t := range started {
			response.Results[i] = batchResult{
				ID:       request.Tracks[i].ID,
				Metadata: part(t.metadata),
				Cover:    part(t.cover),
				Lyrics:   part(t.lyrics),
			}
		}
		if response.Pending > 0 {
			setOutcome(r, "batch_partial")
		} else {
			setOutcome(r, "batch_complete")
		}
		writeJSON(w, http.StatusOK, response)
	}
}

// awaitBatch returns once every lookup is finished or waiting on a provider,
// giving the latter a short grace to finish anyway.
func awaitBatch(ctx context.Context, lookups []*batchLookup) {
	ctx, cancel := context.WithTimeout(ctx, batchWait)
	defer cancel()
	for _, lookup := range lookups {
		select {
		case <-lookup.done:
		case <-lookup.queued:
		case <-ctx.Done():
			return
		}
	}
	grace := time.NewTimer(batchGrace)
	defer grace.Stop()
	for _, lookup := range lookups {
		select {
		case <-lookup.done:
		case <-grace.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func decodeBatch(w http.ResponseWriter, r *http.Request, maxTracks int) (request batchRequest, include map[string]bool, status int, err error) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, batchMaxBodySize))
	if err := decoder.Decode(&request); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return request, nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request body must be at most %d bytes", batchMaxBodySize)
		}
		var wrongType *json.UnmarshalTypeError
		if errors.As(err, &wrongType) && wrongType.Field != "" {
			return request, nil, http.StatusBadRequest, fmt.Errorf("%s has the wrong type", wrongType.Field)
		}
		return request, nil, http.StatusBadRequest, errors.New("request body must be valid JSON")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return request, nil, http.StatusBadRequest, errors.New("request body must be a single JSON object")
	}
	if len(request.Tracks) == 0 || len(request.Tracks) > maxTracks {
		return request, nil, http.StatusBadRequest, fmt.Errorf("tracks must contain 1 to %d tracks", maxTracks)
	}
	if len(request.Include) == 0 {
		request.Include = []string{"metadata"}
	}
	include = make(map[string]bool, len(request.Include))
	for _, name := range request.Include {
		name = strings.ToLower(strings.TrimSpace(name))
		switch name {
		case "metadata", "cover", "lyrics":
			include[name] = true
		default:
			return request, nil, http.StatusBadRequest, errors.New("include must only contain metadata, cover, or lyrics")
		}
	}
	return request, include, 0, nil
}

// target is the single-track URL for t. Its query is encoded in sorted order,
// so it doubles as the key that identical lookups share.
func (t batchTrack) target(path string, withDuration bool) *url.URL {
	query := url.Values{}
	set := func(name, value string) {
		if value = strings.TrimSpace(value); value != "" {
			query.Set(name, value)
		}
	}
	set("track_name", t.TrackName)
	if query.Get("track_name") == "" {
		set("isrc", strings.ToUpper(t.ISRC))
	}
	set("artist_name", t.ArtistName)
	set("album_name", t.AlbumName)
	if withDuration && t.Duration != 0 {
		set("duration", strconv.FormatFloat(t.Duration, 'f', -1, 64))
	}
	return &url.URL{Path: path, RawQuery: query.Encode()}
}

// metadataTarget always carries the ISRC: it is the better key when both an
// ISRC and names are given.
func (t batchTrack) metadataTarget() *url.URL {
	target := t.target("/api/metadata/get", true)
	if isrc := strings.ToUpper(strings.TrimSpace(t.ISRC)); isrc != "" {
		query := target.Query()
		query.Set("isrc", isrc)
		target.RawQuery = query.Encode()
	}
	return target
}

func (t batchTrack) lyricsTarget(request batchRequest) *url.URL {
	target := t.target("/api/lyrics/get", true)
	query := target.Query()
	if videoID := sanitizeVideoID(t.VideoID); videoID != "" {
		query.Set("video_id", videoID)
	}
	if request.IncludeRichSync {
		query.Set("include_rich_sync", "true")
		if request.SyncType != "" {
			query.Set("sync_type", request.SyncType)
		}
	}
	target.RawQuery = query.Encode()
	return target
}
