package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/fakegw"
	"github.com/tmojzes/bob-software-factory/internal/forge"
	"github.com/tmojzes/bob-software-factory/internal/gateway"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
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

// tokenScale turns the old Bobcoin figures that the tests speak in into the
// tokens the runtime counts, so that a test that says a call cost 0.5 says it
// used 500 tokens.
const tokenScale = 1000

// tokens is n old cost units in tokens.
func tokens(n float64) int64 { return int64(math.Round(n * tokenScale)) }

const testConfig = `base: main
gates: ["true"]
models: { manager: reviewer-model, worker: builder-model, reviewer: reviewer-model }
auto-publish: true
protected: [Taskfile.yml]
limits: { tasks: 1, step-timeout: 30s, step-turns: 2 }
`

const (
	// originURL is what the owner's checkout calls the origin.
	originURL = "https://git.example.com/team/repo.git"
	// logPushes is a hook of the origin that records what is pushed.
	logPushes = "#!/bin/sh\ncat >> pushes\n"
)

// answer is one answer a step was scripted to get, in the shape the fake bob
// used: Sh is a shell script that runs as a bash tool call in the step's
// directory, and Cost is scaled to the tokens the answer reports.
type answer struct {
	Sh, Final string
	// Cost is in old Bobcoin units; the fake gateway reports tokens(Cost).
	Cost float64
	// Sleep makes a writable step's bash call hang before it goes on: with no
	// Final it is a tool call that never returns, which a test interrupts.
	Sleep time.Duration
	// Delay hangs the model call itself, which also works for a read-only
	// step that has no bash.
	Delay      time.Duration
	Stderr     string
	Exit       int
	ErrorEvent string
	NoResult   bool
	Status     string
}

// rule answers the steps whose prompt contains Match, with its answers in
// order; the last one repeats.
type rule struct {
	Match     string
	Responses []answer
}

// call is one step as the engine asked the runner to run it.
type call = runtime.Request

// noKey is what an answer says when the gateway rejects the key.
const noKey = "key rejected"

// fakegwRule converts a scripted rule into the fake gateway's answers. Each
// answer is one model turn in the fake bob's terms; the gateway hands out one
// response per request, so an answer with a tool call and something to say is
// two responses, a bash call and then the final text.
func fakegwRule(r rule) fakegw.Rule {
	out := fakegw.Rule{Match: r.Match}
	last := 0
	for i, a := range r.Responses {
		if i == len(r.Responses)-1 {
			// The last answer repeats whole, as the fake bob's last response
			// did.
			last = len(out.Responses)
		}
		out.Responses = append(out.Responses, fakegwAnswers(a)...)
	}
	if len(r.Responses) > 0 {
		out.RepeatFrom = &last
	}
	return out
}

func fakegwAnswers(a answer) []fakegw.Response {
	out := stepAnswers(a)
	if a.Delay > 0 && len(out) > 0 {
		out[0].Delay = a.Delay
	}
	return out
}

// stepAnswers is the responses an answer takes, before any server delay.
func stepAnswers(a answer) []fakegw.Response {
	tok := tokens(a.Cost)
	failed := a.NoResult || a.Exit != 0 || a.Status == "failed" || a.Stderr != ""
	if failed {
		var out []fakegw.Response
		switch {
		case a.Sh != "" || a.Sleep > 0:
			out = append(out, bashCall(sleepCommand(a.Sh, a.Sleep), tok))
		case tok > 0:
			// A run that failed after some work still spent what it used.
			out = append(out, bashCall("true", tok))
		}
		return append(out, failureResponse(a.Stderr))
	}
	if a.ErrorEvent != "" {
		// The step hits the turn limit at the top of the next turn.
		return []fakegw.Response{bashCall("true", tok), bashCall("true", 0)}
	}
	cmd := sleepCommand(a.Sh, a.Sleep)
	switch {
	case a.Sleep > 0 && a.Final == "":
		// It is meant to be interrupted before it says anything.
		return []fakegw.Response{bashCall(cmd, 0)}
	case cmd != "":
		return []fakegw.Response{bashCall(cmd, 0), {Final: a.Final, PromptTokens: tok}}
	default:
		return []fakegw.Response{{Final: a.Final, PromptTokens: tok}}
	}
}

