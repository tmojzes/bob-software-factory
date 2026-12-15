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
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// pulls is a forge that knows of PRs what the test says.
type pulls struct {
	Forge
	// states are those of PRs by URL, if not OPEN.
	states   map[string]string
	feedback string
	// errs are what calls fail with, by the name of the method.
	errs map[string]error
	// during, if set, is called by State, and commenting by Comment.
	during, commenting func()
	// calls are the methods that were called, and comments what was posted.
	calls, comments []string
}

func (f *fixture) pulls() *pulls {
	p := &pulls{Forge: f.engine.Forge, states: map[string]string{}, errs: map[string]error{}}
	f.engine.Forge = p
	return p
}

func (p *pulls) State(_ context.Context, _, url string) (string, error) {
	p.calls = append(p.calls, "State "+url)
	if p.during != nil {
		p.during()
	}
	if err := p.errs["State"]; err != nil {
		return "", err
	}
	if state := p.states[url]; state != "" {
		return state, nil
	}
	return "OPEN", nil
}

func (p *pulls) Comment(_ context.Context, _, url, text string) error {
	p.calls = append(p.calls, "Comment "+url)
	if p.commenting != nil {
		p.commenting()
	}
	if p.errs["Comment"] == nil {
		p.comments = append(p.comments, text)
	}
	return p.errs["Comment"]
}

func (p *pulls) Feedback(_ context.Context, _, url string) (string, error) {
	p.calls = append(p.calls, "Feedback "+url)
	return p.feedback, p.errs["Feedback"]
}

// stuckJob is a job that is stuck and would go on from next.
func (f *fixture) stuckJob(next job.Stage) job.Job {
	f.t.Helper()
	j := f.specReady(specText("T"))
	f.giveClone(j)
	f.change(j.ID, func(j *job.Job) {
		j.Stage, j.Next, j.StuckReason, j.SpecHash = job.Stuck, next, "why", hashOf(specText("T"))
		j.CheckedHead, j.CheckedBase, j.ReviewedHead = "checked", "base", "checked"
		j.BuiltHead = git(f.t, f.path(j.ID, "clone"), "rev-parse", "HEAD")
		j.Cost, j.CostBudget, j.BaseReturns = tokens(19), tokens(20), 2
	})
	writeFile(f.t, f.path(j.ID, "stuck.md"), "stuck")
	return f.job(j.ID)
}

// openJob is a job with an open PR, but without any of its work.
func (f *fixture) openJob() job.Job {
	f.t.Helper()
	j := f.specReady(specText("T"))
	f.change(j.ID, func(j *job.Job) {
		j.Stage, j.PRURL, j.SpecHash = job.PROpen, prURL(j.ID), hashOf(specText("T"))
		j.CheckedHead, j.CheckedBase, j.ReviewedHead = "checked", "base", "checked"
		j.Cost, j.CostBudget = tokens(19), tokens(20)
	})
	return f.job(j.ID)
}

// publishedJob is a job that has been published, with all of its work.
func (f *fixture) publishedJob() job.Job {
	f.t.Helper()
	f.forge()
	f.bobs(works, nil)
	h := f.publishingJob()
	defer h.Release()
	return f.steps(h, job.PROpen)
}

// mustRework is a rework that must succeed.
func (f *fixture) mustRework(id int, note string) job.Job {
	f.t.Helper()
	if err := f.engine.Rework(f.t.Context(), id, note); err != nil {
		f.t.Fatal(err)
	}
	return f.job(id)
}

// same fails the test if the job is not as it was.
func (f *fixture) same(before job.Job) {
	f.t.Helper()
	if got := f.job(before.ID); !reflect.DeepEqual(got, before) {
		f.t.Errorf("job = %+v\nwas   %+v", got, before)
	}
}

