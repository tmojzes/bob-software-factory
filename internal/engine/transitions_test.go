package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

func TestApproveBlockedByOpenQuestion(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(withQuestion("T"))
	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("no error")
	}
	contains(t, err.Error(), "How often?")
	if got := f.job(j.ID); got.Stage != job.PlanReady || got.PlanHash != "" {
		t.Errorf("job = %+v", got)
	}
}

func TestApproveUsesFileOnDisk(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(withQuestion("T"))
	edited := strings.Replace(withQuestion("T"), "  A:", "  A: three times", 1)
	writeFile(t, f.path(j.ID, "plan.md"), edited)
	f.change(j.ID, func(j *job.Job) { j.Cost = tokens(1.5) })
	if err := f.engine.Approve(t.Context(), j.ID); err != nil {
		t.Fatal(err)
	}
	got := f.job(j.ID)
	if got.Stage != job.Approved || got.PlanHash != plan.Hash([]byte(edited)) {
		t.Errorf("job = %+v", got)
	}
	if got.Pass != 1 || got.Phase != job.PhaseNext || got.Cost != tokens(1.5) {
		t.Errorf("pass %d, phase %s, cost %v", got.Pass, got.Phase, got.Cost)
	}
}

func TestApproveRefusesWhatIsNotAPlan(t *testing.T) {
	f := newFixture(t)
	j := f.planReady("# T\n")
	if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), "plan.md") {
		t.Errorf("err = %v", err)
	}
	if err := os.Remove(f.path(j.ID, "plan.md")); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Approve(t.Context(), j.ID); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v", err)
	}
	if got := f.job(j.ID); got.Stage != job.PlanReady {
		t.Errorf("job = %+v", got)
	}
}

func TestApproveRefusedWhenBusy(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(planText("T"))
	h := f.acquire(j.ID)
	defer h.Release()
	if err := f.engine.Approve(t.Context(), j.ID); !errors.Is(err, job.ErrBusy) {
		t.Errorf("err = %v", err)
	}
	if err := f.engine.Reject(t.Context(), j.ID, "why"); !errors.Is(err, job.ErrBusy) {
		t.Errorf("err = %v", err)
	}
	if err := f.engine.Approve(t.Context(), 99); !errors.Is(err, job.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestApproveWrongStage(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(planText("T"))
	for _, stage := range []job.Stage{job.Queued, job.Planning, job.Rework, job.Working,
		job.Publishing, job.Done, job.Closed, job.Dropped} {
		f.change(j.ID, func(j *job.Job) { j.Stage = stage; j.PlanHash = "old" })
		if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), string(stage)) {
			t.Errorf("%s: err = %v", stage, err)
		}
		if got := f.job(j.ID).Stage; got != stage {
			t.Errorf("%s became %s", stage, got)
		}
	}
}

func TestApproveStuckNeedsChangedPlan(t *testing.T) {
	for _, stage := range []job.Stage{job.Stuck, job.PROpen} {
		t.Run(string(stage), func(t *testing.T) {
			f := newFixture(t)
			j := f.planReady(planText("T"))
			f.change(j.ID, func(j *job.Job) {
				j.Stage, j.PlanHash = stage, plan.Hash([]byte(planText("T")))
				j.Head, j.CheckedHead, j.ReviewedHead = "head", "head", "head"
				j.Cost, j.Pass, j.Progress = tokens(20), 3, []job.OpenWork{{Findings: 2}}
				if stage == job.Stuck {
					j.StuckReason, j.Next = "no progress", at(job.PhaseVerify)
				}
			})
			writeFile(t, f.path(j.ID, "stuck.md"), "stuck")
			before := f.job(j.ID)

			err := f.engine.Approve(t.Context(), j.ID)
			if err == nil {
				t.Fatal("an unchanged plan was approved")
			}
			contains(t, err.Error(), "factory rework 1")
			if got := f.job(j.ID); got.Stage != stage || got.CheckedHead != "head" {
				t.Errorf("job = %+v", got)
			}

			writeFile(t, f.path(j.ID, "plan.md"), withQuestion("T"))
			if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), "How often?") {
				t.Errorf("err = %v", err)
			}

			changed := planText("Changed")
			writeFile(t, f.path(j.ID, "plan.md"), changed)
			if err := f.engine.Approve(t.Context(), j.ID); err != nil {
				t.Fatal(err)
			}
			got := f.job(j.ID)
			if got.Stage != job.Approved || got.PlanHash != plan.Hash([]byte(changed)) {
				t.Errorf("job = %+v", got)
			}
			if got.Branch != before.Branch || got.Head != "head" {
				t.Errorf("the work was forgotten: %+v", got)
			}
			if got.CheckedHead != "" || got.ReviewedHead != "" || got.StuckReason != "" || got.Next != "" {
				t.Errorf("earlier results still count: %+v", got)
			}
			// It goes on with a new pass, whose decision is for the new plan.
			if got.Pass != 4 || got.Phase != job.PhaseNext || got.Progress != nil || got.Cost != tokens(20) {
				t.Errorf("job = %+v", got)
			}
			if exists(f.path(j.ID, "stuck.md")) {
				t.Error("stuck.md is still there")
			}
		})
	}
}

