package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// badPlan is a plan that plan.Parse refuses.
func badPlan() string {
	return strings.Replace(planText("T"), "1. go test ./... -run TestRetry", "- none", 1)
}

func TestWritePlans(t *testing.T) {
	f := newFixture(t)
	f.script(
		answer{Final: "Here is the plan:\n\n" + planText("First"), Cost: 0.25},
		answer{Final: withQuestion("Second"), Cost: 0.5},
	)
	f.add("first feature")
	f.add("second feature")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[int]struct {
		plan string
		cost float64
	}{1: {planText("First"), 0.25}, 2: {withQuestion("Second"), 0.5}} {
		j := f.job(id)
		if j.Stage != job.PlanReady || j.Cost != tokens(want.cost) || j.PlanHash != "" {
			t.Errorf("job %d = %+v", id, j)
		}
		path := f.path(id, "plan.md")
		if got := readFile(t, path); got != want.plan {
			t.Errorf("job %d plan.md = %q", id, got)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("job %d plan.md: %v, %v", id, fi.Mode(), err)
		}
		if got := git(t, f.path(id, "task"), "rev-parse", "--abbrev-ref", "HEAD"); got != j.Branch {
			t.Errorf("the task repository of job %d is on %s, want %s", id, got, j.Branch)
		}
	}

	calls := calls(t)
	if len(calls) != 2 {
		t.Fatalf("%d calls", len(calls))
	}
	for i, c := range calls {
		if c.Agent != runtime.Planner || c.Model != "reviewer-model" {
			t.Errorf("call %d runs %s as %s", i, c.Agent, c.Model)
		}
		if arg(c, "--disable-tool-groups") == "" {
			t.Errorf("call %d was not read-only: %+v", i, c)
		}
		if arg(c, "--max-turns") != "2" {
			t.Errorf("call %d limits: %+v", i, c)
		}
		want, err := filepath.EvalSymlinks(f.path(i+1, "task"))
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := filepath.EvalSymlinks(c.Dir); got != want {
			t.Errorf("call %d ran in %s, want %s", i, got, want)
		}
	}
	gates := "- `true`: green at base, must pass"
	tmpl, err := plan.ReplaceGates(plan.Template(), gates)
	if err != nil {
		t.Fatal(err)
	}
	if want := prompt.Plan("first feature", tmpl, gates, "", "", "", []string{"Taskfile.yml"}); calls[0].Prompt != want {
		t.Errorf("prompt = %q", calls[0].Prompt)
	}
	if !strings.Contains(readFile(t, f.path(1, "plan-events.jsonl")), `"kind":"final"`) {
		t.Error("the job directory has no event log")
	}
	contains(t, f.out.String(), "job 1", "job 2", "open questions: 1")
}

func TestWritePlansStartsTheTaskAtTheFreshBase(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Final: planText("T")})
	f.add("feature")
	f.upstream("new.txt", "pushed after the owner's last fetch")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !exists(f.path(1, "task/new.txt")) {
		t.Error("the task repository does not have the current base")
	}
}

// The task repository is made once: the workers' clones share its objects.
func TestPlanningAgainKeepsTheTaskRepository(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Final: planText("T")})
	f.add("feature")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	task := f.path(1, "task")
	sh(t, task, "echo w > w.txt && git add w.txt && git commit --quiet -m w")
	head := git(t, task, "rev-parse", "HEAD")
	f.change(1, func(j *job.Job) { j.Stage = job.Queued })
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := git(t, task, "rev-parse", "HEAD"); got != head || f.job(1).Stage != job.PlanReady {
		t.Errorf("HEAD %s, want %s; job = %+v", got, head, f.job(1))
	}
	if c := calls(t); len(c) != 2 || c[1].Dir != task {
		t.Errorf("calls = %+v", c)
	}
}

