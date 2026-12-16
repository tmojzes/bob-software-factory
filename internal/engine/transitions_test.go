package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if got.RoundsLeft != 3 || got.Cost != tokens(1.5) {
		t.Errorf("rounds %d, cost %v", got.RoundsLeft, got.Cost)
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
	for _, stage := range []job.Stage{job.Queued, job.Planning, job.Rework, job.Building, job.Checking,
		job.Reviewing, job.Publishing, job.Done, job.Closed, job.Dropped} {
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
				j.Cost = tokens(20)
				if stage == job.Stuck {
					j.StuckReason, j.Next = "rounds exhausted", job.Building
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
			if got.RoundsLeft != 3 || got.Cost != tokens(20) {
				t.Errorf("rounds %d, cost %v", got.RoundsLeft, got.Cost)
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
	f.change(j.ID, func(j *job.Job) { j.Cost, j.RoundsLeft = tokens(1.5), 1 })

	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("an unchanged plan was approved again")
	}
	contains(t, err.Error(), "job 1", "already approved", string(job.Approved))
	if got := f.job(j.ID); got.Stage != job.Approved || got.PlanHash != hashOf(planText("T")) || got.RoundsLeft != 1 {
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
	if got.Stage != job.Approved || got.PlanHash != hashOf(changed) {
		t.Errorf("job = %+v", got)
	}
	if got.RoundsLeft != 3 || got.Cost != tokens(1.5) {
		t.Errorf("rounds %d, cost %v", got.RoundsLeft, got.Cost)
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
	// Writing a new plan starts from a new clone, so it must not be possible
	// for a job whose clone holds work.
	for name, edit := range map[string]func(*job.Job){
		"commits": func(j *job.Job) { j.Head = "abc" },
		"PR":      func(j *job.Job) { j.PRURL = "abc" },
		"a round": func(j *job.Job) { j.Round = 1 },
	} {
		f.change(j.ID, edit)
		if err := f.engine.Reject(t.Context(), j.ID, "why"); err == nil || !strings.Contains(err.Error(), "factory approve 1") {
			t.Errorf("job with %s: err = %v", name, err)
		}
		f.change(j.ID, func(j *job.Job) { j.Head, j.PRURL, j.Round = "", "", 0 })
	}
	f.change(j.ID, func(j *job.Job) { j.Stage = job.Building })
	if err := f.engine.Reject(t.Context(), j.ID, "why"); err == nil || !strings.Contains(err.Error(), "building") {
		t.Errorf("err = %v", err)
	}
	if got := f.job(j.ID); got.Stage != job.Building || got.RejectReason != "" {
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
	if !exists(f.path(1, "clone")) {
		t.Fatal("the clone of a busy job was removed")
	}

	// A step of a factory that was killed may still be writing to the clone.
	ended := f.running(1, "build.pid")
	if err := f.engine.Drop(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if !ended() {
		t.Error("an interrupted step is still running")
	}
	if j := f.job(1); j.Stage != job.Dropped {
		t.Errorf("job = %+v", j)
	}
	if exists(f.path(1, "clone")) {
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
	for _, stage := range []job.Stage{job.Queued, job.Planning, job.PlanReady, job.Approved, job.Rework, job.Building,
		job.Checking, job.Reviewing, job.Publishing, job.PROpen, job.Stuck, job.Closed, job.Done} {
		f.change(1, func(j *job.Job) { j.Stage = stage })
		writeFile(t, f.path(1, "clone/x"), "x")
		err := f.engine.Drop(t.Context(), 1)
		dropped, removed := f.job(1).Stage == job.Dropped, !exists(f.path(1, "clone"))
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
	writeFile(t, f.path(1, "rounds/1/x"), "x")
	for _, target := range []string{outside, f.path(1, "rounds")} {
		if err := os.Symlink(target, f.path(1, "clone")); err != nil {
			t.Fatal(err)
		}
		if err := f.engine.Drop(t.Context(), 1); err == nil {
			t.Errorf("%s: no error", target)
		}
		if !exists(filepath.Join(outside, "precious")) || !exists(f.path(1, "rounds/1/x")) {
			t.Errorf("removed through a link to %s", target)
		}
		if err := os.Remove(f.path(1, "clone")); err != nil {
			t.Fatal(err)
		}
	}
}