// The owner may edit the plan of a job that no run has started yet.
func TestApproveEditedPlanOfApprovedJob(t *testing.T) {
	f := newFixture(t)
	j := f.approved()
	f.change(j.ID, func(j *job.Job) { j.Cost, j.Progress = tokens(1.5), []job.OpenWork{{Findings: 2}} })

	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("an unchanged plan was approved again")
	}
	contains(t, err.Error(), "job 1", "already approved", string(job.Approved))
	if got := f.job(j.ID); got.Stage != job.Approved || got.PlanHash != hashOf(planText("T")) || got.Progress == nil {
		t.Errorf("job = %+v", got)
	}

	writeFile(t, f.path(j.ID, "plan.md"), withQuestion("T"))
	if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), "How often?") {
		t.Errorf("err = %v", err)
	}

	// A run that halted may have saved a next decision of the pass, for the
	// plan before.
	if err := decide.Append(f.path(j.ID, "decisions.jsonl"), decide.Record{Time: time.Now(), Pass: 1, Kind: kindNext, Decision: []byte(`{"failures":{},"pieces":[{"instruction":"old"}]}`)}); err != nil {
		t.Fatal(err)
	}
	changed := planText("Changed")
	writeFile(t, f.path(j.ID, "plan.md"), changed)
	if err := f.engine.Approve(t.Context(), j.ID); err != nil {
		t.Fatal(err)
	}
	got := f.job(j.ID)
	if got.Stage != job.Approved || got.PlanHash != hashOf(changed) {
		t.Errorf("job = %+v", got)
	}
	// A new pass, so that no decision for the plan before is used for it.
	if got.Progress != nil || got.Pass != 2 || got.Cost != tokens(1.5) {
		t.Errorf("job = %+v", got)
	}
	if _, ok, err := decide.Last(f.path(j.ID, "decisions.jsonl"), got.Pass, kindNext); ok || err != nil {
		t.Errorf("the new pass has a decision already: %v, %v", ok, err)
	}
	contains(t, f.out.String(), "job 1: approved")
}

func TestApproveKeepsStuckFileUntilSaved(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(planText("T"))
	writeFile(t, f.path(j.ID, "stuck.md"), "stuck")
	// A hook of the fetch makes saving fail after the job was read.
	hook := filepath.Join(f.owner, ".git", "hooks", "reference-transaction")
	file := f.path(j.ID, "job.json")
	writeFile(t, hook, "#!/bin/sh\n[ -d '"+file+"' ] || { rm '"+file+"' && mkdir '"+file+"'; }\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	f.upstream("new.txt", "something to fetch")
	if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), "job.json") {
		t.Errorf("err = %v", err)
	}
	if !exists(f.path(j.ID, "stuck.md")) {
		t.Error("stuck.md was removed before the stage was saved")
	}
}

