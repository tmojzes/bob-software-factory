package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/bob"
	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

// work is what a builder does in its clone: one commit of one file.
const work = "echo work >> work.txt && git add work.txt && git commit --quiet -m work"

// builder makes the fake bob answer builder calls in order.
func (f *fixture) builder(responses ...fakebin.Response) {
	f.t.Helper()
	fakebin.Script(f.t, []fakebin.Rule{{Match: "ROLE: builder", Responses: responses}})
}

// checks replaces the checks of the base branch, and more of the config.
func (f *fixture) checks(list string, replace ...string) {
	f.t.Helper()
	text := strings.Replace(testConfig, `["true"]`, "["+list+"]", 1)
	f.upstream(".factory.yml", strings.NewReplacer(replace...).Replace(text))
	f.cfg = nil
}

// building adds a job whose spec is approved and that is about to be built.
func (f *fixture) building(specMD string) *job.Handle {
	f.t.Helper()
	j := f.specReady(specMD)
	h := f.acquire(j.ID)
	cfg := f.config()
	f.giveClone(j)
	h.Job.Stage, h.Job.SpecHash = job.Building, spec.Hash([]byte(specMD))
	h.Job.RoundsLeft, h.Job.CostBudget = cfg.Limits.Rounds, cfg.Limits.JobCost
	if err := h.Save(); err != nil {
		f.t.Fatal(err)
	}
	return h
}

// giveClone gives the job its clone. Making one takes many git commands, so
// if the base branch is as it was in the template, it is copied.
func (f *fixture) giveClone(j job.Job) {
	f.t.Helper()
	dir := f.path(j.ID, "clone")
	clone := func(dst string) {
		if _, err := f.engine.Owner.Clone(f.t.Context(), dst, "main", j.Branch); err != nil {
			f.t.Fatal(err)
		}
	}
	if git(f.t, f.owner, "rev-list", "--count", "origin/main") != "1" || j.ID != 1 {
		clone(dir)
		return
	}
	kept := filepath.Join(template.dir, "clone")
	if !exists(kept) {
		clone(kept)
	}
	if err := os.CopyFS(dir, os.DirFS(kept)); err != nil {
		f.t.Fatal(err)
	}
}

// config is the config of the base branch, read again if checks has changed it.
func (f *fixture) config() config.Config {
	f.t.Helper()
	if f.cfg == nil {
		cfg, err := f.engine.loadConfig(f.t.Context())
		if err != nil {
			f.t.Fatal(err)
		}
		f.cfg = &cfg
	}
	return *f.cfg
}

// step runs the step of the job's stage, with the job as it was saved.
func (f *fixture) step(h *job.Handle) error {
	f.t.Helper()
	h.Job = f.job(h.Job.ID)
	if h.Job.Stage == job.Building {
		return f.engine.buildStep(f.t.Context(), h, f.config())
	}
	return f.engine.checkStep(f.t.Context(), h, f.config())
}

// steps runs steps that must succeed and end in the stages given.
func (f *fixture) steps(h *job.Handle, want ...job.Stage) job.Job {
	f.t.Helper()
	for i, stage := range want {
		if err := f.step(h); err != nil {
			f.t.Fatalf("step %d: %v", i+1, err)
		}
		if got := f.job(h.Job.ID); got.Stage != stage {
			f.t.Fatalf("step %d: stage %s, want %s (%s)", i+1, got.Stage, stage, got.StuckReason)
		}
	}
	return f.job(h.Job.ID)
}

func (f *fixture) clone(args ...string) string {
	f.t.Helper()
	return git(f.t, f.path(1, "clone"), args...)
}

func naming(path string) string {
	return strings.Replace(specText("T"), "## Protected paths\n- none", "## Protected paths\n- "+path+": the job is about it", 1)
}

func TestBuildPassesToChecks(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work + ` && grep -e '"Stage"' -e '"Round"' ../job.json > ../seen; ls .. >> ../seen`, Final: "done it", Cost: 0.5})
	h := f.building(specText("T"))
	j := f.steps(h, job.Checking)
	if j.Head != f.clone("rev-parse", "HEAD") || j.BuilderTask != "fake-task-0001" {
		t.Errorf("job = %+v", j)
	}
	if j.Round != 1 || !near(j.Cost, 0.5) || !near(j.BuilderCost, 0.5) {
		t.Errorf("job = %+v", j)
	}
	contains(t, readFile(t, f.path(1, "seen")), `"Stage": "building"`, `"Round": 1`, "build.pid")
	if got := readFile(t, f.path(1, "rounds/1/build.md")); got != "done it" {
		t.Errorf("build.md = %q", got)
	}
	contains(t, readFile(t, f.path(1, "rounds/1/build.jsonl")), `"type":"result"`)

	c := fakebin.Calls(t)[0]
	if want := prompt.Build(specText("T"), []string{"Taskfile.yml"}); c.Prompt != want {
		t.Errorf("prompt = %q", c.Prompt)
	}
	if arg(c, "--resume") != "" || arg(c, "--disable-tool-groups") != "" || arg(c, "--max-cost") != "5" || arg(c, "--max-turns") != "77" {
		t.Errorf("args = %v", c.Args)
	}
}