// sleepCommand is sh, and then a sleep of d if there is one.
func sleepCommand(sh string, d time.Duration) string {
	if d <= 0 {
		return sh
	}
	sleep := "sleep " + strconv.FormatFloat(d.Seconds(), 'f', -1, 64)
	if sh == "" {
		return sleep
	}
	return sh + "; " + sleep
}

// bashCall is a response that calls the bash tool.
func bashCall(command string, tok int64) fakegw.Response {
	args, _ := json.Marshal(map[string]string{"command": command})
	return fakegw.Response{
		ToolCalls:    []fakegw.ToolCall{{ID: "call_1", Name: "bash", Arguments: string(args)}},
		PromptTokens: tok,
	}
}

// failureResponse is a response that fails the step. A rejected key is
// unavailable to every job; anything else is the job's own failure.
func failureResponse(stderr string) fakegw.Response {
	status := 400
	if strings.Contains(stderr, "API key") || stderr == noKey {
		status = 401
	}
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": "scripted failure", "type": "fakegw_error"},
	})
	return fakegw.Response{Status: status, Body: string(body)}
}

// recording is the runtime, remembering each step it was asked to run.
type recording struct {
	inner *runtime.Runner
	mu    sync.Mutex
	reqs  []runtime.Request
}

func (r *recording) Run(ctx context.Context, req runtime.Request) (runtime.Result, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	r.mu.Unlock()
	return r.inner.Run(ctx, req)
}

func (r *recording) Calls() []runtime.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runtime.Request(nil), r.reqs...)
}

// Reset forgets the steps recorded so far, as a new script of the fake did.
func (r *recording) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = nil
}

// current is the fixture of the test that is running. The tests of this
// package do not run in parallel.
var current *fixture

// calls returns the steps the runner was asked to run in this test.
func calls(t *testing.T) []runtime.Request {
	t.Helper()
	if current == nil || current.runner == nil {
		t.Fatal("calls: no fixture in this test")
	}
	return current.runner.Calls()
}

// fixture is a bare origin, the owner's checkout of it, another developer's
// checkout to change the origin with, a store, and an engine on top that runs
// against the fake gateway and the fake gh. Both fakes refuse every call until
// the test scripts them.
type fixture struct {
	t                    *testing.T
	origin, owner, other string
	store                *job.Store
	engine               *Engine
	runner               *recording
	gw                   *fakegw.Server
	out                  *bytes.Buffer
	// moved means that the base branch is not as it was in the template.
	moved bool
	// cfg is what config has read.
	cfg *config.Config
	// scripted is what the test last scripted the fake gateway with.
	scripted []fakegw.Rule
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	directGit(t)
	// Before hermetic, so that the Go build cache is where it always is.
	fakebin.Build(t)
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

	profile, ok := gateway.ProfileByName("litellm")
	if !ok {
		t.Fatal("no litellm profile")
	}
	f.gw = fakegw.New(t, profile)
	profile.Base = f.gw.URL
	f.runner = &recording{inner: runtime.NewRunner(profile, "test-key")}

	store, err := job.Open(filepath.Join(root, "state"), "repo")
	if err != nil {
		t.Fatal(err)
	}
	f.store = store
	f.out = &bytes.Buffer{}
	f.engine = &Engine{Store: store, Owner: ownerOf(f.owner, store), Runner: f.runner, Forge: forge.GH{}, Out: f.out}
	current = f
	return f
}

// ownerOf is the owner's checkout at dir, locked as the program locks it.
func ownerOf(dir string, store *job.Store) gitx.Owner {
	return gitx.Owner{Dir: dir, Lock: func(ctx context.Context) (func(), error) {
		return store.LockContext(ctx, "owner-repo")
	}}
}

// onOwnerLock has before run each time the owner's repository is about to be
// written to, with the owner's lock not yet taken. The owner's hooks run for
// a push only, so this is what a test hooks into the owner's fetches. If
// before fails, so does taking the lock. Call it before the engine runs.
func (f *fixture) onOwnerLock(before func(ctx context.Context) error) {
	f.t.Helper()
	lock := f.engine.Owner.Lock
	f.engine.Owner.Lock = func(ctx context.Context) (func(), error) {
		if err := before(ctx); err != nil {
			return nil, err
		}
		return lock(ctx)
	}
}

