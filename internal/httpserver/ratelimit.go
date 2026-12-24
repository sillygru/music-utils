package httpserver

import (
	"context"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sillygru/music-utils/internal/config"
	"golang.org/x/time/rate"
)

const (
	limiterCleanupInterval = 5 * time.Minute
	limiterStaleAfter      = 10 * time.Minute
)

type limiterEntry struct {
	mu       sync.Mutex
	perSec   *rate.Limiter
	requests []time.Time
	lastSeen time.Time
}

type rateLimiter struct {
	mu      sync.Mutex
	entries map[string]*limiterEntry
	config  config.Config
	stop    context.CancelFunc
	stopped chan struct{}
	stopOne sync.Once
}

func newRateLimiter(cfg config.Config) *rateLimiter {
	cfg = normalizedRateLimitConfig(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	limiter := &rateLimiter{
		entries: make(map[string]*limiterEntry),
		config:  cfg,
		stop:    cancel,
		stopped: make(chan struct{}),
	}
	go limiter.cleanup(ctx)
	return limiter
}

func (l *rateLimiter) cleanup(ctx context.Context) {
	ticker := time.NewTicker(limiterCleanupInterval)
	defer ticker.Stop()
	defer close(l.stopped)

	for {
		select {
		case <-ticker.C:
			l.evictStale(time.Now())
		case <-ctx.Done():
			return
		}
	}
}

func (l *rateLimiter) evictStale(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for ip, entry := range l.entries {
		entry.mu.Lock()
		stale := now.Sub(entry.lastSeen) > limiterStaleAfter
		entry.mu.Unlock()
		if stale {
			delete(l.entries, ip)
		}
	}
}

func (l *rateLimiter) Stop() {
	l.stopOne.Do(func() {
		l.stop()
		<-l.stopped
	})
}

func (l *rateLimiter) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Health and version probes are never rate limited; keep that
		// guarantee even though they now live under /api/.
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/healthz" || r.URL.Path == "/api/version" {
			next.ServeHTTP(w, r)
			return
		}
		// A batch is charged per track, which only its handler can count.
		if r.Method == http.MethodPost && r.URL.Path == batchPath {
			next.ServeHTTP(w, r)
			return
		}

		ip := clientIP(r, l.config.TrustProxy)
		if allowed, retryAfter := l.allow(ip); !allowed {
			setOutcome(r, "rate_limited")
			writeRateLimitResponse(w, retryAfter)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allow records one request for ip under the limiter's per-second and
// per-minute limits and reports whether it may proceed. retryAfter is only
// meaningful when allowed is false. It is safe to call concurrently and is
// reused by the fallback budget limiter.
func (l *rateLimiter) allow(ip string) (allowed bool, retryAfter int) {
	return l.allowN(ip, 1)
}

// allowN is allow for n requests at once: all of them are admitted and
// recorded, or none. n must not exceed the per-minute limit. The per-second
// limit admits any n while the client has allowance left and lets the rest be
// owed: nothing more is admitted until the bucket has refilled past the debt.
func (l *rateLimiter) allowN(ip string, n int) (allowed bool, retryAfter int) {
	entry := l.entryFor(ip)
	now := time.Now()

	entry.lastSeen = now
	entry.requests = recentRequests(entry.requests, now.Add(-time.Minute))

	if excess := len(entry.requests) + n - l.config.RateLimitPerMin; excess > 0 {
		// Room appears once the oldest excess requests leave the window.
		blocking := min(excess, len(entry.requests)) - 1
		retryAfter := 60
		if blocking >= 0 {
			retryAfter = retryAfterWindow(entry.requests[blocking], now)
		}
		entry.mu.Unlock()
		return false, retryAfter
	}
	if tokens := entry.perSec.TokensAt(now); tokens < 1 {
		entry.mu.Unlock()
		return false, max(1, int(math.Ceil((1-tokens)/float64(l.config.RateLimitPerSec))))
	}
	// One reservation cannot exceed the bucket size, but several can together.
	for owed := n; owed > 0; owed -= l.config.RateLimitPerSec {
		entry.perSec.ReserveN(now, min(owed, l.config.RateLimitPerSec))
	}

	for range n {
		entry.requests = append(entry.requests, now)
	}
	entry.mu.Unlock()
	return true, 0
}

// entryFor returns an entry with its mutex held. The caller must unlock it.
func (l *rateLimiter) entryFor(ip string) *limiterEntry {
	l.mu.Lock()
	defer l.mu.Unlock()

	entry, ok := l.entries[ip]
	if !ok {
		entry = &limiterEntry{
			perSec: rate.NewLimiter(rate.Limit(l.config.RateLimitPerSec), l.config.RateLimitPerSec),
		}
		l.entries[ip] = entry
	}
	// Lock the entry before releasing the map lock so cleanup cannot evict this
	// entry between lookup and use, which could split one IP across buckets.
	entry.mu.Lock()
	return entry
}

func recentRequests(requests []time.Time, cutoff time.Time) []time.Time {
	firstRecent := 0
	for firstRecent < len(requests) && !requests[firstRecent].After(cutoff) {
		firstRecent++
	}
	return requests[firstRecent:]
}

func retryAfterWindow(firstRequest, now time.Time) int {
	seconds := math.Ceil(firstRequest.Add(time.Minute).Sub(now).Seconds())
	if seconds < 1 {
		return 1
	}
	return int(seconds)
}

func normalizedRateLimitConfig(cfg config.Config) config.Config {
	if cfg.RateLimitPerSec < 1 {
		cfg.RateLimitPerSec = 10
	}
	if cfg.RateLimitPerMin < 1 {
		cfg.RateLimitPerMin = 180
	}
	return cfg
}

func writeRateLimitResponse(w http.ResponseWriter, retryAfter int) {
	if retryAfter < 1 {
		retryAfter = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	writeJSON(w, http.StatusTooManyRequests, apiError{
		Code:    http.StatusTooManyRequests,
		Message: "Rate limit exceeded",
	})
}

// clientIP identifies the client a request is charged to.
//
// With trustProxy set, the address comes from X-Forwarded-For, taking the
// rightmost entry: that is the one the trusted reverse proxy appended itself.
// Everything to its left was supplied by the client and can be forged, so
// reading the leftmost entry would let any client pick its own rate-limit
// bucket just by sending the header.
func clientIP(r *http.Request, trustProxy bool) string {
	address := r.RemoteAddr
	if trustProxy {
		if forwarded := lastForwardedFor(r.Header.Values("X-Forwarded-For")); forwarded != "" {
			address = forwarded
		}
	}

	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return strings.Trim(strings.TrimSpace(address), "[]")
}

// lastForwardedFor returns the last non-empty address across every
// X-Forwarded-For header line (a proxy may append a new line rather than
// extend the existing one).
func lastForwardedFor(values []string) string {
	for i := len(values) - 1; i >= 0; i-- {
		parts := strings.Split(values[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			if part := strings.TrimSpace(parts[j]); part != "" {
				return part
			}
		}
	}
	return ""
}
