package engine

import (
	"context"
	"errors"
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
	if f.engine.Steer(1, "too early") == nil {
		t.Fatal("Steer took a note for a job that is not working")
	}

	real := f.engine.Runner
	var queued atomic.Bool
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: worker") && strings.Contains(r.Prompt, "Write first.txt") {
			queued.Store(f.engine.Steer(1, note) == nil)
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
	if f.engine.Steer(1, "too late") == nil {
		t.Error("Steer took a note for a job that is ready")
	}
}

// The note is saved into the job before the manager is asked, so that a run
// that stops in between does not lose it.
func TestSteerIsSavedBeforeTheDecision(t *testing.T) {
	f := newFixture(t)
	const note = "mind the retry path"
	f.rules(manager(onePiece))
	h := f.started(planText("T"))
	// As a run of this engine does.
	f.engine.openSteer()
	if err := f.engine.Steer(h.Job.ID, note); err != nil {
		t.Fatal(err)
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

// Steer takes a note only for a job that is working, in a run of this
// engine: no other run, and no stale job, would read it.
func TestSteerOnlyForWorkingJobs(t *testing.T) {
	f := newFixture(t)
	h := f.started(planText("T"))
	// Working, as after a crash, or as another process runs it.
	err := f.engine.Steer(h.Job.ID, "a note")
	if !errors.Is(err, ErrNoRun) {
		t.Errorf("Steer without a run: %v", err)
	}
	f.engine.openSteer()
	if err := f.engine.Steer(h.Job.ID, ""); err == nil {
		t.Error("Steer queued an empty note")
	}
	if err := f.engine.Steer(h.Job.ID, "a note"); err != nil {
		t.Errorf("Steer on a working job in a run: %v", err)
	}
	h.Job.Stage = job.Stuck
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Steer(h.Job.ID, "a note"); err == nil || !strings.Contains(err.Error(), "stuck") {
		t.Errorf("Steer on a stuck job: %v", err)
	}
	if f.engine.Steer(99, "a note") == nil {
		t.Error("Steer took a note for a job that does not exist")
	}
	h.Release()
	// The run ends: the note it took is kept in the job, and no more are
	// taken.
	if err := f.engine.closeSteer(); err != nil {
		t.Fatal(err)
	}
	if got := f.job(1).Notes; !slices.Equal(got, []string{"a note"}) {
		t.Errorf("notes = %q", got)
	}
	if err := f.engine.Steer(1, "after"); !errors.Is(err, ErrNoRun) {
		t.Errorf("Steer after the run: %v", err)
	}
}

// A run that is stopped keeps the notes that no decision took in the jobs,
// so that the next run's decisions read them.
func TestSteerNotesSurviveAStoppedRun(t *testing.T) {
	f := newFixture(t)
	const note = "keep the old API"
	f.rules(
		manager(decision(nil, "Write first.txt")),
		worker("Write first.txt", answer{Sh: commits("first.txt", "first")}),
	)
	f.approved()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	real := f.engine.Runner
	var queued atomic.Bool
	f.engine.Runner = runnerFunc(func(c context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: worker") {
			queued.Store(f.engine.Steer(1, note) == nil)
			cancel()
		}
		return real.Run(c, r)
	})
	if err := f.engine.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v\n%s", err, f.out)
	}
	if !queued.Load() {
		t.Fatal("Steer did not queue the note while a worker ran")
	}
	j := f.job(1)
	if j.Stage != job.Working || !slices.Contains(j.Notes, note) {
		t.Errorf("job = %+v", j)
	}
	if len(f.engine.steered) != 0 {
		t.Errorf("notes are still queued in memory: %+v", f.engine.steered)
	}
	contains(t, f.out.String(), "no decision came for the note", note)
}

// A note that came too late for any decision, in the last pass, is kept and
// said, not dropped: it is in the job's notes, and the manager of the pass
// that a rework starts reads it.
func TestSteerNoteAfterTheLastDecisionIsKept(t *testing.T) {
	f := newFixture(t)
	const note = "also handle the empty case"
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	f.rules(
		manager(decision(nil, "Write first.txt"), decision(nil, "Write second.txt")),
		worker("Write first.txt", answer{Sh: commits("first.txt", "first")}),
		worker("Write second.txt", answer{Sh: commits("second.txt", "second")}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()

	real := f.engine.Runner
	var queued atomic.Bool
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: reviewer spec") {
			queued.Store(f.engine.Steer(1, note) == nil)
		}
		return real.Run(ctx, r)
	})
	f.run()
	if !queued.Load() {
		t.Fatal("Steer did not queue the note while the reviewers ran")
	}
	j := f.job(1)
	if j.Stage != job.Ready || j.Pass != 1 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	if !slices.Equal(j.Notes, []string{note}) {
		t.Errorf("job.Notes = %q, want the note kept", j.Notes)
	}
	contains(t, f.out.String(), "no decision came for the note", note)
	if f.engine.steered[1] != nil {
		t.Errorf("the note is still queued in memory: %+v", f.engine.steered[1])
	}
	if f.engine.Steer(1, "later") == nil {
		t.Error("Steer took a note for a ready job")
	}

	// The rework's manager reads it.
	if err := f.engine.Rework(t.Context(), 1, ""); err != nil {
		t.Fatal(err)
	}
	f.run()
	nexts := asked(t, askedNext)
	if len(nexts) != 2 {
		t.Fatalf("manager calls = %d\n%s", len(nexts), f.out)
	}
	contains(t, nexts[1].Prompt, note)
}

// The workers of a pass are steps of the job while they run, so the viewer
// knows the pass is live.
func TestSteppingWhileWorkersRun(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	f.rules(
		manager(decision(nil, "Write a.txt", "Write b.txt")),
		worker("Write a.txt", answer{Sh: commits("a.txt", "a")}),
		worker("Write b.txt", answer{Sh: commits("b.txt", "b")}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	real := f.engine.Runner
	var during, workers atomic.Int32
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: worker") {
			workers.Add(1)
			if f.engine.Stepping(1) {
				during.Add(1)
			}
		}
		return real.Run(ctx, r)
	})
	f.run()
	if workers.Load() != 2 || during.Load() != 2 {
		t.Errorf("Stepping was true for %d of %d workers", during.Load(), workers.Load())
	}
	if f.engine.Stepping(1) {
		t.Error("Stepping after the run returned true")
	}
}

// A note is cleared when the workers have read it. If no piece was left to do,
// nobody has, so it is kept for the manager's next decision.
func TestNoteNoWorkerReadIsKept(t *testing.T) {
	f := newFixture(t)
	const note = "use a timer, not a sleep"
	h, _, _ := f.working()
	f.set(h, func(j *job.Job) { j.Notes = []string{note} })
	f.workers(answer{Sh: work})
	if j := f.steps(h, job.PhaseMerge); !slices.Equal(j.Notes, []string{note}) {
		t.Fatalf("notes = %q", j.Notes)
	}
	// Nothing was merged, so the pass is over, and the next one is decided.
	if j := f.steps(h, job.PhaseWork); j.Pass != 2 {
		t.Fatalf("job = %+v", j)
	}
	nexts := asked(t, askedNext)
	if len(nexts) != 1 {
		t.Fatalf("%d next decisions", len(nexts))
	}
	contains(t, nexts[0].Prompt, note)
	// Its workers read it too, and then it is done with.
	if j := f.steps(h, job.PhaseMerge); len(j.Notes) != 0 {
		t.Errorf("notes = %q", j.Notes)
	}
	contains(t, callsTo(t, "worker")[0].Prompt, note)
}
