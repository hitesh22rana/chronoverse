package client //nolint:testpackage // Tests the private breaker policy directly.

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

func TestCircuitBreakerConcurrentTransitions(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(3, 2, time.Millisecond)
	errFail := errors.New("upstream failure")
	errNeutral := errors.New("neutral failure")
	neutral := func(err error) bool { return errors.Is(err, errNeutral) }

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				var wantErr error
				switch (id + i) % 10 {
				case 0:
					wantErr = errFail
				case 1:
					wantErr = errNeutral
				}
				err := cb.Run(func() error {
					return wantErr
				}, neutral)
				if err != nil && !errors.Is(err, wantErr) && status.Code(err) != codes.Unavailable {
					t.Errorf("unexpected Run error: %v", err)
				}

				switch state := cb.GetState(); state {
				case circuitClosed, circuitOpen, circuitHalfOpen:
				default:
					t.Errorf("unexpected circuit state: %v", state)
				}
			}
		}(g)
	}
	wg.Wait()

	// After the open timeout elapses, consecutive healthy calls recover to closed.
	time.Sleep(5 * time.Millisecond)
	for range 2 {
		if err := cb.Run(func() error { return nil }, neutral); err != nil {
			t.Fatalf("recovery run error = %v", err)
		}
	}
	if got := cb.GetState(); got != circuitClosed {
		t.Fatalf("state after recovery = %v, want closed", got)
	}
}

func TestCircuitBreakerCountsFailureAfterRecovery(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, time.Millisecond)
	counted := func(error) bool { return false }
	started := make(chan struct{})
	release := make(chan struct{})
	probe := make(chan error, 1)

	if err := cb.Run(func() error { return errors.New("trip") }, counted); err == nil {
		t.Fatal("trip error = nil, want failure")
	}
	time.Sleep(5 * time.Millisecond)

	// Admit a half-open probe, then let another probe close the circuit first.
	go func() {
		probe <- cb.Run(func() error {
			close(started)
			<-release
			return errors.New("late failure")
		}, counted)
	}()
	<-started
	if err := cb.Run(func() error { return nil }, counted); err != nil {
		t.Fatalf("recovery error = %v", err)
	}
	if got := cb.GetState(); got != circuitClosed {
		t.Fatalf("state after recovery = %v, want closed", got)
	}

	close(release)
	if err := <-probe; err == nil {
		t.Fatal("probe error = nil, want failure")
	}
	// Closing does not advance the generation, so the late failure still counts
	// and reopens the circuit.
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state after late failure = %v, want open", got)
	}
}

func TestCircuitBreakerIgnoresSuccessAfterRecovery(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, time.Millisecond)
	counted := func(error) bool { return false }
	started := make(chan struct{})
	release := make(chan struct{})
	probe := make(chan error, 1)

	if err := cb.Run(func() error { return errors.New("trip") }, counted); err == nil {
		t.Fatal("trip error = nil, want failure")
	}
	time.Sleep(5 * time.Millisecond)

	// Admit a half-open probe, then let another probe close the circuit first.
	go func() {
		probe <- cb.Run(func() error {
			close(started)
			<-release
			return nil
		}, counted)
	}()
	<-started
	if err := cb.Run(func() error { return nil }, counted); err != nil {
		t.Fatalf("recovery error = %v", err)
	}
	if got := cb.GetState(); got != circuitClosed {
		t.Fatalf("state after recovery = %v, want closed", got)
	}

	close(release)
	if err := <-probe; err != nil {
		t.Fatalf("probe error = %v, want nil", err)
	}
	// The late success was admitted half-open but lands in the closed state, so
	// it must not count toward anything.
	if got := cb.GetState(); got != circuitClosed {
		t.Fatalf("state after late success = %v, want closed", got)
	}
	if cb.successes != 0 {
		t.Fatalf("successes = %d, want 0: late success counted after recovery", cb.successes)
	}
}

