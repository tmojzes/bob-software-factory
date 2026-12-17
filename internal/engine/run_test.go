package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// run is a run that must succeed.
func (f *fixture) run() {
	f.t.Helper()
	if err := f.engine.Run(f.t.Context()); err != nil {
		f.t.Fatalf("%v\n%s", err, f.out)
	}
}

// during runs do when an agent is called for the first time in a role.
func (f *fixture) during(role string, do func()) {
	real := f.engine.Runner
	var once sync.Once
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: "+role) {
			once.Do(do)
		}
		return real.Run(ctx, r)
	})
}

// elsewhere is another factory process: the same store, owner, runner and
// forge, but state of its own, as the engine holds its live steering channels.
func (f *fixture) elsewhere() *Engine {
	return &Engine{
		Store: f.engine.Store, Owner: f.engine.Owner, Runner: f.engine.Runner,
		Forge: f.engine.Forge, LocalConfig: f.engine.LocalConfig, Out: &bytes.Buffer{},
	}
}

var failure = answer{NoResult: true, Exit: 1}

func TestHappyPath(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, map[string][]answer{"spec": {{Final: pass, Cost: 0.25}}})
	f.approved()
	f.run()
	f.published(1)
	if len(asked(t, askedNext)) != 1 || len(asked(t, askedIntegrity)) != 1 || len(callsTo(t, "worker")) != 1 || len(callsTo(t, "reviewer")) != 3 || created(t) != 1 {
		t.Errorf("calls = %+v", calls(t))
	}
	if j := f.job(1); j.Cost != tokens(0.75) || j.Pass != 1 || j.Progress != nil {
		t.Errorf("job = %+v", j)
	}
	contains(t, body(t), "Downloads are retried.", "All 1 gates passed.", "Reviews: ", "VERDICT: PASS")
	if strings.Contains(body(t), "Rounds:") || strings.Contains(body(t), "Cost:") {
		t.Errorf("body:\n%s", body(t))
	}
	for _, line := range []string{
		"job 1 (retry downloads): working, next, pass 1, cost 0\n",
		"job 1: pass 1, the manager decides\n",
		"job 1: pass 1, 1 workers\n",
		"job 1: pass 1, verify\n",
		"job 1: pass 1, review\n",
		"job 1 (retry downloads): publishing, pass 1, cost 750\n",
		"job 1 (retry downloads): pr-open, pass 1, cost 750\n",
	} {
		if strings.Count(f.out.String(), line) != 1 {
			t.Errorf("no %q in:\n%s", line, f.out)
		}
	}
}

// A red gate takes another pass, and so do the reviewers' findings.
func TestPassesUntilThePR(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.checks(`"test -f second.txt"`)
	f.team([]answer{onePiece, counting("test -f second.txt"), onePiece},
		[]answer{{Sh: work}, {Sh: "touch second.txt && git add . && git commit --quiet -m second"}, {Sh: work}},
		map[string][]answer{"security": {{Final: changes}, {Final: pass}}})
	f.approved()
	f.run()
	f.published(1)
	j := f.job(1)
	if j.Pass != 3 || len(j.Progress) != 2 || len(asked(t, askedNext)) != 3 || len(callsTo(t, "worker")) != 3 || len(callsTo(t, "reviewer")) != 6 {
		t.Errorf("job = %+v", j)
	}
	// The second pass turned the gate green, and the third left nothing for
	// the reviewers.
	if len(j.Progress[0].Red) != 1 || j.Progress[0].Findings != 0 || len(j.Progress[1].Red) != 0 || j.Progress[1].Findings != 1 {
		t.Errorf("progress = %+v", j.Progress)
	}
}

func TestRunWithNothingToDo(t *testing.T) {
	f := newFixture(t)
	f.planReady(planText("T"))
	f.run()
	if j := f.job(1); j.Stage != job.PlanReady {
		t.Errorf("job = %+v", j)
	}
}

