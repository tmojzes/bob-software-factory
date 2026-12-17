package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

func TestChecksPass(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test -f work.txt", "echo second"`)
	f.workers(answer{Sh: work})
	h := f.started(planText("T"))
	j := f.steps(h, job.PhaseVerify, job.PhaseReview)
	head := f.clone("rev-parse", "HEAD")
	if j.Head != head || j.CheckedHead != head || git(t, f.path(1, "verify"), "rev-parse", "HEAD") != head || j.CheckedBase != git(t, f.owner, "rev-parse", "origin/main") {
		t.Errorf("job = %+v", j)
	}
	if j.Pass != 1 || j.TaskHead != head {
		t.Errorf("job = %+v", j)
	}
	contains(t, readFile(t, f.path(1, "passes/1/gates/2.log")), "second")
	if exists(f.path(1, "passes/1/findings.md")) {
		t.Error("there are findings")
	}
	if !checkedCurrent(h, head) || checkedCurrent(h, strings.Repeat("0", 40)) || checkedCurrent(&job.Handle{}, "") {
		t.Error("checkedCurrent is wrong")
	}
}

// What the verify finds goes to the manager in the next pass, and so does a
// piece whose work is not taken.
func TestPassFailures(t *testing.T) {
	for name, c := range map[string]struct {
		sh, checks string
		// upstream is what happens to the base branch after the work.
		upstream func(f *fixture)
		// want is in the findings of the verify, or why is why the piece's
		// work was not taken.
		want, why []string
		// after looks at the job and the task repository.
		after func(t *testing.T, f *fixture, j job.Job)
	}{
		"no commits": {sh: "true", why: []string{"nothing was committed", "factory/1-retry-downloads-piece-1"}},
		"commits without changes": {sh: "git commit --quiet --allow-empty -m nothing",
			want: []string{"no changes"}},
		"dirty tree": {sh: work + " && echo more >> work.txt && mkdir notes && touch notes/x 'odd name'",
			why: []string{" M work.txt", "?? notes/", "?? odd name", "left files uncommitted"},
			after: func(t *testing.T, f *fixture, j job.Job) {
				if got := f.clone("status", "--porcelain"); got != "" {
					t.Errorf("status %q", got)
				}
			}},
		"another branch": {sh: "git checkout --quiet -b elsewhere && " + work, why: []string{"nothing was committed"}},
		"detached":       {sh: "git checkout --quiet --detach && " + work, why: []string{"nothing was committed"}},
		"unborn branch":  {sh: "git checkout --quiet --orphan empty", why: []string{"nothing was committed"}},
		"failing checks": {sh: work, checks: `"echo first; exit 3", "echo the other one ran", "kill -9 $$", "no-such-tool-anywhere"`,
			upstream: func(f *fixture) { f.upstream("theirs.txt", "theirs\n") },
			want:     []string{"echo first; exit 3", "exit 3", "PASS", "the other one ran", "killed by a signal", "exit 127"},
			after: func(t *testing.T, f *fixture, j job.Job) {
				// The task branch has the base merged in, so the next workers
				// start from what was checked.
				if got := f.clone("rev-parse", "HEAD"); got != git(t, f.path(1, "verify"), "rev-parse", "HEAD") || got != j.TaskHead {
					t.Error("that is not what was checked")
				}
			}},
		"timed out": {sh: work, upstream: func(f *fixture) { f.checks(`"sleep 60"`, "30s", "500ms") }, want: []string{"sleep 60", "timed out"}},
		"base conflict": {sh: "echo mine > both.txt && echo mine > 'second one.txt' && git add . && git commit --quiet -m mine",
			upstream: func(f *fixture) {
				f.upstream("both.txt", "theirs\n")
				f.upstream("second one.txt", "theirs\n")
			},
			want: []string{"The base branch main, at ", "both.txt", "second one.txt", "git merge refs/factory/base"},
			after: func(t *testing.T, f *fixture, j job.Job) {
				if got := f.clone("status", "--porcelain"); got != "" {
					t.Errorf("status %q", got)
				}
				// A worker can do what the finding tells it to.
				clone := f.path(1, "a worker")
				git(t, f.path(1, "task"), "clone", "--quiet", "--shared", f.path(1, "task"), clone)
				cmd := exec.Command("sh", "-c", strings.Split(readFile(t, f.path(1, "passes/1/findings.md")), "    ")[1])
				cmd.Dir = clone
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				if got := git(t, clone, "rev-parse", "refs/factory/base"); got != git(t, f.owner, "rev-parse", "origin/main") {
					t.Errorf("refs/factory/base is %s", got)
				}
			}},
		"check changes a tracked file": {sh: work, checks: `"echo formatted > work.txt"`,
			want: []string{" M work.txt", "echo formatted > work.txt", "tracked"}},
		"check commits": {sh: work, checks: `"git commit --quiet --allow-empty -m mine"`, want: []string{"must not commit", "git commit"},
			after: func(t *testing.T, f *fixture, j job.Job) {
				if got := f.clone("log", "--format=%s", "-1"); got == "mine" || f.clone("rev-parse", "HEAD") != j.TaskHead {
					t.Errorf("the check's commit reached the task branch: %s, job = %+v", got, j)
				}
			}},
		"unrelated history": {sh: work + " && b=$(git rev-parse --abbrev-ref HEAD) && git checkout --quiet --orphan new && " + work + " && git branch --quiet --force $b && git checkout --quiet $b",
			why: []string{"cannot be merged", "unrelated"}},
		"not as committed": {sh: `printf 'a\r\n' > a.txt && git add . && git commit --quiet -m crlf && echo 'a.txt text' > .gitattributes && git add .gitattributes && git commit --quiet -m text`,
			why: []string{"uncommitted", " M a.txt"}},
		"not as committed, in a sparse clone": {sh: `printf 'a\r\n' > a.txt && git add . && git commit --quiet -m crlf && echo 'a.txt text' > .gitattributes && git add .gitattributes && git commit --quiet -m text && git sparse-checkout set --no-cone /.gitattributes && rm -f a.txt`,
			why: []string{"do not check out as they were committed", " M a.txt"}},
		"links": {sh: "mkdir d && ln -s ../../clone/x d/up && ln -s /etc/hosts abs && ln -s d/up chain && ln -s loop loop && git add . && git commit --quiet -m links",
			want: []string{"d/up -> ../../clone/x", "abs -> /etc/hosts", "chain -> d/up", "loop -> loop", "outside the repository"}},
		"check switches branches": {sh: work, checks: `"git checkout --quiet -b other"`, want: []string{"must not commit", "branch other"}},
		"failing check that changes a file": {sh: work, checks: `"echo formatted > work.txt; exit 1"`,
			want: []string{"FAIL", " M work.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.workers(answer{Sh: c.sh})
			h := f.started(planText("T"))
			f.steps(h, job.PhaseMerge)
			if c.checks != "" {
				f.checks(c.checks)
			}
			if c.upstream != nil {
				c.upstream(f)
			}
			f.holdGates(h)
			j := f.steps(h, job.PhaseNext)
			if j.Pass != 2 || j.CheckedHead != "" || j.StuckReason != "" {
				t.Errorf("job = %+v", j)
			}
			if c.why != nil {
				if j.Pieces[0].State != pieceFailed || exists(f.path(1, "passes/1/findings.md")) {
					t.Errorf("job = %+v", j)
				}
				contains(t, j.Pieces[0].Why, c.why...)
			} else {
				contains(t, readFile(t, f.path(1, "passes/1/findings.md")), c.want...)
			}
			if c.after != nil {
				c.after(t, f, j)
			}
		})
	}
}