func TestChecksPass(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test -f work.txt", "echo second"`)
	f.builder(fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	j := f.steps(h, job.Checking, job.Reviewing)
	head := f.clone("rev-parse", "HEAD")
	if j.Head != head || j.CheckedHead != head || j.CheckedBase != git(t, f.owner, "rev-parse", "origin/main") || j.CleanHead != "" {
		t.Errorf("job = %+v", j)
	}
	if j.Round != 1 || j.RoundsLeft != 3 {
		t.Errorf("job = %+v", j)
	}
	contains(t, readFile(t, f.path(1, "rounds/1/checks/2.log")), "second")
	if exists(f.path(1, "rounds/1/findings.md")) {
		t.Error("there are findings")
	}
	if !checkedCurrent(h, head) || checkedCurrent(h, strings.Repeat("0", 40)) || checkedCurrent(&job.Handle{}, "") {
		t.Error("checkedCurrent is wrong")
	}
}

func TestSecondRoundResumes(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test -f second.txt"`)
	f.builder(fakebin.Response{Sh: work, Cost: 0.5}, fakebin.Response{Sh: "touch second.txt && git add . && git commit --quiet -m second", Cost: 0.25})
	h := f.building(specText("T"))
	j := f.steps(h, job.Checking, job.Building)
	if j.Round != 2 || j.RoundsLeft != 2 || j.CheckedHead != "" {
		t.Errorf("job = %+v", j)
	}
	j = f.steps(h, job.Checking, job.Reviewing)
	c := fakebin.Calls(t)[1]
	if arg(c, "--resume") != "fake-task-0001" || arg(c, "--max-cost") != "5.5" {
		t.Errorf("args = %v", c.Args)
	}
	findings := readFile(t, f.path(1, "rounds/1/findings.md"))
	contains(t, findings, "test -f second.txt")
	if want := prompt.Rebuild(specText("T"), findings, nil, true, []string{"Taskfile.yml"}); c.Prompt != want {
		t.Errorf("prompt = %q", c.Prompt)
	}
	if !near(j.Cost, 0.75) || !near(j.BuilderCost, 0.75) || j.BuilderTask != "fake-task-0001" || j.Round != 2 {
		t.Errorf("job = %+v", j)
	}
}

func TestSecondRoundWithoutResume(t *testing.T) {
	for name, c := range map[string]struct {
		facts bob.Facts
		task  string
	}{
		"resuming does not work": {bob.Facts{CostCumulativeOnResume: true, MaxCostCumulativeOnResume: true, CostReadable: true}, "task"},
		"no saved task":          {bob.CurrentFacts(), ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			bob.SetFactsForTest(t, c.facts)
			f.builder(fakebin.Response{Sh: work, Cost: 0.25})
			h := f.building(specText("T"))
			h.Job.Round, h.Job.BuilderTask, h.Job.BuilderCost, h.Job.Cost = 2, c.task, 0.5, 0.5
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			writeFile(t, f.path(1, "rounds/1/findings.md"), "what was wrong")
			j := f.steps(h, job.Checking)
			call := fakebin.Calls(t)[0]
			if arg(call, "--resume") != "" || arg(call, "--max-cost") != "5" {
				t.Errorf("args = %v", call.Args)
			}
			contains(t, call.Prompt, specText("T"), "what was wrong", "Earlier work exists on this branch")
			if j.BuilderTask != "fake-task-0001" || !near(j.BuilderCost, 0.25) || !near(j.Cost, 0.75) || j.Round != 2 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

func TestBuilderStuck(t *testing.T) {
	f := newFixture(t)
	const final = "\nSTUCK: spec contradicts itself\n\nCriterion 1.\n"
	f.builder(fakebin.Response{Sh: work, Final: final, Cost: 0.5})
	h := f.building(specText("T"))
	j := f.steps(h, job.Stuck)
	if j.Next != job.Building || j.StuckReason != "spec contradicts itself\n\nCriterion 1." {
		t.Errorf("next %s, reason %q", j.Next, j.StuckReason)
	}
	if j.BuilderTask != "fake-task-0001" || !near(j.Cost, 0.5) || j.RoundsLeft != 3 || j.Head != f.clone("rev-parse", "HEAD") {
		t.Errorf("job = %+v", j)
	}
	if got := readFile(t, f.path(1, "rounds/1/build.md")); got != final {
		t.Errorf("build.md = %q", got)
	}
	contains(t, readFile(t, f.path(1, "stuck.md")), "spec contradicts itself", "Stage: building")
}

func TestStuckReason(t *testing.T) {
	for final, want := range map[string]string{
		"STUCK: spec contradicts itself":      "spec contradicts itself",
		"\n \nSTUCK: why\n\nand more\n":       "why\n\nand more",
		"STUCK:\nwhy":                         "why",
		"STUCK: ":                             "the builder says it is stuck, but not why",
		"STUCK: " + strings.Repeat("ü", 3000): strings.Repeat("ü", 2000),
		"Done.\nSTUCK: not":                   "",
		"The STUCK: protocol":                 "",
		"STUCK without a colon":               "",
		"":                                    "",
	} {
		if got, ok := stuckReason(final); got != want || ok != (want != "") {
			t.Errorf("stuckReason(%.30q) = %.60q, %v", final, got, ok)
		}
	}
}

func TestBuilderStuckOnlyCountsIfTheCallSucceeded(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Final: "STUCK: no", Status: "failed"}, fakebin.Response{Sh: work})
	f.steps(f.building(specText("T")), job.Checking)
}

func TestRoundFailures(t *testing.T) {
	for name, c := range map[string]struct {
		sh, checks string
		// upstream is what happens to the base branch after the build.
		upstream func(f *fixture)
		want     []string
		// after looks at the job and the clone.
		after func(t *testing.T, f *fixture, j job.Job)
	}{
		"no commits": {sh: "true", want: []string{"no changes", "factory/1-retry-downloads", "commit"}},
		"commits without changes": {sh: "git commit --quiet --allow-empty -m nothing",
			want: []string{"no changes"}},
		"dirty tree": {sh: work + " && echo more >> work.txt && mkdir notes && touch notes/x 'odd name'",
			want: []string{" M work.txt", "?? notes/", `?? "odd name"`, "Commit or delete"},
			after: func(t *testing.T, f *fixture, j job.Job) {
				contains(t, f.clone("status", "--porcelain"), "M work.txt", "?? notes/")
			}},
		"hidden change": {sh: work + " && git update-index --skip-worktree .factory.yml && echo '#' >> .factory.yml",
			want: []string{"skip-worktree", ".factory.yml"}},
		"unfinished merge": {sh: work + " && git checkout --quiet -b x HEAD^ && git commit --quiet --allow-empty -m x && git checkout --quiet - && git merge --quiet --no-commit -s ours x",
			want: []string{"MERGE_HEAD"}},
		"no longer ignored": {sh: work + " && touch x.cache",
			upstream: func(f *fixture) {
				f.upstream(".gitignore", "")
			},
			want: []string{"?? x.cache"}},
		"another branch": {sh: "git checkout --quiet -b elsewhere && " + work,
			want: []string{"branch elsewhere", "factory/1-retry-downloads"}},
		"detached":      {sh: "git checkout --quiet --detach && " + work, want: []string{"detached"}},
		"unborn branch": {sh: "git checkout --quiet --orphan empty", want: []string{"branch empty"}},
		"failing checks": {sh: work, checks: `"echo first; exit 3", "echo the other one ran", "kill -9 $$", "no-such-tool-anywhere"`,
			want: []string{"echo first; exit 3", "exit 3", "PASS", "the other one ran", "killed by a signal", "exit 127"}},
		"timed out": {sh: work, upstream: func(f *fixture) { f.checks(`"sleep 60"`, "30s", "500ms") }, want: []string{"sleep 60", "timed out"}},
		"base conflict": {sh: "echo mine > both.txt && echo mine > 'second one.txt' && git add . && git commit --quiet -m mine",
			upstream: func(f *fixture) {
				f.upstream("both.txt", "theirs\n")
				f.upstream("second one.txt", "theirs\n")
			},
			want: []string{"both.txt", "second one.txt", "git merge refs/factory/base"},
			after: func(t *testing.T, f *fixture, j job.Job) {
				if got := f.clone("status", "--porcelain"); got != "" {
					t.Errorf("status %q", got)
				}
				// What the finding tells the builder to merge is there.
				f.clone("merge-base", "--is-ancestor", git(t, f.owner, "rev-parse", "origin/main"), "refs/factory/base")
			}},
		"check changes a tracked file": {sh: work, checks: `"echo formatted > work.txt"`,
			want: []string{" M work.txt", "echo formatted > work.txt", "tracked"}},
		"check hides a change": {sh: work, checks: `"git update-index --assume-unchanged work.txt; echo x > work.txt"`,
			want: []string{"assume-unchanged", "work.txt"}},
		"check commits": {sh: work, checks: `"git commit --quiet --allow-empty -m mine"`, want: []string{"must not commit", "git commit"},
			after: func(t *testing.T, f *fixture, j job.Job) {
				if j.Head != f.clone("rev-parse", "HEAD") {
					t.Errorf("job = %+v", j)
				}
			}},
		"check switches branches": {sh: work, checks: `"git checkout --quiet -b other"`, want: []string{"must not commit", "branch other"}},
		"failing check that changes a file": {sh: work, checks: `"echo formatted > work.txt; exit 1"`,
			want: []string{"FAIL", " M work.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.builder(fakebin.Response{Sh: c.sh})
			if name == "no longer ignored" {
				f.upstream(".gitignore", "*.cache\n")
			}
			h := f.building(specText("T"))
			f.steps(h, job.Checking)
			if c.checks != "" {
				f.checks(c.checks)
			}
			if c.upstream != nil {
				c.upstream(f)
			}
			j := f.steps(h, job.Building)
			if j.Round != 2 || j.RoundsLeft != 2 || j.CheckedHead != "" || j.CleanHead != "" || j.StuckReason != "" {
				t.Errorf("job = %+v", j)
			}
			contains(t, readFile(t, f.path(1, "rounds/1/findings.md")), c.want...)
			if c.after != nil {
				c.after(t, f, j)
			}
		})
	}
}

func TestUntrackedCheckOutputCleaned(t *testing.T) {
	f := newFixture(t)
	f.checks(`"mkdir out && touch coverage.out out/x && test -f work.txt && test ! -f fail"`)
	f.builder(fakebin.Response{Sh: work + " && touch fail && git add fail && git commit --quiet -m fail"}, fakebin.Response{Sh: "git rm --quiet fail && git commit --quiet -m fixed"})
	h := f.building(specText("T"))
	// Also if the checks fail: the builder must not have to clean up.
	f.steps(h, job.Checking, job.Building)
	if got := f.clone("status", "--porcelain"); got != "" {
		t.Errorf("status %q", got)
	}
	f.steps(h, job.Checking, job.Reviewing)
	if got := f.clone("status", "--porcelain"); got != "" {
		t.Errorf("status %q", got)
	}
}

func TestChecksSeeMergedBase(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	built := f.steps(h, job.Checking).Head
	stale := f.config()
	f.upstream("theirs.txt", "x")
	f.checks(`"test -f theirs.txt", "test -f work.txt"`)
	if err := f.engine.checkStep(t.Context(), h, stale); err != nil {
		t.Fatal(err)
	}
	j := f.job(1)
	if j.Stage != job.Reviewing {
		t.Fatalf("job = %+v", j)
	}
	head := f.clone("rev-parse", "HEAD")
	if head == built || j.Head != head || j.CheckedHead != head || j.CheckedBase != git(t, f.other, "rev-parse", "HEAD") {
		t.Errorf("built %s, HEAD %s, job = %+v", built, head, j)
	}
	contains(t, readFile(t, f.path(1, "rounds/1/checks/checks.json")), "theirs.txt")

	// The config is the one on the commit that was merged.
	f.upstream(".factory.yml", strings.Replace(testConfig, `["true"]`, `["false"]`, 1))
	if _, err := f.engine.loadConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if cfg, err := f.engine.configAt(t.Context(), j.CheckedBase, "main"); err != nil || len(cfg.Checks) != 2 {
		t.Errorf("cfg = %+v, %v", cfg, err)
	}
	if _, err := f.engine.configAt(t.Context(), j.CheckedBase, "develop"); err == nil {
		t.Error("the config of another base branch was accepted")
	}
}

func TestRoundsExhausted(t *testing.T) {
	f := newFixture(t)
	f.checks(`"echo the reason; false"`, "rounds: 3", "rounds: 2")
	f.builder(fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	j := f.steps(h, job.Checking, job.Building, job.Checking, job.Building, job.Checking, job.Stuck)
	if n := len(fakebin.Calls(t)); n != 3 {
		t.Errorf("%d builder calls, want 3", n)
	}
	if j.Next != job.Building || j.Round != 3 || j.RoundsLeft != 0 {
		t.Errorf("job = %+v", j)
	}
	contains(t, j.StuckReason, "rounds", f.path(1, "rounds/3/findings.md"), "FAIL `echo the reason; false`")
	contains(t, readFile(t, f.path(1, "stuck.md")), j.StuckReason, "Stage: checking")

	// When it continues, the builder gets those findings, and they are kept.
	h.Job.Stage, h.Job.Next, h.Job.RoundsLeft = job.Building, "", 2
	h.Job.Notes = []string{"the owner's note"}
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	j = f.steps(h, job.Checking)
	findings := readFile(t, f.path(1, "rounds/3/findings.md"))
	if want := prompt.Rebuild(specText("T"), findings, []string{"the owner's note"}, true, []string{"Taskfile.yml"}); fakebin.Calls(t)[3].Prompt != want {
		t.Errorf("prompt = %q", fakebin.Calls(t)[3].Prompt)
	}
	if j.Round != 4 || j.RoundsLeft != 2 || len(j.Notes) != 0 {
		t.Errorf("job = %+v", j)
	}
}

func TestProtectedPath(t *testing.T) {
	const taskfile = "echo weak > Taskfile.yml && git commit --quiet -am weak"
	setup := func(t *testing.T, specMD, sh string) (*fixture, *job.Handle) {
		f := newFixture(t)
		f.upstream("Taskfile.yml", "strong")
		f.checks(`"touch ../checks-ran"`)
		f.builder(fakebin.Response{Sh: sh})
		return f, f.building(specMD)
	}
	for name, c := range map[string]struct{ sh, path string }{
		"Taskfile":             {taskfile, "Taskfile.yml"},
		"config":               {`echo 'checks: ["true"]' > .factory.yml && git commit --quiet -am weak`, ".factory.yml"},
		"renamed over":         {"echo weak > w && git add w && git commit --quiet -m w && git mv -f w Taskfile.yml && git commit --quiet -m over", "Taskfile.yml"},
		"new in the directory": {"mkdir -p .factory/reviewers && echo x > .factory/reviewers/spec.md && git add . && git commit --quiet -m new", ".factory/reviewers/spec.md"},
		"record of base moved": {taskfile + " && git update-ref refs/factory/base HEAD && " + work, "Taskfile.yml"},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := setup(t, naming("docs/"), c.sh)
			j := f.steps(h, job.Checking, job.Stuck)
			if j.Next != job.Building || j.RoundsLeft != 3 || j.CheckedHead != "" || j.CleanHead != "" {
				t.Errorf("job = %+v", j)
			}
			if !strings.HasSuffix(j.StuckReason, ": "+c.path) || !strings.Contains(j.StuckReason, "protected") {
				t.Errorf("reason %q", j.StuckReason)
			}
			contains(t, readFile(t, f.path(1, "rounds/1/findings.md")), "    "+c.path, "git checkout")
			if exists(f.path(1, "checks-ran")) || exists(f.path(1, "rounds/1/checks")) {
				t.Error("a check ran")
			}
		})
	}
	for name, c := range map[string]struct{ spec, sh string }{
		"named": {naming("taskfile.yml"), taskfile},
		// Only what the branch changes in the end counts.
		"undone later": {specText("T"), taskfile + " && git revert --no-edit HEAD && " + work},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := setup(t, c.spec, c.sh)
			f.steps(h, job.Checking, job.Reviewing)
			if !exists(f.path(1, "checks-ran")) {
				t.Error("no check ran")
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
		left := notNamed([]string{"other", c.path}, []spec.ProtectedPath{{Path: "unrelated"}, {Path: c.named}})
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
	f.builder(
		fakebin.Response{Sh: work + " && echo weak > Taskfile.yml && git commit --quiet -am weak"},
		fakebin.Response{Sh: "git checkout --quiet refs/factory/base -- Taskfile.yml && git commit --quiet -m undo"})
	h := f.building(specText("T"))
	f.steps(h, job.Checking, job.Stuck)
	f.upstream("later.txt", "x")
	h.Job.Stage, h.Job.Next = job.Building, ""
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	f.steps(h, job.Checking, job.Reviewing)
	contains(t, fakebin.Calls(t)[1].Prompt, "protected paths were changed", "    Taskfile.yml")
}

func TestWeakenedConfigOnBranch(t *testing.T) {
	const weak = `printf 'base: main\nchecks: [\"true\"]\nprotected: []\n' > `
	for name, c := range map[string]struct{ sh, named string }{
		"config":              {weak + ".factory.yml && git commit --quiet -am weak", ".factory.yml"},
		"config renamed over": {weak + "w && git add w && git commit --quiet -m w && git mv -f w .factory.yml && git commit --quiet -m over", ".factory.yml"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"echo the checks of base; false"`)
			f.builder(fakebin.Response{Sh: c.sh})
			h := f.building(naming(c.named))
			f.steps(h, job.Checking, job.Building)
			contains(t, f.clone("show", "HEAD:.factory.yml"), `checks: ["true"]`)
			contains(t, readFile(t, f.path(1, "rounds/1/findings.md")), "the checks of base")
		})
	}
	// What the branch's config protects does not count either.
	t.Run("config and Taskfile", func(t *testing.T) {
		f := newFixture(t)
		f.upstream("Taskfile.yml", "strong")
		f.builder(fakebin.Response{Sh: weak + ".factory.yml && echo weak > Taskfile.yml && git commit --quiet -am weak"})
		h := f.building(naming(".factory.yml"))
		j := f.steps(h, job.Checking, job.Stuck)
		if !strings.HasSuffix(j.StuckReason, ": Taskfile.yml") {
			t.Errorf("reason %q", j.StuckReason)
		}
	})
	// Nor does a Taskfile that only lies in the clone.
	t.Run("Taskfile hidden from git", func(t *testing.T) {
		f := newFixture(t)
		f.upstream("Taskfile.yml", "strong")
		f.checks(`"grep strong Taskfile.yml"`)
		f.builder(fakebin.Response{Sh: work + " && git update-index --assume-unchanged Taskfile.yml && echo weak > Taskfile.yml"})
		h := f.building(specText("T"))
		f.steps(h, job.Checking, job.Building)
		if exists(f.path(1, "rounds/1/checks")) {
			t.Error("a check ran")
		}
	})
}

func TestStepLimits(t *testing.T) {
	for name, c := range map[string]struct {
		response fakebin.Response
		timeout  string
		reason   string
	}{
		"cost":    {fakebin.Response{ErrorEvent: "limit", Cost: 5, Final: "half done"}, "30s", "cost limit"},
		"turns":   {fakebin.Response{ErrorEvent: "limit", Cost: 1, Final: "half done"}, "30s", "turn limit"},
		"timeout": {fakebin.Response{Sleep: time.Minute}, "1s", "timed out"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"exit 0"`, "30s", c.timeout)
			f.builder(c.response)
			h := f.building(specText("T"))
			h.Job.Notes = []string{"a note"}
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			j := f.steps(h, job.Stuck)
			if j.Next != job.Building || !strings.Contains(j.StuckReason, c.reason) {
				t.Errorf("job = %+v", j)
			}
			if !near(j.Cost, c.response.Cost) || !near(j.BuilderCost, c.response.Cost) || len(j.Notes) != 1 {
				t.Errorf("job = %+v", j)
			}
			if name != "timeout" && (j.BuilderTask != "fake-task-0001" || readFile(t, f.path(1, "rounds/1/build.md")) != "half done") {
				t.Errorf("job = %+v", j)
			}
			if n := len(fakebin.Calls(t)); n != 1 {
				t.Errorf("%d calls, want 1", n)
			}
		})
	}
	t.Run("budget", func(t *testing.T) {
		f := newFixture(t)
		f.builder()
		h := f.building(specText("T"))
		h.Job.Cost = h.Job.CostBudget
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
		j := f.steps(h, job.Stuck)
		if j.Next != job.Building || !strings.Contains(j.StuckReason, "budget") || len(fakebin.Calls(t)) != 0 {
			t.Errorf("job = %+v", j)
		}
	})
}

func TestKilledResumeKeepsTask(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work, Cost: 0.5}, fakebin.Response{Sleep: time.Minute}, fakebin.Response{Cost: 0.25})
	f.checks(`"false"`)
	h := f.building(specText("T"))
	f.steps(h, job.Checking, job.Building)
	f.checks(`"false"`, "30s", "1s")
	j := f.steps(h, job.Stuck)
	if j.BuilderTask != "fake-task-0001" || !near(j.BuilderCost, 0.5) || !strings.Contains(j.StuckReason, "timed out") {
		t.Errorf("job = %+v", j)
	}
	f.checks(`"false"`)
	h.Job.Stage = job.Building
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	j = f.steps(h, job.Checking)
	if c := fakebin.Calls(t)[2]; arg(c, "--resume") != "fake-task-0001" || arg(c, "--max-cost") != "5.5" {
		t.Errorf("args = %v", c.Args)
	}
	if !near(j.BuilderCost, 0.75) || !near(j.Cost, 0.75) {
		t.Errorf("job = %+v", j)
	}
}