func TestReworkOnlyQueues(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.stuckJob(job.Building)
	f.openJob()
	f.change(2, func(j *job.Job) { j.BaseReturns = 2 })
	for id, note := range map[int]string{1: "", 2: "note"} {
		j := f.mustRework(id, note)
		if j.Stage != job.Rework || j.Next != job.Building || j.StuckReason != "" {
			t.Errorf("job = %+v", j)
		}
		if j.RoundsLeft != 3 || j.CostBudget != tokens(39) || j.Cost != tokens(19) || j.BaseReturns != 0 {
			t.Errorf("rounds %d, budget %v, cost %v, returns %d", j.RoundsLeft, j.CostBudget, j.Cost, j.BaseReturns)
		}
		if j.CheckedHead != "" || j.CheckedBase != "" || j.ReviewedHead != "" {
			t.Errorf("earlier results still count: %+v", j)
		}
	}
	if len(calls(t)) != 0 || exists(f.path(1, "stuck.md")) {
		t.Error("Bob was called, or stuck.md is still there")
	}
	// Only a job with an open PR has feedback.
	if want := []string{"State " + prURL(2), "Feedback " + prURL(2)}; !slices.Equal(p.calls, want) {
		t.Errorf("calls = %v", p.calls)
	}
	contains(t, f.out.String(), "job 1: ", "factory run")
}

func TestApproveRenews(t *testing.T) {
	f := newFixture(t)
	f.openJob()
	f.change(1, func(j *job.Job) { j.BaseReturns = 2 })
	writeFile(t, f.path(1, "spec.md"), specText("Other"))
	if err := f.engine.Approve(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if j := f.job(1); j.RoundsLeft != 3 || j.CostBudget != tokens(39) || j.BaseReturns != 0 || !j.PROutdated {
		t.Errorf("job = %+v", j)
	}
	f.specReady(specText("T"))
	if err := f.engine.Approve(t.Context(), 2); err != nil || f.job(2).PROutdated {
		t.Errorf("%v: a job without a PR has one that is outdated", err)
	}
}

func TestReworkPR(t *testing.T) {
	f := newFixture(t)
	first := f.publishedJob()
	p := f.pulls()
	p.feedback = "### retry.go:3\n\nThis leaks."

	j := f.mustRework(1, "  use a timeout\n")
	if !slices.Equal(j.Notes, []string{p.feedback, "use a timeout"}) {
		t.Errorf("notes = %q", j.Notes)
	}
	f.run()
	f.published(1)
	f.notForced()
	calls := callsTo(t, "builder")
	if len(calls) != 1 {
		t.Fatalf("calls = %+v", calls)
	}
	contains(t, calls[0].Prompt, "This leaks.", "use a timeout")
	j = f.job(1)
	if j.Round != 2 || j.PRURL != first.PRURL || j.Branch != first.Branch || j.CheckedHead == first.CheckedHead || len(j.Notes) != 0 {
		t.Errorf("job = %+v", j)
	}
	if pushes := f.pushes(); !slices.Equal(pushes, []string{first.CheckedHead, j.CheckedHead}) {
		t.Errorf("pushes = %v", pushes)
	}
	// The reworked PR carries the same spec, checks and verdicts here, so its
	// body may read the same; what must happen is that it was sent again.
	edited := false
	for _, c := range fakebin.GHCalls(t) {
		if slices.Contains(c.Args, "edit") && slices.Contains(c.Args, first.PRURL) {
			edited = true
		}
	}
	if !edited {
		t.Errorf("the PR was not edited with the rebuilt body:\n%s\nbody:\n%s", f.out, body(t))
	}
}

// Where a job that got stuck goes on. A failed spec has a test of its own.
func TestReworkReentry(t *testing.T) {
	limit := []answer{{ErrorEvent: "limit", Cost: 1}}
	for name, c := range map[string]struct {
		builder   []answer
		reviewers map[string][]answer
		setup     func(f *fixture)
		want      job.Stage
	}{
		"rounds":       {setup: func(f *fixture) { f.checks(`"false"`) }, want: job.Building},
		"builder":      {builder: []answer{{Final: "STUCK: no"}}, want: job.Building},
		"build limit":  {builder: limit, want: job.Building},
		"verdict":      {reviewers: map[string][]answer{"security": {{Final: "ok"}}}, want: job.Reviewing},
		"review limit": {reviewers: map[string][]answer{"security": limit}, want: job.Reviewing},
		"publish": {setup: func(f *fixture) {
			f.hook(filepath.Join(f.origin, "hooks", "pre-receive"), "echo not today >&2; exit 1\n")
		}, want: job.Publishing},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.forge()
			if c.setup != nil {
				c.setup(f)
			}
			switch c.want {
			case job.Reviewing:
				f.reviewingJob().Release()
			case job.Publishing:
				f.publishingJob().Release()
			default:
				f.approved()
				f.change(1, func(j *job.Job) { j.RoundsLeft = 0 })
			}
			f.bobs(slices.Concat(c.builder, works), c.reviewers)
			f.run()
			before := f.job(1)
			if before.Stage != job.Stuck {
				t.Fatalf("job = %+v", before)
			}

			j := f.mustRework(1, "")
			if j.Stage != job.Rework || j.Next != c.want || j.RoundsLeft != 3 || j.CostBudget != j.Cost+tokens(20) {
				t.Errorf("job = %+v", j)
			}
			if c.want == job.Building {
				if j.CheckedHead != "" || j.ReviewedHead != "" {
					t.Errorf("earlier results still count: %+v", j)
				}
				return
			}
			if j.CheckedHead == "" || j.CheckedHead != before.CheckedHead || j.CheckedBase != before.CheckedBase || j.ReviewedHead != before.ReviewedHead {
				t.Errorf("results were forgotten: %+v", j)
			}
			// It goes on with the same commit, and asks only for what is missing.
			os.Remove(filepath.Join(f.origin, "hooks", "pre-receive"))
			f.bobs(works, nil)
			f.run()
			f.published(1)
			want := map[job.Stage]int{job.Reviewing: 1, job.Publishing: 0}[c.want]
			if got := len(calls(t)); got != want || f.job(1).CheckedHead != before.CheckedHead {
				t.Errorf("%d calls, want %d, job = %+v", got, want, f.job(1))
			}
		})
	}
}