func TestWritePlansSavesStageBeforeTheAgent(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Final: planText("T")})
	f.add("feature")
	f.during("planner", func() {
		writeFile(t, f.path(1, "seen"), readFile(t, f.path(1, "job.json")))
	})
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	contains(t, readFile(t, f.path(1, "seen")), `"Stage": "planning"`)
}

func TestWritePlansSkipsBusyAndOtherStages(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Final: planText("T")})
	f.add("busy")
	f.add("free")
	f.add("stuck")
	f.change(3, func(j *job.Job) { j.Stage = job.Stuck })
	busy := f.acquire(1)
	defer busy.Release()
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]job.Stage{1: job.Queued, 2: job.PlanReady, 3: job.Stuck} {
		if got := f.job(id).Stage; got != want {
			t.Errorf("job %d is %s, want %s", id, got, want)
		}
	}
	contains(t, f.out.String(), "job 1")
}

func TestWritePlansWithNothingToDo(t *testing.T) {
	f := newFixture(t)
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestPlanRetriedOnce(t *testing.T) {
	_, parseErr := plan.Parse(badPlan())
	if parseErr == nil {
		t.Fatal("the bad plan is good")
	}
	failure := answer{NoResult: true, Exit: 1}
	bad := answer{Final: badPlan(), Cost: 0.25}
	good := answer{Final: planText("T"), Cost: 0.5}
	for _, c := range []struct {
		name      string
		responses []answer
		want      job.Stage
		cost      float64
	}{
		{"invalid then valid", []answer{bad, good}, job.PlanReady, 0.75},
		{"failed then valid", []answer{failure, good}, job.PlanReady, 0.5},
		{"two invalid", []answer{bad, bad, good}, job.Stuck, 0.5},
		{"two failed", []answer{failure, failure, good}, job.Stuck, 0},
		{"failed then invalid", []answer{failure, bad, good}, job.Stuck, 0.25},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.script(c.responses...)
			f.add("feature")
			if err := f.engine.WritePlans(t.Context()); err != nil {
				t.Fatal(err)
			}
			j := f.job(1)
			if j.Stage != c.want || j.Cost != tokens(c.cost) {
				t.Errorf("job = %+v", j)
			}
			calls := calls(t)
			if len(calls) != 2 {
				t.Fatalf("%d calls, want 2", len(calls))
			}
			// Only a reply that did not parse is something to fix.
			if told := strings.Contains(calls[1].Prompt, parseErr.Error()); told != (c.responses[0].Final != "") {
				t.Errorf("second prompt has the parse error: %v", told)
			}
			if c.want == job.PlanReady {
				return
			}
			if j.Next != job.Queued || j.StuckReason == "" {
				t.Errorf("job = %+v", j)
			}
			if exists(f.path(1, "plan.md")) {
				t.Error("there is a plan.md")
			}
			contains(t, readFile(t, f.path(1, "stuck.md")), "Stage: planning", j.StuckReason, "factory rework 1")
		})
	}
}

func TestPlanLimitsStickWithoutRetry(t *testing.T) {
	for name, c := range map[string]struct {
		response answer
		timeout  string
		reason   string
	}{
		"turns":   {answer{ErrorEvent: "limit", Cost: 1}, "29s", "turn limit"},
		"timeout": {answer{Delay: time.Minute}, "500ms", "timed out"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.upstream(".factory.yml", strings.Replace(testConfig, "30s", c.timeout, 1))
			f.script(c.response)
			f.add("feature")
			f.add("the next job still gets its turn")
			if err := f.engine.WritePlans(t.Context()); err != nil {
				t.Fatal(err)
			}
			j := f.job(1)
			if j.Stage != job.Stuck || j.Next != job.Queued || !strings.Contains(j.StuckReason, c.reason) {
				t.Errorf("job = %+v", j)
			}
			if j.Cost != tokens(c.response.Cost) {
				t.Errorf("cost = %v, want %v", j.Cost, tokens(c.response.Cost))
			}
			// The next job still gets its turn, and no step is retried.
			if j := f.job(2); j.Stage != job.Stuck || !strings.Contains(j.StuckReason, c.reason) {
				t.Errorf("job 2 = %+v", j)
			}
			if n := len(calls(t)); n != 2 {
				t.Errorf("%d calls, want 2", n)
			}
		})
	}
}

