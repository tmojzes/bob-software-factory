package engine

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// TestStepEventsReachTheBus pins the engine's fan-out: a step's request
// carries a bus, and every event the runner emits through it reaches the
// engine's sink with the job and agent that produced it.
func TestStepEventsReachTheBus(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("watch it")
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	h.Job.Stage, h.Job.CostBudget = job.Building, 1000
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}

	events := []runtime.Event{
		{Kind: "model", Text: "thinking"},
		{Kind: "tool-call", Text: "bash", ToolCall: runtime.ToolCall{ID: "call_1", Name: "bash", Arguments: `{"command":"true"}`}},
		{Kind: "tool-result", Text: "ok", ToolCall: runtime.ToolCall{ID: "call_1", Name: "bash"}},
		{Kind: "final", Text: "done"},
	}
	e := &Engine{Store: store, Out: io.Discard}
	e.Runner = runnerFunc(func(_ context.Context, r runtime.Request) (runtime.Result, error) {
		if r.Bus == nil {
			t.Error("the step has no bus")
			return runtime.Result{Final: "done"}, nil
		}
		if !e.Stepping(j.ID) {
			t.Error("the job is not reported as stepping while its step runs")
		}
		for _, ev := range events {
			r.Bus.Event(ev)
		}
		return runtime.Result{Final: "done", Usage: runtime.Usage{PromptTokens: 1}}, nil
	})

	got := make(chan StepEvent, len(events))
	e.SetBus(func(se StepEvent) { got <- se })
	if _, err := e.runStep(context.Background(), h, runtime.Request{Agent: runtime.Builder}, config.Config{}, 1); err != nil {
		t.Fatalf("runStep: %v", err)
	}
	if e.Stepping(j.ID) {
		t.Error("the job still steps after its step returned")
	}
	for i, want := range events {
		select {
		case se := <-got:
			if se.Job != j.ID || se.Agent != runtime.Builder || se.Event != want {
				t.Errorf("event %d = %+v, want job %d agent %s event %+v", i, se, j.ID, runtime.Builder, want)
			}
		default:
			t.Fatalf("event %d did not reach the bus", i)
		}
	}
}

// TestReviewerStepsGetTheBus pins the other wiring: the reviewers of a round
// run at once through callStep without runStep, and each of their events still
// reaches the sink under its own agent name.
func TestReviewerStepsGetTheBus(t *testing.T) {
	f := newFixture(t)
	f.bobs(works, nil)
	h := f.reviewingJob()

	var mu sync.Mutex
	seen := map[runtime.Agent]int{}
	f.engine.SetBus(func(se StepEvent) {
		mu.Lock()
		seen[se.Agent]++
		mu.Unlock()
	})
	if err := f.engine.reviewStep(f.t.Context(), h, f.config()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"spec", "concurrency", "security"} {
		agent := runtime.Reviewer(name)
		if seen[agent] == 0 {
			t.Errorf("no events reached the bus from %s: %v", agent, seen)
		}
	}
}

// TestBusIsSafeForConcurrentSteps pins that the fan-out can be called from
// the concurrent steps of a reviewer group: every event reaches the sink, and
// the sink sees them from several goroutines.
func TestBusIsSafeForConcurrentSteps(t *testing.T) {
	e := &Engine{}
	var n atomic.Int64
	e.SetBus(func(se StepEvent) { n.Add(1) })
	build := e.stepBus(1, runtime.Builder)
	review := e.stepBus(1, runtime.Reviewer("spec"))
	var wg sync.WaitGroup
	for _, bus := range []runtime.Bus{build, review} {
		wg.Add(1)
		go func(b runtime.Bus) {
			defer wg.Done()
			for range 100 {
				b.Event(runtime.Event{Kind: "model", Text: "x"})
			}
		}(bus)
	}
	wg.Wait()
	if got := n.Load(); got != 200 {
		t.Errorf("the sink saw %d events, want 200", got)
	}
}
