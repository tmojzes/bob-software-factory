package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/bob"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/forge"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

func TestMain(m *testing.M) {
	if os.Getenv(envCrash) != "" {
		os.Exit(runUntilCrash())
	}
	code := fakebin.Run(m)
	os.RemoveAll(template.dir)
	os.Exit(code)
}

// template is the repositories of a fixture, to copy for each test, since
// making them takes many git commands.
var template struct {
	once sync.Once
	dir  string
}

const testConfig = `language: go
base: main
checks: ["true"]
protected: [Taskfile.yml]
limits: { rounds: 3, step-timeout: 30s, step-cost: 5, step-turns: 77, job-cost: 20 }
`

const (
	// originURL is what the owner's checkout calls the origin.
	originURL = "https://git.example.com/team/repo.git"
	// logPushes is a hook of the origin that records what is pushed.
	logPushes = "#!/bin/sh\ncat >> pushes\n"
)

// fixture is a bare origin, the owner's checkout of it, another developer's
// checkout to change the origin with, a store, and an engine on top that uses
// the fake bob and the fake gh. Both fakes refuse every call until the test
// scripts them.
type fixture struct {
	t                    *testing.T
	origin, owner, other string
	store                *job.Store
	engine               *Engine
	out                  *bytes.Buffer
	// moved means that the base branch is not as it was in the template.
	moved bool
	// cfg is what config has read.
	cfg *config.Config
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	directGit(t)
	// Before hermetic, so that the Go build cache is where it always is.
	fakebin.Build(t)
	fakebin.Script(t, nil)
	fakebin.GHScript(t, nil)
	hermetic(t)

	template.once.Do(func() {
		dir, err := os.MkdirTemp("", "engine-test-")
		if err != nil {
			t.Fatal(err)
		}
		template.dir = dir
		f := fixtureAt(t, dir)
		git(t, dir, "init", "--quiet", "--bare", f.origin)
		git(t, dir, "clone", "--quiet", f.origin, f.other)
		f.upstream(".factory.yml", testConfig)
		git(t, dir, "clone", "--quiet", f.origin, f.owner)
		git(t, f.owner, "config", "remote.origin.url", originURL)
		git(t, f.owner, "config", "url."+f.origin+".insteadOf", originURL)
		writeFile(t, filepath.Join(f.origin, "hooks", "post-receive"), logPushes)
		if err := os.Chmod(filepath.Join(f.origin, "hooks", "post-receive"), 0o700); err != nil {
			t.Fatal(err)
		}
	})
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(template.dir)); err != nil {
		t.Fatal(err)
	}
	f := fixtureAt(t, root)
	for _, dir := range []string{f.owner, f.other} {
		config := filepath.Join(dir, ".git", "config")
		writeFile(t, config, strings.ReplaceAll(readFile(t, config), template.dir, root))
	}

	store, err := job.Open(filepath.Join(root, "state"), "repo")
	if err != nil {
		t.Fatal(err)
	}
	f.store = store
	f.out = &bytes.Buffer{}
	f.engine = &Engine{Store: store, Owner: gitx.Owner{Dir: f.owner}, Bob: bob.Runner{}, Forge: forge.GH{}, Out: f.out}
	return f
}

func fixtureAt(t *testing.T, root string) *fixture {
	return &fixture{
		t:      t,
		origin: filepath.Join(root, "origin.git"),
		owner:  filepath.Join(root, "owner"),
		other:  filepath.Join(root, "other"),
	}
}

var gitExecPath = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("git", "--exec-path").Output()
	return strings.TrimSpace(string(out)), err
})

