package client //nolint:testpackage // Tests the private breaker policy directly.

import (
	"errors"
	"testing"
	"time"
)

func TestCircuitBreakerExpiresStaleErrors(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(2, 1, time.Millisecond)
	cb.record(cb.generation, errors.New("first"))
	time.Sleep(5 * time.Millisecond)
	cb.record(cb.generation, errors.New("second"))

	if got := cb.GetState(); got != circuitClosed {
		t.Fatalf("state = %v, want closed: the first error is outside the rolling window", got)
	}
}

func TestCircuitBreakerReopensWhenProbeFails(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, time.Millisecond)
	probe := func() error { return errors.New("upstream failure") }

	if err := cb.Run(probe, func(error) bool { return false }); err == nil {
		t.Fatal("first run error = nil, want failure")
	}
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state = %v, want open", got)
	}

	time.Sleep(5 * time.Millisecond)
	if err := cb.Run(probe, func(error) bool { return false }); err == nil {
		t.Fatal("probe error = nil, want failure")
	}
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state after failed probe = %v, want open", got)
	}
}

func TestCircuitBreakerIgnoresSuccessFromBeforeTrip(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 2, time.Millisecond)
	counted := func(error) bool { return false }
	started := make(chan struct{})
	release := make(chan struct{})
	old := make(chan error, 1)

	// Admit the old call while the circuit is closed, then hold it in flight.
	go func() {
		old <- cb.Run(func() error {
			close(started)
			<-release
			return nil
		}, counted)
	}()
	<-started
	if err := cb.Run(func() error { return errors.New("trip") }, counted); err == nil {
		t.Fatal("trip error = nil, want failure")
	}
	time.Sleep(5 * time.Millisecond)

	if err := cb.Run(func() error { return nil }, func(error) bool { return false }); err != nil {
		t.Fatalf("fresh probe error = %v", err)
	}
	if got := cb.GetState(); got != circuitHalfOpen {
		t.Fatalf("state after fresh probe = %v, want half-open", got)
	}

	// The old call finishes after the trip; its success cannot satisfy the
	// other recovery probe.
	close(release)
	if err := <-old; err != nil {
		t.Fatalf("old call error = %v", err)
	}
	if got := cb.GetState(); got != circuitHalfOpen {
		t.Fatalf("state after stale success = %v, want half-open", got)
	}
}

func TestCircuitBreakerIgnoresResultsAfterAnotherCallerOpens(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, time.Hour)
	cb.record(cb.generation, errors.New("first"))
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state = %v, want open", got)
	}

	// The circuit opened while this call was in flight; its result is stale.
	cb.record(0, errors.New("late"))
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state = %v, want open", got)
	}
}
