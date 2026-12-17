package engine

import (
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
	"github.com/tmojzes/bob-software-factory/internal/fakegw"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

func TestReviewPasses(t *testing.T) {
	f := newFixture(t)
	h := f.reviewingJob()
	f.bobs(works, map[string][]answer{
		"spec":        {{Final: pass, Cost: 0.25}},
		"security":    {{Final: pass, Delay: time.Second}},
		"concurrency": {{Final: pass, Cost: 0.125}},
	})
	j := f.steps(h, job.Publishing)
	if j.ReviewedHead != j.CheckedHead || j.CheckedHead == "" || j.Cost != tokens(0.875) || j.Pass != 1 {
		t.Errorf("job = %+v", j)
	}
	calls := callsTo(t, "reviewer")
	if len(calls) != 3 {
		t.Fatalf("%d calls", len(calls))
	}
	verify, err := filepath.EvalSymlinks(f.path(1, "verify"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if got, _ := filepath.EvalSymlinks(c.Dir); got != verify {
			t.Errorf("in %s", c.Dir)
		}
		if arg(c, "--disable-tool-groups") == "" || c.Resume || arg(c, "--max-turns") != "2" {
			t.Errorf("request = %+v", c)
		}
		contains(t, c.Prompt, planText("T"), "+work", "- PASS `true`")
	}
	if got := readFile(t, f.path(1, "passes/1/review-spec.md")); got != pass {
		t.Errorf("review = %q", got)
	}
	log := readFile(t, f.path(1, "passes/1/review-spec.jsonl"))
	contains(t, log, `"kind":"final"`)
	if exists(f.path(1, "passes/1/findings.md")) {
		t.Error("there are findings")
	}
}

func TestAllReviewersFinishBeforeTheNextPass(t *testing.T) {
	f := newFixture(t)
	h := f.reviewingJob()
	f.bobs(works, map[string][]answer{
		"security": {{Final: changes}},
		"spec":     {{Final: pass, Delay: 2 * time.Second}},
	})
	j := f.steps(h, job.PhaseNext)
	if n := len(callsTo(t, "manager")); n != 0 {
		t.Errorf("%d calls of the manager", n)
	}
	if j.Pass != 2 || j.CheckedHead != "" || j.ReviewedHead != "" {
		t.Errorf("job = %+v", j)
	}
	reviews := readFile(t, f.path(1, "passes/1/reviews.json"))
	contains(t, reviews, "it does not work")
	if strings.Contains(reviews, "Nothing to change.") {
		t.Errorf("a review that wants no change is among them: %s", reviews)
	}
	// The manager is told what the reviewers want.
	f.steps(h, job.PhaseWork)
	contains(t, callsTo(t, "manager")[0].Prompt, "Reviewer findings", "work.txt:1: it does not work")
}

func TestBadVerdictRetriedOnce(t *testing.T) {
	bad := answer{Final: "Looks good to me.", Cost: 0.25}
	t.Run("then good", func(t *testing.T) {
		f := newFixture(t)
		h := f.reviewingJob()
		// A review that names the file the change touches, without a verdict.
		review := "work.txt:1 has the word the plan asks for. Nothing else changed."
		f.bobs(works, map[string][]answer{"security": {{Final: review, Cost: 0.25}, {Final: pass, Cost: 0.25}}})
		j := f.steps(h, job.Publishing)
		calls := callsTo(t, "reviewer security")
		if len(calls) != 2 || len(callsTo(t, "reviewer")) != 4 || j.Cost != tokens(1) {
			t.Fatalf("%d calls, job = %+v", len(calls), j)
		}
		contains(t, calls[1].Prompt, review, "neither begins nor ends with VERDICT", "Do not review again")
		if strings.Contains(calls[0].Prompt, "neither begins nor ends with VERDICT") {
			t.Error("the first call is told of a retry")
		}
		// The review is shown once: the problem does not quote it again.
		if n := strings.Count(calls[1].Prompt, review); n != 1 {
			t.Errorf("the review is in the prompt %d times:\n%s", n, calls[1].Prompt)
		}
		// It is asked for the verdict on its review only, not for the review.
		for _, gone := range []string{planText("T"), "+work", "- PASS `true`"} {
			if strings.Contains(calls[1].Prompt, gone) {
				t.Errorf("the second call has %q:\n%s", gone, calls[1].Prompt)
			}
		}
		if calls[1].Model != calls[0].Model || calls[1].Dir != calls[0].Dir || arg(calls[1], "--disable-tool-groups") == "" {
			t.Errorf("first = %+v\nsecond = %+v", calls[0], calls[1])
		}
		if got := readFile(t, f.path(1, "passes/1/review-security.md")); got != pass {
			t.Errorf("review = %q", got)
		}
	})
	t.Run("then changes", func(t *testing.T) {
		f := newFixture(t)
		h := f.reviewingJob()
		review := "work.txt:1: it does not work\n"
		f.bobs(works, map[string][]answer{"security": {{Final: review}, {Final: changes}}})
		j := f.steps(h, job.PhaseNext)
		if j.Pass != 2 {
			t.Errorf("job = %+v", j)
		}
		calls := callsTo(t, "reviewer security")
		if len(calls) != 2 {
			t.Fatalf("%d calls", len(calls))
		}
		contains(t, calls[1].Prompt, review, "Do not review again")
		if strings.Contains(calls[1].Prompt, planText("T")) {
			t.Errorf("the second call has the plan:\n%s", calls[1].Prompt)
		}
		contains(t, readFile(t, f.path(1, "passes/1/reviews.json")), "VERDICT: CHANGES")
	})
	// A reply that names no file the change touches is no review of it: the
	// reviewer reviews again, whole.
	t.Run("narration", func(t *testing.T) {
		f := newFixture(t)
		h := f.reviewingJob()
		narration := "Let me look at the diff first."
		f.bobs(works, map[string][]answer{"security": {{Final: narration}, {Final: pass}}})
		f.steps(h, job.Publishing)
		calls := callsTo(t, "reviewer security")
		if len(calls) != 2 {
			t.Fatalf("%d calls", len(calls))
		}
		contains(t, calls[1].Prompt, planText("T"), "+work", "neither begins nor ends with VERDICT")
		if strings.Contains(calls[1].Prompt, "Do not review again") {
			t.Errorf("the second call asks for the verdict only:\n%s", calls[1].Prompt)
		}
	})
	t.Run("empty", func(t *testing.T) {
		f := newFixture(t)
		h := f.reviewingJob()
		f.bobs(works, map[string][]answer{"security": {{Final: " \n"}, {Final: pass}}})
		f.steps(h, job.Publishing)
		calls := callsTo(t, "reviewer security")
		if len(calls) != 2 {
			t.Fatalf("%d calls", len(calls))
		}
		// With nothing to judge, it reviews again.
		contains(t, calls[1].Prompt, planText("T"), "+work", "the message is empty")
	})
	t.Run("twice", func(t *testing.T) {
		f := newFixture(t)
		h := f.reviewingJob()
		f.bobs(works, map[string][]answer{"security": {bad, bad, {Final: pass}}})
		j := f.steps(h, job.Stuck)
		if j.Next != at(job.PhaseReview) || j.BobFailed || j.Cost != tokens(1) || j.CheckedHead == "" || j.ReviewedHead != "" {
			t.Errorf("job = %+v", j)
		}
		contains(t, j.StuckReason, "reviewer security", "Looks good to me.")
		for _, name := range []string{"spec", "concurrency"} {
			if got := readFile(t, f.path(1, "passes/1/review-"+name+".md")); got != pass {
				t.Errorf("review = %q", got)
			}
		}
		// Only that one is asked when it is reworked.
		before := len(callsTo(t, "reviewer"))
		f.set(h, func(j *job.Job) { j.Stage, j.Phase = job.Working, job.PhaseReview })
		f.steps(h, job.Publishing)
		if n := len(callsTo(t, "reviewer")) - before; n != 1 || len(callsTo(t, "reviewer security")) != 3 {
			t.Errorf("%d more calls", n)
		}
	})
}

func TestFailedReviewerRetriedOnce(t *testing.T) {
	failure := answer{Status: "failed", Final: pass, Cost: 0.25}
	for name, c := range map[string]struct {
		responses []answer
		want      job.Stage
		cost      float64
		bobFailed bool
	}{
		"then good":  {[]answer{failure, {Final: pass}}, job.Publishing, 0.75, false},
		"twice":      {[]answer{failure, failure, {Final: pass}}, job.Stuck, 1, true},
		"then bad":   {[]answer{failure, {Final: "hm"}, {Final: pass}}, job.Stuck, 0.75, false},
		"then limit": {[]answer{failure, {ErrorEvent: "limit", Cost: 0.25}, {Final: pass}}, job.Stuck, 1, false},
		// A failed step's text is no review, even if it reads like one.
		"with text": {[]answer{{Status: "failed", Final: "work.txt:1 looks fine.", Cost: 0.25}, {Final: pass}}, job.Publishing, 0.75, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			h := f.reviewingJob()
			f.bobs(works, map[string][]answer{"spec": c.responses})
			j := f.steps(h, c.want)
			if n := len(callsTo(t, "reviewer spec")); n != 2 || len(callsTo(t, "reviewer")) != 4 {
				t.Errorf("%d calls", n)
			}
			if j.Cost != tokens(c.cost) || j.BobFailed != c.bobFailed || j.Stage == job.Stuck && j.Next != at(job.PhaseReview) {
				t.Errorf("job = %+v", j)
			}
			// It reviews again, whole.
			if calls := callsTo(t, "reviewer spec"); len(calls) == 2 {
				contains(t, calls[1].Prompt, planText("T"), "+work")
			}
		})
	}
}

func TestReviewLimits(t *testing.T) {
	for name, c := range map[string]struct {
		response answer
		reason   string
	}{
		"turns":   {answer{ErrorEvent: "limit", Cost: 1}, "turn limit"},
		"timeout": {answer{Delay: time.Minute}, "timed out"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			h := f.reviewingJob()
			// The others end after it, and before it.
			f.bobs(works, map[string][]answer{
				"concurrency": {c.response},
				"spec":        {{Final: pass, Cost: 0.25, Delay: time.Second / 2}},
				"security":    {{Final: changes, Cost: 0.25}},
			})
			if name == "timeout" {
				f.checks(`"true"`, "30s", "2s")
			}
			j := f.steps(h, job.Stuck)
			if j.Next != at(job.PhaseReview) || j.Cost != tokens(1+c.response.Cost) || j.Pass != 1 || j.CheckedHead == "" {
				t.Errorf("job = %+v", j)
			}
			contains(t, j.StuckReason, "reviewer concurrency", c.reason)
			if n := len(callsTo(t, "reviewer")); n != 3 {
				t.Errorf("%d calls", n)
			}
			for _, name := range []string{"spec", "security"} {
				if !exists(f.path(1, "passes/1/review-"+name+".json")) {
					t.Errorf("the review of %s is not saved", name)
				}
			}
		})
	}
}

