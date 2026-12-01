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

const testConfig = `base: main
checks: ["true"]
protected: [Taskfile.yml]
limits: { rounds: 3, step-timeout: 30s, step-cost: 5, step-turns: 77, job-cost: 20 }
`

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