func TestUntrackedCheckOutputCleaned(t *testing.T) {
	f := newFixture(t)
	// Output of one check is there for the next, but not for the next round,
	// and it never reaches the clone.
	f.checks(`"test ! -e coverage.out && mkdir out && touch coverage.out out/x && chmod 500 out", "test -f coverage.out && test -f work.txt && test ! -f fail"`)
	f.rules(manager(onePiece, counting("test -f coverage.out && test -f work.txt && test ! -f fail")),
		rule{Match: "ROLE: worker", Responses: []answer{{Sh: work + " && touch fail && git add fail && git commit --quiet -m fail"}, {Sh: "git rm --quiet fail && git commit --quiet -m fixed"}}})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify, job.PhaseNext)
	if got := f.clone("status", "--porcelain"); got != "" {
		t.Errorf("status %q", got)
	}
	f.steps(h, job.PhaseVerify, job.PhaseReview)
	if got := f.clone("status", "--porcelain"); got != "" {
		t.Errorf("status %q", got)
	}
	// Nor is its read-only directory in anyone's way.
	if err := f.engine.Drop(t.Context(), 1); !errors.Is(err, job.ErrBusy) {
		t.Fatal(err)
	}
	h.Release()
	if err := f.engine.Drop(t.Context(), 1); err != nil || exists(f.path(1, "verify")) {
		t.Errorf("err = %v", err)
	}
}

func TestChecksSeeMergedBase(t *testing.T) {
	f := newFixture(t)
	f.workers(answer{Sh: work})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify)
	built := f.clone("rev-parse", "HEAD")
	stale := f.config()
	f.upstream("theirs.txt", "x")
	f.checks(`"test -f theirs.txt", "test -f work.txt"`)
	f.holdGates(h)
	if err := f.engine.verifyPhase(t.Context(), h, stale); err != nil {
		t.Fatal(err)
	}
	j := f.job(1)
	if j.Phase != job.PhaseIntegrity {
		t.Fatalf("job = %+v", j)
	}
	head := git(t, f.path(1, "verify"), "rev-parse", "HEAD")
	// The task branch moves on to the merge.
	if f.clone("rev-parse", "HEAD") != head || j.TaskHead != head || git(t, f.path(1, "verify"), "rev-parse", "HEAD^1") != built {
		t.Error("the task branch is not the merge")
	}
	if head == built || j.Head != head || j.CheckedHead != head || j.CheckedBase != git(t, f.other, "rev-parse", "HEAD") {
		t.Errorf("built %s, HEAD %s, job = %+v", built, head, j)
	}
	contains(t, readFile(t, f.path(1, "passes/1/gates/checks.json")), "theirs.txt")

	// The config is the one on the commit that was merged.
	f.upstream(".factory.yml", strings.Replace(testConfig, `["true"]`, `["false"]`, 1))
	if _, err := f.engine.loadConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p, err := f.engine.pinned(t.Context(), j.CheckedBase, "main"); err != nil || len(p.cfg.Gates) != 2 {
		t.Errorf("cfg = %+v, %v", p.cfg, err)
	}
	if _, err := f.engine.pinned(t.Context(), j.CheckedBase, "develop"); err == nil {
		t.Error("the config of another base branch was accepted")
	}
}

func TestProtectedPath(t *testing.T) {
	const taskfile = "echo weak > Taskfile.yml && git commit --quiet -am weak"
	setup := func(t *testing.T, planMD, sh string) (*fixture, *job.Handle) {
		f := newFixture(t)
		f.upstream("Taskfile.yml", "strong")
		f.checks(`"touch ../checks-ran"`)
		f.workers(answer{Sh: sh})
		return f, f.started(planMD)
	}
	for name, c := range map[string]struct{ sh, path string }{
		"Taskfile":             {taskfile, "Taskfile.yml"},
		"config":               {`printf 'gates: ["true"]\n' > .factory.yml && git commit --quiet -am weak`, ".factory.yml"},
		"renamed over":         {"echo weak > w && git add w && git commit --quiet -m w && git mv -f w Taskfile.yml && git commit --quiet -m over", "Taskfile.yml"},
		"new in the directory": {"mkdir -p .factory/reviewers && echo x > .factory/reviewers/spec.md && git add . && git commit --quiet -m new", ".factory/reviewers/spec.md"},
		"record of base moved": {taskfile + " && git update-ref refs/factory/base HEAD && " + work, "Taskfile.yml"},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := setup(t, naming("docs/"), c.sh)
			j := f.steps(h, job.PhaseVerify, job.Stuck)
			if j.Next != at(job.PhaseNext) || j.Pass != 1 || j.CheckedHead != "" {
				t.Errorf("job = %+v", j)
			}
			if !strings.HasSuffix(j.StuckReason, ": "+c.path) || !strings.Contains(j.StuckReason, "protected") {
				t.Errorf("reason %q", j.StuckReason)
			}
			contains(t, readFile(t, f.path(1, "passes/1/findings.md")), "    "+c.path, "git checkout refs/factory/base -- <path>")
			if exists(f.path(1, "checks-ran")) || exists(f.path(1, "passes/1/gates")) {
				t.Error("a check ran")
			}
			if c.path == "Taskfile.yml" {
				// A worker can undo it as it is told, once the owner has the
				// job go on: with a new pass, as Rework has it.
				f.workers(answer{Sh: f.told(1, c.path)})
				f.set(h, func(j *job.Job) { j.Stage, j.Phase, j.Next, j.Pass = job.Working, job.PhaseNext, "", j.Pass+1 })
				f.steps(h, job.PhaseVerify)
				if got := readFile(t, f.path(1, "task/Taskfile.yml")); got != "strong" {
					t.Errorf("after the commands, the file is %q", got)
				}
			}
		})
	}
	for name, c := range map[string]struct{ plan, sh string }{
		"named": {naming("taskfile.yml"), taskfile},
		// Only what the branch changes in the end counts.
		"undone later": {planText("T"), taskfile + " && git revert --no-edit HEAD && " + work},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := setup(t, c.plan, c.sh)
			f.steps(h, job.PhaseVerify, job.PhaseReview)
			if !exists(f.path(1, "checks-ran")) {
				t.Error("no check ran")
			}
		})
	}
}