func TestBobUnavailableRestoresStage(t *testing.T) {
	unavailable := answer{Stderr: noKey, NoResult: true, Exit: 1}
	for _, before := range []job.Stage{job.Queued, job.Planning} {
		t.Run(string(before), func(t *testing.T) {
			f := newFixture(t)
			f.script(unavailable)
			f.add("first")
			f.add("second")
			f.change(1, func(j *job.Job) { j.Stage = before })
			err := f.engine.WritePlans(t.Context())
			if !errors.Is(err, runtime.ErrUnavailable) {
				t.Fatalf("err = %v", err)
			}
			if f.job(1).Stage != before || f.job(2).Stage != job.Queued {
				t.Errorf("stages = %s, %s", f.job(1).Stage, f.job(2).Stage)
			}
			if n := len(calls(t)); n != 1 {
				t.Errorf("%d calls, want 1", n)
			}
		})
	}
	t.Run("on the retry", func(t *testing.T) {
		f := newFixture(t)
		f.script(answer{Final: "no", Cost: 0.5}, unavailable)
		f.add("first")
		if err := f.engine.WritePlans(t.Context()); !errors.Is(err, runtime.ErrUnavailable) {
			t.Fatalf("err = %v", err)
		}
		if j := f.job(1); j.Stage != job.Queued || j.Cost != tokens(0.5) {
			t.Errorf("job = %+v", j)
		}
	})
}

// breakSaving is a shell script, run in a job's clone, that makes every later
// Save of the job fail.
const breakSaving = "mv ../job.json ../job.saved && mkdir ../job.json"

func TestFaultThatIsNotTheJobsHaltsOnRetry(t *testing.T) {
	for name, first := range map[string]answer{
		"after an invalid reply": {Final: "no", Cost: 0.5},
		"after a failure":        {NoResult: true, Exit: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.script(first, answer{Final: planText("T")})
			f.add("first")
			f.add("second")
			// The event log cannot be opened for the second call.
			real, attempts := f.engine.Runner, 0
			f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
				if attempts++; attempts == 2 {
					if err := os.Remove(f.path(1, "plan-events.jsonl")); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(f.path(1, "plan-events.jsonl"), 0o700); err != nil {
						t.Fatal(err)
					}
					writeFile(t, f.path(1, "plan-events.jsonl/x"), "x")
				}
				return real.Run(ctx, r)
			})
			err := f.engine.WritePlans(t.Context())
			if err == nil || isOwnFault(err) {
				t.Fatalf("err = %v", err)
			}
			contains(t, err.Error(), "plan-events.jsonl")
			if f.job(1).Stage != job.Queued || f.job(2).Stage != job.Queued || f.job(1).Cost != tokens(first.Cost) {
				t.Errorf("jobs = %+v, %+v", f.job(1), f.job(2))
			}
			if exists(f.path(1, "stuck.md")) {
				t.Error("there is a stuck.md")
			}
			if attempts != 2 {
				t.Errorf("%d attempts, want 2", attempts)
			}
		})
	}
}

