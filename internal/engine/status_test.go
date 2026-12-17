package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

func (f *fixture) settle() {
	f.t.Helper()
	if err := f.engine.Settle(f.t.Context()); err != nil {
		f.t.Fatalf("%v\n%s", err, f.out)
	}
}

func (f *fixture) rows() []Row {
	f.t.Helper()
	rows, err := f.engine.Rows(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

// needs is what the row of a job says.
func (f *fixture) needs(id int) string {
	f.t.Helper()
	for _, r := range f.rows() {
		if r.ID == id {
			return r.NeedsYou
		}
	}
	f.t.Fatalf("no row for job %d", id)
	return ""
}

// repositories are what is in a job's directory for its work only, and
// records what is there to stay.
var (
	repositories = []string{"task", "task.partial", "task.index", "workers", "verify", "verify.new", "verify.old", "verify.index", "verify.push", "verify.push.left-123"}
	records      = []string{"plan.md", "plan-events.jsonl", "passes/1/findings.md", "verified/x", "task.txt/x"}
)

// fill gives a job its files.
func (f *fixture) fill(id int) {
	f.t.Helper()
	for _, name := range repositories {
		writeFile(f.t, f.path(id, filepath.Join(name, "dir", "x")), "x")
	}
	for _, name := range records {
		writeFile(f.t, f.path(id, name), planText("T"))
	}
	writeFile(f.t, f.path(id, "stuck.md"), "stuck")
	// As a check may leave it.
	if err := os.Chmod(f.path(id, "verify/dir"), 0o500); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { os.Chmod(f.path(id, "verify/dir"), 0o700) })
}

// cleaned fails the test unless only the records of a job are left, or all.
func (f *fixture) cleaned(id int, want bool) {
	f.t.Helper()
	for _, name := range append([]string{"stuck.md"}, repositories...) {
		if exists(f.path(id, name)) == want {
			f.t.Errorf("job %d: %s exists: %v", id, name, !want)
		}
	}
	for _, name := range records {
		if !exists(f.path(id, name)) {
			f.t.Errorf("job %d: %s is gone", id, name)
		}
	}
}

func TestSettle(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	for id, c := range []struct {
		stage job.Stage
		state string
		want  job.Stage
	}{
		{},
		{job.PROpen, "MERGED", job.Done},
		{job.PROpen, "CLOSED", job.Closed},
		{job.PROpen, "OPEN", job.PROpen},
		{job.Stuck, "MERGED", job.Done},
		{job.Rework, "CLOSED", job.Closed},
		{job.PlanReady, "MERGED", job.Done},
		{job.Dropped, "MERGED", job.Dropped},
		{job.Closed, "MERGED", job.Closed},
	} {
		if id == 0 {
			continue
		}
		f.openJob()
		f.fill(id)
		f.change(id, func(j *job.Job) { j.Stage, j.Next, j.StuckReason = c.stage, at(job.PhaseNext), "why" })
		p.states[prURL(id)] = c.state
		defer func() {
			if j := f.job(id); j.Stage != c.want || j.CheckedHead != "checked" {
				t.Errorf("job = %+v, want %s", j, c.want)
			}
			f.cleaned(id, c.want == job.Done || c.want == job.Closed)
		}()
	}
	f.planReady(planText("T")) // without a PR
	f.settle()
	var asked []string
	for id := 1; id <= 6; id++ {
		asked = append(asked, "State "+prURL(id))
	}
	if !slices.Equal(p.calls, asked) {
		t.Errorf("calls = %v", p.calls)
	}
	contains(t, f.out.String(), "job 1: ", "merged", "job 2: ", "closed")
	if strings.Contains(f.out.String(), "warning") {
		t.Errorf("out:\n%s", f.out)
	}
	f.settle()
}

// What the owner's repo keeps of a job goes when the job ends, and nothing
// else does.
func TestEndForgetsTheBranch(t *testing.T) {
	for name, end := range map[string]func(f *fixture){
		"merged": func(f *fixture) {
			f.pulls().states[prURL(1)] = "MERGED"
			f.settle()
		},
		"dropped": func(f *fixture) {
			if err := f.engine.Drop(f.t.Context(), 1); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			j := f.publishedJob()
			git(t, f.owner, "update-ref", "refs/factory/origin/"+j.Branch, j.PushedHead)
			git(t, f.owner, "update-ref", "refs/factory/jobs/factory/9-other", j.PushedHead)
			// As a push that was killed leaves its worktree.
			git(t, f.owner, "worktree", "add", "--quiet", "--detach", f.path(1, "verify.push"), j.PushedHead)
			end(f)
			if refs := git(t, f.owner, "for-each-ref", "--format=%(refname)", "refs/factory/"); refs != "refs/factory/jobs/factory/9-other" {
				t.Errorf("refs:\n%s", refs)
			}
			if trees := git(t, f.owner, "worktree", "list"); strings.Contains(trees, "verify.push") {
				t.Errorf("worktrees:\n%s", trees)
			}
			if j := f.job(1); j.Stage != job.Done && j.Stage != job.Dropped {
				t.Errorf("job = %+v\n%s", j, f.out)
			}
		})
	}
}