func TestReviewHaltsWhenBobIsUnavailable(t *testing.T) {
	f := newFixture(t)
	h := f.reviewingJob()
	f.bobs(works, map[string][]answer{
		"spec":        {{Final: pass, Cost: 0.25}},
		"concurrency": {{Stderr: noKey, NoResult: true, Exit: 1, Delay: time.Second}, {Final: pass}},
		"security":    {{Final: pass, Delay: time.Minute}, {Final: pass}},
	})
	begin := time.Now()
	err := f.step(h)
	if !errors.Is(err, runtime.ErrUnavailable) || isOwnFault(err) {
		t.Fatalf("err = %v", err)
	}
	contains(t, err.Error(), "job 1", "concurrency")
	if took := time.Since(begin); took > 30*time.Second {
		t.Errorf("it took %s", took)
	}
	if j := f.job(1); j.Phase != job.PhaseReview || j.Cost != tokens(0.75) || j.ReviewedHead != "" {
		t.Errorf("job = %+v", j)
	}
	if left, _ := filepath.Glob(f.path(1, "*.pid")); len(left) != 0 {
		t.Errorf("still running: %v", left)
	}
	if n := len(callsTo(t, "reviewer")); n != 3 {
		t.Errorf("%d calls", n)
	}
	// What was finished is not paid for again.
	f.steps(h, job.Publishing)
	if n := len(callsTo(t, "reviewer spec")); n != 1 {
		t.Errorf("%d calls", n)
	}
}

