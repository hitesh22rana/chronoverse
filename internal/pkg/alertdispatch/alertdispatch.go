// Package alertdispatch runs best-effort notification attempts off the
// scheduling critical path: bounded concurrency, a per-attempt timeout,
// and drop-and-report when saturated, so a slow or hung notifications
// service can never delay workflow scheduling or job execution.
package alertdispatch

import (
	"context"
	"sync"
	"time"
)

// Dispatcher bounds concurrent best-effort alert attempts.
type Dispatcher struct {
	slots   chan struct{}
	timeout time.Duration

	// In-flight tracking without a WaitGroup: a shared WaitGroup's Add
	// from multiple synctest bubbles (parallel tests sharing a
	// dispatcher) is a fatal error, and Add racing Wait is misuse.
	// A mutex-guarded count plus an idle channel closed at zero has
	// neither restriction.
	mu       sync.Mutex
	inflight int
	idle     chan struct{}
}

// New creates a dispatcher allowing capacity concurrent attempts, each
// bounded by timeout.
func New(capacity int, timeout time.Duration) *Dispatcher {
	return &Dispatcher{slots: make(chan struct{}, capacity), timeout: timeout}
}

// Dispatch starts fn in the background with a detached, timeout-bounded
// context (values such as auth and logger are preserved; caller
// cancellation is not). It reports false without starting fn when every
// slot is busy: the caller logs the dropped best-effort attempt.
func (d *Dispatcher) Dispatch(ctx context.Context, fn func(context.Context)) bool {
	select {
	case d.slots <- struct{}{}:
	default:
		return false
	}
	d.mu.Lock()
	if d.inflight == 0 {
		d.idle = make(chan struct{})
	}
	d.inflight++
	d.mu.Unlock()
	go func() {
		defer func() {
			<-d.slots
			d.mu.Lock()
			d.inflight--
			if d.inflight == 0 {
				close(d.idle)
			}
			d.mu.Unlock()
		}()
		attemptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.timeout)
		defer cancel()
		fn(attemptCtx)
	}()
	return true
}

// Wait blocks until every dispatched attempt finishes. Tests use it to
// observe asynchronous delivery deterministically.
func (d *Dispatcher) Wait() {
	d.mu.Lock()
	if d.inflight == 0 {
		d.mu.Unlock()
		return
	}
	idle := d.idle
	d.mu.Unlock()
	<-idle
}