func TestSettleWithoutGH(t *testing.T) {
	f := newFixture(t)
	fakebin.GHScript(t, []fakebin.GHRule{
		{Match: "pr view " + prURL(1), Responses: []fakebin.GHResponse{{Stderr: "log in first", Exit: 4}}},
		{Match: "pr view " + prURL(2), Responses: []fakebin.GHResponse{{Stdout: `{"state":"MERGED"}`}}},
	})
	f.openJob()
	f.openJob()
	f.fill(1)
	before := f.job(1)
	f.settle()
	f.same(before)
	f.cleaned(1, false)
	if f.job(2).Stage != job.Done {
		t.Errorf("job = %+v", f.job(2))
	}
	contains(t, f.out.String(), "warning: job 1: ", "log in first")
	if n := strings.Count(f.out.String(), "warning"); n != 1 {
		t.Errorf("%d warnings", n)
	}
	if rows := f.rows(); len(rows) != 2 || rows[0].NeedsYou != "review PR" {
		t.Errorf("rows = %+v", rows)
	}
	// What needs no network is done all the same.
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	f.settle()
	if !f.job(1).PROutdated {
		t.Errorf("job = %+v", f.job(1))
	}
}

func TestSettleLeavesBusyJobs(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	before := f.openJob()
	f.openJob()
	p.states[prURL(1)], p.states[prURL(2)] = "MERGED", "MERGED"
	h := f.acquire(1)
	f.settle()
	f.same(before)
	if f.job(2).Stage != job.Done || !slices.Equal(p.calls, []string{"State " + prURL(2)}) || strings.Contains(f.out.String(), "job 1") {
		t.Errorf("calls = %v\n%s", p.calls, f.out)
	}
	h.Release()

	// A run must not find a job in use because GitHub takes its time.
	var held *job.Handle
	p.during = func() { held = f.acquire(1) }
	f.settle()
	f.same(before)
	if held == nil {
		t.Fatal("the PR's state was not asked for")
	}
	held.Release()
	for name, change := range map[string]func(j *job.Job){
		"another PR": func(j *job.Job) { j.PRURL = prURL(3) },
		"dropped":    func(j *job.Job) { j.Stage = job.Dropped },
	} {
		p.during = func() { f.change(1, change) }
		f.settle()
		if j := f.job(1); j.Stage == job.Done {
			t.Errorf("%s: job = %+v", name, j)
		}
		f.change(1, func(j *job.Job) { *j = before })
	}
	p.during = nil
	f.settle()
	if f.job(1).Stage != job.Done {
		t.Errorf("job = %+v", f.job(1))
	}
}

