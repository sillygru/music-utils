package httpserver

import (
	"context"
	"sync"
	"time"

	"github.com/sillygru/music-utils/internal/db"
)

const lyricsResponseWait = 3 * time.Second

// lyricsLookupResult is the normalized result shared by all synchronous and
// background lyrics providers. A result may contain ordinary lyrics, a rich
// variant, or both.
type lyricsLookupResult struct {
	track  *db.Track
	lyrics *db.Lyrics
	rich   *db.RichLyrics

	err      error
	status   int
	retry    int
	upstream time.Duration
}

func (r lyricsLookupResult) usable() bool {
	return r.track != nil && ((r.lyrics != nil && lyricsAvailable(r.lyrics)) || r.rich != nil)
}

func (r lyricsLookupResult) quality() int {
	if r.rich != nil {
		return 3
	}
	if r.lyrics != nil && r.lyrics.SyncedLyrics != "" {
		return 2
	}
	if r.lyrics != nil && (r.lyrics.PlainLyrics != "" || r.lyrics.Instrumental) {
		return 1
	}
	return 0
}

func betterLyricsLookupResult(current, candidate lyricsLookupResult) lyricsLookupResult {
	if !candidate.usable() {
		return current
	}
	if !current.usable() || candidate.quality() > current.quality() {
		return candidate
	}
	// Prefer a result that enriches an existing result with a second variant.
	if current.track == nil || candidate.track == nil {
		return current
	}
	if candidate.track == nil {
		candidate.track = current.track
	}
	if current.lyrics == nil || !lyricsAvailable(current.lyrics) {
		candidate.lyrics = current.lyrics
	}
	if current.rich == nil {
		candidate.rich = current.rich
	}
	return candidate
}

type lyricsLookupJob struct {
	done chan struct{}
	wake chan struct{}

	mu   sync.Mutex
	best lyricsLookupResult
}

func (j *lyricsLookupJob) publish(result lyricsLookupResult) {
	if !result.usable() && result.err == nil {
		return
	}
	j.mu.Lock()
	if result.err != nil && j.best.err == nil {
		j.best.err = result.err
		j.best.status = result.status
		j.best.retry = result.retry
		j.best.upstream = result.upstream
	}
	if !result.usable() {
		j.mu.Unlock()
		select {
		case j.wake <- struct{}{}:
		default:
		}
		return
	}
	previous := j.best
	j.best = betterLyricsLookupResult(j.best, result)
	if j.best.upstream <= 0 {
		j.best.upstream = result.upstream
	}
	changed := j.best.quality() != previous.quality() || j.best.track == nil
	j.mu.Unlock()
	if changed {
		select {
		case j.wake <- struct{}{}:
		default:
		}
	}
}

func (j *lyricsLookupJob) snapshot() lyricsLookupResult {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.best
}

// lyricsLookupGroup guarantees one provider fan-out per canonical key. The
// fan-out runs detached from the request, so provider calls can finish and
// persist after the three-second response window.
type lyricsLookupGroup struct {
	bg   *background
	mu   sync.Mutex
	jobs map[string]*lyricsLookupJob
}

// backgroundJobTimeout bounds one detached upstream fan-out, independently of
// whichever request is waiting on it.
const backgroundJobTimeout = 30 * time.Second

func newLyricsLookupGroup(bg *background) *lyricsLookupGroup {
	return &lyricsLookupGroup{bg: bg, jobs: make(map[string]*lyricsLookupJob)}
}

func (g *lyricsLookupGroup) lookup(ctx context.Context, key string, start func(context.Context, func(lyricsLookupResult))) lyricsLookupResult {
	g.mu.Lock()
	job, exists := g.jobs[key]
	if !exists {
		job = &lyricsLookupJob{done: make(chan struct{}), wake: make(chan struct{}, 1)}
		g.jobs[key] = job
		g.bg.Go("lyrics lookup", backgroundJobTimeout, func(ctx context.Context) {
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

	if batchLookupFrom(ctx) != nil {
		// Nobody is holding a connection open for a batch lookup, so it takes
		// the best of every provider instead of the first within the window.
		select {
		case <-job.done:
		case <-ctx.Done():
		}
		return job.snapshot()
	}

	timer := time.NewTimer(lyricsResponseWait)
	defer timer.Stop()
	for {
		if result := job.snapshot(); result.usable() {
			return result
		}
		select {
		case <-job.wake:
		case <-job.done:
			return job.snapshot()
		case <-timer.C:
			return job.snapshot()
		case <-ctx.Done():
			return job.snapshot()
		}
	}
}