// directGit makes PATH find git itself first: the git on PATH may be a
// wrapper that takes longer to start than most commands need.
func directGit(t *testing.T) {
	t.Helper()
	dir, err := gitExecPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// hermetic keeps the developer's git configuration out of the test.
func hermetic(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	global := filepath.Join(home, "global.gitconfig")
	system := filepath.Join(home, "system.gitconfig")
	writeFile(t, global, "[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n\ttemplateDir =\n")
	writeFile(t, system, "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", system)
	for _, name := range []string{
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_ASKPASS", "SSH_ASKPASS",
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_DEFAULT_REF_FORMAT",
	} {
		t.Setenv(name, "") // restores the variable after the test
		os.Unsetenv(name)
	}
}

// upstream commits a file to the origin's main branch.
func (f *fixture) upstream(path, content string) {
	f.t.Helper()
	f.moved = true
	writeFile(f.t, filepath.Join(f.other, path), content)
	git(f.t, f.other, "add", "--", path)
	git(f.t, f.other, "commit", "--quiet", "-m", "change "+path)
	git(f.t, f.other, "push", "--quiet", "origin", "HEAD:main")
}

// script makes the fake bob answer spec-writer calls in order.
func (f *fixture) script(responses ...fakebin.Response) {
	f.t.Helper()
	fakebin.Script(f.t, []fakebin.Rule{{Match: "ROLE: spec-writer", Responses: responses}})
}

func (f *fixture) add(feature string) job.Job {
	f.t.Helper()
	j, err := f.store.Add(feature)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

func (f *fixture) job(id int) job.Job {
	f.t.Helper()
	j, err := f.store.Get(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

// change edits a job as another step would have left it.
func (f *fixture) change(id int, edit func(j *job.Job)) {
	f.t.Helper()
	h := f.acquire(id)
	defer h.Release()
	edit(&h.Job)
	if err := h.Save(); err != nil {
		f.t.Fatal(err)
	}
}

// acquire returns the job's handle, released at the end of the test at latest.
func (f *fixture) acquire(id int) *job.Handle {
	f.t.Helper()
	h, err := f.store.Acquire(id)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(h.Release)
	return h
}

// path is a path in the job's directory.
func (f *fixture) path(id int, name string) string {
	return filepath.Join(f.store.Dir(id), name)
}

// specReady adds a job with the spec, as if Bob had written it.
func (f *fixture) specReady(spec string) job.Job {
	f.t.Helper()
	j := f.add("retry downloads")
	writeFile(f.t, f.path(j.ID, "spec.md"), spec)
	f.change(j.ID, func(j *job.Job) { j.Stage = job.SpecReady })
	return f.job(j.ID)
}

// orphan starts a process group and records it in a PID file of the job, as a
// factory that was killed leaves one behind. ended waits for it to end.
func (f *fixture) orphan(id int, pidFile string) (ended func() bool) {
	f.t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	before := time.Now()
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	f.t.Cleanup(func() {
		cmd.Process.Kill()
		<-done
	})
	record, err := json.Marshal(map[string]any{"pgid": cmd.Process.Pid, "startedAfter": before, "startedBefore": time.Now()})
	if err != nil {
		f.t.Fatal(err)
	}
	writeFile(f.t, f.path(id, pidFile), string(record))
	return func() bool {
		select {
		case <-done:
			return true
		case <-time.After(5 * time.Second):
			return false
		}
	}
}

// specText is a valid spec without open questions.
func specText(title string) string {
	return "# " + title + `

## Goal
Downloads are retried.

## Out of scope
- none

## Acceptance criteria
1. A failed download is retried.

## Proof
1. go test ./... -run TestRetry

## Unproven cloud behaviour
- none

## Protected paths
- none

## Open questions
- none
`
}

// withQuestion is a spec whose open question has no answer.
func withQuestion(title string) string {
	return strings.Replace(specText(title), "## Open questions\n- none", "## Open questions\n- Q: How often?\n  A:", 1)
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// arg is the value of a flag in a call of the fake bob, or "".
func arg(c fakebin.Call, name string) string {
	i := slices.Index(c.Args, name)
	if i < 0 || i+1 >= len(c.Args) {
		return ""
	}
	return c.Args[i+1]
}

// contains fails the test for each want that is not in text.
func contains(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("no %q in:\n%s", w, text)
		}
	}
}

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
	if f.moved {
		clone(dir)
		return
	}
	kept := filepath.Join(template.dir, fmt.Sprintf("clone-%d", j.ID))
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
	switch h.Job.Stage {
	case job.Building:
		return f.engine.buildStep(f.t.Context(), h, f.config())
	case job.Reviewing:
		return f.engine.reviewStep(f.t.Context(), h, f.config())
	case job.Publishing:
		return f.engine.publishStep(f.t.Context(), h, f.config())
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

// told runs the git commands of the findings of a round in the clone, as the
// builder is told to. <path> in them is path.
func (f *fixture) told(round int, path string) {
	f.t.Helper()
	var commands []string
	for line := range strings.Lines(readFile(f.t, f.path(1, fmt.Sprintf("rounds/%d/findings.md", round)))) {
		if command, ok := strings.CutPrefix(line, "    git "); ok {
			commands = append(commands, "git "+strings.ReplaceAll(strings.TrimSpace(command), "<path>", path))
		}
	}
	if len(commands) == 0 {
		f.t.Fatal("the findings name no command")
	}
	cmd := exec.Command("sh", "-c", strings.Join(commands, " && "))
	cmd.Dir = f.path(1, "clone")
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("%q: %v\n%s", commands, err, out)
	}
}

// The final messages of reviewers.
const (
	pass    = "VERDICT: PASS\n\nNothing to change.\n"
	changes = "VERDICT: CHANGES\n\nwork.txt:1: it does not work\n"
)

// bobs makes the fake bob answer calls of the builder and of reviewers. A
// reviewer that is not named passes everything.
func (f *fixture) bobs(builder []fakebin.Response, reviewers map[string][]fakebin.Response) {
	f.t.Helper()
	rules := []fakebin.Rule{{Match: "ROLE: builder", Responses: builder}}
	for _, name := range []string{"spec", "concurrency", "security"} {
		responses := reviewers[name]
		if responses == nil {
			responses = []fakebin.Response{{Final: pass}}
		}
		rules = append(rules, fakebin.Rule{Match: "ROLE: reviewer " + name, Responses: responses})
	}
	fakebin.Script(f.t, rules)
}

// works is a builder that does its work each time.
var works = []fakebin.Response{{Sh: work, Cost: 0.5}}

// callsTo are the calls of the fake bob in a role.
func callsTo(t *testing.T, role string) []fakebin.Call {
	t.Helper()
	return slices.DeleteFunc(fakebin.Calls(t), func(c fakebin.Call) bool { return !strings.HasPrefix(c.Prompt, "ROLE: "+role) })
}

func prURL(id int) string { return fmt.Sprintf("https://git.example.com/team/repo/pull/%d", 100+id) }

// forge makes the fake gh answer as GitHub does for the first three jobs: the
// first list of a job's PRs is empty, and later ones have its PR.
func (f *fixture) forge() {
	f.t.Helper()
	rules := []fakebin.GHRule{{Match: "auth status"}}
	for id := 1; id <= 3; id++ {
		branch := fmt.Sprintf("factory/%d-retry-downloads", id)
		listed := fmt.Sprintf(`[{"url":%q,"headRefName":%q,"isCrossRepository":false}]`, prURL(id), branch)
		rules = append(rules,
			fakebin.GHRule{Match: "pr list --head " + branch, Responses: []fakebin.GHResponse{{Stdout: "[]"}, {Stdout: listed}}},
			fakebin.GHRule{Match: "--head " + branch, Responses: []fakebin.GHResponse{{Stdout: prURL(id) + "\n"}}},
			fakebin.GHRule{Match: "pr edit " + prURL(id)})
	}
	fakebin.GHScript(f.t, rules)
}

// created counts the PRs that were opened.
func created(t *testing.T) (n int) {
	t.Helper()
	for _, c := range fakebin.GHCalls(t) {
		if slices.Contains(c.Args, "create") {
			n++
		}
	}
	return n
}

// pushes are the commits that were pushed to branches of jobs, in order.
func (f *fixture) pushes() (commits []string) {
	f.t.Helper()
	if !exists(filepath.Join(f.origin, "pushes")) {
		return nil
	}
	for line := range strings.Lines(readFile(f.t, filepath.Join(f.origin, "pushes"))) {
		// <old> SP <new> SP <ref>
		if fields := strings.Fields(line); strings.HasPrefix(fields[2], "refs/heads/factory/") {
			commits = append(commits, fields[1])
		}
	}
	return commits
}

// reviewingJob is a job that has passed its checks.
func (f *fixture) reviewingJob() *job.Handle {
	f.t.Helper()
	return f.jobThrough(job.Checking, job.Reviewing)
}

// publishingJob is a job that has passed its checks and its reviews.
func (f *fixture) publishingJob() *job.Handle {
	f.t.Helper()
	return f.jobThrough(job.Checking, job.Reviewing, job.Publishing)
}

// jobThrough is a job that has been through these stages. Getting it there
// takes many git commands, so if the base branch is as it was in the template,
// it is copied. This test's fake bob gets no calls for it.
func (f *fixture) jobThrough(stages ...job.Stage) *job.Handle {
	f.t.Helper()
	get := func() *job.Handle {
		h := f.building(specText("T"))
		f.steps(h, stages...)
		return h
	}
	if f.moved {
		return get()
	}
	const here = "@JOB@"
	dir, results := f.store.Dir(1), "rounds/1/checks/checks.json"
	kept := filepath.Join(template.dir, "job-"+string(stages[len(stages)-1]))
	if !exists(kept) {
		script, state := os.Getenv("FAKEBIN_SCRIPT"), os.Getenv("FAKEBIN_STATE")
		f.bobs(works, nil)
		h := get()
		f.t.Setenv("FAKEBIN_SCRIPT", script)
		f.t.Setenv("FAKEBIN_STATE", state)
		f.set(h, func(j *job.Job) { j.BuilderTask, j.BuilderCost = "", 0 })
		h.Release()
		if err := os.CopyFS(kept, os.DirFS(dir)); err != nil {
			f.t.Fatal(err)
		}
		writeFile(f.t, filepath.Join(kept, results), strings.ReplaceAll(readFile(f.t, filepath.Join(kept, results)), dir, here))
		if err := os.Remove(filepath.Join(kept, "job.lock")); err != nil {
			f.t.Fatal(err)
		}
		return f.acquire(1)
	}
	f.add("retry downloads")
	if err := os.Remove(filepath.Join(dir, "job.json")); err != nil {
		f.t.Fatal(err)
	}
	if err := os.CopyFS(dir, os.DirFS(kept)); err != nil {
		f.t.Fatal(err)
	}
	writeFile(f.t, filepath.Join(dir, results), strings.ReplaceAll(readFile(f.t, filepath.Join(dir, results)), here, dir))
	return f.acquire(1)
}

// approved adds a job that is approved, for a run to take.
func (f *fixture) approved() job.Job {
	f.t.Helper()
	h := f.building(specText("T"))
	defer h.Release()
	h.Job.Stage = job.Approved
	if err := h.Save(); err != nil {
		f.t.Fatal(err)
	}
	return h.Job
}

// published fails the test unless the job has one PR, for a commit that
// passed its checks and reviews and was pushed once.
func (f *fixture) published(id int) {
	f.t.Helper()
	j := f.job(id)
	if j.Stage != job.PROpen || j.PRURL != prURL(id) {
		f.t.Fatalf("job = %+v\n%s", j, f.out)
	}
	head := git(f.t, f.origin, "rev-parse", j.Branch)
	if j.CheckedHead != head || j.ReviewedHead != head || j.PushedHead != head || j.PushingHead != "" {
		f.t.Errorf("%s was pushed, job = %+v", head, j)
	}
	if git(f.t, f.path(id, "verify"), "rev-parse", "HEAD") != head {
		f.t.Error("that is not what was verified")
	}
	seen := map[string]bool{}
	for _, commit := range f.pushes() {
		if seen[commit] {
			f.t.Errorf("%s was pushed twice", commit)
		}
		seen[commit] = true
	}
	n := 0
	for _, c := range fakebin.GHCalls(f.t) {
		if slices.Contains(c.Args, "create") && slices.Contains(c.Args, j.Branch) {
			n++
		}
	}
	if n != 1 {
		f.t.Errorf("%d PRs, want 1", n)
	}
}

// hook makes a script a hook of the owner's repo, or of the origin.
func (f *fixture) hook(path, script string) {
	f.t.Helper()
	writeFile(f.t, path, "#!/bin/sh\n"+script)
	if err := os.Chmod(path, 0o700); err != nil {
		f.t.Fatal(err)
	}
}

// set edits the job of a handle, as it was saved.
func (f *fixture) set(h *job.Handle, edit func(j *job.Job)) {
	f.t.Helper()
	h.Job = f.job(h.Job.ID)
	edit(&h.Job)
	if err := h.Save(); err != nil {
		f.t.Fatal(err)
	}
}

func sh(t *testing.T, dir, script string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

func hashOf(specMD string) string { return spec.Hash([]byte(specMD)) }
