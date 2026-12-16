package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/forge"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// body is the PR's description as it was last given to gh.
func body(t *testing.T) string {
	t.Helper()
	text := ""
	for _, c := range fakebin.GHCalls(t) {
		if c.BodyFile != "" {
			text = c.BodyFile
		}
	}
	return text
}

func TestPublish(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.checks(`"echo from the check; printf 'a\\033[1mb\\n'"`)
	f.bobs([]answer{{Sh: "echo 'version: 3' > Taskfile.yml && git add . && " + work, Cost: 0.5}}, nil)
	planMD := strings.Replace(naming("Taskfile.yml"), "## Unproven cloud behaviour\n- none", "## Unproven cloud behaviour\n- what the cloud does", 1)
	h := f.building(planMD)
	f.steps(h, job.Checking, job.Reviewing, job.Publishing)
	f.set(h, func(j *job.Job) { j.PROutdated, j.BaseReturns = true, 2 })
	head := f.job(1).CheckedHead
	j := f.steps(h, job.PROpen)
	f.published(1)
	if j.PROutdated || j.BaseReturns != 0 || j.CheckedHead != head {
		t.Errorf("job = %+v", j)
	}
	for _, c := range fakebin.GHCalls(t) {
		if c.Env["GH_HOST"] != "git.example.com" {
			t.Errorf("host %s", c.Env["GH_HOST"])
		}
		if slices.Contains(c.Args, "create") {
			contains(t, strings.Join(c.Args, " "), "--title retry downloads", "--base main", "--head "+j.Branch)
			want, _ := filepath.EvalSymlinks(f.owner)
			if got, _ := filepath.EvalSymlinks(c.Dir); got != want {
				t.Errorf("in %s", c.Dir)
			}
		}
	}
	text := body(t)
	contains(t, text, "Protected files changed", "+version: 3", "- what the cloud does", "# T", "All 1 gates passed.", "from the check", "VERDICT: PASS",
		"Reviews: ", "<summary>concurrency</summary>", "<summary>security</summary>", "<summary>spec</summary>", "<summary>The full plan</summary>")
	if strings.Contains(text, "Rounds:") || strings.Contains(text, "Cost:") {
		t.Error("the body still tells rounds and cost")
	}
	if strings.Contains(text, "+work") {
		t.Error("the diff of other files is there")
	}
	if strings.Contains(text, "\033") {
		t.Error("the output has control characters")
	}
	if strings.Contains(text, "has moved") || strings.Contains(strings.ToLower(text), "session") {
		t.Errorf("body:\n%s", text)
	}
	contains(t, f.out.String(), prURL(1))
}

func TestNothingProtectedMeansNoDiff(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, nil)
	f.steps(f.publishingJob(), job.PROpen)
	if text := body(t); strings.Contains(text, "+work") || strings.Contains(text, "Protected files changed") {
		t.Errorf("body:\n%s", text)
	}
}

