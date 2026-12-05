package tui

import (
	"context"
	"errors"
	"testing"
)

// TestRunnerWaitsForTheRun pins the ordering that Run relies on: after the run
// is cancelled, wait returns only once the run function has finished, so the
// engine's teardown (it kills the step's process group after its context
// fires) is done before the process may exit.
func TestRunnerWaitsForTheRun(t *testing.T) {
	var r runner
	started := make(chan struct{})
	unwind := make(chan struct{})
	finished := make(chan struct{})
	run := func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		// Stands in for the engine's teardown, which is synchronous.
		<-unwind
		close(finished)
		return ctx.Err()
	}

	cmd := r.start(context.Background(), run)
	<-started
	r.stop()

	// The run is cancelled but still unwinding: wait must not return yet.
	select {
	case <-finished:
		t.Fatal("the run finished before its teardown was allowed to")
	default:
	}
	close(unwind)
	r.wait()
	select {
	case <-finished:
	default:
		t.Fatal("wait returned before the run finished")
	}

	msg, ok := cmd().(runDoneMsg)
	if !ok {
		t.Fatalf("the command returned %T, not runDoneMsg", msg)
	}
	if !errors.Is(msg.err, context.Canceled) {
		t.Errorf("the run ended with %v, want context.Canceled", msg.err)
	}
}

// A TUI that never started a run has nothing to wait for.
func TestRunnerWaitWithoutARun(t *testing.T) {
	var r runner
	r.stop()
	r.wait()
}