func TestSettleFinishesAnInterruptedCleanup(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	for id, stage := range []job.Stage{"", job.Done, job.Closed} {
		if id > 0 {
			f.openJob()
			f.fill(id)
			f.change(id, func(j *job.Job) { j.Stage = stage })
		}
	}
	h := f.acquire(1)
	f.settle()
	f.cleaned(1, false)
	f.cleaned(2, true)
	h.Release()
	ended := f.running(1, "worker-1.pid")
	f.settle()
	f.cleaned(1, true)
	if !ended() || f.job(1).Stage != job.Done || f.job(2).Stage != job.Closed || len(p.calls) != 0 {
		t.Errorf("calls = %v, job = %+v", p.calls, f.job(1))
	}
}

func TestSettleEndsWhatIsLeftRunning(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.openJob()
	f.fill(1)
	p.states[prURL(1)] = "MERGED"
	// A reviewer cannot leave a child: it runs no bash. A killed worker can,
	// and it is that kind of leftover that Settle ends.
	ended := f.running(1, "worker-1.pid")
	f.settle()
	if !ended() {
		t.Error("an interrupted step is still running")
	}
	f.cleaned(1, true)
}

func TestSettleSavesBeforeItRemoves(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.openJob()
	f.openJob()
	f.fill(1)
	p.states[prURL(1)], p.states[prURL(2)] = "MERGED", "MERGED"
	// The save of job 1 must fail mid-settle. An immutable job.json is
	// replaced by neither root nor anyone else; without the capability to
	// set that flag, a non-root owner makes the job's directory read-only
	// instead, and root without the capability skips, since no pre-set
	// failure reaches the save there. A read-only directory would not stop
	// root, and a directory in place of job.json would stop Store.List and
	// Acquire from reading the job at all, before the save the test is
	// about is reached.
	jobFile := f.path(1, "job.json")
	if makeImmutable(t, jobFile) {
		t.Cleanup(func() { clearImmutable(t, jobFile) })
	} else if os.Geteuid() != 0 {
		// The flag needs a capability that ordinary users do not have. A
		// non-root owner can still make the job's directory read-only, which
		// fails the save at the temporary file's creation, as it always did
		// on the owner's machine.
		dir := f.store.Dir(1)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
	} else {
		t.Skipf("job.json cannot be made immutable here, and root writes a read-only directory: no pre-set failure reaches the save")
	}
	err := f.engine.Settle(t.Context())
	// job.json in the error tells that it is the save that failed, rather
	// than the store being unreadable.
	if err == nil || !strings.Contains(err.Error(), "job 1") || !strings.Contains(err.Error(), "job.json") {
		t.Errorf("err = %v", err)
	}
	if f.job(1).Stage != job.PROpen || f.job(2).Stage != job.Done || !exists(f.path(1, "task/dir/x")) {
		t.Errorf("jobs = %+v, %+v", f.job(1), f.job(2))
	}
}

// A cleanup that fails is not the store's failure, and is tried again.
func TestSettleWithAForeignClone(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.openJob()
	p.states[prURL(1)] = "MERGED"
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "precious"), "x")
	if err := os.Symlink(outside, f.path(1, "task")); err != nil {
		t.Fatal(err)
	}
	f.settle()
	contains(t, f.out.String(), "warning: job 1: ", "remove the link")
	if !exists(filepath.Join(outside, "precious")) || f.job(1).Stage != job.PROpen {
		t.Errorf("job = %+v", f.job(1))
	}
	if err := os.Remove(f.path(1, "task")); err != nil {
		t.Fatal(err)
	}
	f.settle()
	if f.job(1).Stage != job.Done {
		t.Errorf("job = %+v", f.job(1))
	}
}

func TestSettleCancelled(t *testing.T) {
	for name, err := range map[string]error{"answered": nil, "interrupted": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			p := f.pulls()
			before := f.openJob()
			f.fill(1)
			p.states[prURL(1)] = "MERGED"
			ctx, cancel := context.WithCancel(t.Context())
			p.during, p.errs["State"] = cancel, err
			if err := f.engine.Settle(ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
			f.same(before)
			f.cleaned(1, false)
			if f.out.Len() != 0 {
				t.Errorf("out:\n%s", f.out)
			}
		})
	}
}