func TestNoPublishWithoutProof(t *testing.T) {
	other := strings.Repeat("1", 40)
	review := func(f *fixture, edit func(r *savedReview)) {
		path := f.path(1, "rounds/1/review-security.json")
		var r savedReview
		if err := json.Unmarshal([]byte(readFile(f.t, path)), &r); err != nil {
			f.t.Fatal(err)
		}
		edit(&r)
		data, err := json.Marshal(r)
		if err != nil {
			f.t.Fatal(err)
		}
		writeFile(f.t, path, string(data))
	}
	f := newFixture(t)
	f.bobs(works, nil)
	h := f.publishingJob()
	good := f.job(1)
	if good.PushedHead != "" {
		t.Fatal("it was published already")
	}
	saved := readFile(t, f.path(1, "rounds/1/review-security.json"))
	results := readFile(t, f.path(1, "rounds/1/checks/checks.json"))
	for name, c := range map[string]struct {
		damage func(f *fixture, j *job.Job)
		want   error
	}{
		"CheckedHead":  {func(f *fixture, j *job.Job) { j.CheckedHead = other }, errUnproven},
		"ReviewedHead": {func(f *fixture, j *job.Job) { j.ReviewedHead = other }, errUnproven},
		"both":         {func(f *fixture, j *job.Job) { j.CheckedHead, j.ReviewedHead = other, other }, errUnproven},
		"empty":        {func(f *fixture, j *job.Job) { j.CheckedHead, j.ReviewedHead = "", "" }, errUnproven},
		"no base":      {func(f *fixture, j *job.Job) { j.CheckedBase = "" }, errUnproven},
		"not reviewed": {func(f *fixture, j *job.Job) { j.ReviewedHead = "" }, errUnproven},
		"base branch":  {func(f *fixture, j *job.Job) { j.CheckedBase = j.CheckedHead }, errUnproven},
		"checkout": {func(f *fixture, j *job.Job) {
			git(t, f.path(1, "verify"), "commit", "--quiet", "--allow-empty", "-m", "more")
		}, errUnproven},
		"broken checkout": {func(f *fixture, j *job.Job) {
			if err := os.Rename(f.path(1, "verify/.git"), f.path(1, "verify/git")); err != nil {
				t.Fatal(err)
			}
		}, errUnproven},
		"plan":              {func(f *fixture, j *job.Job) { writeFile(t, f.path(1, "plan.md"), planText("Other")) }, errPlanChanged},
		"another round":     {func(f *fixture, j *job.Job) { j.Round = 2 }, errUnproven},
		"review missing":    {func(f *fixture, j *job.Job) { os.Remove(f.path(1, "rounds/1/review-security.json")) }, errUnproven},
		"review CHANGES":    {func(f *fixture, j *job.Job) { review(f, func(r *savedReview) { r.Message = changes }) }, errUnproven},
		"review not usable": {func(f *fixture, j *job.Job) { review(f, func(r *savedReview) { r.Message = "ok" }) }, errUnproven},
		"review of another": {func(f *fixture, j *job.Job) { review(f, func(r *savedReview) { r.Head = other }) }, errUnproven},
		"review of another plan": {func(f *fixture, j *job.Job) {
			review(f, func(r *savedReview) { r.PlanHash = other })
		}, errUnproven},
		"check failed": {func(f *fixture, j *job.Job) {
			writeFile(t, f.path(1, "rounds/1/checks/checks.json"), strings.Replace(results, `"exitCode": 0`, `"exitCode": 1`, 1))
		}, errUnproven},
		"check missing": {func(f *fixture, j *job.Job) { writeFile(t, f.path(1, "rounds/1/checks/checks.json"), "[]") }, errUnproven},
	} {
		t.Run(name, func(t *testing.T) {
			fakebin.GHScript(t, nil)
			defer func() {
				writeFile(t, f.path(1, "plan.md"), planText("T"))
				writeFile(t, f.path(1, "rounds/1/review-security.json"), saved)
				writeFile(t, f.path(1, "rounds/1/checks/checks.json"), results)
				os.Rename(f.path(1, "verify/git"), f.path(1, "verify/.git"))
				git(t, f.path(1, "verify"), "reset", "--quiet", "--hard", good.CheckedHead)
			}()
			f.set(h, func(j *job.Job) {
				*j = good
				c.damage(f, j)
			})
			err := f.engine.publishStep(t.Context(), h, f.config())
			if !errors.Is(err, c.want) || isOwnFault(err) {
				t.Errorf("err = %v", err)
			}
			if f.pushes() != nil || len(fakebin.GHCalls(t)) != 0 || git(t, f.origin, "branch", "--list", "factory/*") != "" {
				t.Error("it was published")
			}
			if j := f.job(1); j.Stage != job.Publishing || j.PushedHead != "" || j.PushingHead != "" {
				t.Errorf("job = %+v", j)
			}
		})
	}
	// So it is not something else that the cases have in common.
	f.forge()
	f.set(h, func(j *job.Job) { *j = good })
	f.steps(h, job.PROpen)
	f.published(1)
}