func TestApproveStuckThatWasNeverApproved(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(planText("T"))
	f.change(j.ID, func(j *job.Job) { j.Stage, j.Next = job.Stuck, job.Queued })
	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("no error")
	}
	contains(t, err.Error(), "never approved", "factory rework 1")
}

func TestRejectReasonReachesNextPlan(t *testing.T) {
	f := newFixture(t)
	f.script(
		answer{Final: planText("First")},
		answer{Final: planText("Second")},
		answer{Final: planText("Third")},
	)
	f.add("feature")
	write := func() {
		t.Helper()
		if err := f.engine.WritePlans(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(why string) {
		t.Helper()
		if err := f.engine.Reject(t.Context(), 1, why); err != nil {
			t.Fatal(err)
		}
		if j := f.job(1); j.Stage != job.Queued || j.RejectReason != why {
			t.Errorf("job = %+v", j)
		}
	}
	write()
	reject("covers the wrong client")
	write()
	contains(t, calls(t)[1].Prompt, "rejected the previous plan", "covers the wrong client")
	reject("still too wide")
	write()
	contains(t, calls(t)[2].Prompt, "still too wide")

	for name, title := range map[string]string{"plan.md": "Third", "plan.rejected-1.md": "First", "plan.rejected-2.md": "Second"} {
		if got := readFile(t, f.path(1, name)); got != planText(title) {
			t.Errorf("%s = %q", name, got)
		}
	}
	if j := f.job(1); j.Stage != job.PlanReady || j.RejectReason != "" {
		t.Errorf("job = %+v", j)
	}
}

func TestRejectRefused(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(planText("T"))
	if err := f.engine.Reject(t.Context(), j.ID, " \n"); err == nil {
		t.Error("a reason is required")
	}
	// The work done is for the plan that was approved, so a job that has
	// any may not have its plan written anew.
	for name, edit := range map[string]func(*job.Job){
		"commits": func(j *job.Job) { j.Head = "abc" },
		"PR":      func(j *job.Job) { j.PRURL = "abc" },
		"work":    func(j *job.Job) { j.TaskHead = "abc" },
	} {
		f.change(j.ID, edit)
		if err := f.engine.Reject(t.Context(), j.ID, "why"); err == nil || !strings.Contains(err.Error(), "factory approve 1") {
			t.Errorf("job with %s: err = %v", name, err)
		}
		f.change(j.ID, func(j *job.Job) { j.Head, j.PRURL, j.TaskHead = "", "", "" })
	}
	f.change(j.ID, func(j *job.Job) { j.Stage = job.Working })
	if err := f.engine.Reject(t.Context(), j.ID, "why"); err == nil || !strings.Contains(err.Error(), "working") {
		t.Errorf("err = %v", err)
	}
	if got := f.job(j.ID); got.Stage != job.Working || got.RejectReason != "" {
		t.Errorf("job = %+v", got)
	}
}

func TestRejectForgetsEarlierApproval(t *testing.T) {
	f := newFixture(t)
	j := f.planReady(planText("T"))
	f.change(j.ID, func(j *job.Job) { j.PlanHash = "approved before it was edited" })
	if err := f.engine.Reject(t.Context(), j.ID, "why"); err != nil {
		t.Fatal(err)
	}
	// Otherwise the rejected plan could be approved if the next one fails.
	if got := f.job(j.ID); got.PlanHash != "" {
		t.Errorf("job = %+v", got)
	}
}

func TestDropRemovesCloneKeepsFiles(t *testing.T) {
	f := newFixture(t)
	f.script(answer{Final: planText("T")})
	f.add("feature")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}

	h := f.acquire(1)
	if err := f.engine.Drop(t.Context(), 1); !errors.Is(err, job.ErrBusy) {
		t.Errorf("busy: err = %v", err)
	}
	h.Release()
	if !exists(f.path(1, "task")) {
		t.Fatal("the clone of a busy job was removed")
	}

	// A step of a factory that was killed may still be writing to the clone.
	ended := f.running(1, "worker-1.pid")
	if err := f.engine.Drop(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if !ended() {
		t.Error("an interrupted step is still running")
	}
	if j := f.job(1); j.Stage != job.Dropped {
		t.Errorf("job = %+v", j)
	}
	if exists(f.path(1, "task")) {
		t.Error("the clone is still there")
	}
	for _, name := range []string{"plan.md", "plan-events.jsonl", "job.json"} {
		if !exists(f.path(1, name)) {
			t.Errorf("%s is gone", name)
		}
	}
	// Again, for a job without a clone.
	if err := f.engine.Drop(t.Context(), 1); err != nil {
		t.Errorf("second drop: %v", err)
	}
}

func TestDropAllowedFromAnyStageExceptDone(t *testing.T) {
	f := newFixture(t)
	f.add("feature")
	for _, stage := range []job.Stage{job.Queued, job.Planning, job.PlanReady, job.Approved, job.Rework, job.Working,
		job.Publishing, job.PROpen, job.Stuck, job.Closed, job.Done} {
		f.change(1, func(j *job.Job) { j.Stage = stage })
		writeFile(t, f.path(1, "task/x"), "x")
		err := f.engine.Drop(t.Context(), 1)
		dropped, removed := f.job(1).Stage == job.Dropped, !exists(f.path(1, "task"))
		if want := stage != job.Done; (err == nil) != want || dropped != want || removed != want {
			t.Errorf("%s: err = %v, dropped %v, clone removed %v", stage, err, dropped, removed)
		}
	}
}

func TestDropNeverLeavesTheJobDirectory(t *testing.T) {
	f := newFixture(t)
	f.add("feature")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "precious"), "x")
	writeFile(t, f.path(1, "passes/1/x"), "x")
	for _, target := range []string{outside, f.path(1, "passes")} {
		if err := os.Symlink(target, f.path(1, "task")); err != nil {
			t.Fatal(err)
		}
		if err := f.engine.Drop(t.Context(), 1); err == nil {
			t.Errorf("%s: no error", target)
		}
		if !exists(filepath.Join(outside, "precious")) || !exists(f.path(1, "passes/1/x")) {
			t.Errorf("removed through a link to %s", target)
		}
		if err := os.Remove(f.path(1, "task")); err != nil {
			t.Fatal(err)
		}
	}
}