func TestReviewHaltsOnWhatIsNotTheJobsFault(t *testing.T) {
	f := newFixture(t)
	h := f.reviewingJob()
	f.bobs(works, map[string][]answer{"spec": {{Final: pass, Cost: 0.25}}})
	// Its log cannot be written.
	real := f.engine.Runner
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: reviewer security") {
			r.TranscriptPath = filepath.Join(r.TranscriptPath, "x", "y")
		}
		return real.Run(ctx, r)
	})
	err := f.step(h)
	if err == nil || isOwnFault(err) || !strings.Contains(err.Error(), "security") {
		t.Fatalf("err = %v", err)
	}
	if j := f.job(1); j.Phase != job.PhaseReview || j.Cost != tokens(0.75) {
		t.Errorf("job = %+v", j)
	}
	if n := len(callsTo(t, "reviewer")); n != 3 {
		t.Errorf("%d calls", n)
	}
}

func TestReviewCancelled(t *testing.T) {
	f := newFixture(t)
	h := f.reviewingJob()
	f.bobs(works, map[string][]answer{
		"spec":     {{Final: pass, Cost: 0.25}},
		"security": {{Final: pass}, {Final: pass}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	real := f.engine.Runner
	var once sync.Once
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		if strings.HasPrefix(r.Prompt, "ROLE: reviewer spec") {
			res, err := real.Run(ctx, r)
			once.Do(func() { close(started) })
			return res, err
		}
		if strings.HasPrefix(r.Prompt, "ROLE: reviewer security") {
			<-started
			cancel()
			<-ctx.Done()
			return runtime.Result{}, ctx.Err()
		}
		return real.Run(ctx, r)
	})
	if err := f.engine.reviewPhase(ctx, h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if j := f.job(1); j.Phase != job.PhaseReview || j.Cost != tokens(0.75) || exists(f.path(1, "stuck.md")) {
		t.Errorf("job = %+v", j)
	}
	f.engine.Runner = real
	f.steps(h, job.Publishing)
}

func TestReviewerChangedTree(t *testing.T) {
	for name, damage := range map[string]string{
		"moves HEAD":       "git commit --quiet --allow-empty -m mine",
		"edits a file":     "echo better > work.txt",
		"adds a file":      "touch new.txt",
		"breaks it":        "rm -rf .git",
		"checks out other": "git checkout --quiet --detach HEAD~1",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.forge()
			h := f.reviewingJob()
			f.bobs(works, map[string][]answer{"security": {{Final: pass}, {Final: pass}}})
			// A read-only reviewer cannot run a command, so the test changes
			// the checkout itself, at the same point.
			real, damaged := f.engine.Runner, false
			f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
				if strings.HasPrefix(r.Prompt, "ROLE: reviewer security") && !damaged {
					damaged = true
					sh(t, f.path(1, "verify"), damage)
				}
				return real.Run(ctx, r)
			})
			j := f.steps(h, job.Stuck)
			if j.Next != at(job.PhaseReview) || j.ReviewedHead != "" {
				t.Errorf("job = %+v", j)
			}
			contains(t, j.StuckReason, "was changed")
			if f.pushes() != nil || len(fakebin.GHCalls(t)) != 0 {
				t.Error("it was published")
			}
			// What any of them said may be about the change.
			if left, _ := filepath.Glob(f.path(1, "passes/1/review-*.json")); len(left) != 0 {
				t.Errorf("saved: %v", left)
			}
			if name == "breaks it" {
				return // the commit was only there
			}
			f.set(h, func(j *job.Job) { j.Stage, j.Phase = job.Working, job.PhaseReview })
			if j = f.steps(h, job.Publishing); git(t, f.path(1, "verify"), "rev-parse", "HEAD") != j.ReviewedHead {
				t.Error("the checkout has another commit")
			}
			if n := len(callsTo(t, "reviewer")); n != 6 {
				t.Errorf("%d calls", n)
			}
		})
	}
}