func TestPlanEditedMidRun(t *testing.T) {
	// Where the plan is edited.
	for name, c := range map[string]struct {
		worker, reviewer, check string
		// pr is whether the job has a PR already.
		pr bool
	}{
		"while working":   {worker: "echo >> ../../plan.md"},
		"while checking":  {check: "echo >> ../plan.md"},
		"while reviewing": {reviewer: "echo >> ../plan.md"},
		"of an open PR":   {worker: "echo >> ../../plan.md", pr: true},
		"removed":         {worker: "rm ../../plan.md"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if c.check != "" {
				f.checks(`"` + c.check + `"`)
			}
			if c.reviewer != "" {
				// A reviewer is read-only, so the test edits the plan itself
				// at the same point.
				f.bobs([]answer{{Sh: work + ";" + c.worker}}, nil)
				real := f.engine.Runner
				f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
					if strings.HasPrefix(r.Prompt, "ROLE: reviewer spec") {
						path := f.path(1, "plan.md")
						writeFile(t, path, readFile(t, path)+"\n")
					}
					return real.Run(ctx, r)
				})
			} else {
				f.bobs([]answer{{Sh: work + ";" + c.worker}}, nil)
			}
			f.approved()
			if c.pr {
				f.change(1, func(j *job.Job) { j.PRURL = prURL(1) })
			}
			f.run()
			j := f.job(1)
			if j.Stage != job.PlanReady || j.CheckedHead != "" || j.ReviewedHead != "" || j.PROutdated != c.pr {
				t.Errorf("job = %+v", j)
			}
			if f.pushes() != nil || len(fakebin.GHCalls(t)) != 0 {
				t.Error("it was published")
			}
			contains(t, f.out.String(), "factory approve 1", "(retry downloads): plan-ready")
			if !c.pr {
				return
			}
			// Approving it again goes on from there.
			f.forge()
			f.bobs(works, nil)
			if err := f.engine.Approve(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
			f.run()
			f.published(1)
		})
	}
}

// Between the run's own look at the plan and that of the step.
func TestPlanEditedAtTheLastMoment(t *testing.T) {
	f := newFixture(t)
	f.bobs(works, nil)
	f.approved()
	r := run{Engine: f.engine, base: "main", busy: map[int]bool{}, unproven: map[int]bool{}}
	h := f.acquire(1)
	f.set(h, func(j *job.Job) { j.Stage, j.Phase = job.Working, job.PhaseNext })
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	if err := r.step(t.Context(), h, f.config()); !errors.Is(err, errPlanChanged) {
		t.Fatalf("err = %v", err)
	}
	if err := r.work(t.Context(), h); err != nil || f.job(1).Stage != job.PlanReady {
		t.Errorf("err = %v, job = %+v", err, f.job(1))
	}
}

func TestHaltLeavesJobs(t *testing.T) {
	for _, stage := range []job.Stage{job.Approved, job.Rework, job.Working} {
		t.Run(string(stage), func(t *testing.T) {
			f := newFixture(t)
			f.rules(manager(answer{Stderr: noKey, NoResult: true, Exit: 1}))
			f.approved()
			f.approved()
			f.change(1, func(j *job.Job) {
				j.Stage = stage
				if stage == job.Rework {
					j.Next, j.StuckReason = at(job.PhaseNext), "why"
				}
			})
			err := f.engine.Run(t.Context())
			if !errors.Is(err, ErrHalted) || !errors.Is(err, runtime.ErrUnavailable) {
				t.Fatalf("err = %v", err)
			}
			contains(t, err.Error(), "job 1", noKey, "BOB_API_KEY", "factory run")
			one, two := f.job(1), f.job(2)
			if one.Stage != stage || two.Stage != job.Approved || len(calls(t)) != 1 {
				t.Errorf("jobs = %+v, %+v", one, two)
			}
			if stage == job.Rework && (one.Next != at(job.PhaseNext) || one.StuckReason != "why") {
				t.Errorf("job = %+v", one)
			}
			if stage == job.Rework {
				f.forge()
				f.bobs(works, nil)
				f.run()
				f.published(1)
				f.published(2)
			}
		})
	}
}