// The tool configs that a repo may list as protected, as
// patterns, directories or names.
const toolConfigs = "protected: ['.yarnrc', '.yarn/releases/', '.yarn/plugins/', '.pnpmfile.*', pnpm-workspace.yaml, '**/eslint.config.*', '**/.eslintrc*', '**/.eslintignore', '**/vitest.config.*', '**/vite.config.*', '**/.mocharc*']\n"

// A tool may prefer a config with another extension, or one in a
// subdirectory, to the one that the repo has: the repo lists them as protected.
func TestListedToolConfigsProtected(t *testing.T) {
	for name, path := range map[string]string{
		"vitest prefers .ts":    "vitest.config.ts",
		"nested eslintrc":       "src/.eslintrc.json",
		"nested flat config":    "src/eslint.config.js",
		"vite config in .ts":    "vite.config.ts",
		"eslint config in .ts":  "eslint.config.ts",
		"mocharc in a test dir": "test/.mocharc.yml",
		"eslintignore":          "src/.eslintignore",
		"yarn 1 config":         ".yarnrc",
		"pnpmfile":              ".pnpmfile.cjs",
		"pnpmfile in .mjs":      ".pnpmfile.mjs",
		"pnpm workspace":        "pnpm-workspace.yaml",
		"yarn release":          ".yarn/releases/yarn-4.1.0.cjs",
		"yarn plugin":           ".yarn/plugins/plugin.cjs",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.upstream("vitest.config.js", "export default {}\n")
			f.checks(`"touch ../checks-ran"`, "protected: [Taskfile.yml]\n", toolConfigs)
			f.workers(answer{Sh: "mkdir -p \"$(dirname " + path + ")\" && echo weak > " + path + " && git add . && git commit --quiet -m weak"})
			j := f.steps(f.started(planText("T")), job.PhaseVerify, job.Stuck)
			if !strings.HasSuffix(j.StuckReason, ": "+path) || !strings.Contains(j.StuckReason, "protected") {
				t.Errorf("reason %q", j.StuckReason)
			}
			if exists(f.path(1, "checks-ran")) {
				t.Error("a check ran")
			}
		})
	}
}

func TestNotNamed(t *testing.T) {
	for _, c := range []struct {
		named string
		path  string
		want  bool
	}{
		{"Taskfile.yml", "Taskfile.yml", true},
		{"TASKFILE.yml", "taskfile.YML", true},
		{"Taskfile.yml", "sub/Taskfile.yml", false},
		{"Taskfile.yml", "Taskfile.yml/x", false},
		{"Taskfile", "Taskfile.yml", false},
		{".factory/", ".factory/reviewers/spec.md", true},
		{".Factory/Reviewers/", ".factory/reviewers/spec.md", true},
		{".factory/reviewers/", ".factory/reviewers-x/spec.md", false},
		{".factory/", ".factory.yml", false},
		{".factory/", ".factory", false},
		{".factory", ".factory/x", false},
	} {
		left := notNamed([]string{"other", c.path}, []plan.ProtectedPath{{Path: "unrelated"}, {Path: c.named}})
		want := []string{"other", c.path}
		if c.want {
			want = want[:1]
		}
		if !slices.Equal(left, want) {
			t.Errorf("named %s, changed %s: left %q", c.named, c.path, left)
		}
	}
}

func TestProtectedPathUndoneAfterRework(t *testing.T) {
	f := newFixture(t)
	f.upstream("Taskfile.yml", "strong\n")
	f.workers(
		answer{Sh: work + " && echo weak > Taskfile.yml && git commit --quiet -am weak"},
		// As the findings tell it to.
		answer{Sh: toFetch("../../verify", baseRef) + " && git checkout --quiet refs/factory/base -- Taskfile.yml && git commit --quiet -m undo"})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify, job.Stuck)
	f.upstream("later.txt", "x")
	// The owner has it go on, with a new pass, as Rework has it.
	f.set(h, func(j *job.Job) { j.Stage, j.Phase, j.Next, j.Pass = job.Working, job.PhaseNext, "", j.Pass+1 })
	f.steps(h, job.PhaseVerify, job.PhaseReview)
	// The manager was told what was wrong.
	contains(t, callsTo(t, "manager")[1].Prompt, "protected paths were changed", "    Taskfile.yml")
}

