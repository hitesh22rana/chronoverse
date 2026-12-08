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
