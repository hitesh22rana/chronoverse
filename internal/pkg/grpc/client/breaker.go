package client

import (
	"sync"
	"time"
)

type circuitState uint8

const (
	circuitClosed circuitState = iota
	circuitOpen
	circuitHalfOpen
)

// circuitBreaker is a tri-state breaker that lets callers report a neutral
// outcome. Cancellations and application-level errors say nothing about
// upstream health, so they neither count toward opening the circuit nor
// satisfy a half-open probe.
type circuitBreaker struct {
	mu               sync.Mutex
	errorThreshold   int
	successThreshold int
	timeout          time.Duration
	state            circuitState
	generation       uint64
	errors           int
	successes        int
	lastError        time.Time
}

func newCircuitBreaker(errorThreshold, successThreshold int, timeout time.Duration) *circuitBreaker {
	return &circuitBreaker{
		errorThreshold:   errorThreshold,
		successThreshold: successThreshold,
		timeout:          timeout,
	}
}

// GetState returns the current state. Callers must not mutate the result.
func (b *circuitBreaker) GetState() circuitState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Run executes work unless the circuit is open. A result for which neutral
// returns true is returned unchanged without changing the circuit state.
func (b *circuitBreaker) Run(work func() error, neutral func(error) bool) error {
	b.mu.Lock()
	if b.state == circuitOpen {
		if time.Since(b.lastError) < b.timeout {
			b.mu.Unlock()
			return breakerOpenError()
		}
		// The open timeout elapsed; allow a fresh probe.
		b.state = circuitHalfOpen
		b.errors = 0
		b.successes = 0
	}
	state := b.state
	generation := b.generation
	b.mu.Unlock()

	err := work()
	if err != nil && neutral(err) {
		return err
	}
	// A success admitted while closed cannot change the breaker, so the common
	// path can skip the lock.
	if err == nil && state == circuitClosed {
		return err
	}

	b.record(generation, err)
	return err
}

func (b *circuitBreaker) record(generation uint64, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// A result from before the circuit tripped says nothing about the new
	// generation, even when it arrives during a half-open probe.
	if generation != b.generation {
		return
	}

	if err == nil {
		if b.state == circuitHalfOpen {
			b.successes++
			if b.successes >= b.successThreshold {
				b.state = circuitClosed
				b.errors = 0
				b.successes = 0
			}
		}
		return
	}

	// Match the previous breaker's rolling window: errors older than the
	// timeout no longer count toward the threshold.
	if b.errors > 0 && time.Since(b.lastError) >= b.timeout {
		b.errors = 0
	}

	switch b.state {
	case circuitClosed:
		b.errors++
		b.lastError = time.Now()
		if b.errors >= b.errorThreshold {
			b.open()
		}
	case circuitHalfOpen:
		b.open()
	case circuitOpen:
		// Another caller opened the circuit while this work was in flight, so
		// this result is stale and must not change the state.
	}
}

func (b *circuitBreaker) open() {
	b.state = circuitOpen
	b.generation++
	b.errors = 0
	b.successes = 0
	b.lastError = time.Now()
}