// jobFileIsDirectory is for onOwnerLock: it makes saving the job fail, as its
// file is gone, and a directory is there.
func (f *fixture) jobFileIsDirectory(id int) func(context.Context) error {
	file := f.path(id, "job.json")
	return func(context.Context) error {
		if fi, err := os.Stat(file); err == nil && fi.IsDir() {
			return nil
		}
		if err := os.Remove(file); err != nil {
			return err
		}
		return os.Mkdir(file, 0o700)
	}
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

// rules scripts the fake gateway. It starts a fresh record of its calls.
func (f *fixture) rules(list ...rule) {
	f.t.Helper()
	// The integrity check finds nothing, unless the test says otherwise. It
	// comes first, since another rule's text may be in its prompt.
	if !slices.ContainsFunc(list, func(r rule) bool { return r.Match == askedIntegrity }) {
		list = append([]rule{integrity(clean)}, list...)
	}
	out := make([]fakegw.Rule, len(list))
	for i, r := range list {
		out[i] = fakegwRule(r)
	}
	f.scripted = out
	f.gw.Script(out...)
	f.runner.Reset()
}

// script makes the fake gateway answer planner calls in order.
func (f *fixture) script(responses ...answer) {
	f.t.Helper()
	f.rules(rule{Match: "ROLE: planner", Responses: responses})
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

// planReady adds a job with the plan, as if Bob had written it.
func (f *fixture) planReady(md string) job.Job {
	f.t.Helper()
	j := f.add("retry downloads")
	writeFile(f.t, f.path(j.ID, "plan.md"), md)
	f.change(j.ID, func(j *job.Job) { j.Stage = job.PlanReady })
	return f.job(j.ID)
}

// running starts a bash process in a group of its own and records it in a
// job's PID file in proc's format, as a killed step of a factory leaves one
// behind. The next run has to reap it with killLeftovers. Only a writable
// step (a worker) runs bash, so only its steps can leave one.
func (f *fixture) running(id int, pidFile string) (ended func() bool) {
	f.t.Helper()
	cmd := exec.Command("bash", "-c", "sleep 60")
	cmd.Dir = f.store.Dir(id)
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
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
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

// planText is a valid plan without open questions.
func planText(title string) string {
	return "# " + title + `

## Goal
Downloads are retried.

## Out of scope
- none

## Gates
- ` + "`true`" + `: green at base, must pass

## Acceptance criteria
1. A failed download is retried.

## Proof
1. go test ./... -run TestRetry

## Steps
1. Retry a failed download.

## Unproven cloud behaviour
- none

## Gate files
- none

## Protected paths
- none

## Open questions
- none
`
}

// withQuestion is a plan whose open question has no answer.
func withQuestion(title string) string {
	return strings.Replace(planText(title), "## Open questions\n- none", "## Open questions\n- Q: How often?\n  A:", 1)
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

// glob lists the paths that match the pattern.
func glob(t *testing.T, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// arg is a request field under the name of the fake bob's flag, so that a
// test that asked for --max-turns 2 still reads so. "" is what the flag would
// be absent for.
func arg(c call, name string) string {
	switch name {
	case "--resume":
		if c.Resume {
			return "resume"
		}
		return ""
	case "--max-turns":
		return strconv.Itoa(c.MaxTurns)
	case "--disable-tool-groups":
		if c.ReadOnly {
			return "read-only"
		}
		return ""
	}
	return ""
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

// work is what a worker does in its clone: one commit of one file.
// The branch in the body keeps two jobs' commits apart when they are made in
// the same second, which an in-process worker can do; the subject stays
// "work", which tests check.
const work = "echo work >> work.txt && git add work.txt && git commit --quiet -m work -m \"$(git rev-parse --abbrev-ref HEAD)\""

// fromWorker is a script that reaches the job's directory as "..", made to
// reach it from a worker's clone, which is two directories below.
func fromWorker(script string) string { return strings.ReplaceAll(script, "../", "../../") }

// doTheWork is the instruction of the piece that the manager gives in every
// pass, unless a test scripts it otherwise.
const doTheWork = "Do the work."

// onePiece is the manager's next decision with one piece, doTheWork.
var onePiece = decision(nil, doTheWork)

// counting is the manager's next decision with one piece, doTheWork, that
// counts one failure for each of the red gates.
func counting(red ...string) answer {
	failures := map[string]int{}
	for _, gate := range red {
		failures[gate] = 1
	}
	return decision(failures, doTheWork)
}

// workers makes the fake gateway answer the workers in order, and the
// manager with onePiece every time.
func (f *fixture) workers(responses ...answer) {
	f.t.Helper()
	f.rules(manager(onePiece), rule{Match: "ROLE: worker", Responses: responses})
}

// checks replaces the gates of the base branch, and more of the config.
func (f *fixture) checks(list string, replace ...string) {
	f.t.Helper()
	text := strings.Replace(testConfig, `["true"]`, "["+list+"]", 1)
	f.upstream(".factory.yml", strings.NewReplacer(replace...).Replace(text))
	f.cfg = nil
}

// started adds a job whose plan is approved and whose first pass is about to
// start, with the manager's decision. As approval would, it holds the plan to
// the gates of the config on the base as it is now: see withConfigGates.
func (f *fixture) started(planMD string) *job.Handle {
	f.t.Helper()
	cfg := f.config()
	planMD = withConfigGates(f.t, planMD, cfg.Gates)
	j := f.planReady(planMD)
	h := f.acquire(j.ID)
	f.giveTask(j)
	h.Job.Stage, h.Job.Phase, h.Job.Pass, h.Job.PlanHash = job.Working, job.PhaseNext, 1, plan.Hash([]byte(planMD))
	h.Job.GatesBase = f.base()
	if err := h.Save(); err != nil {
		f.t.Fatal(err)
	}
	return h
}

// withConfigGates is planMD with a Gates section for gates, the config's. A
// gate that planMD has keeps its line. Any other is red at the base and must
// pass, which is what a test that sets the gates means: they hold the job, as
// all gates did before plans had a choice. They are not run on the base.
func withConfigGates(t *testing.T, planMD string, gates []string) string {
	t.Helper()
	p, err := plan.Parse(planMD)
	if err != nil || slices.Equal(planGates(p), gates) {
		return planMD
	}
	states := make([]plan.GateState, len(gates))
	kept := make([]plan.Gate, len(gates))
	for i, command := range gates {
		states[i], kept[i] = plan.GateState{Command: command}, plan.Gate{Command: command, RedAtBase: true, MustPass: true}
		for _, g := range p.Gates {
			if g.Command == command {
				states[i].Green, kept[i] = !g.RedAtBase, g
			}
		}
	}
	md, err := plan.ReplaceGates(planMD, plan.GatesSection(states, kept))
	if err != nil {
		t.Fatal(err)
	}
	return md
}

// holdGates holds the job's plan to the gates that the config has now, as an
// owner who approved them would: see withConfigGates. A plan that has them
// already is left as it is.
func (f *fixture) holdGates(h *job.Handle) {
	f.t.Helper()
	f.cfg = nil
	path := f.path(h.Job.ID, "plan.md")
	before := readFile(f.t, path)
	md := withConfigGates(f.t, before, f.config().Gates)
	if md == before {
		return
	}
	writeFile(f.t, path, md)
	f.set(h, func(j *job.Job) { j.PlanHash, j.GatesBase = hashOf(md), f.base() })
}

// base is the commit of the base branch at the origin.
func (f *fixture) base() string {
	f.t.Helper()
	if err := f.engine.Owner.Fetch(f.t.Context(), "main"); err != nil {
		f.t.Fatal(err)
	}
	commit, err := f.engine.Owner.BaseCommit(f.t.Context(), "main")
	if err != nil {
		f.t.Fatal(err)
	}
	return commit
}

// giveTask gives the job its task repository, as planning it would. Making
// one takes many git commands, so if the base branch is as it was in the
// template, it is copied.
func (f *fixture) giveTask(j job.Job) {
	f.t.Helper()
	dir := f.path(j.ID, "task")
	kept := filepath.Join(template.dir, fmt.Sprintf("task-%d", j.ID))
	if f.moved || !exists(kept) {
		if _, err := f.engine.taskRepo(f.t.Context(), j, f.config()); err != nil {
			f.t.Fatal(err)
		}
		if !f.moved {
			if err := os.CopyFS(kept, os.DirFS(dir)); err != nil {
				f.t.Fatal(err)
			}
		}
		return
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

// step runs the step of the job's stage, or of its phase, with the job as it
// was saved.
func (f *fixture) step(h *job.Handle) error {
	f.t.Helper()
	h.Job = f.job(h.Job.ID)
	if h.Job.Stage == job.Publishing {
		return f.engine.publishStep(f.t.Context(), h, f.config())
	}
	return f.engine.workingStep(f.t.Context(), h, f.config())
}

// maxSteps is how many steps steps takes to get to one place.
const maxSteps = 40

// steps runs steps that must succeed until the job gets to each place in
// turn: a stage, or a phase of the working stage. It takes one step at least
// for each.
func (f *fixture) steps(h *job.Handle, want ...any) job.Job {
	f.t.Helper()
	for _, place := range want {
		for n := 1; ; n++ {
			if err := f.step(h); err != nil {
				f.t.Fatalf("on the way to %v, step %d: %v", place, n, err)
			}
			got := f.job(h.Job.ID)
			if reached(got, place) {
				break
			}
			if n == maxSteps || got.Stage != job.Working && got.Stage != job.Publishing {
				f.t.Fatalf("on the way to %v: stage %s, phase %s, pass %d (%s)", place, got.Stage, got.Phase, got.Pass, got.StuckReason)
			}
		}
	}
	return f.job(h.Job.ID)
}

// until runs steps that must succeed until done says that the job is where it
// should be.
func (f *fixture) until(h *job.Handle, done func(job.Job) bool) job.Job {
	f.t.Helper()
	for n := 1; ; n++ {
		if err := f.step(h); err != nil {
			f.t.Fatalf("step %d: %v", n, err)
		}
		got := f.job(h.Job.ID)
		if done(got) {
			return got
		}
		if n == maxSteps || got.Stage != job.Working && got.Stage != job.Publishing {
			f.t.Fatalf("step %d: stage %s, phase %s, pass %d (%s)", n, got.Stage, got.Phase, got.Pass, got.StuckReason)
		}
	}
}

// reached tells whether the job is at place: a stage, or a phase of the
// working stage.
func reached(j job.Job, place any) bool {
	switch p := place.(type) {
	case job.Stage:
		return j.Stage == p
	case job.Phase:
		return j.Stage == job.Working && j.Phase == p
	}
	panic(fmt.Sprintf("not a place: %v", place))
}

// clone runs git in the task repository of job 1.
func (f *fixture) clone(args ...string) string {
	f.t.Helper()
	return git(f.t, f.path(1, "task"), args...)
}

func naming(path string) string {
	return strings.Replace(planText("T"), "## Protected paths\n- none", "## Protected paths\n- "+path+": the job is about it", 1)
}

// told is a worker's script that runs the git commands of the findings of a
// pass, as a worker is told to, and commits. <path> in them is path.
func (f *fixture) told(pass int, path string) string {
	f.t.Helper()
	var commands []string
	for line := range strings.Lines(readFile(f.t, f.path(1, fmt.Sprintf("passes/%d/findings.md", pass)))) {
		if command, ok := strings.CutPrefix(line, "    git "); ok {
			commands = append(commands, "git "+strings.ReplaceAll(strings.TrimSpace(command), "<path>", path))
		}
	}
	if len(commands) == 0 {
		f.t.Fatal("the findings name no command")
	}
	return strings.Join(commands, " && ") + " && git commit --quiet --allow-empty -m told"
}

// The final messages of reviewers.
const (
	pass    = "VERDICT: PASS\n\nNothing to change.\n"
	changes = "VERDICT: CHANGES\n\nwork.txt:1: it does not work\n"
)

// bobs makes the fake gateway answer calls of the workers and of reviewers,
// and the manager with onePiece. A reviewer that is not named passes
// everything.
func (f *fixture) bobs(workers []answer, reviewers map[string][]answer) {
	f.t.Helper()
	f.team([]answer{onePiece}, workers, reviewers)
}

// team is bobs with the manager's next decisions too.
func (f *fixture) team(decisions, workers []answer, reviewers map[string][]answer) {
	f.t.Helper()
	rules := []rule{manager(decisions...), {Match: "ROLE: worker", Responses: workers}}
	for _, name := range []string{"spec", "concurrency", "security"} {
		responses := reviewers[name]
		if responses == nil {
			responses = []answer{{Final: pass}}
		}
		rules = append(rules, rule{Match: "ROLE: reviewer " + name, Responses: responses})
	}
	f.rules(rules...)
}

// works is a worker that does its work each time.
var works = []answer{{Sh: work, Cost: 0.5}}

// callsTo are the steps of the runner in a role.
func callsTo(t *testing.T, role string) []runtime.Request {
	t.Helper()
	return slices.DeleteFunc(calls(t), func(c runtime.Request) bool { return !strings.HasPrefix(c.Prompt, "ROLE: "+role) })
}

func prURL(id int) string { return fmt.Sprintf("https://git.example.com/team/repo/pull/%d", 100+id) }

// forge makes the fake gh answer as GitHub does for the first four jobs: the
// first list of a job's PRs is empty, and later ones have its PR.
func (f *fixture) forge() {
	f.t.Helper()
	rules := []fakebin.GHRule{{Match: "auth status"}}
	for id := 1; id <= 4; id++ {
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

// reviewingJob is a job that has passed its gates, in pass 1.
func (f *fixture) reviewingJob() *job.Handle {
	f.t.Helper()
	return f.jobThrough(job.PhaseReview)
}

// publishingJob is a job that has passed its gates and its reviews, in pass 1.
func (f *fixture) publishingJob() *job.Handle {
	f.t.Helper()
	return f.jobThrough(job.PhaseReview, job.Publishing)
}

// jobThrough is a job that has been to these places: see steps. Getting it
// there takes many git commands, so if the base branch is as it was in the
// template, it is copied. This test's fake gateway gets no calls for it.
func (f *fixture) jobThrough(places ...any) *job.Handle {
	f.t.Helper()
	get := func() *job.Handle {
		h := f.started(planText("T"))
		f.steps(h, places...)
		return h
	}
	if f.moved {
		return get()
	}
	const here = "@JOB@"
	dir, results := f.store.Dir(1), "passes/1/gates/checks.json"
	kept := filepath.Join(template.dir, fmt.Sprintf("job-%v", places[len(places)-1]))
	if !exists(kept) {
		scripted := f.scripted
		f.bobs(works, nil)
		h := get()
		h.Release()
		// Building the job is not part of this test: it leaves no steps in
		// the record, and the test's own script as it was before.
		f.gw.Script(scripted...)
		f.runner.Reset()
		f.scripted = scripted
		if err := os.CopyFS(kept, os.DirFS(dir)); err != nil {
			f.t.Fatal(err)
		}
		// A worker's clone borrows the objects of the task repository of this
		// test, which is gone in the next.
		if err := os.RemoveAll(filepath.Join(kept, "workers")); err != nil {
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
	h := f.started(planText("T"))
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

func hashOf(planMD string) string { return plan.Hash([]byte(planMD)) }

// withGates is planText("T") with these lines as its Gates section.
func withGates(lines ...string) string {
	return strings.Replace(planText("T"), "## Gates\n- `true`: green at base, must pass\n", "## Gates\n"+strings.Join(lines, "\n")+"\n", 1)
}

// withGateFiles is planMD with these entries as its Gate files section.
func withGateFiles(planMD string, files ...string) string {
	return strings.Replace(planMD, "## Gate files\n- none\n", "## Gate files\n- "+strings.Join(files, "\n- ")+"\n", 1)
}

// outcomesOf reads the outcomes of a pass's gates.
func outcomesOf(t *testing.T, f *fixture, pass int) []check.Outcome {
	t.Helper()
	var outcomes []check.Outcome
	if err := json.Unmarshal([]byte(readFile(t, f.path(1, fmt.Sprintf("passes/%d/gates/checks.json", pass)))), &outcomes); err != nil {
		t.Fatal(err)
	}
	return outcomes
}