func TestSettleCannotReadTheStore(t *testing.T) {
	f := newFixture(t)
	f.pulls()
	f.openJob()
	writeFile(t, f.path(1, "job.json"), "{")
	if err := f.engine.Settle(t.Context()); err == nil || !strings.Contains(err.Error(), "job.json") {
		t.Errorf("err = %v", err)
	}
	if _, err := f.engine.Rows(t.Context()); err == nil || !strings.Contains(err.Error(), "job.json") {
		t.Errorf("err = %v", err)
	}
}

func TestOutdatedPR(t *testing.T) {
	f := newFixture(t)
	f.publishedJob()
	p := f.pulls()
	f.settle()
	if j := f.job(1); j.PROutdated || j.OutdatedComment || len(p.comments) != 0 || f.needs(1) != "review PR" {
		t.Fatalf("job = %+v", j)
	}
	outdated := func(comments int) {
		t.Helper()
		for range 2 {
			f.settle()
		}
		if j := f.job(1); !j.PROutdated || !j.OutdatedComment || len(p.comments) != comments {
			t.Errorf("job = %+v, comments = %q", j, p.comments)
		}
	}
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	outdated(1)
	contains(t, p.comments[0], "outdated", "plan")
	if f.job(1).Stage != job.PROpen || f.needs(1) != "approve plan (PR outdated)" {
		t.Errorf("job = %+v, needs %q", f.job(1), f.needs(1))
	}
	// Edited back, and then again.
	writeFile(t, f.path(1, "plan.md"), planText("T"))
	f.settle()
	if j := f.job(1); j.PROutdated || j.OutdatedComment || f.needs(1) != "review PR" {
		t.Errorf("job = %+v", j)
	}
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	outdated(2)

	if err := f.engine.Approve(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	outdated(2)
	if f.needs(1) != "" {
		t.Errorf("needs %q", f.needs(1))
	}
	f.bobs(works, nil)
	f.run()
	f.published(1)
	if j := f.job(1); j.PROutdated || j.OutdatedComment || f.needs(1) != "review PR" {
		t.Errorf("job = %+v", j)
	}
	f.settle()
	if len(p.comments) != 2 {
		t.Errorf("comments = %q", p.comments)
	}
	if err := os.Remove(f.path(1, "plan.md")); err != nil {
		t.Fatal(err)
	}
	outdated(3)
}

func TestOutdatedCommentIsTriedAgain(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.openJob()
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	p.errs["Comment"] = errors.New("try later")
	f.settle()
	if j := f.job(1); !j.PROutdated || j.OutdatedComment || j.Stage != job.PROpen {
		t.Errorf("job = %+v", j)
	}
	contains(t, f.out.String(), "warning: job 1: ", "try later")
	delete(p.errs, "Comment")
	f.settle()
	f.settle()
	if j := f.job(1); !j.OutdatedComment || len(p.comments) != 1 {
		t.Errorf("job = %+v, comments = %q", j, p.comments)
	}
}

// GitHub may take its time, also for a comment.
func TestRunDuringAComment(t *testing.T) {
	f := newFixture(t)
	f.publishedJob()
	p := f.pulls()
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	if err := f.engine.Approve(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	f.bobs(works, nil)
	other := f.elsewhere()
	p.commenting = func() {
		if err := other.Run(t.Context()); err != nil {
			t.Error(err)
		}
	}
	f.settle()
	f.published(1)
	if j := f.job(1); j.Pass != 2 || j.PROutdated || j.OutdatedComment || len(p.comments) != 1 {
		t.Errorf("job = %+v, comments = %q\n%s", j, p.comments, other.Out)
	}
}

// What was said is only noted if it is still so.
func TestJobChangesDuringAComment(t *testing.T) {
	for name, c := range map[string]struct {
		change func(j *job.Job)
		said   bool
	}{
		"working":    {func(j *job.Job) { j.Stage = job.Working }, true},
		"another PR": {func(j *job.Job) { j.PRURL = prURL(3) }, false},
		"up to date": {func(j *job.Job) { j.PROutdated = false }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			p := f.pulls()
			f.openJob()
			f.change(1, func(j *job.Job) { j.Stage, j.PROutdated = job.Approved, true })
			p.commenting = func() { f.change(1, c.change) }
			f.settle()
			want := f.job(1)
			want.OutdatedComment = c.said
			c.change(&want)
			f.same(want)
			if len(p.comments) != 1 {
				t.Errorf("comments = %q", p.comments)
			}
		})
	}
	// One in use by then gets the comment again.
	f := newFixture(t)
	p := f.pulls()
	f.openJob()
	f.change(1, func(j *job.Job) { j.Stage, j.PROutdated = job.Approved, true })
	var held *job.Handle
	p.commenting = func() { held = f.acquire(1) }
	f.settle()
	held.Release()
	if j := f.job(1); j.OutdatedComment || j.Stage != job.Approved {
		t.Errorf("job = %+v", j)
	}
	p.commenting = nil
	f.settle()
	f.settle()
	if len(p.comments) != 2 || !f.job(1).OutdatedComment || strings.Contains(f.out.String(), "warning") {
		t.Errorf("comments = %q\n%s", p.comments, f.out)
	}
}

// Its plan is the one that the PR is for.
func TestReworkOfAPRThatIsNotOutdatedAnyMore(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.openJob()
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	p.errs["Comment"] = errors.New("try later")
	f.settle()
	delete(p.errs, "Comment")
	f.openJob()
	f.change(2, func(j *job.Job) { j.PROutdated, j.OutdatedComment = true, true })
	writeFile(t, f.path(1, "plan.md"), planText("T"))
	for id := 1; id <= 2; id++ {
		if j := f.mustRework(id, "note"); j.PROutdated || j.OutdatedComment {
			t.Errorf("job = %+v", j)
		}
	}
	f.settle()
	if len(p.comments) != 0 {
		t.Errorf("comments = %q", p.comments)
	}
}

// Whatever becomes of the job meanwhile.
func TestOutdatedCommentInAnyStage(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	stages := []job.Stage{job.PlanReady, job.Approved, job.Rework, job.Working, job.Publishing, job.Stuck}
	for _, stage := range stages {
		id := f.openJob().ID
		f.change(id, func(j *job.Job) { j.Stage, j.PROutdated = stage, true })
	}
	merged := f.openJob().ID
	f.change(merged, func(j *job.Job) { j.Stage, j.PROutdated = job.Stuck, true })
	p.states[prURL(merged)] = "MERGED"
	f.settle()
	f.settle()
	if len(p.comments) != len(stages) {
		t.Errorf("%d comments, want %d", len(p.comments), len(stages))
	}
	for i, stage := range stages {
		// Only for an open PR is the plan looked at.
		if j := f.job(i + 1); j.Stage != stage || !j.PROutdated || !j.OutdatedComment {
			t.Errorf("job = %+v", j)
		}
	}
}

func TestRowsSaveThatThePRIsOutdated(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.openJob()
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	h := f.acquire(1)
	if f.needs(1) != "approve plan (PR outdated)" || f.job(1).PROutdated {
		t.Errorf("a job in use: job = %+v", f.job(1))
	}
	h.Release()
	if f.needs(1) != "approve plan (PR outdated)" || !f.job(1).PROutdated || f.job(1).Stage != job.PROpen {
		t.Errorf("job = %+v", f.job(1))
	}
	f.change(1, func(j *job.Job) { j.OutdatedComment = true })
	writeFile(t, f.path(1, "plan.md"), planText("T"))
	if f.needs(1) != "review PR" || f.job(1).PROutdated || f.job(1).OutdatedComment {
		t.Errorf("job = %+v", f.job(1))
	}
	if len(p.calls) != 0 {
		t.Errorf("calls = %v", p.calls)
	}
}

func TestNeedsYou(t *testing.T) {
	f := newFixture(t)
	f.openJob()
	for _, outdated := range []bool{false, true} {
		for _, stage := range []job.Stage{job.Queued, job.Planning, job.PlanReady, job.Approved, job.Rework, job.Working,
			job.Publishing, job.Ready, job.PROpen, job.Stuck, job.Done, job.Closed, job.Dropped} {
			want := map[job.Stage]string{job.PlanReady: "approve plan", job.Ready: "open the PR (yours)", job.PROpen: "review PR", job.Stuck: "read stuck.md"}[stage]
			writeFile(t, f.path(1, "plan.md"), planText("T"))
			if outdated && (stage == job.PlanReady || stage == job.PROpen) {
				want = "approve plan (PR outdated)"
				writeFile(t, f.path(1, "plan.md"), planText("Other"))
			}
			f.change(1, func(j *job.Job) { j.Stage, j.PROutdated = stage, outdated })
			if got := f.needs(1); got != want {
				t.Errorf("%s, outdated %v: %q, want %q", stage, outdated, got, want)
			}
		}
	}
}

func TestRows(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.add("retry downloads\n\nAll of them.")
	f.add("second")
	f.add("third")
	f.change(1, func(j *job.Job) {
		j.Stage, j.Phase, j.Pass, j.Cost, j.PRURL = job.Working, job.PhaseVerify, 2, tokens(1.5), prURL(1)
	})
	f.change(3, func(j *job.Job) { j.Stage, j.Pass = job.Dropped, 1 })
	f.acquire(1) // as a run does
	want := []Row{{ID: 1, Feature: "retry downloads", Stage: "working", Pass: 2, Phase: "verify", Cost: tokens(1.5)},
		{ID: 2, Feature: "second", Stage: "queued"}, {ID: 3, Feature: "third", Stage: "dropped", Pass: 1}}
	if got := f.rows(); !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v", got)
	}
	if len(p.calls) != 0 || len(fakebin.GHCalls(t)) != 0 {
		t.Error("gh was called")
	}
}