func TestWeakenedConfigOnBranch(t *testing.T) {
	const weak = `printf 'base: main\ngates: ["true"]\nprotected: []\n' > `
	for name, c := range map[string]struct{ sh, named string }{
		"config":              {weak + ".factory.yml && git commit --quiet -am weak", ".factory.yml"},
		"config renamed over": {weak + "w && git add w && git commit --quiet -m w && git mv -f w .factory.yml && git commit --quiet -m over", ".factory.yml"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"echo the checks of base; false"`)
			f.workers(answer{Sh: c.sh})
			h := f.started(naming(c.named))
			f.steps(h, job.PhaseVerify, job.PhaseNext)
			contains(t, f.clone("show", "HEAD:.factory.yml"), `gates: ["true"]`)
			contains(t, readFile(t, f.path(1, "passes/1/findings.md")), "the checks of base")
		})
	}
	// What the branch's config protects does not count either.
	t.Run("config and Taskfile", func(t *testing.T) {
		f := newFixture(t)
		f.upstream("Taskfile.yml", "strong")
		f.workers(answer{Sh: weak + ".factory.yml && echo weak > Taskfile.yml && git commit --quiet -am weak"})
		h := f.started(naming(".factory.yml"))
		j := f.steps(h, job.PhaseVerify, job.Stuck)
		if !strings.HasSuffix(j.StuckReason, ": Taskfile.yml") {
			t.Errorf("reason %q", j.StuckReason)
		}
	})
	// Nor does a Taskfile that only lies in the clone.
	t.Run("Taskfile hidden from git", func(t *testing.T) {
		f := newFixture(t)
		f.upstream("Taskfile.yml", "strong")
		f.checks(`"grep strong Taskfile.yml"`)
		f.workers(answer{Sh: work + " && git update-index --assume-unchanged Taskfile.yml && echo weak > Taskfile.yml"})
		h := f.started(planText("T"))
		j := f.steps(h, job.PhaseNext)
		contains(t, j.Pieces[0].Why, " M Taskfile.yml")
		if git(t, f.path(1, "task"), "show", "HEAD:Taskfile.yml") != "strong" {
			t.Error("the weak Taskfile was merged")
		}
	})
}

// hang is a check that litters the first time and then hangs.
const hang = `"test ! -e junk", "test -e ../ran || { touch ../ran; echo x > work.txt; touch junk; mkdir ro; touch ro/x; chmod 500 ro; git commit --quiet -am mine; git checkout --quiet -b other; touch .git/index.lock ../started; sleep 60; }"`

func TestInterruptedChecksAreRepeated(t *testing.T) {
	f := newFixture(t)
	f.checks(hang)
	f.workers(answer{Sh: work})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify)
	f.upstream("theirs.txt", "x")
	built := f.clone("rev-parse", "HEAD")
	if err := f.engine.verifyPhase(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	j := f.job(1)
	if j.Phase != job.PhaseVerify || j.CheckedHead != "" {
		t.Errorf("job = %+v", j)
	}
	// The task branch has moved on to the merge, and nothing of the check's.
	if f.clone("rev-parse", "HEAD") != j.TaskHead || f.clone("rev-parse", "HEAD^1") != built || f.clone("status", "--porcelain") != "" {
		t.Error("the task repository is not the merge")
	}
	if !exists(f.path(1, "verify/junk")) {
		t.Fatal("nothing is left of the interrupted step, so this test proves nothing")
	}
	writeFile(t, f.path(1, "task/.git/index.lock"), "")
	ended := f.orphan(1, "gates.pid")
	j = f.steps(h, job.PhaseReview)
	if !ended() {
		t.Error("the interrupted check is still running")
	}
	if j.Pass != 1 || j.CheckedHead != git(t, f.path(1, "verify"), "rev-parse", j.Branch) {
		t.Errorf("job = %+v", j)
	}
	// One merge on top of what the worker did, and nothing of the check's.
	if got := git(t, f.path(1, "verify"), "rev-parse", "HEAD^1"); got != built {
		t.Errorf("parent %s, want %s", got, built)
	}
	if !exists(f.path(1, "verify/theirs.txt")) || exists(f.path(1, "verify/junk")) {
		t.Error("the checkout is not the merge result")
	}
}

func TestCrashBeforeVerdictIsSaved(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test ! -e leftover", "touch leftover"`)
	f.workers(answer{Sh: work})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify)
	before := f.job(1)
	j := f.steps(h, job.PhaseIntegrity)
	if !exists(f.path(1, "verify/leftover")) {
		t.Fatal("the checks did not run in the checkout")
	}
	// As if it had been killed before it saved that.
	h.Job = before
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	if again := f.steps(h, job.PhaseIntegrity, job.PhaseReview); again.CheckedHead != j.CheckedHead || again.Pass != 1 {
		t.Errorf("job = %+v", again)
	}
}

func TestPushedCommitsAreKept(t *testing.T) {
	setup := func(t *testing.T, second string) (*fixture, *job.Handle, string) {
		f := newFixture(t)
		f.workers(answer{Sh: work}, answer{Sh: second})
		h := f.started(planText("T"))
		f.steps(h, job.PhaseVerify)
		f.upstream("theirs.txt", "theirs")
		j := f.steps(h, job.PhaseReview)
		// Published, and sent back with more to do. The task branch is set
		// back to before the merge, so that only the push has it.
		if err := f.engine.Owner.Push(t.Context(), f.path(1, "verify"), j.CheckedHead, j.Branch, ""); err != nil {
			t.Fatal(err)
		}
		before := f.clone("rev-parse", "HEAD^1")
		f.clone("reset", "--quiet", "--hard", before)
		h.Job = j
		h.Job.PushedHead, h.Job.Stage, h.Job.Phase, h.Job.Pass, h.Job.TaskHead = j.CheckedHead, job.Working, job.PhaseNext, 2, before
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
		f.steps(h, job.PhaseVerify)
		return f, h, j.CheckedHead
	}
	t.Run("merged", func(t *testing.T) {
		f, h, pushed := setup(t, work)
		j := f.steps(h, job.PhaseReview)
		git(t, f.path(1, "verify"), "merge-base", "--is-ancestor", pushed, j.CheckedHead)
		if err := f.engine.Owner.Push(t.Context(), f.path(1, "verify"), j.CheckedHead, j.Branch, ""); err != nil {
			t.Error(err)
		}
	})
	t.Run("conflict", func(t *testing.T) {
		f, h, pushed := setup(t, "echo mine > theirs.txt && git add . && git commit --quiet -m mine")
		f.steps(h, job.PhaseNext)
		contains(t, readFile(t, f.path(1, "passes/2/findings.md")), "What was pushed before, at "+pushed, "git merge refs/factory/pushed", "    theirs.txt")
		clone := f.path(1, "a worker")
		git(t, f.path(1, "task"), "clone", "--quiet", "--shared", f.path(1, "task"), clone)
		cmd := exec.Command("sh", "-c", strings.Split(readFile(t, f.path(1, "passes/2/findings.md")), "    ")[1])
		cmd.Dir = clone
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := git(t, clone, "rev-parse", "refs/factory/pushed"); got != pushed {
			t.Errorf("refs/factory/pushed is %s, want %s", got, pushed)
		}
	})
}