func TestPublishFailure(t *testing.T) {
	refuse := func(f *fixture) {
		f.hook(filepath.Join(f.origin, "hooks", "pre-receive"), "echo not today >&2; exit 1\n")
	}
	for name, c := range map[string]struct {
		damage func(f *fixture)
		rules  []fakebin.GHRule
		// halts is whether the run halts for it.
		halts  bool
		reason string
		// repair lets the next attempt succeed.
		repair func(f *fixture)
	}{
		"push refused": {damage: refuse, rules: []fakebin.GHRule{{Match: "auth status"}}, reason: "not today",
			repair: func(f *fixture) { os.Remove(filepath.Join(f.origin, "hooks", "pre-receive")) }},
		"push refused, gh logged out": {damage: refuse, rules: []fakebin.GHRule{{Match: "auth status", Responses: []fakebin.GHResponse{{Stderr: "log in first", Exit: 1}}}},
			halts: true, reason: "log in first",
			repair: func(f *fixture) { os.Remove(filepath.Join(f.origin, "hooks", "pre-receive")) }},
		"origin not reachable": {damage: func(f *fixture) {
			f.hook(filepath.Join(f.owner, ".git", "hooks", "pre-push"), "mv '"+f.origin+"' '"+f.origin+".away'; exit 1\n")
		}, halts: true, reason: "origin cannot be reached", repair: func(f *fixture) {
			os.Rename(f.origin+".away", f.origin)
			os.Remove(filepath.Join(f.owner, ".git", "hooks", "pre-push"))
		}},
		"no PR": {damage: func(f *fixture) {}, rules: []fakebin.GHRule{{Match: "pr list", Responses: []fakebin.GHResponse{{Stderr: "try later", Exit: 1}}}, {Match: "auth status"}},
			reason: "try later", repair: func(f *fixture) {}},
		"no PR, gh logged out": {damage: func(f *fixture) {}, rules: []fakebin.GHRule{
			{Match: "pr list", Responses: []fakebin.GHResponse{{Stderr: "try later", Exit: 1}}}, {Match: "auth status", Responses: []fakebin.GHResponse{{Exit: 1}}}},
			halts: true, reason: "try later", repair: func(f *fixture) {}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.bobs(works, nil)
			h := f.publishingJob()
			fakebin.GHScript(t, c.rules)
			c.damage(f)
			err := f.step(h)
			j := f.job(1)
			if c.halts {
				if err == nil || isOwnFault(err) || !strings.Contains(err.Error(), c.reason) {
					t.Errorf("err = %v", err)
				}
				if j.Stage != job.Publishing || exists(f.path(1, "stuck.md")) {
					t.Errorf("job = %+v", j)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if j.Stage != job.Stuck || j.Next != job.Publishing || j.BobFailed || !strings.Contains(j.StuckReason, c.reason) {
					t.Errorf("job = %+v", j)
				}
			}
			if j.CheckedHead == "" || j.ReviewedHead != j.CheckedHead || j.PRURL != "" {
				t.Errorf("job = %+v", j)
			}
			if pushed := strings.HasPrefix(name, "no PR"); pushed != (j.PushedHead == j.CheckedHead) || pushed != (len(f.pushes()) == 1) {
				t.Errorf("pushed %v, job = %+v", f.pushes(), j)
			}
			c.repair(f)
			f.forge()
			f.set(h, func(j *job.Job) { j.Stage = job.Publishing })
			f.steps(h, job.PROpen)
			f.published(1)
		})
	}
}

// What fails on this machine would fail for any job, so the run halts, and
// the job is left as it was.
func TestPublishFailsLocally(t *testing.T) {
	for name, c := range map[string]struct {
		damage func(t *testing.T, f *fixture) (repair func())
		// pushed is whether the push arrived.
		pushed bool
	}{
		"push worktree": {damage: func(t *testing.T, f *fixture) func() {
			// Git keeps the push worktree's administrative entry under
			// .git/worktrees. A regular file there makes git worktree add
			// fail for root and anyone else, where a read-only directory
			// would stop only the latter.
			trees := filepath.Join(f.owner, ".git", "worktrees")
			if err := os.RemoveAll(trees); err != nil {
				t.Fatal(err)
			}
			writeFile(t, trees, "")
			repair := func() { os.RemoveAll(trees) }
			t.Cleanup(repair)
			return repair
		}},
		"PR description": {pushed: true, damage: func(t *testing.T, f *fixture) func() {
			was := os.Getenv("TMPDIR")
			t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
			return func() { os.Setenv("TMPDIR", was) }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.bobs(works, nil)
			h := f.publishingJob()
			f.forge()
			repair := c.damage(t, f)
			err := f.step(h)
			if err == nil || isOwnFault(err) {
				t.Errorf("err = %v", err)
			}
			j := f.job(1)
			if j.Stage != job.Publishing || exists(f.path(1, "stuck.md")) || j.PRURL != "" {
				t.Errorf("job = %+v", j)
			}
			if c.pushed != (j.PushedHead == j.CheckedHead) || c.pushed == (j.PushingHead == j.CheckedHead) || c.pushed != (len(f.pushes()) == 1) {
				t.Errorf("pushed %v, job = %+v", f.pushes(), j)
			}
			repair()
			f.forge()
			f.steps(h, job.PROpen)
			f.published(1)
		})
	}
}

