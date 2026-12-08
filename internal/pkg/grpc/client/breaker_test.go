package client //nolint:testpackage // Tests the private breaker policy directly.

import (
	"errors"
	"testing"
	"time"
)

func TestCircuitBreakerExpiresStaleErrors(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(2, 1, time.Millisecond)
	cb.record(errors.New("first"))
	time.Sleep(5 * time.Millisecond)
	cb.record(errors.New("second"))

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

func TestCircuitBreakerIgnoresResultsAfterAnotherCallerOpens(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, time.Hour)
	cb.record(errors.New("first"))
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state = %v, want open", got)
	}

	// The circuit opened while this call was in flight; its result is stale.
	cb.record(errors.New("late"))
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state = %v, want open", got)
	}
}
