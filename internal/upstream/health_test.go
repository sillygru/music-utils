package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHealthRecordStatus(t *testing.T) {
	now := time.Now()
	r := &healthRecord{}
	if got := r.snapshot("x", now); got.Status != "idle" || got.SuccessRate != nil {
		t.Fatalf("new record = %+v", got)
	}
	for range 9 {
		r.add(now, 100*time.Millisecond, "")
	}
	r.add(now, 0, "timeout")
	if got := r.snapshot("x", now); got.Status != "ok" || got.Requests != 10 || got.AverageMs != 100 || got.Errors["timeout"] != 1 {
		t.Fatalf("90%% success = %+v", got)
	}
	r.add(now, 0, "HTTP 403")
	if got := r.snapshot("x", now); got.Status != "degraded" || got.LastError != "HTTP 403" {
		t.Fatalf("under 90%% = %+v", got)
	}
	r.add(now, 0, "HTTP 403")
	if got := r.snapshot("x", now); got.Status != "down" {
		t.Fatalf("three failures in a row = %+v", got)
	}
	if got := r.snapshot("x", now.Add(2*time.Hour)); got.Status != "idle" || got.Requests != 0 || got.LastFailure == nil {
		t.Fatalf("after the window = %+v", got)
	}
}

func TestTransportClassifiesAnswers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			http.NotFound(w, r)
		case "/broken":
			w.WriteHeader(http.StatusBadGateway)
		case "/slow":
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: Transport("classify-test", nil), Timeout: 100 * time.Millisecond}
	for _, path := range []string{"/", "/missing", "/broken", "/slow"} {
		if response, err := client.Get(server.URL + path); err == nil {
			response.Body.Close()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if _, err := client.Do(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled request: %v", err)
	}
	for _, health := range HealthSnapshot() {
		if health.Name != "classify-test" {
			continue
		}
		if health.Requests != 4 || *health.SuccessRate != 0.5 || health.Errors["HTTP 502"] != 1 || health.Errors["timeout"] != 1 {
			t.Fatalf("health = %+v", health)
		}
		return
	}
	t.Fatal("provider not listed")
}