// breakJobSave makes every later Save of the job fail.
func breakJobSave(f *fixture) {
	f.t.Helper()
	if err := os.Rename(f.path(1, "job.json"), f.path(1, "job.saved")); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Mkdir(f.path(1, "job.json"), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

func TestSaveFailureHaltsBeforeAnotherCall(t *testing.T) {
	f := newFixture(t)
	f.script(answer{NoResult: true, Exit: 1}, answer{Final: planText("T")})
	f.add("first")
	f.during("planner", func() { breakJobSave(f) })
	err := f.engine.WritePlans(t.Context())
	if err == nil || isOwnFault(err) {
		t.Fatalf("err = %v", err)
	}
	contains(t, err.Error(), "job.json")
	if n := len(calls(t)); n != 1 {
		t.Errorf("%d calls, want 1: the cost of the first is not recorded", n)
	}
	if exists(f.path(1, "stuck.md")) {
		t.Error("there is a stuck.md")
	}
}

func TestSaveFailureKeepsBobsOutage(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Stderr: noKey, NoResult: true, Exit: 1})
	f.add("first")
	f.during("planner", func() { breakJobSave(f) })
	err := f.engine.WritePlans(t.Context())
	if !errors.Is(err, runtime.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	contains(t, err.Error(), "job.json")
}

func TestPlanReadyRemovesStuckFile(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Final: planText("T")})
	f.add("feature")
	writeFile(t, f.path(1, "stuck.md"), "from before the rework")
	h := f.acquire(1)
	h.Release() // so that it cannot be saved
	if err := f.engine.savePlan(h, planText("T"), 0); err == nil {
		t.Fatal("no error")
	}
	if !exists(f.path(1, "stuck.md")) {
		t.Error("stuck.md was removed before the stage was saved")
	}
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.job(1).Stage != job.PlanReady || exists(f.path(1, "stuck.md")) {
		t.Errorf("job = %+v, stuck.md exists: %v", f.job(1), exists(f.path(1, "stuck.md")))
	}
}

func TestPlanCancelled(t *testing.T) {
	f := newFixture(t)
	f.add("first")
	f.add("second")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-ctx.Done()
		return runtime.Result{}, ctx.Err()
	})
	go func() { <-started; cancel() }()
	if err := f.engine.WritePlans(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if f.job(1).Stage != job.Planning || f.job(2).Stage != job.Queued {
		t.Errorf("stages = %s, %s", f.job(1).Stage, f.job(2).Stage)
	}
	if exists(f.path(1, "stuck.md")) {
		t.Error("cancelling made the job stuck")
	}
	if err := f.engine.WritePlans(ctx); !errors.Is(err, context.Canceled) || f.job(2).Stage != job.Queued {
		t.Errorf("already cancelled: err = %v", err)
	}
}

func TestInterruptedPlanRerun(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Final: planText("T")})
	f.add("feature")
	f.change(1, func(j *job.Job) { j.Stage = job.Planning })
	// What an attempt that was killed may leave behind. A plan step is
	// read-only, so it runs no bash and cannot leave a process of its own.
	writeFile(t, f.path(1, "task.partial/half-made.txt"), "x")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	if j := f.job(1); j.Stage != job.PlanReady {
		t.Errorf("job = %+v", j)
	}
	if exists(f.path(1, "task.partial")) || exists(f.path(1, "task/half-made.txt")) || !exists(f.path(1, "task/.factory.yml")) {
		t.Error("the half-made task repository was taken, or left")
	}
}

func TestPlanTaskIsNeverUsedThroughLink(t *testing.T) {
	f := newFixture(t)
	f.add("feature")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "precious"), "x")
	if err := os.Symlink(outside, f.path(1, "task")); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.WritePlans(t.Context()); err == nil {
		t.Error("no error")
	}
	if !exists(filepath.Join(outside, "precious")) {
		t.Error("a directory outside the job directory was removed")
	}
	if j := f.job(1); j.Stage != job.Queued {
		t.Errorf("job = %+v", j)
	}
}

