package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

func TestApproveBlockedByOpenQuestion(t *testing.T) {
	f := newFixture(t)
	j := f.specReady(withQuestion("T"))
	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("no error")
	}
	contains(t, err.Error(), "How often?")
	if got := f.job(j.ID); got.Stage != job.SpecReady || got.SpecHash != "" {
		t.Errorf("job = %+v", got)
	}
}

func TestApproveUsesFileOnDisk(t *testing.T) {
	f := newFixture(t)
	j := f.specReady(withQuestion("T"))
	edited := strings.Replace(withQuestion("T"), "  A:", "  A: three times", 1)
	writeFile(t, f.path(j.ID, "spec.md"), edited)
	f.change(j.ID, func(j *job.Job) { j.Cost = 1.5 })
	if err := f.engine.Approve(t.Context(), j.ID); err != nil {
		t.Fatal(err)
	}
	got := f.job(j.ID)
	if got.Stage != job.Approved || got.SpecHash != spec.Hash([]byte(edited)) {
		t.Errorf("job = %+v", got)
	}
	if got.RoundsLeft != 3 || !near(got.CostBudget, 21.5) || !near(got.Cost, 1.5) {
		t.Errorf("rounds %d, budget %v, cost %v", got.RoundsLeft, got.CostBudget, got.Cost)
	}
}

func TestApproveRefusesWhatIsNotASpec(t *testing.T) {
	f := newFixture(t)
	j := f.specReady("# T\n")
	if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), "spec.md") {
		t.Errorf("err = %v", err)
	}
	if err := os.Remove(f.path(j.ID, "spec.md")); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Approve(t.Context(), j.ID); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v", err)
	}
	if got := f.job(j.ID); got.Stage != job.SpecReady {
		t.Errorf("job = %+v", got)
	}
}

func TestApproveRefusedWhenBusy(t *testing.T) {
	f := newFixture(t)
	j := f.specReady(specText("T"))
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
	j := f.specReady(specText("T"))
	for _, stage := range []job.Stage{job.Queued, job.Specing, job.Rework, job.Building, job.Checking,
		job.Reviewing, job.Publishing, job.Done, job.Closed, job.Dropped} {
		f.change(j.ID, func(j *job.Job) { j.Stage = stage; j.SpecHash = "old" })
		if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), string(stage)) {
			t.Errorf("%s: err = %v", stage, err)
		}
		if got := f.job(j.ID).Stage; got != stage {
			t.Errorf("%s became %s", stage, got)
		}
	}
}

func TestApproveStuckNeedsChangedSpec(t *testing.T) {
	for _, stage := range []job.Stage{job.Stuck, job.PROpen} {
		t.Run(string(stage), func(t *testing.T) {
			f := newFixture(t)
			j := f.specReady(specText("T"))
			f.change(j.ID, func(j *job.Job) {
				j.Stage, j.SpecHash = stage, spec.Hash([]byte(specText("T")))
				j.BuilderTask, j.Head, j.CheckedHead, j.ReviewedHead = "task", "head", "head", "head"
				j.Cost, j.CostBudget = 20, 20
				if stage == job.Stuck {
					j.StuckReason, j.Next = "rounds exhausted", job.Building
				}
			})
			writeFile(t, f.path(j.ID, "stuck.md"), "stuck")
			before := f.job(j.ID)

			err := f.engine.Approve(t.Context(), j.ID)
			if err == nil {
				t.Fatal("an unchanged spec was approved")
			}
			contains(t, err.Error(), "factory rework 1")
			if got := f.job(j.ID); got.Stage != stage || got.CheckedHead != "head" {
				t.Errorf("job = %+v", got)
			}

			writeFile(t, f.path(j.ID, "spec.md"), withQuestion("T"))
			if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), "How often?") {
				t.Errorf("err = %v", err)
			}

			changed := specText("Changed")
			writeFile(t, f.path(j.ID, "spec.md"), changed)
			if err := f.engine.Approve(t.Context(), j.ID); err != nil {
				t.Fatal(err)
			}
			got := f.job(j.ID)
			if got.Stage != job.Approved || got.SpecHash != spec.Hash([]byte(changed)) {
				t.Errorf("job = %+v", got)
			}
			if got.Branch != before.Branch || got.BuilderTask != "task" || got.Head != "head" {
				t.Errorf("the work was forgotten: %+v", got)
			}
			if got.CheckedHead != "" || got.ReviewedHead != "" || got.StuckReason != "" || got.Next != "" {
				t.Errorf("earlier results still count: %+v", got)
			}
			if got.RoundsLeft != 3 || !near(got.CostBudget, 40) {
				t.Errorf("rounds %d, budget %v", got.RoundsLeft, got.CostBudget)
			}
			if exists(f.path(j.ID, "stuck.md")) {
				t.Error("stuck.md is still there")
			}
		})
	}
}

