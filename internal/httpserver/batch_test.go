package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sillygru/music-utils/internal/config"
	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/lrclib"
)

func postBatch(t *testing.T, handler http.Handler, body string) (*httptest.ResponseRecorder, batchResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, batchPath, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var response batchResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatalf("batch body %q: %v", rec.Body.String(), err)
		}
	}
	return rec, response
}

func batchOf(n int, prefix string) string {
	tracks := make([]string, n)
	for i := range tracks {
		tracks[i] = fmt.Sprintf(`{"track_name":"%s %d","artist_name":"Nobody"}`, prefix, i)
	}
	return `{"tracks":[` + strings.Join(tracks, ",") + `]}`
}

func TestBatchMatchesSingleEndpointsInOrder(t *testing.T) {
	e := newTestEnv(t, nil)
	seedTrack(t, e, db.Track{Name: "Alpha", ArtistName: "Band", AlbumName: "One", Duration: 100}, db.Lyrics{PlainLyrics: "la la"})
	seedTrack(t, e, db.Track{Name: "Beta", ArtistName: "Band", AlbumName: "One", Duration: 120}, db.Lyrics{PlainLyrics: "na na"})

	_, got := postBatch(t, e.handler, `{"include":["metadata","lyrics"],"tracks":[
		{"id":"b","track_name":"Beta","artist_name":"Band"},
		{"id":"none","track_name":"Missing","artist_name":"Band"},
		{"id":"bad"},
		{"id":"a","track_name":"Alpha","artist_name":"Band"}]}`)
	if got.Pending != 0 || len(got.Results) != 4 {
		t.Fatalf("batch = %+v", got)
	}
	for i, want := range []struct{ id, status string }{{"b", "ok"}, {"none", "not_found"}, {"bad", "invalid"}, {"a", "ok"}} {
		result := got.Results[i]
		if result.ID != want.id || result.Metadata.Status != want.status || result.Lyrics.Status != want.status {
			t.Errorf("result %d = %s metadata %s lyrics %s, want %+v", i, result.ID, result.Metadata.Status, result.Lyrics.Status, want)
		}
		if result.Cover != nil {
			t.Errorf("result %d has a cover nobody asked for", i)
		}
	}
	for path, part := range map[string]*batchPart{"metadata": got.Results[3].Metadata, "lyrics": got.Results[3].Lyrics} {
		var single, batched any
		_ = json.Unmarshal(get(t, e.handler, "/api/"+path+"/get?track_name=Alpha&artist_name=Band", nil).Body.Bytes(), &single)
		_ = json.Unmarshal(part.Data, &batched)
		if single == nil || fmt.Sprint(single) != fmt.Sprint(batched) {
			t.Errorf("%s: batch %v, single %v", path, batched, single)
		}
	}
}

func TestBatchRejectsBadInput(t *testing.T) {
	handler, _ := testServer(t, nil)
	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"not json":        {`nope`, http.StatusBadRequest},
		"no tracks":       {`{}`, http.StatusBadRequest},
		"too many":        {batchOf(batchMaxTracks+1, "x"), http.StatusBadRequest},
		"unknown include": {`{"include":["video"],"tracks":[{"track_name":"x"}]}`, http.StatusBadRequest},
		"wrong type":      {`{"tracks":[{"track_name":5}]}`, http.StatusBadRequest},
		"trailing data":   {`{"tracks":[{"track_name":"x"}]} {}`, http.StatusBadRequest},
		"too large":       {`{"tracks":[{"track_name":"` + strings.Repeat("x", batchMaxBodySize) + `"}]}`, http.StatusRequestEntityTooLarge},
	} {
		if rec, _ := postBatch(t, handler, tc.body); rec.Code != tc.status {
			t.Errorf("%s = %d, want %d (%s)", name, rec.Code, tc.status, rec.Body.String())
		}
	}
}

func TestBatchRateLimitCountsTracks(t *testing.T) {
	handler, _ := testServer(t, map[string]string{"RATE_LIMIT_PER_SEC": "1000", "RATE_LIMIT_PER_MIN": "10"})
	if rec, _ := postBatch(t, handler, batchOf(11, "over")); rec.Code != http.StatusBadRequest {
		t.Fatalf("batch above the per-minute limit = %d, want 400", rec.Code)
	}
	// The rejected batch cost one request, which leaves nine.
	if rec, _ := postBatch(t, handler, batchOf(8, "a")); rec.Code != http.StatusOK {
		t.Fatalf("8 tracks = %d, want 200", rec.Code)
	}
	rec, _ := postBatch(t, handler, batchOf(2, "b"))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("2 tracks with 1 left = %d %v, want 429", rec.Code, rec.Header())
	}
	// A refused batch costs nothing, so the last request is still there.
	if rec := get(t, handler, "/api/metadata/search?q=x", nil); rec.Code != http.StatusOK {
		t.Fatalf("last request = %d, want 200", rec.Code)
	}
	if rec := get(t, handler, "/api/metadata/search?q=y", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request over the limit = %d, want 429", rec.Code)
	}
}