func TestRunHaltsWithoutOrigin(t *testing.T) {
	f := newFixture(t)
	f.bobs(works, nil)
	f.approved()
	if err := os.Rename(f.origin, f.origin+".away"); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Run(t.Context()); !errors.Is(err, ErrHalted) || f.job(1).Stage != job.Approved {
		t.Errorf("err = %v", err)
	}
	if err := os.Rename(f.origin+".away", f.origin); err != nil {
		t.Fatal(err)
	}
	f.upstream(".factory.yml", strings.Replace(testConfig, `["true"]`, "[]", 1))
	if err := f.engine.Run(t.Context()); !errors.Is(err, ErrHalted) || f.job(1).Stage != job.Approved || len(calls(t)) != 0 {
		t.Errorf("err = %v", err)
	}
}

func TestRunHaltsWhenAJobCannotBeSaved(t *testing.T) {
	f := newFixture(t)
	f.bobs([]answer{{Sh: work + " && " + fromWorker(breakSaving)}}, nil)
	f.approved()
	f.approved()
	err := f.engine.Run(t.Context())
	if !errors.Is(err, ErrHalted) {
		t.Fatalf("err = %v", err)
	}
	contains(t, err.Error(), "job 1", "job.json")
	if j := f.job(2); j.Stage != job.Approved {
		t.Errorf("job = %+v", j)
	}
}

// The manager failing is Bob failing.
func TestBreaker(t *testing.T) {
	f := newFixture(t)
	f.team([]answer{failure}, works, nil)
	for range 3 {
		f.approved()
	}
	err := f.engine.Run(t.Context())
	if !errors.Is(err, ErrHalted) {
		t.Fatalf("err = %v", err)
	}
	contains(t, err.Error(), "[1 2]", "stuck", "factory rework")
	for id, want := range map[int]job.Stage{1: job.Stuck, 2: job.Stuck, 3: job.Approved} {
		if j := f.job(id); j.Stage != want {
			t.Errorf("job = %+v", j)
		}
	}
	if n := len(calls(t)); n != 4 {
		t.Errorf("%d calls", n)
	}
}

func TestBreakerCountsOnlyInARow(t *testing.T) {
	for name, between := range map[string]answer{
		"works":               onePiece,
		"stuck for itself":    {Final: `{"failures": {}, "stuck": "no"}`},
		"stuck at its limits": {ErrorEvent: "limit", Cost: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.forge()
			f.team([]answer{failure, failure, between, failure, failure}, works, nil)
			for range 3 {
				f.approved()
			}
			f.run()
			if f.job(1).Stage != job.Stuck || f.job(3).Stage != job.Stuck || f.job(2).BobFailed {
				t.Errorf("job = %+v", f.job(2))
			}
		})
	}
}

func TestStuckDoesNotBlock(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.team([]answer{{Final: `{"failures": {}, "stuck": "no"}`}, onePiece}, works, nil)
	f.approved()
	f.approved()
	f.run()
	if j := f.job(1); j.Stage != job.Stuck || j.Next != at(job.PhaseNext) || j.StuckReason != "the manager is stuck: no" {
		t.Errorf("job = %+v", j)
	}
	f.published(2)
}

func TestPicksUpNewWork(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, nil)
	f.approved()
	f.approved()
	f.change(2, func(j *job.Job) { j.Stage = job.PlanReady })
	f.during("worker", func() {
		if err := f.elsewhere().Approve(t.Context(), 2); err != nil {
			t.Error(err)
		}
	})
	f.run()
	f.published(1)
	f.published(2)
	// The oldest first.
	if calls := callsTo(t, "reviewer"); !strings.Contains(calls[0].Dir, "/1/") || !strings.Contains(calls[3].Dir, "/2/") {
		t.Errorf("calls = %+v", calls)
	}
}