func TestReviewersReadTheCheckedCommit(t *testing.T) {
	for name, damage := range map[string]string{
		"left by checks":               "mkdir -p .git/info out && touch out/x && chmod 500 out && echo out > .git/info/exclude",
		"hidden edit":                  "git update-index --assume-unchanged work.txt && echo better > work.txt",
		"another commit":               "echo better > work.txt && git commit --quiet -a -m better",
		"killed while it was replaced": "cp -R . ../verify.new && mkdir ../verify.old && touch ../verify.old/x",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.bobs(works, nil)
			h := f.reviewingJob()
			// Reviewers are read-only, so the spec reviewer reads the file it
			// judges with the read tool.
			f.gw.Script(
				fakegw.Rule{Match: "ROLE: reviewer spec", Responses: []fakegw.Response{
					{ToolCalls: []fakegw.ToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":"work.txt"}`}}},
					{Final: pass},
				}},
				fakegw.Rule{Match: "ROLE: reviewer concurrency", Responses: []fakegw.Response{{Final: pass}}},
				fakegw.Rule{Match: "ROLE: reviewer security", Responses: []fakegw.Response{{Final: pass}}},
			)
			sh(t, f.path(1, "verify"), damage)
			j := f.steps(h, job.Publishing)
			log := readFile(t, f.path(1, "passes/1/review-spec.jsonl"))
			contains(t, log, `"kind":"tool-result"`, "work\\n")
			if git(t, f.path(1, "verify"), "rev-parse", "HEAD") != j.ReviewedHead || exists(f.path(1, "verify.new")) || exists(f.path(1, "verify.old")) {
				t.Error("the checkout was not replaced")
			}
		})
	}
}