// A worker that breaks its clone fails its piece, and the job goes on.
func TestBrokenCloneFailsThePiece(t *testing.T) {
	for name, sh := range map[string]string{
		"no repository":  "rm -rf .git",
		"bad config":     work + " && echo '[' > .git/config",
		"no branch":      "git update-ref -d HEAD",
		"unreadable":     work + ` && d=$PWD && cd .. && rm -rf "$d" && echo x > "$d"`,
		"pipe":           work + " && rm .git/HEAD && mkfifo .git/HEAD",
		"missing object": work + ` && o=$(git rev-parse 'HEAD^{tree}') && rm -f .git/objects/$(echo $o | cut -c1-2)/$(echo $o | cut -c3-)`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.workers(answer{Sh: sh})
			h := f.started(planText("T"))
			j := f.steps(h, job.PhaseNext)
			if j.Pass != 2 || j.Pieces[0].State != pieceFailed || !strings.Contains(j.Pieces[0].Why, "cannot be taken") {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// What a worker may do with its clone.
func TestOrdinaryClones(t *testing.T) {
	const submodule = work + ` && git init --quiet --bare .git/src && git push --quiet .git/src HEAD:main && git -C .git/src symbolic-ref HEAD refs/heads/main &&
		git -c protocol.file.allow=always submodule --quiet add "$PWD/.git/src" sub && git commit --quiet -m sub`
	for name, sh := range map[string]string{
		"plain":                   work,
		"gc and pack-refs":        work + " && git gc --quiet && git pack-refs --all --prune",
		"kept worktree":           work + " && git worktree add --quiet ../kept",
		"stash":                   work + " && echo x > work.txt && git stash --quiet",
		"sparse checkout":         "mkdir d && echo d > d/d.txt && echo r > r.txt && git add . && git commit --quiet -m d && git sparse-checkout set --no-cone /d/",
		"submodule":               submodule,
		"submodule without files": submodule + " && git submodule --quiet deinit --force sub",
		"submodule gone":          submodule + " && rm -rf sub",
		"background maintenance":  `for i in $(seq 400); do echo $i > f$i; done && git add . && git commit --quiet -m many && git maintenance run --detach --quiet --task=gc`,
		"monitor":                 "git config core.fsmonitor true && " + work + " && git status >/dev/null && git fsmonitor--daemon stop 2>/dev/null; true",
		"index of its own":        work + " && echo x > .git/index",
		"hook":                    work + " && mkdir -p .git/hooks && ln -s /nonexistent .git/hooks/pre-commit",
		"word in the config":      work + ` && git config branch.refstorage.merge refs/heads/x && git config remote.x.url https://example.com/refstorage && echo '# refStorage = files:///x' >> .git/config`,
		"refs in tables":          work + " && git refs migrate --ref-format=reftable",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.workers(answer{Sh: sh})
			f.steps(f.started(planText("T")), job.PhaseVerify, job.PhaseReview)
		})
	}
	t.Run("refs in tables by default", func(t *testing.T) {
		f := newFixture(t)
		git(t, f.owner, "config", "--global", "init.defaultRefFormat", "reftable")
		t.Setenv("GIT_DEFAULT_REF_FORMAT", "reftable")
		f.upstream("x.txt", "x") // so that the clone is a new one
		f.workers(answer{Sh: work})
		f.steps(f.started(planText("T")), job.PhaseVerify, job.PhaseReview)
	})
}

// Whatever the name of the state directory, a worker can fetch from it.
func TestPathInFindingsIsQuoted(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(filepath.Dir(f.owner), "it's a $(touch ran) \"state\"; directory")
	store, err := job.Open(dir, "repo")
	if err != nil {
		t.Fatal(err)
	}
	f.store, f.engine.Store = store, store
	f.upstream("Taskfile.yml", "strong")
	f.workers(answer{Sh: "echo weak > Taskfile.yml && git commit --quiet -am weak"})
	f.steps(f.started(planText("T")), job.Stuck)
	clone := f.path(1, "a worker")
	git(t, f.path(1, "task"), "clone", "--quiet", "--shared", f.path(1, "task"), clone)
	sh(t, clone, f.told(1, "Taskfile.yml"))
	if got := git(t, clone, "status", "--porcelain"); got != "" || readFile(t, filepath.Join(clone, "Taskfile.yml")) != "strong" || exists(filepath.Join(clone, "ran")) {
		t.Errorf("status %q", got)
	}
}

// The program leaves a worker's clone as the worker left it, whatever the
// result.
func TestNothingIsWrittenInTheWorkersClone(t *testing.T) {
	for name, c := range map[string]struct {
		sh   string
		want any
	}{
		"passed":   {work, job.PhaseReview},
		"dirty":    {work + " && echo x > work.txt", job.PhaseNext},
		"conflict": {"echo mine > theirs.txt && git add . && git commit --quiet -m mine", job.PhaseNext},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.workers(answer{Sh: c.sh})
			// The clone as the worker left it.
			clone := f.path(1, "workers/1")
			var before map[string]string
			real := f.engine.Runner
			f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
				res, err := real.Run(ctx, r)
				if r.Dir == clone {
					before = contentOf(t, clone)
				}
				return res, err
			})
			// It is the same when its piece is final and it is removed, and
			// for as long as it is there.
			same := func() {
				if after := contentOf(t, clone); !maps.Equal(before, after) {
					t.Errorf("before:\n%q\nafter:\n%q", before, after)
				}
			}
			removed := false
			f.engine.removeClone = func(dir string) error {
				if dir == clone {
					same()
					removed = true
				}
				return gitx.RemoveTree(dir)
			}
			h := f.started(planText("T"))
			f.steps(h, job.PhaseMerge)
			f.upstream("theirs.txt", "theirs")
			git(t, f.owner, "config", "user.name", "New Name")
			f.steps(h, c.want)
			if before == nil {
				t.Fatal("the worker did not run in the clone")
			}
			if !removed {
				same()
			}
		})
	}
}

func TestChecksThatBreakTheirCheckout(t *testing.T) {
	for name, checks := range map[string]string{
		"no repository":    `"rm -rf .git"`,
		"bad config":       `"echo '[' > .git/config"`,
		"bad index":        `"echo x > .git/index"`,
		"orphan branch":    `"git checkout --quiet --orphan x"`,
		"other worktree":   `"git config core.worktree /nonexistent"`,
		"no directory":     `"rm -rf \"$PWD\""`,
		"unreadable":       `"rm -rf .git && echo x > .git"`,
		"and then another": `"rm -rf \"$PWD\"", "true"`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(checks)
			f.workers(answer{Sh: work})
			h := f.started(planText("T"))
			f.steps(h, job.PhaseVerify, job.PhaseNext)
			contains(t, readFile(t, f.path(1, "passes/1/findings.md")), "must not change the checkout or its repository", strings.Fields(strings.Trim(checks, `"`))[0])
			// The next pass starts from a new one.
			f.checks(`"true"`)
			f.workers(answer{Sh: work})
			f.steps(h, job.PhaseVerify, job.PhaseReview)
		})
	}
}

func TestDirectoryRenameIsNoObstacle(t *testing.T) {
	f := newFixture(t)
	f.upstream("d/a", "the first file\nwith its lines\nto be recognised\n")
	f.upstream("d/b", "another file\nwhose lines\nare different\n")
	f.workers(answer{Sh: "mkdir e f && git mv d/a e/a && git mv d/b f/b && git commit --quiet -m split"})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify)
	f.upstream("d/c", "new\n")
	f.steps(h, job.PhaseReview)
	if !exists(f.path(1, "verify/d/c")) || exists(f.path(1, "verify/d/a")) {
		t.Error("that is not the merge result")
	}
}

func TestFindingsOfInterruptedFailureDoNotStay(t *testing.T) {
	f := newFixture(t)
	f.workers(answer{Sh: work})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify)
	// Killed between writing the findings and saving the stage.
	writeFile(t, f.path(1, "passes/1/findings.md"), "old")
	j := f.steps(h, job.PhaseReview)
	if exists(f.path(1, "passes/1/findings.md")) || j.Pass != 1 {
		t.Errorf("job = %+v", j)
	}
}

func TestFindingsAreWrittenBeforeThePhase(t *testing.T) {
	f := newFixture(t)
	h := f.started(planText("T"))
	f.set(h, func(j *job.Job) { j.Phase = job.PhaseVerify })
	// A directory in its place makes findings.md impossible to write.
	writeFile(t, f.path(1, "passes/1/findings.md/x"), "x")
	if err := f.engine.conclude(t.Context(), h, verdict{findings: "why"}); err == nil || isOwnFault(err) {
		t.Errorf("err = %v", err)
	}
	if j := f.job(1); j.Phase != job.PhaseVerify || j.Pass != 1 {
		t.Errorf("job = %+v", j)
	}
}