func TestBusyJobIsSkipped(t *testing.T) {
	t.Run("all the time", func(t *testing.T) {
		f := newFixture(t)
		f.forge()
		f.bobs(works, nil)
		f.approved()
		f.approved()
		h := f.acquire(1)
		defer h.Release()
		was := busyWait
		busyWait = time.Second
		defer func() { busyWait = was }()
		start := time.Now()
		f.run()
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("the run took %v", d)
		}
		f.published(2)
		if j := f.job(1); j.Stage != job.Approved || strings.Count(f.out.String(), "in use") != 1 {
			t.Errorf("job = %+v\n%s", j, f.out)
		}
	})
	// As another command holds it.
	t.Run("for a moment", func(t *testing.T) {
		f := newFixture(t)
		f.forge()
		f.bobs(works, nil)
		f.approved()
		h, err := f.store.Acquire(1)
		if err != nil {
			t.Fatal(err)
		}
		released := make(chan struct{})
		go func() {
			defer close(released)
			time.Sleep(300 * time.Millisecond)
			h.Release()
		}()
		f.run()
		<-released
		f.published(1)
	})
	t.Run("for a while", func(t *testing.T) {
		f := newFixture(t)
		f.forge()
		f.bobs(works, nil)
		f.approved()
		f.approved()
		h := f.acquire(1)
		f.during("reviewer", h.Release)
		f.run()
		f.published(1)
		f.published(2)
	})
}

func TestRunLocked(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, nil)
	f.approved()
	f.during("worker", func() {
		if err := f.elsewhere().Run(t.Context()); !errors.Is(err, job.ErrRunLocked) {
			t.Errorf("err = %v", err)
		}
	})
	f.run()
	f.published(1)
	f.run() // it was released
}

func TestRunCancelled(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs([]answer{{Sh: "touch ../../started", Sleep: time.Minute}, {Sh: work}}, nil)
	f.approved()
	f.approved()
	if err := f.engine.Run(cancelWhen(t, f.path(1, "started"))); err != context.Canceled {
		t.Fatalf("err = %v", err)
	}
	if j := f.job(1); j.Stage != job.Working || j.Phase != job.PhaseWork || f.job(2).Stage != job.Approved || exists(f.path(1, "stuck.md")) {
		t.Errorf("job = %+v", f.job(1))
	}
	f.run()
	f.published(1)
	f.published(2)
}

func TestReworkGoesToItsStage(t *testing.T) {
	setup := func(t *testing.T, next job.Stage) (*fixture, job.Job) {
		f := newFixture(t)
		f.forge()
		f.bobs(works, nil)
		h := f.publishingJob()
		before := f.job(1)
		writeFile(t, f.path(1, "stuck.md"), "stuck")
		f.set(h, func(j *job.Job) {
			j.Stage, j.Next, j.StuckReason = job.Rework, next, "why"
			if next == at(job.PhaseNext) {
				j.Pass++ // as Rework does
			}
		})
		h.Release()
		f.run()
		if next != job.Queued {
			f.published(1)
		}
		j := f.job(1)
		if j.Next != "" || j.StuckReason != "" || exists(f.path(1, "stuck.md")) {
			t.Errorf("job = %+v", j)
		}
		return f, before
	}
	t.Run("publishing", func(t *testing.T) {
		f, before := setup(t, job.Publishing)
		if len(calls(t)) != 0 || f.job(1).CheckedHead != before.CheckedHead {
			t.Errorf("job = %+v", f.job(1))
		}
	})
	t.Run("review", func(t *testing.T) {
		f, before := setup(t, at(job.PhaseReview))
		if len(calls(t)) != 0 || f.job(1).CheckedHead != before.CheckedHead {
			t.Errorf("job = %+v", f.job(1))
		}
	})
	t.Run("verify", func(t *testing.T) {
		f, before := setup(t, at(job.PhaseVerify))
		// The reviews of the same commit count.
		if len(calls(t)) != 0 || f.job(1).CheckedHead != before.CheckedHead {
			t.Errorf("job = %+v", f.job(1))
		}
	})
	t.Run("next", func(t *testing.T) {
		f, _ := setup(t, at(job.PhaseNext))
		if len(asked(t, askedNext)) != 1 || len(callsTo(t, "worker")) != 1 || f.job(1).Pass != 2 {
			t.Errorf("job = %+v", f.job(1))
		}
	})
	t.Run("queued", func(t *testing.T) {
		f, _ := setup(t, job.Queued)
		if f.job(1).Stage != job.Queued || len(callsTo(t, "worker")) != 0 {
			t.Errorf("job = %+v", f.job(1))
		}
	})
	t.Run("none", func(t *testing.T) {
		f := newFixture(t)
		f.approved()
		f.change(1, func(j *job.Job) { j.Stage = job.Rework })
		f.run()
		if j := f.job(1); j.Stage != job.Stuck || j.Next != at(job.PhaseNext) {
			t.Errorf("job = %+v", j)
		}
	})
}

