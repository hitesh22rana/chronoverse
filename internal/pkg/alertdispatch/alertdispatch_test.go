//nolint:testpackage // Tests dispatcher internals.
package alertdispatch

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestDispatchHungAttemptDoesNotBlockCallerAndSaturationDrops(t *testing.T) {
	d := New(1, 50*time.Millisecond)
	release := make(chan struct{})
	started := make(chan struct{})
	var timedOut atomic.Bool
	if !d.Dispatch(context.Background(), func(ctx context.Context) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			timedOut.Store(true)
		}
	}) {
		t.Fatal("first dispatch dropped")
	}
	<-started
	// Caller proceeds while the attempt hangs; saturation drops.
	if d.Dispatch(context.Background(), func(context.Context) {}) {
		t.Fatal("saturated dispatch accepted")
	}
	d.Wait()
	if !timedOut.Load() {
		t.Fatal("hung attempt was not bounded by timeout")
	}
	close(release)
	// Slot freed after completion.
	done := make(chan struct{})
	if !d.Dispatch(context.Background(), func(context.Context) { close(done) }) {
		t.Fatal("dispatch after completion dropped")
	}
	d.Wait()
	select {
	case <-done:
	default:
		t.Fatal("second attempt did not run")
	}
}

// TestDispatchFromMultipleSynctestBubbles is the regression for the CI
// fatal: a shared WaitGroup's Add from multiple synctest bubbles (and
// Add racing Wait) crashes the test binary. The mutex/idle-channel
// design must tolerate concurrent dispatch and Wait from separate
// bubbles sharing one dispatcher.
func TestDispatchFromMultipleSynctestBubbles(t *testing.T) {
	d := New(4, time.Second)
	var ran atomic.Int32
	for range 3 {
		synctest.Test(t, func(t *testing.T) {
			if !d.Dispatch(context.Background(), func(context.Context) { ran.Add(1) }) {
				t.Fatal("dispatch dropped")
			}
			synctest.Wait()
		})
	}
	d.Wait()
	if got := ran.Load(); got != 3 {
		t.Fatalf("ran = %d, want 3", got)
	}
	// Wait with nothing in flight returns immediately.
	d.Wait()
}