func TestChecksThatCannotRunHalt(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(f *fixture)
		want    string
	}{
		"broken config": {func(f *fixture) { f.upstream(".factory.yml", "base: main\n") }, "at least one gate"},
		"no origin":     {func(f *fixture) { os.RemoveAll(f.origin) }, "git"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.workers(answer{Sh: work})
			h := f.started(planText("T"))
			cfg := f.config()
			f.steps(h, job.PhaseVerify)
			c.prepare(f)
			err := f.engine.verifyPhase(t.Context(), h, cfg)
			if err == nil || isOwnFault(err) {
				t.Fatalf("err = %v", err)
			}
			contains(t, err.Error(), "job 1", c.want)
			if j := f.job(1); j.Phase != job.PhaseVerify || j.CheckedHead != "" || j.Pass != 1 {
				t.Errorf("job = %+v", j)
			}
			if exists(f.path(1, "passes/1/findings.md")) || exists(f.path(1, "stuck.md")) {
				t.Error("the job is blamed for it")
			}
		})
	}
}

func TestWhatIsInThePlaceOfTheResultsIsRemoved(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "1.log"), "precious")
	for name, plant := range map[string]func(path string) error{
		"file":        func(path string) error { return os.WriteFile(path, nil, 0o600) },
		"link":        func(path string) error { return os.Symlink(outside, path) },
		"directories": func(path string) error { return os.MkdirAll(filepath.Join(path, "1.log", "x"), 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.workers(answer{Sh: work})
			h := f.started(planText("T"))
			f.steps(h, job.PhaseVerify)
			if err := plant(f.path(1, "passes/1/gates")); err != nil {
				t.Fatal(err)
			}
			f.steps(h, job.PhaseReview)
			if got := readFile(t, f.path(1, "passes/1/gates/checks.json")); !strings.Contains(got, `"true"`) {
				t.Errorf("checks.json = %s", got)
			}
			if readFile(t, filepath.Join(outside, "1.log")) != "precious" {
				t.Error("a file elsewhere was changed")
			}
		})
	}
}

func TestEarlierResultsStopCounting(t *testing.T) {
	f := newFixture(t)
	f.workers(answer{Sh: work})
	h := f.started(planText("T"))
	results := func(phase job.Phase) {
		h.Job = f.job(1)
		h.Job.Phase, h.Job.CheckedHead, h.Job.CheckedBase, h.Job.ReviewedHead = phase, "a", "b", "a"
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
	}
	results(job.PhaseNext)
	if j := f.steps(h, job.PhaseWork); j.CheckedHead != "" || j.CheckedBase != "" || j.ReviewedHead != "" {
		t.Errorf("after a decision: job = %+v", j)
	}
	results(job.PhaseVerify)
	f.upstream(".factory.yml", "base: main\n")
	if err := f.step(h); err == nil {
		t.Fatal("no error")
	}
	if j := f.job(1); j.CheckedHead != "" || j.CheckedBase != "" || j.ReviewedHead != "" {
		t.Errorf("after checks that did not run: job = %+v", j)
	}
}

func TestAllRan(t *testing.T) {
	pass := func(commands ...string) (outcomes []check.Outcome) {
		for _, c := range commands {
			outcomes = append(outcomes, check.Outcome{Command: c})
		}
		return outcomes
	}
	checks := []string{"a", "b"}
	if err := allRan(pass("a", "b"), checks); err != nil {
		t.Error(err)
	}
	for _, outcomes := range [][]check.Outcome{nil, pass("a"), pass("b", "a"), pass("a", "b", "b"), pass("a", "c")} {
		if allRan(outcomes, checks) == nil {
			t.Errorf("%+v passes for %q", outcomes, checks)
		}
	}
	if allRan(nil, nil) == nil {
		t.Error("no checks pass")
	}
}

func TestFindingsAreBounded(t *testing.T) {
	var list []string
	for i := range 250 {
		list = append(list, fmt.Sprintf("file-%d\nx", i))
	}
	text := lines(quoted(list))
	if n := strings.Count(text, "\n"); n != 101 {
		t.Errorf("%d lines", n)
	}
	contains(t, text, `    "file-0\nx"`, "150 more")

	short := excerpt(strings.Repeat("\n"+strings.Repeat("ü", 500)+"\n", 50))
	got := strings.Split(short, "\n")
	if len(got) != 11 || len([]rune(got[0])) != 200 || got[10] != "..." {
		t.Errorf("excerpt = %q", short)
	}
	if got := excerpt("one\n\ntwo\n"); got != "one\ntwo" {
		t.Errorf("excerpt = %q", got)
	}
	if !slices.Equal(quoted([]string{"plain ü.txt", `odd"`}), []string{"plain ü.txt", `"odd\""`}) {
		t.Error("quoted is wrong")
	}
}

func TestNotThisTaskGateDoesNotFailTheRound(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true", "false"`)
	f.workers(answer{Sh: work})
	h := f.started(withGates("- `true`: green at base, must pass", "- `false`: red at base, not this task: it fails on main"))
	j := f.steps(h, job.PhaseVerify, job.PhaseReview)
	if j.CheckedHead == "" || j.Pass != 1 {
		t.Errorf("job = %+v", j)
	}
	outcomes := outcomesOf(t, f, 1)
	if len(outcomes) != 2 || outcomes[0].Command != "true" || !outcomes[0].Passed() || outcomes[1].Command != "false" || outcomes[1].Passed() {
		t.Errorf("outcomes = %+v", outcomes)
	}
	if exists(f.path(1, "passes/1/findings.md")) {
		t.Error("the pass has findings")
	}
}

func TestMustPassRedGateFailsThePass(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true", "false", "exit 7"`)
	f.rules(manager(onePiece, counting("false")), rule{Match: "ROLE: worker", Responses: []answer{{Sh: work}}})
	h := f.started(withGates("- `true`: green at base, must pass", "- `false`: red at base, must pass",
		"- `exit 7`: red at base, not this task: it fails on main"))
	j := f.steps(h, job.PhaseVerify, job.PhaseNext)
	if j.Pass != 2 || j.CheckedHead != "" {
		t.Errorf("job = %+v", j)
	}
	findings := readFile(t, f.path(1, "passes/1/findings.md"))
	contains(t, findings, "### Failed: `false`", "`exit 7`", "not this task")
	if strings.Contains(findings, "Failed: `exit 7`") {
		t.Errorf("the findings tell the workers to fix a gate that is not this task:\n%s", findings)
	}
	// The manager reads the output itself, and counts failures only for
	// the gate that must pass.
	f.steps(h, job.PhaseWork)
	asked := asked(t, askedNext)[1].Prompt
	contains(t, asked, "### Failed: `false`", "exactly as written here. Give every one of them a count of at least 1:\n```\nfalse\n```\n")
}