// The commit has to be proven again, once.
func TestRunChecksAgainWithoutProof(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, nil)
	h := f.publishingJob()
	h.Release()
	if err := os.RemoveAll(f.path(1, "verify")); err != nil {
		t.Fatal(err)
	}
	f.run()
	f.published(1)

	f = newFixture(t)
	f.forge()
	f.bobs(works, nil)
	h = f.publishingJob()
	h.Release()
	f.change(1, func(j *job.Job) { j.ReviewedHead = "" })
	// So that it is not proven then, either.
	f.during("worker", func() { t.Error("it was built again") })
	r := run{Engine: f.engine, base: "main", busy: map[int]bool{}, unproven: map[int]bool{1: true}}
	h = f.acquire(1)
	if err := r.work(t.Context(), h); err != nil || f.pushes() != nil {
		t.Errorf("err = %v", err)
	}
	if j := f.job(1); j.Stage != job.Stuck || j.Next != at(job.PhaseVerify) || !strings.Contains(j.StuckReason, "the reviewers have passed") {
		t.Errorf("job = %+v", j)
	}
	contains(t, readFile(t, f.path(1, "stuck.md")), "the reviewers have passed")
}

// The checks write their output again.
func TestRunChecksAgainWithoutCheckOutput(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, nil)
	h := f.publishingJob()
	h.Release()
	removeCheckOutput(t, f.path(1, "passes/1/gates/checks.json"))
	f.run()
	f.published(1)
	contains(t, f.out.String(), "back to the gates")
}

// removeCheckOutput removes the output files of the checks whose results are
// in path.
func removeCheckOutput(t *testing.T, path string) {
	t.Helper()
	var outcomes []check.Outcome
	if err := json.Unmarshal([]byte(readFile(t, path)), &outcomes); err != nil {
		t.Fatal(err)
	}
	if len(outcomes) == 0 {
		t.Fatal("no checks, so this test proves nothing")
	}
	for _, o := range outcomes {
		if err := os.Remove(o.OutputPath); err != nil {
			t.Fatal(err)
		}
	}
}

// A job that cannot be proven, even after its checks again, is stuck, and the
// run goes on with the others.
func TestUnprovenJobDoesNotBlock(t *testing.T) {
	f := newFixture(t)
	f.forge()
	// The checks of job 1 lose their output every time.
	f.checks(`"case $PWD in */1/verify*) rm -f ../passes/*/gates/*.log;; esac"`)
	f.bobs(works, nil)
	f.approved()
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Stuck || j.Next != at(job.PhaseVerify) || !strings.Contains(j.StuckReason, ".log") {
		t.Errorf("job = %+v\n%s", j, f.out)
	}
	if f.pushes() == nil || strings.Count(f.out.String(), "job 1: back to the gates") != 1 {
		t.Errorf("pushes %v\n%s", f.pushes(), f.out)
	}
	f.published(2)
}

func TestDropRemovesUnfinishedCheckouts(t *testing.T) {
	f := newFixture(t)
	f.planReady(planText("T"))
	for _, name := range []string{"verify", "verify.new", "verify.old"} {
		writeFile(t, f.path(1, filepath.Join(name, "x")), "x")
	}
	if err := f.engine.Drop(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(f.path(1, "verify*")); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// cancelsLater is a context that is cancelled right after it was first asked.
type cancelsLater struct {
	context.Context
	asked bool
}

func (c *cancelsLater) Err() error {
	if c.asked {
		return context.Canceled
	}
	c.asked = true
	return nil
}

// An error that stopped the run is returned or said, also if the caller
// cancels just then.
func TestOverLosesNoError(t *testing.T) {
	f := newFixture(t)
	r := run{Engine: f.engine}
	err := r.over(&cancelsLater{Context: t.Context()}, []error{errors.New("the disk is full")})
	if !strings.Contains(err.Error()+f.out.String(), "the disk is full") {
		t.Errorf("the error is lost: %v\n%s", err, f.out)
	}
}
