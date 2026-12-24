package httpserver

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"sync"
	"time"
)

// responseReplayTTL is how long a cached response is replayed before it is
// dropped. A request that hits the cache does NOT extend this window: each
// entry lives exactly TTL past the moment it was first produced, so repeated
// identical requests keep returning the same output until the timer expires.
const responseReplayTTL = 5 * time.Second

const (
	replayMaxEntries  = 512
	replayMaxKeySize  = 2 << 10
	replayMaxBodySize = 64 << 10
)

// cachedResponse is the captured status, headers, and body of one response.
type cachedResponse struct {
	status int
	header http.Header
	body   []byte
	// expiry is the absolute deadline; reading an entry never moves it.
	expiry time.Time
}

// responseCache replays identical requests without re-running the database or
// upstream work. Entries are keyed by method, path, and query string, so a
// distinct User-Agent does not create a separate entry.
type responseCache struct {
	mu      sync.RWMutex
	entries map[string]cachedResponse
	ttl     time.Duration
	stop    context.CancelFunc
	doneCh  chan struct{}
}

func newResponseCache(ttl time.Duration) *responseCache {
	ctx, cancel := context.WithCancel(context.Background())
	c := &responseCache{
		entries: make(map[string]cachedResponse),
		ttl:     ttl,
		stop:    cancel,
		doneCh:  make(chan struct{}),
	}
	go c.run(ctx)
	return c
}

// middleware wraps a handler so a cache hit short-circuits the whole inner
// stack (database lookups included) and replays the stored response verbatim.
// The per-entry timer is not refreshed by a hit.
func (c *responseCache) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			len(path)+len(r.URL.RawQuery) > replayMaxKeySize {
			next.ServeHTTP(w, r)
			return
		}
		key := r.Method + "\x00" + path + "\x00" + r.URL.RawQuery
		if cached, ok := c.get(key, time.Now()); ok {
			setOutcome(r, "replay_cache_hit")
			for name, values := range cached.header {
				w.Header()[name] = slices.Clone(values)
			}
			w.WriteHeader(cached.status)
			_, _ = w.Write(cached.body)
			return
		}

		rec := &recordingWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if !rec.skip && r.Context().Err() == nil && replayableStatus(rec.status) {
			header := w.Header().Clone()
			// The body recorded here is the one from before compression, which
			// happens further out and depends on each client.
			header.Del("Content-Encoding")
			c.set(key, cachedResponse{
				status: rec.status,
				header: header,
				body:   rec.body.Bytes(),
			})
		}
	})
}

func replayableStatus(status int) bool {
	return status >= 200 && status < 300 || status == http.StatusNotFound
}

func (c *responseCache) set(key string, res cachedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	previous, found := c.entries[key]
	now := time.Now()
	if (found && now.Before(previous.expiry)) || (!found && len(c.entries) >= replayMaxEntries) {
		return
	}
	res.expiry = now.Add(c.ttl)
	c.entries[key] = res
}

func (c *responseCache) get(key string, now time.Time) (cachedResponse, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	return entry, ok && now.Before(entry.expiry)
}

func (c *responseCache) sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if !now.Before(entry.expiry) {
			delete(c.entries, key)
		}
	}
}

func (c *responseCache) run(ctx context.Context) {
	defer close(c.doneCh)
	ticker := time.NewTicker(max(c.ttl/10, time.Millisecond))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			c.sweep(now)
		}
	}
}

// Stop shuts down the background sweeper and waits for it to finish.
func (c *responseCache) Stop() {
	c.stop()
	<-c.doneCh
}

// recordingWriter captures the status and body a handler wrote so they can be
// replayed later. It forwards all writes to the underlying ResponseWriter so
// the client still receives the response on the first (cache-missing) request.
type recordingWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
	skip   bool
	body   bytes.Buffer
}

func (w *recordingWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.status = code
	w.wrote = true
	w.skip = !replayableStatus(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *recordingWriter) Write(body []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(body)
	if !w.skip {
		if err != nil || n != len(body) || len(body) > replayMaxBodySize-w.body.Len() {
			w.skip = true
			w.body = bytes.Buffer{}
		} else {
			_, _ = w.body.Write(body)
		}
	}
	return n, err
}