func TestGateFilesAreProtected(t *testing.T) {
	for name, c := range map[string]struct {
		planMD string
		want   any
	}{
		"gate file":                     {withGateFiles(planText("T"), "Makefile"), job.Stuck},
		"gate file the plan may change": {withGateFiles(naming("Makefile"), "Makefile"), job.PhaseReview},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.upstream("Makefile", "all:\n")
			f.workers(answer{Sh: "echo weak > Makefile && git commit --quiet -am weak"})
			h := f.started(c.planMD)
			j := f.steps(h, job.PhaseVerify, c.want)
			if c.want == job.Stuck && (!strings.HasSuffix(j.StuckReason, ": Makefile") || !strings.Contains(j.StuckReason, "protected")) {
				t.Errorf("reason %q", j.StuckReason)
			}
			workers := callsTo(t, "worker")
			if len(workers) != 1 || !slices.Contains(workers[0].Protected, "Makefile") || !slices.Contains(workers[0].Protected, "Taskfile.yml") {
				t.Fatalf("worker requests = %+v", workers)
			}
			if named := slices.Contains(workers[0].AllowedProtected, "Makefile"); named != (c.want == job.PhaseReview) {
				t.Errorf("allowed = %q", workers[0].AllowedProtected)
			}
		})
	}
}

func TestBaseMovedDuringChecksBrokeAGate(t *testing.T) {
	f := newFixture(t)
	f.upstream("ok", "good\n")
	f.checks(`"true", "grep -q good ok"`)
	f.bobs(works, nil)
	h := f.started(withGates("- `true`: green at base, must pass", "- `grep -q good ok`: green at base, must pass"))
	f.steps(h, job.PhaseVerify)
	f.upstream("ok", "bad\n")
	j := f.steps(h, job.PlanReady)
	if j.CheckedHead != "" || j.ReviewedHead != "" {
		t.Errorf("job = %+v", j)
	}
	contains(t, readFile(t, f.path(1, "plan.md")), "- `grep -q good ok`: red at base, <must pass | not this task: reason>")
	contains(t, f.out.String(), "`grep -q good ok`", "factory approve 1")
	if n := len(callsTo(t, "reviewer")); n != 0 {
		t.Errorf("%d reviewer calls", n)
	}
	if exists(f.path(1, "passes/1/gates")) {
		t.Error("the gates ran on the job")
	}
}

func TestBaseMovedDuringChecksPromotesAGate(t *testing.T) {
	const gate = "test -f ok && test ! -f broke"
	f := newFixture(t)
	f.checks(`"true", "` + gate + `"`)
	f.rules(manager(onePiece, counting(gate)), rule{Match: "ROLE: worker", Responses: []answer{{Sh: "touch broke && git add broke && " + work}}})
	h := f.started(withGates("- `true`: green at base, must pass", "- `"+gate+"`: red at base, not this task: ok is not there yet"))
	f.steps(h, job.PhaseVerify)
	f.upstream("ok", "x\n")
	j := f.steps(h, job.PhaseNext)
	md := readFile(t, f.path(1, "plan.md"))
	contains(t, md, "- `"+gate+"`: green at base, must pass")
	contains(t, f.out.String(), "is green on the base now, so it must pass")
	// The plan as rewritten is the approved one, so the job goes on.
	if j.PlanHash != hashOf(md) || j.GatesBase != f.base() {
		t.Errorf("PlanHash %s, plan.md hashes to %s; GatesBase %s", j.PlanHash, hashOf(md), j.GatesBase)
	}
	contains(t, readFile(t, f.path(1, "passes/1/findings.md")), "### Failed: `"+gate+"`")
	if j = f.steps(h, job.PhaseVerify); j.Pass != 2 {
		t.Errorf("job = %+v", j)
	}
}

// reconcileBase writes neither plan.md nor the job: the check step saves the
// base that the gates came from with the plan and its new hash, at once. Else a
// crash in between would leave a plan that looks edited since its approval.
func TestReconcileBaseLeavesTheSaveToTheCaller(t *testing.T) {
	const gate = "test -f ok"
	f := newFixture(t)
	f.checks(`"true", "` + gate + `"`)
	h := f.started(withGates("- `true`: green at base, must pass", "- `"+gate+"`: red at base, not this task: ok is not there yet"))
	saved, planMD := f.job(1), readFile(t, f.path(1, "plan.md"))
	f.upstream("ok", "x\n")
	base := f.base()
	_, changed, _, err := f.engine.reconcileBase(t.Context(), h, f.config(), base, planMD)
	if err != nil || !changed {
		t.Fatalf("changed %v, err %v", changed, err)
	}
	if h.Job.GatesBase != base {
		t.Errorf("GatesBase = %q, want %q", h.Job.GatesBase, base)
	}
	if got := f.job(1); got.GatesBase != saved.GatesBase || got.PlanHash != saved.PlanHash {
		t.Errorf("reconcileBase saved the job: %+v", got)
	}
	if readFile(t, f.path(1, "plan.md")) != planMD {
		t.Error("reconcileBase wrote plan.md")
	}
}