// plannedAtBase is a plan-ready job whose plan's gates come from the base as
// it is on the origin now.
func (f *fixture) plannedAtBase(md string) job.Job {
	f.t.Helper()
	j := f.planReady(md)
	base := git(f.t, f.origin, "rev-parse", "main")
	f.change(j.ID, func(j *job.Job) { j.GatesBase = base })
	return f.job(j.ID)
}

// dropUpstream removes a file from the origin's main branch.
func (f *fixture) dropUpstream(path string) {
	f.t.Helper()
	git(f.t, f.other, "rm", "--quiet", "--", path)
	git(f.t, f.other, "commit", "--quiet", "-m", "remove "+path)
	git(f.t, f.other, "push", "--quiet", "origin", "HEAD:main")
}

func TestApproveAfterTheBaseBrokeAGate(t *testing.T) {
	f := newFixture(t)
	f.upstream("ok", "x\n")
	f.checks(`"test -f ok"`)
	j := f.plannedAtBase(gatedPlan("T", "- `test -f ok`: green at base, must pass"))
	f.dropUpstream("ok")

	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("approve took a plan with a gate the base broke")
	}
	contains(t, err.Error(), "test -f ok", "must pass", "not this task")
	got := f.job(j.ID)
	if got.Stage != job.PlanReady || got.PlanHash != "" {
		t.Errorf("job = %+v", got)
	}
	if want := git(t, f.origin, "rev-parse", "main"); got.GatesBase != want {
		t.Errorf("GatesBase = %q, want %q", got.GatesBase, want)
	}
	md := readFile(t, f.path(j.ID, "plan.md"))
	contains(t, md, "- `test -f ok`: red at base, <must pass | not this task: reason>")
	contains(t, f.out.String(), "`test -f ok` is red on the base now")

	edited := strings.Replace(md, "<must pass | not this task: reason>", "not this task: broken upstream", 1)
	writeFile(t, f.path(j.ID, "plan.md"), edited)
	if err := f.engine.Approve(t.Context(), j.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.job(j.ID); got.Stage != job.Approved || got.PlanHash != hashOf(edited) {
		t.Errorf("job = %+v", got)
	}
	if got := readFile(t, f.path(j.ID, "plan.md")); got != edited {
		t.Errorf("approve rewrote the owner's choice: %q", got)
	}
}