func TestReviewWithoutCheckoutGoesBackToTheChecks(t *testing.T) {
	f := newFixture(t)
	f.bobs(works, nil)
	h := f.reviewingJob()
	if err := os.RemoveAll(f.path(1, "verify")); err != nil {
		t.Fatal(err)
	}
	j := f.steps(h, job.PhaseVerify)
	if j.CheckedHead != "" || j.Pass != 1 || len(callsTo(t, "reviewer")) != 0 {
		t.Errorf("job = %+v", j)
	}
	f.steps(h, job.PhaseReview)
	f.set(h, func(j *job.Job) { j.CheckedHead = "" })
	f.steps(h, job.PhaseVerify, job.PhaseReview)
	if err := os.RemoveAll(f.path(1, "verify/.git/objects")); err != nil {
		t.Fatal(err)
	}
	if j = f.steps(h, job.Stuck); j.Next != at(job.PhaseVerify) {
		t.Errorf("job = %+v", j)
	}
}

func TestSavedReviewsOnlyCountForTheSame(t *testing.T) {
	// setup is a job that was killed before it saved what the reviewers said.
	setup := func(t *testing.T) (*fixture, *job.Handle) {
		f := newFixture(t)
		f.bobs(works, nil)
		h := f.reviewingJob()
		before := f.job(1)
		f.steps(h, job.Publishing)
		f.set(h, func(j *job.Job) { *j = before })
		return f, h
	}
	t.Run("same", func(t *testing.T) {
		f, h := setup(t)
		f.steps(h, job.Publishing)
		if n := len(callsTo(t, "reviewer")); n != 3 {
			t.Errorf("%d calls", n)
		}
	})
	t.Run("CHANGES", func(t *testing.T) {
		f := newFixture(t)
		f.bobs(works, map[string][]answer{"spec": {{Final: changes}}})
		h := f.reviewingJob()
		before := f.job(1)
		f.steps(h, job.PhaseNext)
		f.set(h, func(j *job.Job) { *j = before })
		f.steps(h, job.PhaseNext)
		if n := len(callsTo(t, "reviewer")); n != 3 {
			t.Errorf("%d calls", n)
		}
	})
	t.Run("another commit", func(t *testing.T) {
		f, h := setup(t)
		f.upstream("theirs.txt", "x")
		f.set(h, func(j *job.Job) { j.Phase = job.PhaseVerify })
		f.steps(h, job.PhaseReview, job.Publishing)
		if n := len(callsTo(t, "reviewer")); n != 6 {
			t.Errorf("%d calls", n)
		}
	})
	t.Run("another plan", func(t *testing.T) {
		f, h := setup(t)
		f.set(h, func(j *job.Job) {
			writeFile(t, f.path(1, "plan.md"), planText("Other"))
			j.PlanHash = hashOf(planText("Other"))
		})
		f.steps(h, job.Publishing)
		if n := len(callsTo(t, "reviewer")); n != 6 {
			t.Errorf("%d calls", n)
		}
	})
	t.Run("other instructions", func(t *testing.T) {
		f, h := setup(t)
		// As a review by a built-in reviewer of an earlier factory.
		saved := f.path(1, "passes/1/review-security.json")
		var review map[string]any
		if err := json.Unmarshal([]byte(readFile(t, saved)), &review); err != nil {
			t.Fatal(err)
		}
		review["Instructions"] = hashOf("Look less.\n")
		data, err := json.Marshal(review)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, saved, string(data))
		f.steps(h, job.Publishing)
		if n := len(callsTo(t, "reviewer")); n != 4 || len(callsTo(t, "reviewer security")) != 2 {
			t.Errorf("%d calls", n)
		}
	})
	t.Run("cannot be read", func(t *testing.T) {
		f, h := setup(t)
		writeFile(t, f.path(1, "passes/1/review-spec.json"), "{")
		f.steps(h, job.Publishing)
		if n := len(callsTo(t, "reviewer")); n != 4 {
			t.Errorf("%d calls", n)
		}
	})
}