func TestBuildFailedRetriedOnce(t *testing.T) {
	failure := fakebin.Response{NoResult: true, Exit: 1}
	failedWithResult := fakebin.Response{Status: "failed", Cost: 0.5}
	good := fakebin.Response{Sh: work, Cost: 0.25}
	for _, c := range []struct {
		name      string
		responses []fakebin.Response
		want      job.Stage
		cost      float64
	}{
		{"then good", []fakebin.Response{failure, good}, job.Checking, 0.25},
		{"with a result, then good", []fakebin.Response{failedWithResult, good}, job.Checking, 0.75},
		{"twice", []fakebin.Response{failure, failure, good}, job.Stuck, 0},
		{"then limit", []fakebin.Response{failure, {ErrorEvent: "limit", Cost: 0.5}, good}, job.Stuck, 0.5},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.builder(c.responses...)
			h := f.building(specText("T"))
			h.Job.Notes = []string{"the owner's note"}
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			j := f.steps(h, c.want)
			calls := fakebin.Calls(t)
			if len(calls) != 2 || !near(j.Cost, c.cost) {
				t.Fatalf("%d calls, job = %+v", len(calls), j)
			}
			for _, call := range calls {
				if arg(call, "--resume") != "" {
					t.Errorf("args = %v", call.Args)
				}
				contains(t, call.Prompt, "the owner's note")
			}
			if c.want == job.Stuck && (j.Next != job.Building || !strings.Contains(j.StuckReason, "bob failed") || len(j.Notes) != 1) {
				t.Errorf("job = %+v", j)
			}
			if c.want == job.Checking && len(j.Notes) != 0 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

func TestUnknownTaskIsRetriedFresh(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work, Cost: 0.25})
	h := f.building(specText("T"))
	h.Job.BuilderTask, h.Job.BuilderCost, h.Job.Cost = "gone", 3, 3
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	j := f.steps(h, job.Checking)
	calls := fakebin.Calls(t)
	if len(calls) != 2 || arg(calls[0], "--resume") != "gone" || arg(calls[0], "--max-cost") != "8" ||
		arg(calls[1], "--resume") != "" || arg(calls[1], "--max-cost") != "5" {
		t.Errorf("calls = %+v", calls)
	}
	if j.BuilderTask != "fake-task-0001" || !near(j.BuilderCost, 0.25) || !near(j.Cost, 3.25) {
		t.Errorf("job = %+v", j)
	}
}