func TestApproveAfterAGateTurnedGreen(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test -f ok"`)
	j := f.plannedAtBase(gatedPlan("T", "- `test -f ok`: red at base, not this task: not yet"))
	f.upstream("ok", "x\n")

	if err := f.engine.Approve(t.Context(), j.ID); err != nil {
		t.Fatal(err)
	}
	md := readFile(t, f.path(j.ID, "plan.md"))
	contains(t, md, "- `test -f ok`: green at base, must pass")
	if strings.Contains(md, "not this task") {
		t.Errorf("plan.md = %q", md)
	}
	contains(t, f.out.String(), "`test -f ok` is green on the base now, so it must pass")
	got := f.job(j.ID)
	if got.Stage != job.Approved || got.PlanHash != hashOf(md) {
		t.Errorf("job = %+v, plan hash %s", got, hashOf(md))
	}
	if want := git(t, f.origin, "rev-parse", "main"); got.GatesBase != want {
		t.Errorf("GatesBase = %q, want %q", got.GatesBase, want)
	}
}

func TestApproveAfterTheGatesChanged(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true", "false"`)
	// The plan was written for the gate "true" alone, on this very base.
	j := f.plannedAtBase(planText("T"))

	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("approve took a plan that has no choice for a new red gate")
	}
	contains(t, err.Error(), "gates need a choice before approval: false")
	md := readFile(t, f.path(j.ID, "plan.md"))
	contains(t, md, "- `true`: green at base, must pass\n- `false`: red at base, <must pass | not this task: reason>")
	if got := f.job(j.ID); got.Stage != job.PlanReady || got.PlanHash != "" {
		t.Errorf("job = %+v", got)
	}

	// The gate is dropped from the config again: its line goes, and the plan holds.
	f.checks(`"true"`)
	f.change(j.ID, func(j *job.Job) { j.GatesBase = git(t, f.origin, "rev-parse", "main") })
	if err := f.engine.Approve(t.Context(), j.ID); err != nil {
		t.Fatal(err)
	}
	md = readFile(t, f.path(j.ID, "plan.md"))
	if strings.Contains(md, "`false`") {
		t.Errorf("plan.md still has the removed gate: %q", md)
	}
	if got := f.job(j.ID); got.Stage != job.Approved || got.PlanHash != hashOf(md) {
		t.Errorf("job = %+v", got)
	}
}

// A gate that the plan has as red on this very base, which is green when the
// gates run there again, must pass, and the plan is approved. So it is after
// base-gates/ is deleted, or for a gate that was red only because of where it ran.
func TestApproveAfterAGateRanGreenOnTheSameBase(t *testing.T) {
	f := newFixture(t)
	j := f.plannedAtBase(gatedPlan("T", "- `true`: red at base, not this task: it failed here"))

	if err := f.engine.Approve(t.Context(), j.ID); err != nil {
		t.Fatal(err)
	}
	md := readFile(t, f.path(j.ID, "plan.md"))
	contains(t, md, "- `true`: green at base, must pass")
	if got := f.job(j.ID); got.Stage != job.Approved || got.PlanHash != hashOf(md) {
		t.Errorf("job = %+v, plan hash %s", got, hashOf(md))
	}
}

func TestApproveRefusesAGreenGateLeftAside(t *testing.T) {
	f := newFixture(t)
	j := f.plannedAtBase(gatedPlan("T", "- `true`: green at base, not this task: it is slow"))

	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("approve let a green gate be left aside")
	}
	contains(t, err.Error(), `gate "true" is green at the base, so it must pass`)
	if got := f.job(j.ID); got.Stage != job.PlanReady || got.PlanHash != "" {
		t.Errorf("job = %+v", got)
	}
}