// The reviewers' instructions are those of the commit of the base branch that
// the job was checked with, as their names are.
func TestReviewersFromCheckedBase(t *testing.T) {
	f := newFixture(t)
	f.upstream(".factory/reviewers/security.md", "Look as checked.\n")
	f.bobs(works, nil)
	h := f.reviewingJob()
	f.upstream(".factory/reviewers/security.md", "Look as later.\n")
	if err := f.engine.Owner.Fetch(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}
	f.steps(h, job.Publishing)
	calls := callsTo(t, "reviewer security")
	if len(calls) != 1 || !strings.Contains(calls[0].Prompt, "Look as checked.") || strings.Contains(calls[0].Prompt, "as later") {
		t.Errorf("calls = %+v", calls)
	}
}

// A reviewer of the commit of the base branch that the job was checked with
// reviews it, also when the base branch has lost it since. Publishing then
// repeats the checks, with the reviewers of the new base.
func TestReviewerGoneFromBaseRepeatsTheChecks(t *testing.T) {
	f := newFixture(t)
	f.upstream(".factory/reviewers/extra.md", "Look.\n")
	f.upstream(".factory.yml", testConfig+"reviewers: [spec, extra]\n")
	f.cfg = nil
	f.rules(
		manager(onePiece),
		rule{Match: "ROLE: worker", Responses: works},
		rule{Match: "ROLE: reviewer spec", Responses: []answer{{Final: pass}}},
		rule{Match: "ROLE: reviewer extra", Responses: []answer{{Final: pass}}},
	)
	h := f.reviewingJob()
	git(t, f.other, "rm", "--quiet", ".factory/reviewers/extra.md")
	f.upstream(".factory.yml", testConfig+"reviewers: [spec]\n")
	f.cfg = nil
	f.steps(h, job.Publishing)
	j := f.steps(h, job.PhaseVerify)
	if j.CheckedHead != "" || j.Pass != 1 {
		t.Errorf("job = %+v", j)
	}
	f.steps(h, job.PhaseReview, job.Publishing)
	if n, extra := len(callsTo(t, "reviewer")), len(callsTo(t, "reviewer extra")); n != 3 || extra != 1 {
		t.Errorf("%d calls, %d of extra", n, extra)
	}
}