func TestRateLimiterAllowN(t *testing.T) {
	limiter := newRateLimiter(config.Config{RateLimitPerSec: 5, RateLimitPerMin: 100})
	defer limiter.Stop()
	if ok, _ := limiter.allow("a"); !ok {
		t.Fatal("first request refused")
	}
	if ok, _ := limiter.allowN("a", 49); !ok {
		t.Fatal("a batch above the per-second limit must be admitted while allowance is left")
	}
	// 50 requests at 5 per second with 5 up front leave 45 owed: 9 seconds,
	// plus a fraction for the next request's own token.
	if ok, retry := limiter.allowN("a", 1); ok || retry < 9 || retry > 10 {
		t.Fatalf("after a large batch = %v retry %d, want the debt to be waited out", ok, retry)
	}
	if ok, retry := limiter.allowN("a", 51); ok || retry < 59 {
		t.Fatalf("over the minute = %v retry %d", ok, retry)
	}
}

// Misses must not hold the response, must reach the provider once however
// often the client asks, and must be answered on a later request.
func TestBatchMissesArePendingThenResolve(t *testing.T) {
	e := newTestEnv(t, map[string]string{"LRCLIB_FALLBACK_ENABLED": "true"})
	seedTrack(t, e, db.Track{Name: "Cached", ArtistName: "Band"}, db.Lyrics{PlainLyrics: "la"})
	serveLRCLIB(e, lrclib.RemoteResult{TrackName: "Remote", ArtistName: "Band", PlainLyrics: "far away"})
	gate := make(chan struct{})
	e.upstream.mu.Lock()
	answer := e.upstream.routes["/get"]
	e.upstream.mu.Unlock()
	e.upstream.handle("/get", func(w http.ResponseWriter, r *http.Request) {
		<-gate
		answer(w, r)
	})

	body := `{"include":["lyrics"],"tracks":[{"track_name":"Cached","artist_name":"Band"},{"track_name":"Remote","artist_name":"Band"},{"track_name":"Remote","artist_name":"Band"}]}`
	for range 2 {
		started := time.Now()
		_, got := postBatch(t, e.handler, body)
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Errorf("batch waited %v for a miss", elapsed)
		}
		if got.Pending != 2 || got.RetryAfter == 0 || got.Results[0].Lyrics.Status != "ok" || got.Results[1].Lyrics.Status != "pending" {
			t.Fatalf("batch = %+v", got)
		}
	}
	close(gate)
	e.settle(t)
	_, got := postBatch(t, e.handler, body)
	if got.Pending != 0 || got.Results[1].Lyrics.Status != "ok" || !strings.Contains(string(got.Results[1].Lyrics.Data), "far away") {
		t.Fatalf("after settling = %+v", got)
	}
	if calls := e.upstream.takeCalls(); calls["/get"] != 1 {
		t.Errorf("upstream calls = %v, want one lookup", calls)
	}
}

// Metadata brings the cover along, so asking for both is one provider lookup;
// each lookup still spends the client's upstream budget.
func TestBatchCoverReusesMetadataAndChargesBudget(t *testing.T) {
	e := newTestEnv(t, map[string]string{
		"METADATA_FALLBACK_ENABLED": "true",
		"COVER_FALLBACK_ENABLED":    "true",
		"FALLBACK_PER_MIN":          "1",
	})
	e.upstream.handle("/search", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"resultCount": 1, "results": []map[string]any{{
			"trackName": "Song", "artistName": "Band", "collectionName": "LP", "artworkUrl100": "https://img.example/100x100bb.jpg",
		}}})
	})
	body := `{"include":["metadata","cover"],"tracks":[{"track_name":"Song","artist_name":"Band"}]}`
	postBatch(t, e.handler, body)
	e.settle(t)
	_, got := postBatch(t, e.handler, body)
	if got.Pending != 0 || got.Results[0].Metadata.Status != "ok" || got.Results[0].Cover.Status != "ok" {
		t.Fatalf("batch = %+v / %+v", got.Results[0].Metadata, got.Results[0].Cover)
	}
	if hits := e.upstream.hits.Load(); hits != 1 {
		t.Errorf("upstream hits = %d, want 1", hits)
	}
	_, got = postBatch(t, e.handler, `{"tracks":[{"track_name":"Other","artist_name":"Band"}]}`)
	if part := got.Results[0].Metadata; part.Status != "rate_limited" || part.RetryAfter == 0 {
		t.Errorf("over the upstream budget = %+v, want rate_limited", part)
	}
}