// A working job's row has the gates that must pass and failed in its last
// verify.
func TestRowsShowTheRedGates(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true", "echo no; false"`)
	f.rules(manager(onePiece, counting("echo no; false")), rule{Match: "ROLE: worker", Responses: []answer{{Sh: work}}})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseNext)
	want := Row{ID: 1, Feature: "retry downloads", Stage: "working", Pass: 2, Phase: "next", Red: []string{"echo no; false"}}
	if got := f.rows(); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("rows = %+v", got)
	}
	// And so does it while that pass is verified again.
	f.steps(h, job.PhaseVerify)
	if got := f.rows(); len(got) != 1 || !slices.Equal(got[0].Red, want.Red) || got[0].Phase != "verify" {
		t.Errorf("rows = %+v", got)
	}
}

func TestDropCleansUpLikeSettle(t *testing.T) {
	f := newFixture(t)
	f.openJob()
	f.fill(1)
	if err := f.engine.Drop(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	f.cleaned(1, true)
}

// A queued job that waits for another says so; one that can never go on needs
// the owner. A job that is planned already waits for nothing.
func TestRowsShowTheWait(t *testing.T) {
	f := newFixture(t)
	f.add("first")
	f.add("second")
	f.addAfter("waits", 1)
	f.addAfter("never", 2)
	f.addAfter("planned", 1)
	f.change(2, func(j *job.Job) { j.Stage = job.Dropped })
	f.change(5, func(j *job.Job) { j.Stage = job.PlanReady })
	rows := f.rows()
	for i, want := range []struct{ stage, needs string }{
		{"queued", ""},
		{"dropped", ""},
		{"queued (after job 1)", ""},
		{"queued (after job 2)", "job 2 was dropped: drop this one, or add it again"},
		{"plan-ready", "approve plan"},
	} {
		if got := rows[i]; got.StageText() != want.stage || got.NeedsYou != want.needs {
			t.Errorf("row %d = %q, %q; want %q, %q", i+1, got.StageText(), got.NeedsYou, want.stage, want.needs)
		}
	}
	f.change(1, func(j *job.Job) { j.Stage = job.Done })
	if got := f.rows()[2].StageText(); got != "queued" {
		t.Errorf("after job 1 is merged: %q", got)
	}
}
