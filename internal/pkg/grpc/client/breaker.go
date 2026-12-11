package client

import (
	"sync"
	"sync/atomic"
	"time"
)

type circuitState uint8

const (
	circuitClosed circuitState = iota
	circuitOpen
	circuitHalfOpen
)

const (
	stateBits = 2
	stateMask = (1 << stateBits) - 1
	// breakerRejected cannot collide with packStateGen because state is in [0, 2].
	breakerRejected = ^uint64(0)
)

func packStateGen(state circuitState, generation uint64) uint64 {
	return (generation << stateBits) | uint64(state)
}

// circuitBreaker is a tri-state breaker that lets callers report a neutral
// outcome. Cancellations and application-level errors say nothing about
// upstream health, so they neither count toward opening the circuit nor
// satisfy a half-open probe.
type circuitBreaker struct {
	stateGen atomic.Uint64
	openedAt atomic.Int64
	epoch    time.Time
	timeout  time.Duration

	mu               sync.Mutex
	errorThreshold   int
	successThreshold int
	state            circuitState
	generation       uint64
	errors           int
	successes        int
	lastErrorNano    int64
}

func newCircuitBreaker(errorThreshold, successThreshold int, timeout time.Duration) *circuitBreaker {
	return &circuitBreaker{
		epoch:            time.Now(),
		errorThreshold:   errorThreshold,
		successThreshold: successThreshold,
		timeout:          timeout,
	}
}

// GetState returns the current state. Callers must not mutate the result.
func (b *circuitBreaker) GetState() circuitState {
	return circuitState(b.stateGen.Load() & stateMask)
}

// Run executes work unless the circuit is open. A result for which neutral
// returns true is returned unchanged without changing the circuit state.
func (b *circuitBreaker) Run(work func() error, neutral func(error) bool) error {
	sg := b.allow()
	if sg == breakerRejected {
		return breakerOpenError()
	}

	err := work()
	b.finish(sg, err, neutral)
	return err
}

func (b *circuitBreaker) allow() uint64 {
	sg := b.stateGen.Load()
	if sg&stateMask == uint64(circuitOpen) {
		return b.tryEnterOpen(sg)
	}
	return sg
}

func (b *circuitBreaker) tryEnterOpen(sg uint64) uint64 {
	opened := b.openedAt.Load()
	// Confirm stateGen still matches sg after loading openedAt so a caller cannot
	// reject using a newer generation's timestamp before that generation's Open
	// state is published. Comparing elapsed time avoids timeout addition overflow.
	if b.stateGen.Load() == sg && int64(time.Since(b.epoch))-opened < int64(b.timeout) {
		return breakerRejected
	}

	b.mu.Lock()
	if b.state == circuitOpen {
		if int64(time.Since(b.epoch))-b.lastErrorNano < int64(b.timeout) {
			b.mu.Unlock()
			return breakerRejected
		}
		// The open timeout elapsed; allow a fresh probe.
		b.state = circuitHalfOpen
		b.errors = 0
		b.successes = 0
		b.stateGen.Store(packStateGen(circuitHalfOpen, b.generation))
	}
	curSG := packStateGen(b.state, b.generation)
	b.mu.Unlock()
	return curSG
}

func (b *circuitBreaker) finish(sg uint64, err error, neutral func(error) bool) {
	// A success admitted while closed cannot change the breaker, so the common
	// path can skip neutral evaluation and locking.
	if err == nil && sg&stateMask == uint64(circuitClosed) {
		return
	}
	b.recordOutcome(sg>>stateBits, err, neutral)
}

func (b *circuitBreaker) recordOutcome(generation uint64, err error, neutral func(error) bool) {
	if err != nil && neutral(err) {
		return
	}
	b.record(generation, err)
}

func (b *circuitBreaker) record(generation uint64, err error) {
	sg := b.stateGen.Load()
	if generation != sg>>stateBits {
		return
	}
	if err == nil && sg&stateMask != uint64(circuitHalfOpen) {
		return
	}

	b.mu.Lock()

	// A result from before the circuit tripped says nothing about the new
	// generation, even when it arrives during a half-open probe.
	if generation != b.generation {
		b.mu.Unlock()
		return
	}

	if err == nil {
		if b.state == circuitHalfOpen {
			b.successes++
			if b.successes >= b.successThreshold {
				b.state = circuitClosed
				b.errors = 0
				b.successes = 0
				b.stateGen.Store(packStateGen(circuitClosed, b.generation))
			}
		}
		b.mu.Unlock()
		return
	}

	// Match the previous breaker's rolling window: errors older than the
	// timeout no longer count toward the threshold.
	now := int64(time.Since(b.epoch))
	if b.errors > 0 && now-b.lastErrorNano >= int64(b.timeout) {
		b.errors = 0
	}

	switch b.state {
	case circuitClosed:
		b.errors++
		b.lastErrorNano = now
		if b.errors >= b.errorThreshold {
			b.openAt(now)
		}
	case circuitHalfOpen:
		b.openAt(now)
	case circuitOpen:
		// Another caller opened the circuit while this work was in flight, so
		// this result is stale and must not change the state.
	}
	b.mu.Unlock()
}

func (b *circuitBreaker) openAt(now int64) {
	b.state = circuitOpen
	// Only opening advances the generation. Closing does not, so a failed probe
	// that lands after another probe closed the circuit still counts.
	b.generation++
	b.errors = 0
	b.successes = 0
	b.lastErrorNano = now
	b.openedAt.Store(now)
	b.stateGen.Store(packStateGen(circuitOpen, b.generation))
}