func TestBuildHaltsOnWhatIsNotTheJobsFault(t *testing.T) {
	for name, c := range map[string]struct {
		responses []fakebin.Response
		want      string
	}{
		"unavailable":          {[]fakebin.Response{{Stderr: noKey, NoResult: true, Exit: 1}}, noKey},
		"unavailable on retry": {[]fakebin.Response{{NoResult: true, Exit: 1}, {Stderr: noKey, NoResult: true, Exit: 1}}, noKey},
		"cannot be saved":      {[]fakebin.Response{{Sh: breakSaving, NoResult: true, Exit: 1}}, "job.json"},
		"saved only in part":   {[]fakebin.Response{{Sh: breakSaving, Status: "failed", Cost: 0.5}}, "job.json"},
		"no build.md":          {[]fakebin.Response{{Sh: "mkdir ../rounds/1/build.md", ErrorEvent: "limit", Cost: 0.5}}, "build.md"},
		"broken repository":    {[]fakebin.Response{{Sh: "rm -rf .git"}}, "git"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.builder(c.responses...)
			h := f.building(specText("T"))
			h.Job.Notes = []string{"a note"}
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			err := f.step(h)
			if err == nil || isOwnFault(err) {
				t.Fatalf("err = %v", err)
			}
			contains(t, err.Error(), "job 1", c.want)
			if n := len(fakebin.Calls(t)); n != len(c.responses) {
				t.Errorf("%d calls, want %d", n, len(c.responses))
			}
			if exists(f.path(1, "stuck.md")) {
				t.Error("there is a stuck.md")
			}
			if strings.HasPrefix(c.want, "job.json") {
				return
			}
			if j := f.job(1); j.Stage != job.Building || len(j.Notes) != 1 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// cancelWhen cancels the context that it returns once path exists.
func cancelWhen(t *testing.T, path string) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		for !exists(path) && ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	return ctx
}

func TestInterruptedBuildIsRepeated(t *testing.T) {
	f := newFixture(t)
	f.builder(
		fakebin.Response{Sh: work + " && touch ../started .git/index.lock", Sleep: time.Minute},
		fakebin.Response{Sh: "cp ../rounds/1/build.jsonl ../seen.jsonl; ls ../rounds/1 > ../seen; " + work, Final: "done"})
	h := f.building(specText("T"))
	h.Job.Notes = []string{"the owner's note"}
	if err := f.engine.buildStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	j := f.job(1)
	if j.Stage != job.Building || j.Round != 1 || j.BuilderTask != "" || len(j.Notes) != 1 || exists(f.path(1, "stuck.md")) {
		t.Errorf("job = %+v", j)
	}
	// What a factory that was killed leaves behind.
	writeFile(t, f.path(1, "rounds/1/build.md"), "stale")
	ended := f.orphan(1, "build.pid")
	j = f.steps(h, job.Checking)
	if !ended() {
		t.Error("the interrupted builder is still running")
	}
	if j.Round != 1 || j.RoundsLeft != 3 || len(j.Notes) != 0 {
		t.Errorf("job = %+v", j)
	}
	if strings.Contains(readFile(t, f.path(1, "seen")), "build.md") || strings.Count(readFile(t, f.path(1, "rounds/1/build.jsonl")), "the owner's note") != 1 {
		t.Error("files of the interrupted attempt were kept")
	}
	// The first attempt committed, which a new task has to be told.
	contains(t, fakebin.Calls(t)[1].Prompt, "Earlier work exists", "the owner's note", specText("T"))
}

// A check that dirties the clone in every way the first time and then hangs.
const hang = `"test -e ../ran || { touch ../ran; echo x > work.txt; touch junk; git commit --quiet -am mine; git checkout --quiet -b other; echo y > work.txt; touch ../started; sleep 60; }"`

func TestInterruptedChecksAreRepeated(t *testing.T) {
	setup := func(t *testing.T) (*fixture, *job.Handle, string) {
		f := newFixture(t)
		f.checks(hang)
		f.builder(fakebin.Response{Sh: work})
		h := f.building(specText("T"))
		f.steps(h, job.Checking)
		f.upstream("theirs.txt", "x")
		built := f.clone("rev-parse", "HEAD")
		if err := f.engine.checkStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if j := f.job(1); j.Stage != job.Checking || j.CleanHead != built || j.RoundsLeft != 3 || j.CheckedHead != "" {
			t.Errorf("job = %+v", j)
		}
		writeFile(t, f.path(1, "clone/.git/index.lock"), "")
		return f, h, built
	}
	t.Run("checks again", func(t *testing.T) {
		f, h, built := setup(t)
		ended := f.orphan(1, "checks.pid")
		j := f.steps(h, job.Reviewing)
		if !ended() {
			t.Error("the interrupted check is still running")
		}
		if j.RoundsLeft != 3 || j.CleanHead != "" || j.CheckedHead != f.clone("rev-parse", j.Branch) {
			t.Errorf("job = %+v", j)
		}
		// One merge on top of what the builder left, and nothing of the check's.
		if got := f.clone("rev-parse", "HEAD^1"); got != built {
			t.Errorf("parent %s, want %s", got, built)
		}
		if f.clone("status", "--porcelain") != "" || !exists(f.path(1, "clone/theirs.txt")) {
			t.Error("the clone is not the merge result")
		}
	})
	t.Run("builds again", func(t *testing.T) {
		f, h, built := setup(t)
		// As after the owner edited the spec and approved it.
		h.Job = f.job(1)
		h.Job.Stage = job.Building
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
		f.builder(fakebin.Response{Sh: "git rev-parse HEAD HEAD:work.txt $(git hash-object work.txt) > ../seen; git status --porcelain >> ../seen; " + work})
		j := f.steps(h, job.Checking)
		seen := strings.Fields(readFile(t, f.path(1, "seen")))
		if len(seen) != 3 || seen[0] != built || seen[1] != seen[2] {
			t.Errorf("the builder found %q, built %s", seen, built)
		}
		if j.Round != 2 || j.CleanHead != "" {
			t.Errorf("job = %+v", j)
		}
	})
}

func TestFindingsOfInterruptedFailureDoNotStay(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	f.steps(h, job.Checking)
	// Killed between writing the findings and saving the stage.
	writeFile(t, f.path(1, "rounds/1/findings.md"), "old")
	j := f.steps(h, job.Reviewing)
	if exists(f.path(1, "rounds/1/findings.md")) || j.Round != 1 {
		t.Errorf("job = %+v", j)
	}
}

func TestFailRoundWritesFindingsBeforeStage(t *testing.T) {
	f := newFixture(t)
	h := f.building(specText("T"))
	h.Job.Round, h.Job.Stage = 1, job.Checking
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	// A directory in its place makes findings.md impossible to write.
	writeFile(t, f.path(1, "rounds/1/findings.md/x"), "x")
	if err := f.engine.failRound(h, "why"); err == nil || isOwnFault(err) {
		t.Errorf("err = %v", err)
	}
	if j := f.job(1); j.Stage != job.Checking || j.Round != 1 || j.RoundsLeft != 3 {
		t.Errorf("job = %+v", j)
	}
}

func TestFailRoundForgetsResults(t *testing.T) {
	f := newFixture(t)
	h := f.building(specText("T"))
	h.Job.Round, h.Job.CheckedHead, h.Job.CheckedBase, h.Job.ReviewedHead = 1, "a", "b", "a"
	if err := f.engine.failRound(h, "why"); err != nil {
		t.Fatal(err)
	}
	if j := f.job(1); j.CheckedHead != "" || j.CheckedBase != "" || j.ReviewedHead != "" || j.Round != 2 || j.RoundsLeft != 2 {
		t.Errorf("job = %+v", j)
	}
}

func TestChecksThatCannotRunHalt(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(f *fixture)
		want    string
	}{
		"no place for the results": {func(f *fixture) { writeFile(f.t, f.path(1, "rounds/1/checks"), "a file") }, "checks"},
		"broken config":            {func(f *fixture) { f.upstream(".factory.yml", "base: main\n") }, "at least one check"},
		"no origin":                {func(f *fixture) { os.RemoveAll(f.origin) }, "git"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.builder(fakebin.Response{Sh: work})
			h := f.building(specText("T"))
			cfg := f.config()
			f.steps(h, job.Checking)
			c.prepare(f)
			err := f.engine.checkStep(t.Context(), h, cfg)
			if err == nil || isOwnFault(err) {
				t.Fatalf("err = %v", err)
			}
			contains(t, err.Error(), "job 1", c.want)
			if j := f.job(1); j.Stage != job.Checking || j.CheckedHead != "" || j.RoundsLeft != 3 {
				t.Errorf("job = %+v", j)
			}
			if exists(f.path(1, "rounds/1/findings.md")) || exists(f.path(1, "stuck.md")) {
				t.Error("the job is blamed for it")
			}
		})
	}
}