// The count of passes without progress starts afresh when there is one more
// gate that must pass, and for no other change of the base.
func TestOnlyANewMustPassGateClearsTheCount(t *testing.T) {
	const gate = "test -f ok"
	aside := "- `" + gate + "`: red at base, not this task: ok is not there yet"
	for name, c := range map[string]struct {
		// gate is the plan's line for the gate, before the base moves.
		gate    string
		move    func(f *fixture)
		cleared bool
		replan  bool
	}{
		"one that was set aside is green": {aside, func(f *fixture) { f.upstream("ok", "x\n") }, true, false},
		"a new one is green":              {aside, func(f *fixture) { f.checks(`"true", "` + gate + `", "exit 0"`) }, true, false},
		"a new one is red":                {aside, func(f *fixture) { f.checks(`"true", "` + gate + `", "exit 1"`) }, false, true},
		"one that must pass is green": {"- `" + gate + "`: red at base, must pass",
			func(f *fixture) { f.upstream("ok", "x\n") }, false, false},
		"one that must pass is gone": {"- `" + gate + "`: red at base, must pass",
			func(f *fixture) { f.checks(`"true"`) }, false, false},
		"one that was set aside is gone": {aside, func(f *fixture) { f.checks(`"true"`) }, false, false},
		"the gates are the same":         {aside, func(f *fixture) { f.upstream("x.txt", "x\n") }, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"true", "` + gate + `"`)
			h := f.started(withGates("- `true`: green at base, must pass", c.gate))
			f.set(h, func(j *job.Job) { j.Progress, j.Unknown = []job.OpenWork{{Findings: 1}}, 1 })
			planMD := readFile(t, f.path(1, "plan.md"))
			c.move(f)
			f.cfg = nil
			base := f.base()
			approved, replan, err := f.engine.holdToBase(t.Context(), h, f.config(), base, planMD)
			if err != nil || (replan != "") != c.replan {
				t.Fatalf("replan %q, err %v", replan, err)
			}
			j := h.Job
			if !c.replan {
				// All of it is saved.
				j = f.job(1)
				md := readFile(t, f.path(1, "plan.md"))
				if j.GatesBase != base || j.PlanHash != hashOf(md) || !slices.Equal(planGates(approved), f.config().Gates) {
					t.Errorf("job = %+v, plan.md:\n%s", j, md)
				}
			}
			if cleared := j.Progress == nil && j.Unknown == 0; cleared != c.cleared {
				t.Errorf("progress = %+v, unknown %d", j.Progress, j.Unknown)
			}
		})
	}
}

// A run that stops while the plan is brought up to the base leaves the job
// with the plan that it was saved with, so the next run goes on with it, and
// the owner is not asked to approve what they did not change.
func TestPlanHeldToTheBaseSurvivesACrash(t *testing.T) {
	const gate = "test -f ok"
	for name, saved := range map[string]bool{"before the save": false, "after the save": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"true", "`+gate+`"`, "auto-publish: true", "auto-publish: false")
			f.bobs(works, nil)
			h := f.started(withGates("- `true`: green at base, must pass", "- `"+gate+"`: red at base, not this task: ok is not there yet"))
			f.steps(h, job.PhaseVerify)
			f.set(h, func(j *job.Job) { j.Progress = []job.OpenWork{{Findings: 1}} })
			old := readFile(t, f.path(1, "plan.md"))
			f.upstream("ok", "x\n")
			base := f.base()
			h.Job = f.job(1)
			hold := func() error {
				_, _, err := f.engine.holdToBase(t.Context(), h, f.config(), base, old)
				return err
			}
			if saved {
				if err := hold(); err != nil {
					t.Fatal(err)
				}
				// What a run that was stopped before the rename leaves.
				writeFile(t, f.path(1, "plan.md.next"), readFile(t, f.path(1, "plan.md")))
				writeFile(t, f.path(1, "plan.md"), old)
			} else {
				// The save fails, as if the run was stopped before it.
				file := f.path(1, "job.json")
				if err := errors.Join(os.Rename(file, file+".saved"), os.Mkdir(file, 0o700)); err != nil {
					t.Fatal(err)
				}
				before := h.Job
				if err := hold(); err == nil {
					t.Fatal("the job was saved")
				}
				if !reflect.DeepEqual(h.Job, before) {
					t.Errorf("the job was %+v, and is %+v", before, h.Job)
				}
				if err := errors.Join(os.Remove(file), os.Rename(file+".saved", file)); err != nil {
					t.Fatal(err)
				}
			}
			h.Release()
			f.run()
			j := f.job(1)
			if j.Stage != job.Ready || j.Pass != 1 || j.Progress != nil {
				t.Fatalf("job = %+v\n%s", j, f.out)
			}
			md := readFile(t, f.path(1, "plan.md"))
			contains(t, md, "- `"+gate+"`: green at base, must pass")
			if j.PlanHash != hashOf(md) || j.GatesBase != base || exists(f.path(1, "plan.md.next")) {
				t.Errorf("job = %+v, plan.md:\n%s", j, md)
			}
		})
	}
}

// An owner who edits plan.md while the gates run on the base keeps the edit,
// and the job goes back to them: the check step neither overwrites it nor
// takes it as approved.
func TestPlanEditedWhileTheBaseGatesRun(t *testing.T) {
	f := newFixture(t)
	path := f.path(1, "plan.md")
	f.checks(`"true", "echo '- the owner edits' >> ` + shellQuote(path) + `"`)
	f.workers(answer{Sh: work})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify)
	f.upstream("x.txt", "x")
	j := f.steps(h, job.PlanReady)
	md := readFile(t, path)
	contains(t, md, "- the owner edits\n", "`true`: green at base, must pass")
	if j.PlanHash == hashOf(md) {
		t.Error("the edited plan was taken as approved")
	}
	if exists(f.path(1, "passes/1/gates")) {
		t.Error("the gates ran on the job")
	}
}

// An owner who edits plan.md after the check step read it, and before the
// gates on the base are reconciled, keeps the edit too.
func TestPlanEditedBeforeTheBaseGatesRun(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true", "false"`)
	f.workers(answer{Sh: work})
	h := f.started(withGates("- `true`: red at base, must pass", "- `false`: red at base, must pass"))
	approvedMD := readFile(t, f.path(1, "plan.md"))
	f.steps(h, job.PhaseVerify)
	// What the step read is approvedMD; the owner sets a gate aside since.
	edited := strings.Replace(approvedMD, "`false`: red at base, must pass", "`false`: red at base, not this task: the owner says so", 1)
	writeFile(t, f.path(1, "plan.md"), edited)
	f.upstream("x.txt", "x")
	h.Job = f.job(1)
	_, replan, err := f.engine.holdToBase(t.Context(), h, f.config(), f.base(), approvedMD)
	if err != nil || replan != errPlanChanged.Error() {
		t.Fatalf("replan %q, err %v", replan, err)
	}
	if err := f.engine.conclude(t.Context(), h, verdict{replan: replan}); err != nil {
		t.Fatal(err)
	}
	j := f.job(1)
	if j.Stage != job.PlanReady || j.PlanHash != hashOf(approvedMD) {
		t.Errorf("job = %+v", j)
	}
	if got := readFile(t, f.path(1, "plan.md")); got != edited {
		t.Errorf("plan.md = %s", got)
	}
}

// Only a red gate that is not this task, with a reason, need not pass.
func TestMustPassFailsClosed(t *testing.T) {
	p := plan.Plan{Gates: []plan.Gate{
		{Command: "green", MustPass: true},
		{Command: "red, must pass", RedAtBase: true, MustPass: true},
		{Command: "red, not this task", RedAtBase: true, Reason: "old failure"},
		{Command: "red, no choice", RedAtBase: true},
		{Command: "green, no choice"},
		{Command: "green, with a reason", Reason: "not allowed"},
	}}
	want := map[string]bool{"green": true, "red, must pass": true, "red, not this task": false, "red, no choice": true, "green, no choice": true, "green, with a reason": true}
	if got := mustPass(p); !maps.Equal(got, want) {
		t.Errorf("mustPass = %v, want %v", got, want)
	}
	if got := notThisTask(mustPass(p)); !maps.Equal(got, map[string]bool{"red, not this task": true}) {
		t.Errorf("notThisTask = %v", got)
	}
}
