package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/fakegw"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// Steer hands the owner's note to a step that is running: the note is queued
// at once and lands in the conversation at the step's next turn, and a job
// with no step running takes no note.
func TestSteer(t *testing.T) {
	f := newFixture(t)
	const note = "the owner's steer"
	// The manager's first model call is slow, so that the test can steer
	// while the step runs, and the step takes a second turn for the note to
	// land in. The fake matches on the last user message, which is the note
	// in the second turn.
	f.gw.Script(
		fakegw.Rule{Match: askedNext, Responses: []fakegw.Response{{
			ToolCalls: []fakegw.ToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":".factory.yml"}`}},
			Delay:     250 * time.Millisecond,
		}}},
		fakegw.Rule{Match: note, Responses: []fakegw.Response{{Final: onePiece.Final}}},
	)
	h := f.started(planText("T"))
	id := h.Job.ID
	if f.engine.Steer(id, "too early") {
		t.Fatal("Steer on a job with nothing running returned true")
	}

	// Tell the test that the decision has reached the runner: the step's
	// channel is made before that, and its first turn has not ended yet.
	real := f.engine.Runner
	started := make(chan struct{})
	var once sync.Once
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		once.Do(func() { close(started) })
		return real.Run(ctx, r)
	})

	cfg := f.config()
	errc := make(chan error, 1)
	go func() { errc <- f.engine.workingStep(t.Context(), h, cfg) }()
	<-started
	queued := f.engine.Steer(id, note)
	again := f.engine.Steer(id, "a second note")
	err := <-errc

	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if !queued {
		t.Fatal("Steer did not queue the note while the step was running")
	}
	if again {
		t.Error("Steer queued a second note while one was already waiting")
	}
	if got := f.job(id); got.Phase != job.PhaseWork {
		t.Fatalf("job = %+v", got)
	}

	calls := f.gw.Calls()
	if len(calls) < 2 {
		t.Fatalf("%d gateway calls, want at least 2", len(calls))
	}
	if noteInMessages(calls[0].Messages, note) {
		t.Error("the note was already in the first model call, before it was steered")
	}
	next := calls[len(calls)-1]
	if !noteInMessages(next.Messages, note) {
		t.Errorf("the note is not in the next model call's messages: %+v", next.Messages)
	}
	if f.engine.Steer(id, "too late") {
		t.Error("Steer after the step returned true")
	}
}

// noteInMessages tells whether a gateway call sent note as a user message.
func noteInMessages(messages []fakegw.Message, note string) bool {
	for _, m := range messages {
		if m.Role == "user" && m.Content == note {
			return true
		}
	}
	return false
}

// A note that Steer queued is accounted for even if the step ends before its
// next turn: it is reported, never dropped in silence.
func TestSteerLateNoteIsReported(t *testing.T) {
	f := newFixture(t)
	var notices []StepEvent
	f.engine.SetBus(func(se StepEvent) {
		if se.Notice != "" {
			notices = append(notices, se)
		}
	})
	_, done := f.engine.steering(1)
	if !f.engine.Steer(1, "too late") {
		t.Fatal("Steer did not queue the note")
	}
	done()
	if !strings.Contains(f.out.String(), "arrived after the step's last turn") || !strings.Contains(f.out.String(), "too late") {
		t.Errorf("the undelivered note was not reported: %q", f.out.String())
	}
	// The same word reaches a viewer that discards Out, such as the TUI.
	if len(notices) != 1 || notices[0].Job != 1 || !strings.Contains(notices[0].Notice, "too late") || !strings.Contains(notices[0].Notice, "not delivered") {
		t.Errorf("the undelivered note did not reach the bus: %+v", notices)
	}
	if f.engine.Steer(1, "later still") {
		t.Error("Steer after the step ended returned true")
	}
}

// Reviewers run at once on the job's one channel, so a note steered while
// they do reaches the reviewer that has a turn left to take it.
func TestSteerReviewers(t *testing.T) {
	f := newFixture(t)
	h := f.reviewingJob()
	const note = "check the retry path too"
	// Only the spec reviewer calls a tool, so only it reaches another turn;
	// the others answer at once.
	f.gw.Script(
		fakegw.Rule{Match: "ROLE: reviewer spec", Responses: []fakegw.Response{{
			ToolCalls: []fakegw.ToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":".factory.yml"}`}},
			Delay:     250 * time.Millisecond,
		}}},
		fakegw.Rule{Match: "ROLE: reviewer concurrency", Responses: []fakegw.Response{{Final: pass}}},
		fakegw.Rule{Match: "ROLE: reviewer security", Responses: []fakegw.Response{{Final: pass}}},
		fakegw.Rule{Match: note, Responses: []fakegw.Response{{Final: pass}}},
	)

	real := f.engine.Runner
	started := make(chan struct{})
	var once sync.Once
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: reviewer spec") {
			once.Do(func() { close(started) })
		}
		return real.Run(ctx, r)
	})

	cfg := f.config()
	errc := make(chan error, 1)
	go func() { errc <- f.engine.reviewPhase(t.Context(), h, cfg) }()
	<-started
	queued := f.engine.Steer(h.Job.ID, note)
	err := <-errc

	if err != nil {
		t.Fatalf("review: %v", err)
	}
	if !queued {
		t.Fatal("Steer did not queue the note while the reviewers ran")
	}
	carried := false
	for _, c := range f.gw.Calls() {
		if noteInMessages(c.Messages, note) {
			carried = true
		}
	}
	if !carried {
		t.Error("no reviewer's next turn carried the note")
	}
}