func TestEarlierResultsStopCounting(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	results := func(stage job.Stage) {
		h.Job.Stage, h.Job.CheckedHead, h.Job.CheckedBase, h.Job.ReviewedHead = stage, "a", "b", "a"
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
	}
	results(job.Building)
	if j := f.steps(h, job.Checking); j.CheckedHead != "" || j.CheckedBase != "" || j.ReviewedHead != "" {
		t.Errorf("after a build: job = %+v", j)
	}
	results(job.Checking)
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

func TestStepsNeedTheApprovedSpec(t *testing.T) {
	f := newFixture(t)
	f.builder()
	h := f.building(specText("T"))
	writeFile(t, f.path(1, "spec.md"), naming("Taskfile.yml"))
	for _, stage := range []job.Stage{job.Building, job.Checking} {
		h.Job.Stage = stage
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
		if err := f.step(h); !errors.Is(err, errSpecChanged) || isOwnFault(err) {
			t.Errorf("%s: err = %v", stage, err)
		}
		if j := f.job(1); j.Stage != stage {
			t.Errorf("job = %+v", j)
		}
	}
	if len(fakebin.Calls(t)) != 0 {
		t.Error("Bob was called")
	}
}

func TestBuilderIsToldOfWrongBranch(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	f.clone("checkout", "--quiet", "-b", "elsewhere")
	j := f.steps(h, job.Checking)
	contains(t, fakebin.Calls(t)[0].Prompt, "branch elsewhere", "Check out "+j.Branch)
	if j.Head != "" || len(j.Notes) != 0 {
		t.Errorf("job = %+v", j)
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
