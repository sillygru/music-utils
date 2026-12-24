package upstream

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	// HealthWindowMinutes is how far back provider health looks. It is short
	// enough that a provider that broke this morning is not hidden behind a
	// week of good answers.
	HealthWindowMinutes = 60

	healthDownAfter      = 3
	healthDegradedBelow  = 0.9
	healthStatusOK       = "ok"
	healthStatusDegraded = "degraded"
	healthStatusDown     = "down"
	healthStatusIdle     = "idle"
)

// Health is one provider's recent behaviour, as seen by this process.
type Health struct {
	Name string `json:"name"`
	// Status is ok, degraded (under 90% success), down (the last three requests
	// all failed), or idle (no requests inside the window).
	Status   string `json:"status"`
	Requests int    `json:"requests"`
	// SuccessRate is 0 to 1, and nil when idle. A 404 is a success: the
	// provider answered that it does not have the song.
	SuccessRate *float64       `json:"successRate,omitempty"`
	AverageMs   int64          `json:"averageMs,omitempty"`
	Errors      map[string]int `json:"errors,omitempty"`
	LastSuccess *time.Time     `json:"lastSuccess,omitempty"`
	LastFailure *time.Time     `json:"lastFailure,omitempty"`
	LastError   string         `json:"lastError,omitempty"`
}

type healthBucket struct {
	minute  int64
	ok      int
	latency time.Duration
	errors  map[string]int
}

type healthRecord struct {
	mu          sync.Mutex
	buckets     [HealthWindowMinutes]healthBucket
	failStreak  int
	lastSuccess time.Time
	lastFailure time.Time
	lastError   string
}

var (
	healthMu      sync.Mutex
	healthRecords = map[string]*healthRecord{}
)

// Transport wraps base so every request through it counts toward the named
// provider's health. A nil base means http.DefaultTransport. Clients sharing a
// name share one record, which is right when they talk to the same service.
func Transport(name string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	healthMu.Lock()
	defer healthMu.Unlock()
	record, ok := healthRecords[name]
	if !ok {
		record = &healthRecord{}
		healthRecords[name] = record
	}
	return &healthTransport{base: base, record: record}
}

type healthTransport struct {
	base   http.RoundTripper
	record *healthRecord
}

func (t *healthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	started := time.Now()
	response, err := t.base.RoundTrip(req)
	now := time.Now()
	failure := failureKind(response, err)
	if err != nil {
		// http.Client enforces its timeout as a deadline on the request, but
		// what comes back when it passes is not reliably a deadline error.
		if deadline, ok := req.Context().Deadline(); ok && !now.Before(deadline) {
			failure = "timeout"
		} else if errors.Is(err, context.Canceled) {
			// This side gave up, which says nothing about the provider.
			return response, err
		}
	}
	t.record.add(now, now.Sub(started), failure)
	return response, err
}

// failureKind names what went wrong, or returns "" for an answer. It never
// includes the error text, which can carry a request URL and its credentials.
func failureKind(response *http.Response, err error) string {
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() {
			return "timeout"
		}
		return "connection failed"
	}
	if response.StatusCode < http.StatusBadRequest || response.StatusCode == http.StatusNotFound {
		return ""
	}
	return fmt.Sprintf("HTTP %d", response.StatusCode)
}

func (r *healthRecord) add(now time.Time, latency time.Duration, failure string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	minute := now.Unix() / 60
	bucket := &r.buckets[minute%HealthWindowMinutes]
	if bucket.minute != minute {
		*bucket = healthBucket{minute: minute}
	}
	if failure == "" {
		bucket.ok++
		bucket.latency += latency
		r.failStreak = 0
		r.lastSuccess = now
		return
	}
	if bucket.errors == nil {
		bucket.errors = map[string]int{}
	}
	bucket.errors[failure]++
	r.failStreak++
	r.lastFailure, r.lastError = now, failure
}

func (r *healthRecord) snapshot(name string, now time.Time) Health {
	r.mu.Lock()
	defer r.mu.Unlock()
	health := Health{Name: name, Status: healthStatusIdle, LastError: r.lastError}
	if !r.lastSuccess.IsZero() {
		at := r.lastSuccess.UTC().Truncate(time.Second)
		health.LastSuccess = &at
	}
	if !r.lastFailure.IsZero() {
		at := r.lastFailure.UTC().Truncate(time.Second)
		health.LastFailure = &at
	}
	oldest := now.Unix()/60 - HealthWindowMinutes + 1
	ok, failed := 0, 0
	var latency time.Duration
	for _, bucket := range r.buckets {
		if bucket.minute < oldest {
			continue
		}
		ok += bucket.ok
		latency += bucket.latency
		for kind, count := range bucket.errors {
			if health.Errors == nil {
				health.Errors = map[string]int{}
			}
			health.Errors[kind] += count
			failed += count
		}
	}
	health.Requests = ok + failed
	if health.Requests == 0 {
		return health
	}
	rate := float64(ok) / float64(health.Requests)
	health.SuccessRate = &rate
	if ok > 0 {
		health.AverageMs = (latency / time.Duration(ok)).Milliseconds()
	}
	switch {
	case r.failStreak >= healthDownAfter:
		health.Status = healthStatusDown
	case rate < healthDegradedBelow:
		health.Status = healthStatusDegraded
	default:
		health.Status = healthStatusOK
	}
	return health
}

// HealthSnapshot reports every provider that has a client, sorted by name.
func HealthSnapshot() []Health {
	healthMu.Lock()
	records := maps.Clone(healthRecords)
	healthMu.Unlock()
	now := time.Now()
	result := make([]Health, 0, len(records))
	for name, record := range records {
		result = append(result, record.snapshot(name, now))
	}
	slices.SortFunc(result, func(a, b Health) int { return cmp.Compare(a.Name, b.Name) })
	return result
}