func TestRunStepAppliesStepLimits(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Final: "ok"})
	f.add("feature")
	cfg, err := f.engine.loadConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := f.acquire(1)
	defer h.Release()
	before := len(calls(t))
	_, err = f.engine.runStep(t.Context(), h, runtime.Request{
		Dir: t.TempDir(), Prompt: "ROLE: planner",
		TranscriptPath: filepath.Join(t.TempDir(), "step.jsonl"),
	}, cfg)
	steps := calls(t)[before:]
	if err != nil || len(steps) != 1 || steps[0].MaxTurns != cfg.Limits.StepTurns || steps[0].Timeout != cfg.Limits.StepTimeout {
		t.Errorf("err = %v, calls = %+v, want %d turns and %s", err, steps, cfg.Limits.StepTurns, cfg.Limits.StepTimeout)
	}
}

func TestRunStepRecordsCostOfFailedStep(t *testing.T) {
	f := newFixture(t)
	f.script(answer{ErrorEvent: "limit", Cost: 0.75})
	f.add("feature")
	cfg, err := f.engine.loadConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := f.acquire(1)
	defer h.Release()
	h.Job.Cost = tokens(0.25)
	_, err = f.engine.runStep(t.Context(), h, runtime.Request{
		Dir: t.TempDir(), Prompt: "ROLE: planner",
		TranscriptPath: filepath.Join(t.TempDir(), "step.jsonl"),
	}, cfg)
	if !errors.Is(err, runtime.ErrTurnLimit) {
		t.Errorf("err = %v", err)
	}
	if got := f.job(1).Cost; got != tokens(1) {
		t.Errorf("saved cost = %v, want %v", got, tokens(1))
	}
}

func TestLoadConfigReadsOnlyBaseFromWorkingCopy(t *testing.T) {
	f := newFixture(t)
	local := filepath.Join(f.owner, ".factory.yml")
	// Edits that are not pushed do not count, even when they are broken.
	writeFile(t, local, "base: main\nchecks: []\nno-such-key: 1\n")
	f.upstream(".factory.yml", strings.Replace(testConfig, "step-turns: 2", "step-turns: 3", 1))
	cfg, err := f.engine.loadConfig(t.Context())
	if err != nil || cfg.Limits.StepTurns != 3 {
		t.Errorf("cfg = %+v, %v", cfg, err)
	}

	// A checkout without the file means the default base.
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	if cfg, err := f.engine.loadConfig(t.Context()); err != nil || cfg.Base != "main" {
		t.Errorf("cfg = %+v, %v", cfg, err)
	}

	// The base in use and the base in the config in use must be the same.
	git(t, f.other, "push", "--quiet", "origin", "HEAD:develop")
	writeFile(t, local, "base: develop\n")
	_, err = f.engine.loadConfig(t.Context())
	if err == nil {
		t.Fatal("no error")
	}
	contains(t, err.Error(), "develop", "main")

	writeFile(t, local, "base: [\n")
	if _, err := f.engine.loadConfig(t.Context()); err == nil || !strings.Contains(err.Error(), local) {
		t.Errorf("err = %v", err)
	}

	writeFile(t, local, "base: main\n")
	f.upstream(".factory.yml", "nope: 1\n")
	if _, err := f.engine.loadConfig(t.Context()); err == nil || !strings.Contains(err.Error(), "origin/main") {
		t.Errorf("err = %v", err)
	}
}

// Without the file in the working copy, the base is origin's default branch.
func TestBaseWithoutConfigInWorkingCopy(t *testing.T) {
	f := newFixture(t)
	git(t, f.other, "checkout", "--quiet", "-b", "trunk")
	writeFile(t, filepath.Join(f.other, ".factory.yml"), strings.Replace(testConfig, "base: main", "base: trunk", 1))
	git(t, f.other, "commit", "--quiet", "-am", "trunk")
	git(t, f.other, "push", "--quiet", "origin", "HEAD:trunk")
	git(t, f.other, "checkout", "--quiet", "main")
	git(t, f.owner, "fetch", "--quiet", "origin")
	git(t, f.owner, "remote", "set-head", "origin", "trunk")
	if err := os.Remove(filepath.Join(f.owner, ".factory.yml")); err != nil {
		t.Fatal(err)
	}
	if cfg, err := f.engine.loadConfig(t.Context()); err != nil || cfg.Base != "trunk" {
		t.Errorf("cfg = %+v, %v", cfg, err)
	}
	// Nor is it the branch that is checked out.
	git(t, f.owner, "remote", "set-head", "origin", "--delete")
	git(t, f.owner, "checkout", "--quiet", "--detach")
	if _, err := f.engine.loadConfig(t.Context()); err == nil || !strings.Contains(err.Error(), "check out the base branch") {
		t.Errorf("err = %v", err)
	}
}