func TestPublishCancelled(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, nil)
	h := f.publishingJob()
	f.hook(filepath.Join(f.owner, ".git", "hooks", "pre-push"), "touch '"+f.path(1, "started")+"'; exec sleep 60\n")
	if err := f.engine.publishStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if j := f.job(1); j.Stage != job.Publishing || j.PushedHead != "" || j.PushingHead != j.CheckedHead || len(fakebin.GHCalls(t)) != 0 {
		t.Errorf("job = %+v", j)
	}
	os.Remove(filepath.Join(f.owner, ".git", "hooks", "pre-push"))
	// Also left by a factory that was killed.
	writeFile(t, f.path(1, "verify/.git/refs/factory/base.lock"), "")
	f.steps(h, job.PROpen)
	f.published(1)
}

func TestMovedBase(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, nil)
	h := f.publishingJob()
	for n := 1; n <= 3; n++ {
		f.upstream("theirs.txt", strings.Repeat("x", n))
		j := f.steps(h, job.Checking)
		if j.BaseReturns != n || j.CheckedHead != "" || j.ReviewedHead != "" || j.Round != 1 || j.RoundsLeft != testRounds {
			t.Errorf("job = %+v", j)
		}
		if f.pushes() != nil || len(fakebin.GHCalls(t)) != 0 {
			t.Fatal("it was published")
		}
		j = f.steps(h, job.Reviewing, job.Publishing)
		if j.CheckedBase != git(t, f.other, "rev-parse", "HEAD") {
			t.Errorf("job = %+v", j)
		}
	}
	// The config and the reviewers may change with it.
	f.upstream(".factory/reviewers/security.md", "Look harder.\n")
	f.upstream(".factory.yml", strings.Replace(testConfig, `["true"]`, `["false"]`, 1)+"reviewers: [spec, security, concurrency]\n")
	f.cfg = nil
	before := f.job(1)
	j := f.steps(h, job.PROpen)
	f.published(1)
	if j.CheckedHead != before.CheckedHead || j.BaseReturns != 0 {
		t.Errorf("job = %+v", j)
	}
	contains(t, body(t), "The base branch main has moved since this was checked. It was checked with main at commit "+before.CheckedBase)
}

// A push whose end nobody saw may have arrived, so what comes later has to
// build on it.
func TestInterruptedPushIsBuiltOn(t *testing.T) {
	for name, c := range map[string]struct{ arrived, begun bool }{
		"arrived":     {true, true},
		"not arrived": {false, true},
		"not begun":   {false, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.forge()
			f.bobs([]answer{{Sh: work}, {Sh: "true"}}, nil)
			h := f.building(planText("T"))
			f.steps(h, job.Checking)
			f.upstream("theirs.txt", "x")
			j := f.steps(h, job.Reviewing, job.Publishing)
			// Killed before that was saved.
			if c.arrived {
				if err := f.engine.Owner.Push(t.Context(), f.path(1, "verify"), j.CheckedHead, j.Branch, ""); err != nil {
					t.Fatal(err)
				}
			} else if c.begun {
				git(t, f.owner, "fetch", "--quiet", f.path(1, "verify"), j.CheckedHead+":refs/factory/jobs/"+j.Branch)
			}
			f.set(h, func(j *job.Job) { j.PushingHead = j.CheckedHead })
			f.upstream("theirs.txt", "y")
			f.steps(h, job.Checking, job.Reviewing, job.Publishing, job.PROpen)
			f.published(1)
		})
	}
}

// PRs are only known to the forge, so its answer is what counts.
type forgeFunc struct {
	Forge
	upsert func(ctx context.Context, p forge.PR) (string, error)
}

func (f forgeFunc) Upsert(ctx context.Context, p forge.PR) (string, error) { return f.upsert(ctx, p) }

func TestPushedHeadIsSavedBeforeThePR(t *testing.T) {
	f := newFixture(t)
	f.bobs(works, nil)
	h := f.publishingJob()
	f.engine.Forge = forgeFunc{f.engine.Forge, func(ctx context.Context, p forge.PR) (string, error) {
		if j := f.job(1); j.PushedHead != j.CheckedHead || j.PushingHead != "" || git(t, f.origin, "rev-parse", j.Branch) != j.CheckedHead {
			t.Errorf("job = %+v", j)
		}
		return prURL(1), nil
	}}
	f.steps(h, job.PROpen)
}

func TestPublishNeedsOnlyMustPass(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.checks(`"true", "false"`)
	f.bobs(works, nil)
	h := f.building(withGates("- `true`: green at base, must pass", "- `false`: red at base, not this task: it fails on main"))
	f.steps(h, job.Checking, job.Reviewing, job.Publishing, job.PROpen)
	f.published(1)
	contains(t, body(t), "1 of 2 gates passed", "`false`: fail (exit 1) (not this task)")
	if strings.Contains(body(t), "`true`: pass") {
		t.Errorf("body:\n%s", body(t))
	}
}
