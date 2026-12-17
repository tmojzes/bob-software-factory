package engine

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// A note sent while a worker runs reaches the manager's next decision: it
// is in that prompt, and gone from the job once the decision is saved.
func TestSteerReachesTheNextDecision(t *testing.T) {
	f := newFixture(t)
	const note = "use a timer, not a sleep"
	gate := "test -f second.txt || { echo second.txt is missing; exit 1; }"
	f.checks(`"`+gate+`"`, "auto-publish: true", "auto-publish: false")
	f.rules(
		manager(decision(nil, "Write first.txt"), decision(map[string]int{gate: 1}, "Write second.txt")),
		worker("Write first.txt", answer{Sh: commits("first.txt", "first")}),
		worker("Write second.txt", answer{Sh: commits("second.txt", "second")}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	if f.engine.Steer(1, "too early") {
		t.Fatal("Steer on a job that is not working returned true")
	}

	real := f.engine.Runner
	var queued atomic.Bool
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: worker") && strings.Contains(r.Prompt, "Write first.txt") {
			queued.Store(f.engine.Steer(1, note))
		}
		return real.Run(ctx, r)
	})
	f.run()

	if !queued.Load() {
		t.Fatal("Steer did not queue the note while a worker ran")
	}
	j := f.job(1)
	if j.Stage != job.Ready || j.Pass != 2 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	nexts := asked(t, askedNext)
	if len(nexts) != 2 {
		t.Fatalf("manager calls = %d", len(nexts))
	}
	if strings.Contains(nexts[0].Prompt, note) {
		t.Error("the note was in the decision before it was sent")
	}
	contains(t, nexts[1].Prompt, note)
	if len(j.Notes) != 0 {
		t.Errorf("job.Notes = %q after the decision", j.Notes)
	}
	if f.engine.Steer(1, "too late") {
		t.Error("Steer on a job that is ready returned true")
	}
}

// The note is saved into the job before the manager is asked, so that a run
// that stops in between does not lose it.
func TestSteerIsSavedBeforeTheDecision(t *testing.T) {
	f := newFixture(t)
	const note = "mind the retry path"
	f.rules(manager(onePiece))
	h := f.started(planText("T"))
	if !f.engine.Steer(h.Job.ID, note) {
		t.Fatal("Steer on a working job returned false")
	}
	real := f.engine.Runner
	var during []string
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		during = f.job(h.Job.ID).Notes
		return real.Run(ctx, r)
	})
	if err := f.engine.workingStep(t.Context(), h, f.config()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(during, []string{note}) {
		t.Errorf("notes saved while the manager was asked = %q", during)
	}
	if got := f.job(h.Job.ID); len(got.Notes) != 0 || got.Phase != job.PhaseWork {
		t.Errorf("job = %+v", got)
	}
}

// Steer takes a note only for a job that is working.
func TestSteerOnlyForWorkingJobs(t *testing.T) {
	f := newFixture(t)
	h := f.started(planText("T"))
	if f.engine.Steer(h.Job.ID, "") {
		t.Error("Steer queued an empty note")
	}
	h.Job.Stage = job.Stuck
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	if f.engine.Steer(h.Job.ID, "a note") {
		t.Error("Steer on a stuck job returned true")
	}
	if f.engine.Steer(99, "a note") {
		t.Error("Steer on a job that does not exist returned true")
	}
}