func TestConfigMissingOnBase(t *testing.T) {
	f := newFixture(t)
	git(t, f.other, "rm", "--quiet", ".factory.yml")
	git(t, f.other, "commit", "--quiet", "--allow-empty", "-m", "no config")
	git(t, f.other, "push", "--quiet", "origin", "HEAD:main")
	f.add("feature")
	err := f.engine.WritePlans(t.Context())
	if err == nil {
		t.Fatal("no error")
	}
	contains(t, err.Error(), "commit and push", ".factory.yml", "main")
	if j := f.job(1); j.Stage != job.Queued {
		t.Errorf("job = %+v", j)
	}
}

func TestStickWritesWhatTheOwnerCanDo(t *testing.T) {
	for next, c := range map[job.Stage]struct {
		hash      string
		has, lack []string
	}{
		job.Queued: {"", []string{"`factory rework 1`", "`factory plan`", "`factory show 1`", "`factory drop 1`"},
			[]string{"factory approve", "factory run"}},
		at(job.PhaseNext): {"abc", []string{"`factory rework 1`", "from phase next", "tell the manager", "`factory rework 1 \"<note>\"`", "`factory approve 1`", "`factory run`", "plan.md", "`factory drop 1`"},
			[]string{"`factory plan`"}},
		at(job.PhaseWork): {"abc", []string{"`factory rework 1`", "from phase work", "tell the workers what to do", "The workers read the note", "`factory rework 1 \"<note>\"`", "`factory run`"},
			[]string{"`factory plan`", "tell the manager what to do", "the manager does not"}},
		at(job.PhaseReview): {"abc", []string{"`factory rework 1`", "from phase review", "`factory rework 1 \"<note>\"`", "starts a new pass", "`factory approve 1`", "`factory run`"},
			[]string{"`factory plan`"}},
	} {
		t.Run(string(next), func(t *testing.T) {
			f := newFixture(t)
			f.add("retry downloads\nsecond line")
			h := f.acquire(1)
			defer h.Release()
			h.Job.Stage, h.Job.Phase, h.Job.Pass, h.Job.PlanHash = job.Working, job.PhaseVerify, 2, c.hash
			if err := f.engine.stick(h, "no progress", next); err != nil {
				t.Fatal(err)
			}
			j := f.job(1)
			if j.Stage != job.Stuck || j.Next != next || j.StuckReason != "no progress" {
				t.Errorf("job = %+v", j)
			}
			path := f.path(1, "stuck.md")
			text := readFile(t, path)
			contains(t, text, append(c.has, "retry downloads", "Stage: working, pass 2, verify", "no progress")...)
			for _, lack := range c.lack {
				if strings.Contains(text, lack) {
					t.Errorf("%q does not apply:\n%s", lack, text)
				}
			}
			if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("stuck.md: %v, %v", fi.Mode(), err)
			}
		})
	}
}