func TestReworkOfASpec(t *testing.T) {
	for _, note := range []string{"", "smaller"} {
		f := newFixture(t)
		f.script(answer{Final: "no"}, answer{Final: "no"}, answer{Final: specText("T")})
		f.add("feature")
		write := func() {
			t.Helper()
			if err := f.engine.WriteSpecs(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		write()
		contains(t, readFile(t, f.path(1, "stuck.md")), "`factory rework 1`, then `factory spec`", "`factory rework 1 \"<note>\"`, then `factory spec`")
		f.change(1, func(j *job.Job) { j.Cost, j.CostBudget, j.RejectReason = tokens(25), tokens(20), "earlier" })
		j := f.mustRework(1, note)
		want := "earlier"
		if note != "" {
			want = "earlier\n\n" + note
		}
		if j.Stage != job.Queued || j.Next != "" || j.StuckReason != "" || j.RejectReason != want || len(j.Notes) != 0 || j.CostBudget != tokens(45) {
			t.Errorf("job = %+v", j)
		}
		if len(calls(t)) != 2 || exists(f.path(1, "stuck.md")) {
			t.Error("Bob was called, or stuck.md is still there")
		}
		contains(t, f.out.String(), "factory spec")
		write()
		calls := calls(t)
		if len(calls) != 3 {
			t.Fatalf("calls = %+v", calls)
		}
		contains(t, calls[2].Prompt, want)
		if j := f.job(1); j.Stage != job.SpecReady || j.SpecHash != "" {
			t.Errorf("job = %+v", j)
		}
	}
}

// What the owner says about a spec adds up until there is one.
func TestReworkNoteAddsToTheReason(t *testing.T) {
	f := newFixture(t)
	no := answer{Final: "no"}
	f.script(no, no, no, no, no, no, answer{Final: specText("T")})
	f.specReady(specText("T"))
	if err := f.engine.Reject(t.Context(), 1, "use X"); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ note, want string }{
		{"and keep it small", "use X\n\nand keep it small"},
		{"", "use X\n\nand keep it small"},
	} {
		if err := f.engine.WriteSpecs(t.Context()); err != nil {
			t.Fatal(err)
		}
		if j := f.mustRework(1, step.note); j.Stage != job.Queued || j.RejectReason != step.want {
			t.Errorf("job = %+v", j)
		}
	}
	if err := f.engine.WriteSpecs(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.change(1, func(j *job.Job) { j.RejectReason = "" })
	if j := f.mustRework(1, "only this"); j.RejectReason != "only this" {
		t.Errorf("job = %+v", j)
	}
	calls := calls(t)
	contains(t, calls[2].Prompt, "use X\n\nand keep it small")
}

// What the reviewers want changed reaches the builder, however the job gets
// there.
func TestFindingsOfAnUnfinishedReview(t *testing.T) {
	const leak = "VERDICT: CHANGES\n\nFIX-THE-LEAK\n"
	ok := answer{Final: "ok"}
	stuck := func(t *testing.T, security ...answer) *fixture {
		f := newFixture(t)
		f.forge()
		f.reviewingJob().Release()
		f.bobs(works, map[string][]answer{"spec": {{Final: leak}, {Final: pass}}, "security": append([]answer{ok, ok}, security...)})
		f.run()
		if j := f.job(1); j.Stage != job.Stuck || j.Next != job.Reviewing {
			t.Fatalf("job = %+v", j)
		}
		return f
	}
	built := func(f *fixture, want ...string) {
		f.t.Helper()
		f.run()
		f.published(1)
		calls := callsTo(f.t, "builder")
		if len(calls) != 1 {
			f.t.Fatalf("calls = %+v", calls)
		}
		contains(f.t, calls[0].Prompt, append(want, "FIX-THE-LEAK")...)
		if f.job(1).Round != 2 {
			f.t.Errorf("job = %+v", f.job(1))
		}
	}
	t.Run("note", func(t *testing.T) {
		f := stuck(t, answer{Final: pass})
		f.mustRework(1, "the note")
		built(f, "the note")
	})
	t.Run("another spec", func(t *testing.T) {
		f := stuck(t, answer{Final: pass})
		writeFile(t, f.path(1, "spec.md"), specText("Other"))
		if err := f.engine.Approve(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		built(f, "# Other")
	})
	t.Run("no note", func(t *testing.T) {
		f := stuck(t, answer{Final: pass})
		f.mustRework(1, "")
		built(f)
		// In the second round it is asked again.
		if n := len(callsTo(t, "reviewer spec")); n != 2 {
			t.Errorf("%d calls", n)
		}
	})
	t.Run("no note, and then a note", func(t *testing.T) {
		f := stuck(t, answer{Final: pass}, answer{Final: pass})
		// From here every reviewer passes; the test only makes the checkout
		// change under them.
		f.bobs(works, nil)
		real, touched := f.engine.Runner, false
		f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
			if strings.HasPrefix(r.Prompt, "ROLE: reviewer security") && !touched {
				touched = true
				writeFile(t, f.path(1, "verify/junk"), "junk")
			}
			return real.Run(ctx, r)
		})
		f.mustRework(1, "")
		f.run()
		if j := f.job(1); j.Stage != job.Stuck || j.Next != job.Reviewing || !strings.Contains(j.StuckReason, "junk") {
			t.Fatalf("job = %+v", j)
		}
		f.mustRework(1, "the note")
		built(f, "the note")
	})
	t.Run("nothing found", func(t *testing.T) {
		f := newFixture(t)
		h := f.reviewingJob()
		f.bobs(works, map[string][]answer{"security": {ok}})
		// Left by an attempt that was interrupted.
		writeFile(t, f.path(1, "rounds/1/findings.md"), "stale")
		f.steps(h, job.Stuck)
		if exists(f.path(1, "rounds/1/findings.md")) {
			t.Error("there are findings")
		}
	})
}

// What the clone has got since has not been checked.
func TestReworkWithAnotherCommit(t *testing.T) {
	setup := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.forge()
		f.bobs(works, nil)
		h := f.publishingJob()
		f.set(h, func(j *job.Job) { j.Stage, j.Next = job.Stuck, job.Publishing })
		h.Release()
		writeFile(t, f.path(1, "stuck.md"), "stuck")
		return f
	}
	t.Run("same", func(t *testing.T) {
		f := setup(t)
		// Only where the job's branch is counts.
		writeFile(t, f.path(1, "clone/untracked.txt"), "x")
		f.clone("checkout", "--quiet", "-b", "other")
		f.clone("commit", "--quiet", "--allow-empty", "-m", "other")
		f.clone("update-ref", "refs/heads/x/refs/heads/"+f.job(1).Branch, "other")
		if j := f.mustRework(1, ""); j.Stage != job.Rework || j.Next != job.Publishing || j.CheckedHead == "" || j.BuiltHead == "" {
			t.Errorf("job = %+v", j)
		}
	})
	t.Run("another", func(t *testing.T) {
		f := setup(t)
		sh(t, f.path(1, "clone"), "echo more > more.txt && git add more.txt && git commit --quiet -m more")
		if j := f.mustRework(1, ""); j.Stage != job.Rework || j.Next != job.Checking {
			t.Errorf("job = %+v", j)
		}
		f.run()
		f.published(1)
		if git(t, f.origin, "show", f.job(1).Branch+":more.txt") != "more" || len(callsTo(t, "builder")) != 0 {
			t.Error("it was not published, or built again")
		}
		if f.job(1).BuiltHead != f.clone("rev-parse", "HEAD") {
			t.Errorf("job = %+v", f.job(1))
		}
	})
	t.Run("not known", func(t *testing.T) {
		f := setup(t)
		f.change(1, func(j *job.Job) { j.BuiltHead = "" })
		if j := f.mustRework(1, ""); j.Stage != job.Rework || j.Next != job.Checking {
			t.Errorf("job = %+v", j)
		}
	})
	t.Run("no branch", func(t *testing.T) {
		f := setup(t)
		f.clone("checkout", "--quiet", "--detach")
		f.clone("branch", "--quiet", "-D", f.job(1).Branch)
		for _, built := range []string{f.job(1).BuiltHead, ""} {
			f.change(1, func(j *job.Job) { j.Stage, j.Next, j.BuiltHead = job.Stuck, job.Publishing, built })
			if j := f.mustRework(1, ""); j.Stage != job.Rework || j.Next != job.Checking {
				t.Errorf("job = %+v", j)
			}
		}
	})
	for name, damage := range map[string]func(f *fixture) error{
		"unreadable clone": func(f *fixture) error { return os.Rename(f.path(1, "clone/.git"), f.path(1, "clone/git")) },
		"no clone":         func(f *fixture) error { return os.RemoveAll(f.path(1, "clone")) },
		"link": func(f *fixture) error {
			return errors.Join(os.Rename(f.path(1, "clone"), f.path(1, "other")), os.Symlink("other", f.path(1, "clone")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			if err := damage(f); err != nil {
				t.Fatal(err)
			}
			before := f.job(1)
			err := f.engine.Rework(t.Context(), 1, "")
			if err == nil || name != "link" && !errors.Is(err, gitx.ErrClone) {
				t.Errorf("err = %v", err)
			}
			f.same(before)
			if !exists(f.path(1, "stuck.md")) {
				t.Error("stuck.md is gone")
			}
		})
	}
}

// Only the builder reads notes.
func TestReworkNoteGoesToTheBuilder(t *testing.T) {
	f := newFixture(t)
	for _, next := range []job.Stage{job.Building, job.Checking, job.Reviewing, job.Publishing} {
		id := f.stuckJob(next).ID
		f.change(id, func(j *job.Job) { j.Notes = []string{"earlier"} })
		// What is in the clone does not matter then.
		if err := os.RemoveAll(f.path(id, "clone")); err != nil {
			t.Fatal(err)
		}
		j := f.mustRework(id, " do this\n")
		if j.Stage != job.Rework || j.Next != job.Building || !slices.Equal(j.Notes, []string{"earlier", "do this"}) {
			t.Errorf("%s: job = %+v", next, j)
		}
		if j.CheckedHead != "" || j.ReviewedHead != "" {
			t.Errorf("%s: earlier results still count: %+v", next, j)
		}
	}
	for _, next := range []job.Stage{job.Checking, job.Reviewing} {
		if j := f.mustRework(f.stuckJob(next).ID, " \n"); j.Stage != job.Rework || j.Next != next || len(j.Notes) != 0 {
			t.Errorf("%s: job = %+v", next, j)
		}
	}
}

func TestStuckFileSaysWhereANoteGoes(t *testing.T) {
	e := newFixture(t).engine
	for next, want := range map[job.Stage]bool{job.Building: false, job.Checking: true, job.Reviewing: true, job.Publishing: true} {
		text := e.stuckText(job.Job{ID: 1, Stage: job.Publishing}, "why", next)
		contains(t, text, "from stage "+string(next)+": `factory rework 1`, then `factory run`", "`factory rework 1 \"<note>\"`, then `factory run`")
		if got := strings.Contains(text, "goes back to stage building"); got != want {
			t.Errorf("%s:\n%s", next, text)
		}
	}
}

func TestReworkWrongStage(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	f.specReady(specText("T"))
	for _, stage := range []job.Stage{job.Queued, job.Specing, job.SpecReady, job.Approved, job.Rework, job.Building, job.Checking,
		job.Reviewing, job.Publishing, job.Done, job.Closed, job.Dropped} {
		f.change(1, func(j *job.Job) { j.Stage, j.PRURL = stage, prURL(1) })
		before := f.job(1)
		if err := f.engine.Rework(t.Context(), 1, "note"); err == nil || !strings.Contains(err.Error(), "stage "+string(stage)) {
			t.Errorf("%s: err = %v", stage, err)
		}
		f.same(before)
	}
	if err := f.engine.Rework(t.Context(), 99, ""); !errors.Is(err, job.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	f.acquire(1)
	if err := f.engine.Rework(t.Context(), 1, ""); !errors.Is(err, job.ErrBusy) {
		t.Errorf("err = %v", err)
	}
	if len(p.calls) != 0 {
		t.Errorf("calls = %v", p.calls)
	}
}

func TestReworkPRRefused(t *testing.T) {
	down := errors.New("no gh")
	for name, c := range map[string]struct {
		damage func(f *fixture, p *pulls)
		note   string
		want   string
		is     error
		// calls is how many of the forge there are: the state comes first.
		calls int
	}{
		"merged":      {func(_ *fixture, p *pulls) { p.states[prURL(1)] = "MERGED" }, "note", "factory status", nil, 1},
		"closed":      {func(_ *fixture, p *pulls) { p.states[prURL(1)] = "CLOSED" }, "note", "factory status", nil, 1},
		"spec edited": {func(f *fixture, p *pulls) { writeFile(f.t, f.path(1, "spec.md"), specText("Other")) }, "note", "factory approve 1", nil, 1},
		"nothing":     {func(_ *fixture, p *pulls) { p.feedback = "\n" }, " \n", "a note", nil, 2},
		"state":       {func(_ *fixture, p *pulls) { p.errs["State"], p.feedback = down, "x" }, "note", "job 1", down, 1},
		"feedback":    {func(_ *fixture, p *pulls) { p.errs["Feedback"] = down }, "note", "job 1", down, 2},
		"config":      {func(f *fixture, p *pulls) { f.upstream(".factory.yml", "language: go\nchecks: []\n") }, "note", ".factory.yml", nil, 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			p := f.pulls()
			before := f.openJob()
			c.damage(f, p)
			err := f.engine.Rework(t.Context(), 1, c.note)
			if err == nil || !strings.Contains(err.Error(), c.want) || c.is != nil && !errors.Is(err, c.is) {
				t.Errorf("err = %v", err)
			}
			if len(p.calls) != c.calls {
				t.Errorf("calls = %v", p.calls)
			}
			f.same(before)
		})
	}
	// A note alone will do, and so will feedback.
	f := newFixture(t)
	p := f.pulls()
	f.openJob()
	f.openJob()
	if j := f.mustRework(1, "note"); !slices.Equal(j.Notes, []string{"note"}) {
		t.Errorf("job = %+v", j)
	}
	p.feedback = "feedback"
	if j := f.mustRework(2, ""); !slices.Equal(j.Notes, []string{"feedback"}) {
		t.Errorf("job = %+v", j)
	}
}

func TestReworkWithoutGH(t *testing.T) {
	f := newFixture(t)
	fakebin.GHScript(t, []fakebin.GHRule{{Match: "pr view", Responses: []fakebin.GHResponse{{Stderr: "log in first", Exit: 4}}}})
	before := f.openJob()
	if err := f.engine.Rework(t.Context(), 1, "note"); err == nil || !strings.Contains(err.Error(), "log in first") {
		t.Errorf("err = %v", err)
	}
	f.same(before)
}

func TestReworkCancelled(t *testing.T) {
	f := newFixture(t)
	p := f.pulls()
	before := f.openJob()
	ctx, cancel := context.WithCancel(t.Context())
	p.during = cancel
	if err := f.engine.Rework(ctx, 1, "note"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	f.same(before)
}

func TestReworkKeepsStuckFileUntilSaved(t *testing.T) {
	f := newFixture(t)
	f.stuckJob(job.Building)
	// A hook of the fetch makes saving fail after the job was read.
	file := f.path(1, "job.json")
	f.hook(filepath.Join(f.owner, ".git", "hooks", "reference-transaction"), "[ -d '"+file+"' ] || { rm '"+file+"' && mkdir '"+file+"'; }\n")
	f.upstream("new.txt", "something to fetch")
	if err := f.engine.Rework(t.Context(), 1, ""); err == nil || !strings.Contains(err.Error(), "job.json") {
		t.Errorf("err = %v", err)
	}
	if !exists(f.path(1, "stuck.md")) {
		t.Error("stuck.md was removed before the stage was saved")
	}
}