func TestCircuitBreakerDiscardsResultTrippedWhileWaitingForLock(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, time.Hour)
	started := make(chan struct{})
	done := make(chan struct{})

	// Hold the breaker lock so the recording goroutine passes the generation
	// precheck and then blocks acquiring the lock.
	cb.mu.Lock()
	go func() {
		defer close(done)
		close(started)
		cb.record(0, errors.New("late failure"))
	}()
	<-started
	time.Sleep(25 * time.Millisecond)

	// Simulate a tripper completing openAt while the result waits for the lock.
	cb.state = circuitOpen
	cb.generation++
	cb.errors = 0
	cb.successes = 0
	now := int64(time.Since(cb.epoch))
	cb.lastErrorNano = now
	cb.openedAt.Store(now)
	cb.stateGen.Store(packStateGen(circuitOpen, cb.generation))
	cb.mu.Unlock()

	<-done
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state after discarded result = %v, want open", got)
	}
	if cb.errors != 0 {
		t.Fatalf("errors = %d, want 0: result from before the trip was counted", cb.errors)
	}
}

func TestCircuitBreakerRejectsUnderLockForFreshGeneration(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, time.Millisecond)
	counted := func(error) bool { return false }

	if err := cb.Run(func() error { return errors.New("trip") }, counted); err == nil {
		t.Fatal("trip error = nil, want failure")
	}
	staleOpenSG := cb.stateGen.Load()

	// Cycle into half-open with a real admission, then simulate a fresh openAt
	// that has published openedAt and the locked state but not stateGen yet. A
	// caller still holding the stale open stateGen must be rejected by the lock
	// path using the fresh generation's cooldown, not admitted.
	time.Sleep(5 * time.Millisecond)
	if got := cb.allow(); got == breakerRejected || circuitState(got&stateMask) != circuitHalfOpen {
		t.Fatalf("allow() = %v, want half-open admission", got)
	}
	cb.timeout = time.Hour
	now := int64(time.Since(cb.epoch))
	cb.mu.Lock()
	cb.state = circuitOpen
	cb.generation++
	cb.errors = 0
	cb.successes = 0
	cb.lastErrorNano = now
	cb.openedAt.Store(now)
	cb.mu.Unlock()

	if got := cb.tryEnterOpen(staleOpenSG); got != breakerRejected {
		t.Fatalf("tryEnterOpen(staleSG) = %v, want rejection for the fresh generation", got)
	}
}

func TestCircuitBreakerMaxTimeoutDoesNotOverflow(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, time.Duration(math.MaxInt64))
	time.Sleep(time.Millisecond)

	if err := cb.Run(func() error { return errors.New("trip") }, func(error) bool { return false }); err == nil {
		t.Fatal("trip error = nil, want failure")
	}
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state = %v, want open", got)
	}

	called := false
	err := cb.Run(func() error {
		called = true
		return nil
	}, func(error) bool { return false })
	if called {
		t.Fatal("work ran while circuit should remain open for max timeout")
	}
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("error = %v, want Unavailable", err)
	}
	if got := cb.GetState(); got != circuitOpen {
		t.Fatalf("state = %v, want open", got)
	}
}

func TestCircuitBreakerDoesNotRejectWithNewerGenerationDeadline(t *testing.T) {
	t.Parallel()
	cb := newCircuitBreaker(1, 1, 20*time.Millisecond)
	if err := cb.Run(func() error { return errors.New("trip") }, func(error) bool { return false }); err == nil {
		t.Fatal("trip error = nil, want failure")
	}
	staleOpenSG := cb.stateGen.Load()

	// Advance past the initial open timeout and enter half-open.
	time.Sleep(25 * time.Millisecond)
	if got := cb.allow(); got == breakerRejected || circuitState(got&stateMask) != circuitHalfOpen {
		t.Fatalf("allow() = %v (state=%v), want half-open", got, circuitState(got&stateMask))
	}

	// Simulate another caller inside openAt publishing a fresh openedAt timestamp
	// before publishing the new open stateGen. A stale caller with staleOpenSG
	// must not reject with the unpublished generation's deadline while stateGen
	// is still half-open.
	cb.openedAt.Store(int64(time.Since(cb.epoch)))
	if got := cb.tryEnterOpen(staleOpenSG); got == breakerRejected {
		t.Fatal("tryEnterOpen rejected with stale open stateGen using newer openedAt")
	}
}