func TestStickWritesFileBeforeStage(t *testing.T) {
	f := newFixture(t)
	f.add("feature")
	h := f.acquire(1)
	defer h.Release()
	// A directory in its place makes stuck.md impossible to write.
	writeFile(t, f.path(1, "stuck.md/x"), "x")
	if err := f.engine.stick(h, "why", job.Queued); err == nil {
		t.Error("no error")
	}
	if j := f.job(1); j.Stage != job.Queued {
		t.Errorf("job = %+v", j)
	}
	if left, _ := filepath.Glob(f.path(1, "*.tmp*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestPlanCurrent(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(planText("T"))
	h := f.acquire(j.ID)
	defer h.Release()
	path := f.path(j.ID, "plan.md")
	check := func(name string, want bool) {
		t.Helper()
		if got, err := f.engine.planCurrent(t.Context(), h); got != want || err != nil {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
	check("never approved", false)
	h.Job.PlanHash = plan.Hash([]byte(planText("T")))
	check("approved", true)
	writeFile(t, path, planText("T")+"\n")
	check("edited", false)
	writeFile(t, path, "not a plan")
	h.Job.PlanHash = plan.Hash([]byte("not a plan"))
	check("not a plan", false)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("missing", false)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.planCurrent(t.Context(), h); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file that cannot be read: err = %v", err)
	}
}

// addAfter queues a job that waits until job after is merged.
func (f *fixture) addAfter(feature string, after int) job.Job {
	f.t.Helper()
	j, err := f.store.AddAfter(feature, after)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

// A job that waits for another to be merged is not planned until it is.
func TestWaitingJobIsNotPlanned(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.script(answer{Final: planText("T")})
	f.openJob()
	f.addAfter("second", 1)
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	if j := f.job(2); j.Stage != job.Queued {
		t.Errorf("job = %+v", j)
	}
	if n := len(calls(t)); n != 0 {
		t.Errorf("%d calls", n)
	}
	if n := strings.Count(f.out.String(), "job 2: waits for job 1 to be merged"); n != 1 {
		t.Errorf("said %d times:\n%s", n, f.out)
	}
	// It asked the forge about job 1's PR.
	if !slices.Contains(p.calls, "State "+prURL(1)) {
		t.Errorf("calls = %v", p.calls)
	}
}

func TestWaitingJobIsPlannedOnceTheOtherIsMerged(t *testing.T) {
	for name, merge := range map[string]func(f *fixture, p *pulls){
		"done":         func(f *fixture, _ *pulls) { f.change(1, func(j *job.Job) { j.Stage = job.Done }) },
		"on the forge": func(_ *fixture, p *pulls) { p.states[prURL(1)] = "MERGED" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			p := f.pulls()
			f.script(answer{Final: planText("T")})
			f.openJob()
			f.addAfter("second", 1)
			merge(f, p)
			if err := f.engine.WritePlans(t.Context()); err != nil {
				t.Fatal(err)
			}
			if j := f.job(1); j.Stage != job.Done {
				t.Errorf("job 1 = %+v", j)
			}
			if j := f.job(2); j.Stage != job.PlanReady {
				t.Errorf("job 2 = %+v\n%s", j, f.out)
			}
			if strings.Contains(f.out.String(), "waits for") {
				t.Errorf("out:\n%s", f.out)
			}
		})
	}
}

// A job after one that will never be merged can never go on: the owner is
// told what to do.
func TestJobAfterAnEndedJobIsReported(t *testing.T) {
	for _, stage := range []job.Stage{job.Dropped, job.Closed} {
		t.Run(string(stage), func(t *testing.T) {
			f := newFixture(t)
			f.script(answer{Final: planText("T")})
			f.add("first")
			f.change(1, func(j *job.Job) { j.Stage = stage })
			f.addAfter("second", 1)
			if err := f.engine.WritePlans(t.Context()); err != nil {
				t.Fatal(err)
			}
			if j := f.job(2); j.Stage != job.Queued {
				t.Errorf("job = %+v", j)
			}
			if n := len(calls(t)); n != 0 {
				t.Errorf("%d calls", n)
			}
			oneLine := ""
			for line := range strings.Lines(f.out.String()) {
				if strings.HasPrefix(line, "job 2: ") {
					oneLine += line
				}
			}
			contains(t, oneLine, "job 1 was "+string(stage), "factory drop 2", "without `--after`")
		})
	}
}