func TestFindingsOfInterruptedReviewDoNotStay(t *testing.T) {
	f := newFixture(t)
	f.bobs(works, nil)
	h := f.reviewingJob()
	writeFile(t, f.path(1, "passes/1/reviews.json"), `["stale"]`)
	f.steps(h, job.Publishing)
	if exists(f.path(1, "passes/1/reviews.json")) {
		t.Error("the next pass would start from them")
	}
}

// A gate that prints the same old failure on the base and the job, and one more
// where the job has made a.go.
const worseOnTheJob = "echo base-failure; if test -f a.go; then echo new-failure in a.go; fi; exit 1"

// The integrity check holds the gates that the plan leaves red to getting no
// worse: the reviewers are not told of them.
func TestReviewersNoLongerGetTheLeftRedSection(t *testing.T) {
	f := newFixture(t)
	h := f.notThisTaskJob()
	f.steps(h, job.PhaseReview, job.Publishing)
	calls := callsTo(t, "reviewer")
	if len(calls) != 3 {
		t.Fatalf("%d calls", len(calls))
	}
	for _, c := range calls {
		for _, gone := range []string{"Gates this job may leave red", "Files the job changed", "At the base:"} {
			if strings.Contains(c.Prompt, gone) {
				t.Errorf("a reviewer's prompt has %q:\n%s", gone, c.Prompt)
			}
		}
		// The gate's own line still says that it is not this task.
		contains(t, c.Prompt, ", not this task")
	}
}

// notThisTaskJob is a job that has passed its gates with one that is not this
// task, made worse where the job made a.go, and is to be checked for
// integrity.
func (f *fixture) notThisTaskJob() *job.Handle {
	f.t.Helper()
	f.checks(`"true", "` + worseOnTheJob + `"`)
	f.bobs([]answer{{Sh: strings.ReplaceAll(work, "work.txt", "a.go")}}, nil)
	h := f.started(withGates("- `true`: green at base, must pass", "- `"+worseOnTheJob+"`: red at base, not this task: it fails on main"))
	f.steps(h, job.PhaseVerify, job.PhaseIntegrity)
	return h
}

// leftRedSection is what a prompt says of the gates that may stay red.
func leftRedSection(t *testing.T, prompt string) string {
	t.Helper()
	_, section, ok := strings.Cut(prompt, "Gates this job may leave red")
	if !ok {
		t.Fatalf("no section for the gates that may stay red:\n%s", prompt)
	}
	section, _, _ = strings.Cut(section, "The diff of the change")
	return section
}

func TestNotThisTaskReport(t *testing.T) {
	dir := t.TempDir()
	log := func(name, text string) string {
		path := filepath.Join(dir, name)
		writeFile(t, path, text)
		return path
	}
	base := baseRun{Outcomes: []check.Outcome{
		{Command: "lint", ExitCode: 1, OutputPath: log("base-lint", "old ``` problem\n")},
		{Command: "test", ExitCode: 0, OutputPath: log("base-test", "ok\n")},
	}}
	now := []check.Outcome{
		{Command: "lint", ExitCode: 1, OutputPath: log("now-lint", "old ``` problem\nnew problem\n")},
		{Command: "test", ExitCode: 0, OutputPath: log("now-test", "ok\n")},
	}
	if got := notThisTaskReport(&base, now, nil, []string{"a.go"}); got != "" {
		t.Errorf("no gate is set aside, and the report is %q", got)
	}
	got := notThisTaskReport(&base, now, map[string]bool{"lint": true}, []string{"a.go", "b/c.go"})
	contains(t, got, "`lint`", "- a.go", "- b/c.go", "old ``` problem", "new problem")
	if strings.Contains(got, "`test`") {
		t.Errorf("a gate that must pass is in the report:\n%s", got)
	}
	// Without the base's output, the report says so.
	got = notThisTaskReport(nil, now, map[string]bool{"lint": true}, []string{"a.go"})
	contains(t, got, "The output at the base is not available", "new problem")
}
