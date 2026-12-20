package httpserver

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"
)

// background owns the goroutines the server starts on a request's behalf but
// detached from it, such as an upstream fan-out that keeps filling the cache
// after the response has been sent.
//
// Every such goroutine runs under one server-lifetime context, so shutdown can
// cancel the work and wait for it before the databases it writes to are
// closed, and a panic in one of them is logged instead of taking down the
// process (net/http only recovers panics on request goroutines).
type background struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newBackground() *background {
	ctx, cancel := context.WithCancel(context.Background())
	return &background{ctx: ctx, cancel: cancel}
}

// Go runs fn in a new goroutine with a context that ends after timeout or when
// the server shuts down, whichever comes first.
func (b *background) Go(name string, timeout time.Duration, fn func(ctx context.Context)) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer logPanic(name)
		ctx, cancel := context.WithTimeout(b.ctx, timeout)
		defer cancel()
		fn(ctx)
	}()
}

// Stop cancels all background work and waits up to grace for it to return.
// It reports whether everything finished in time.
func (b *background) Stop(grace time.Duration) bool {
	b.cancel()
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(grace):
		return false
	}
}

// logPanic recovers a panic in the calling goroutine and logs it with a stack
// trace. It must be deferred directly: defer logPanic("what was running").
func logPanic(name string) {
	if recovered := recover(); recovered != nil {
		slog.Error("recovered panic in background goroutine",
			"goroutine", name,
			"panic", fmt.Sprint(recovered),
			"stack", string(debug.Stack()))
	}
}