// The owner may edit the spec of a job that no run has started yet.
func TestApproveEditedSpecOfApprovedJob(t *testing.T) {
	f := newFixture(t)
	j := f.approved()
	f.change(j.ID, func(j *job.Job) { j.Cost, j.RoundsLeft, j.CostBudget = 1.5, 1, 2 })

	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("an unchanged spec was approved again")
	}
	contains(t, err.Error(), "job 1", "already approved", string(job.Approved))
	if got := f.job(j.ID); got.Stage != job.Approved || got.SpecHash != hashOf(specText("T")) || got.RoundsLeft != 1 {
		t.Errorf("job = %+v", got)
	}

	writeFile(t, f.path(j.ID, "spec.md"), withQuestion("T"))
	if err := f.engine.Approve(t.Context(), j.ID); err == nil || !strings.Contains(err.Error(), "How often?") {
		t.Errorf("err = %v", err)
	}

	changed := specText("Changed")
	writeFile(t, f.path(j.ID, "spec.md"), changed)
	if err := f.engine.Approve(t.Context(), j.ID); err != nil {
		t.Fatal(err)
	}
	got := f.job(j.ID)
	if got.Stage != job.Approved || got.SpecHash != hashOf(changed) {
		t.Errorf("job = %+v", got)
	}
	if got.RoundsLeft != 3 || !near(got.CostBudget, 21.5) || !near(got.Cost, 1.5) {
		t.Errorf("rounds %d, budget %v, cost %v", got.RoundsLeft, got.CostBudget, got.Cost)
	}
	contains(t, f.out.String(), "job 1: approved")
}

func TestApproveKeepsStuckFileUntilSaved(t *testing.T) {
	f := newFixture(t)
	j := f.specReady(specText("T"))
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
	j := f.specReady(specText("T"))
	f.change(j.ID, func(j *job.Job) { j.Stage, j.Next = job.Stuck, job.Queued })
	err := f.engine.Approve(t.Context(), j.ID)
	if err == nil {
		t.Fatal("no error")
	}
	contains(t, err.Error(), "never approved", "factory rework 1")
}

func TestRejectReasonReachesNextSpec(t *testing.T) {
	f := newFixture(t)
	f.script(
		fakebin.Response{Final: specText("First")},
		fakebin.Response{Final: specText("Second")},
		fakebin.Response{Final: specText("Third")},
	)
	f.add("feature")
	write := func() {
		t.Helper()
		if err := f.engine.WriteSpecs(t.Context()); err != nil {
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
	contains(t, fakebin.Calls(t)[1].Prompt, "rejected the previous spec", "covers the wrong client")
	reject("still too wide")
	write()
	contains(t, fakebin.Calls(t)[2].Prompt, "still too wide")

	for name, title := range map[string]string{"spec.md": "Third", "spec.rejected-1.md": "First", "spec.rejected-2.md": "Second"} {
		if got := readFile(t, f.path(1, name)); got != specText(title) {
			t.Errorf("%s = %q", name, got)
		}
	}
	if j := f.job(1); j.Stage != job.SpecReady || j.RejectReason != "" {
		t.Errorf("job = %+v", j)
	}
}

func TestRejectRefused(t *testing.T) {
	f := newFixture(t)
	j := f.specReady(specText("T"))
	if err := f.engine.Reject(t.Context(), j.ID, " \n"); err == nil {
		t.Error("a reason is required")
	}
	// Writing a new spec starts from a new clone, so it must not be possible
	// for a job whose clone holds work.
	for name, edit := range map[string]func(*job.Job){
		"commits": func(j *job.Job) { j.Head = "abc" },
		"task":    func(j *job.Job) { j.BuilderTask = "abc" },
		"PR":      func(j *job.Job) { j.PRURL = "abc" },
		"a round": func(j *job.Job) { j.Round = 1 },
	} {
		f.change(j.ID, edit)
		if err := f.engine.Reject(t.Context(), j.ID, "why"); err == nil || !strings.Contains(err.Error(), "factory approve 1") {
			t.Errorf("job with %s: err = %v", name, err)
		}
		f.change(j.ID, func(j *job.Job) { j.Head, j.BuilderTask, j.PRURL, j.Round = "", "", "", 0 })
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
	j := f.specReady(specText("T"))
	f.change(j.ID, func(j *job.Job) { j.SpecHash = "approved before it was edited" })
	if err := f.engine.Reject(t.Context(), j.ID, "why"); err != nil {
		t.Fatal(err)
	}
	// Otherwise the rejected spec could be approved if the next one fails.
	if got := f.job(j.ID); got.SpecHash != "" {
		t.Errorf("job = %+v", got)
	}
}

func TestDropRemovesCloneKeepsFiles(t *testing.T) {
	f := newFixture(t)
	f.script(fakebin.Response{Final: specText("T")})
	f.add("feature")
	if err := f.engine.WriteSpecs(t.Context()); err != nil {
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
	ended := f.orphan(1, "build.pid")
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
	for _, name := range []string{"spec.md", "spec-events.jsonl", "job.json"} {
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
	for _, stage := range []job.Stage{job.Queued, job.Specing, job.SpecReady, job.Approved, job.Rework, job.Building,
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
