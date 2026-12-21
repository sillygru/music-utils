package httpserver

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sillygru/music-utils/internal/config"
	"github.com/sillygru/music-utils/internal/db"
)

// fakeUpstream stands in for every provider, so no test can reach a real one.
// Paths without a registered handler answer 404. Every request is counted, so
// a test can assert exactly how much upstream traffic a request caused.
type fakeUpstream struct {
	*httptest.Server
	hits atomic.Int64

	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	calls  map[string]int
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{routes: map[string]http.HandlerFunc{}, calls: map[string]int{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.mu.Lock()
		f.calls[r.URL.Path]++
		route := f.routes[r.URL.Path]
		f.mu.Unlock()
		if route == nil {
			http.NotFound(w, r)
			return
		}
		route(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeUpstream) handle(path string, handler http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[path] = handler
}

// takeCalls returns the per-path request counts since the last call and
// resets them.
func (f *fakeUpstream) takeCalls() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := maps.Clone(f.calls)
	clear(f.calls)
	return calls
}

// testEnv is the full handler stack over fresh SQLite files.
type testEnv struct {
	handler    http.Handler
	metadataDB *sql.DB
	lyricsDB   *sql.DB
	upstream   *fakeUpstream
	bg         *background
}

// newTestEnv boots the server. env is applied on top of a baseline that points
// every provider at the fake upstream and disables every upstream and
// background job, so each test enables exactly what it exercises.
func newTestEnv(t *testing.T, env map[string]string) *testEnv {
	t.Helper()
	upstream := newFakeUpstream(t)
	dir := t.TempDir()
	baseline := map[string]string{
		"METADATA_DB_PATH":          filepath.Join(dir, "metadata.db"),
		"LYRICS_DB_PATH":            filepath.Join(dir, "lyrics.db"),
		"COVER_DB_PATH":             filepath.Join(dir, "cover.db"),
		"REQUEST_LOG_DB_PATH":       filepath.Join(dir, "request_log.db"),
		"LRCLIB_FALLBACK_ENABLED":   "false",
		"RICH_LYRICS_ENABLED":       "false",
		"BETTERLYRICS_ENABLED":      "false",
		"KUGOU_ENABLED":             "false",
		"LYRICSPLUS_ENABLED":        "false",
		"LIMUSIC_ENABLED":           "false",
		"LRCRED_ENABLED":            "false",
		"SIMPMUSIC_ENABLED":         "false",
		"PAXSENIX_ENABLED":          "false",
		"NETEASE_ENABLED":           "false",
		"AMLL_ENABLED":              "false",
		"YOUTUBE_LYRICS_ENABLED":    "false",
		"YOUTUBE_SUBTITLE_ENABLED":  "false",
		"METADATA_FALLBACK_ENABLED": "false",
		"COVER_FALLBACK_ENABLED":    "false",
		"COVER_REFRESH_ENABLED":     "false",
	}
	for _, name := range []string{
		"LRCLIB_BASE_URL", "RICH_LYRICS_BASE_URL", "APPLE_MUSIC_CATALOG_BASE_URL",
		"APPLE_MUSIC_LYRICS_BASE_URL", "MUSIXMATCH_BASE_URL", "ITUNES_BASE_URL",
		"DEEZER_BASE_URL", "LASTFM_BASE_URL", "BETTERLYRICS_BASE_URL",
		"KUGOU_SEARCH_BASE_URL", "KUGOU_LYRICS_BASE_URL", "LYRICSPLUS_API_BASE_URL",
		"YOUTUBE_BASE_URL", "LIMUSIC_BASE_URL", "LRCRED_BASE_URL", "SIMPMUSIC_BASE_URL",
		"PAXSENIX_BASE_URL", "PAXSENIX_SEARCH_BASE_URL", "NETEASE_BASE_URL", "AMLL_BASE_URL",
	} {
		baseline[name] = upstream.URL
	}
	maps.Copy(baseline, env)
	for name, value := range baseline {
		t.Setenv(name, value)
	}

	cfg, err := config.LoadAndValidate()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	ctx := context.Background()
	open := func(path string, migrate func(context.Context, *sql.DB) error) *sql.DB {
		database, err := db.Open(path, db.Config{MmapSize: 1 << 20, CacheSizeKB: -2000, MaxOpenConns: 4, TxLockImmediate: true})
		if err != nil {
			t.Fatalf("open %s: %v", path, err)
		}
		if err := migrate(ctx, database); err != nil {
			t.Fatalf("migrate %s: %v", path, err)
		}
		t.Cleanup(func() { _ = database.Close() })
		return database
	}
	e := &testEnv{upstream: upstream, bg: newBackground()}
	e.metadataDB = open(cfg.MetadataDBPath, db.MigrateMetadata)
	e.lyricsDB = open(cfg.LyricsDBPath, db.MigrateLyrics)
	coverDB := open(cfg.CoverDBPath, db.MigrateCover)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server, cleanup := newServer(cfg, e.metadataDB, e.lyricsDB, coverDB, logger, e.bg)
	// Registered after the databases, so it runs before they close: the same
	// order the application uses.
	t.Cleanup(cleanup)
	e.handler = server.Handler
	return e
}

// settle waits for detached upstream work started by earlier requests.
func (e *testEnv) settle(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		e.bg.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("background work did not settle")
	}
}

func testServer(t *testing.T, env map[string]string) (http.Handler, *fakeUpstream) {
	t.Helper()
	e := newTestEnv(t, env)
	return e.handler, e.upstream
}
