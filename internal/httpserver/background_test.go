package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sillygru/music-utils/internal/db"
)

func TestBackgroundRecoversPanics(t *testing.T) {
	bg := newBackground()
	ran := make(chan struct{})
	bg.Go("panics", time.Second, func(context.Context) { panic("boom") })
	bg.Go("after", time.Second, func(context.Context) { close(ran) })
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("goroutine after a panic never ran")
	}
	if !bg.Stop(time.Second) {
		t.Fatal("Stop timed out")
	}
}

func TestBackgroundStopCancelsAndWaits(t *testing.T) {
	bg := newBackground()
	var finished atomic.Bool
	started := make(chan struct{})
	bg.Go("waits for cancel", time.Hour, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		finished.Store(true)
	})
	<-started
	if !bg.Stop(time.Second) {
		t.Fatal("Stop timed out")
	}
	if !finished.Load() {
		t.Fatal("Stop returned before the goroutine finished")
	}
}

func TestBackgroundStopReportsStragglers(t *testing.T) {
	bg := newBackground()
	release := make(chan struct{})
	defer close(release)
	bg.Go("ignores cancel", time.Hour, func(context.Context) { <-release })
	if bg.Stop(20 * time.Millisecond) {
		t.Fatal("Stop reported success while a goroutine was still running")
	}
}

func TestLyricsLookupGroupCoalesces(t *testing.T) {
	bg := newBackground()
	defer bg.Stop(time.Second)
	group := newLyricsLookupGroup(bg)

	var starts atomic.Int32
	gate := make(chan struct{})
	start := func(ctx context.Context, publish func(lyricsLookupResult)) {
		starts.Add(1)
		<-gate
		publish(lyricsLookupResult{track: &db.Track{Name: "song"}, lyrics: &db.Lyrics{PlainLyrics: "la"}})
	}

	const callers = 8
	var wg sync.WaitGroup
	results := make([]lyricsLookupResult, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = group.lookup(context.Background(), "key", start)
		}()
	}
	// Let every caller join before the single fan-out answers.
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()

	if n := starts.Load(); n != 1 {
		t.Fatalf("fan-out started %d times for one key, want 1", n)
	}
	for i, result := range results {
		if !result.usable() {
			t.Fatalf("caller %d got no result", i)
		}
	}
}

func TestLyricsLookupGroupReturnsAtDeadline(t *testing.T) {
	bg := newBackground()
	defer bg.Stop(time.Second)
	group := newLyricsLookupGroup(bg)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	result := group.lookup(ctx, "slow", func(ctx context.Context, _ func(lyricsLookupResult)) { <-ctx.Done() })
	if result.usable() {
		t.Fatal("expected no result from a provider that never answers")
	}
	if elapsed := time.Since(began); elapsed > time.Second {
		t.Fatalf("lookup waited %v after its request ended", elapsed)
	}
}

func TestResponseCacheReplaysOnlySuccesses(t *testing.T) {
	cache := newResponseCache(time.Minute)
	defer cache.Stop()
	var calls atomic.Int32
	status := http.StatusOK
	handler := cache.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte("body"))
	}))
	serve := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec
	}

	serve("/a")
	if rec := serve("/a"); rec.Body.String() != "body" || calls.Load() != 1 {
		t.Fatalf("second identical request was not replayed (calls=%d)", calls.Load())
	}
	status = http.StatusServiceUnavailable
	serve("/b")
	serve("/b")
	if calls.Load() != 3 {
		t.Fatalf("a 503 was replayed (calls=%d)", calls.Load())
	}
}

func TestClientIP(t *testing.T) {
	cases := []struct {
		name      string
		remote    string
		forwarded []string
		trust     bool
		want      string
	}{
		{"remote addr", "192.0.2.1:1234", nil, false, "192.0.2.1"},
		{"ipv6 remote", "[2001:db8::1]:1234", nil, false, "2001:db8::1"},
		{"untrusted header ignored", "192.0.2.1:1234", []string{"203.0.113.7"}, false, "192.0.2.1"},
		{"trusted single", "127.0.0.1:1234", []string{"203.0.113.7"}, true, "203.0.113.7"},
		{"trusted takes last", "127.0.0.1:1234", []string{"198.51.100.1, 203.0.113.7"}, true, "203.0.113.7"},
		{"trusted across lines", "127.0.0.1:1234", []string{"198.51.100.1", "203.0.113.7"}, true, "203.0.113.7"},
		{"trusted skips blanks", "127.0.0.1:1234", []string{"203.0.113.7, "}, true, "203.0.113.7"},
		{"trusted without header", "192.0.2.1:1234", nil, true, "192.0.2.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remote
			for _, value := range tc.forwarded {
				req.Header.Add("X-Forwarded-For", value)
			}
			if got := clientIP(req, tc.trust); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}
