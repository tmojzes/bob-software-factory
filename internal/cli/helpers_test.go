package cli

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
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/fakegw"
	"github.com/tmojzes/bob-software-factory/internal/gateway"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

func TestMain(m *testing.M) { os.Exit(fakebin.Run(m)) }

const (
	testConfig = `base: main
gates: ["true"]
gateway: { profile: litellm }
models: { manager: reviewer-model, worker: builder-model, reviewer: reviewer-model }
auto-publish: true
limits: { tasks: 1, step-timeout: 60s }
`
	testKey = "test-key-0123456789"
	// originURL is what the owner's checkout calls the origin.
	originURL = "https://git.example.com/team/repo.git"
	// work is what a worker does in its clone.
	// The branch in the body keeps two jobs' commits apart when they are made
	// in the same second, which an in-process worker can do; the subject
	// stays "work".
	work = "echo work >> work.txt && git add work.txt && git commit --quiet -m work -m \"$(git rev-parse --abbrev-ref HEAD)\""
	pass = "VERDICT: PASS\n\nNothing to change.\n"
)

// fixture is a bare origin, the owner's checkout of it, and where the factory
// keeps its jobs. The test runs in the checkout. The fakes of bob and gh
// refuse every call until the test scripts them.
type fixture struct {
	t                    *testing.T
	origin, owner, state string
	gw                   *fakegw.Server
	// gates is the Gates section of the plans that bobs writes, for the
	// gates of the config, or "" for the one gate `true`.
	gates string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	// Before hermetic, so that the Go build cache is where it always is.
	fakebin.Build(t)
	fakebin.GHScript(t, nil)
	hermetic(t)
	profile, ok := gateway.ProfileByName("litellm")
	if !ok {
		t.Fatal("no litellm profile")
	}
	f := &fixture{t: t, gw: fakegw.New(t, profile)}
	// The config names the litellm profile, which has no base of its own; the
	// program reads that from the environment.
	t.Setenv("BOB_GATEWAY_URL", f.gw.URL)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.origin, f.owner, f.state = filepath.Join(root, "origin.git"), filepath.Join(root, "owner"), filepath.Join(root, "state")
	t.Setenv("XDG_STATE_HOME", f.state)
	git(t, root, "init", "--quiet", "--bare", f.origin)
	git(t, root, "clone", "--quiet", f.origin, f.owner)
	f.upstream(map[string]string{".factory.yml": testConfig, "Taskfile.yml": "version: '3'\ntasks: {}\n", "go.mod": "module example.com/repo\n\ngo 1.26\n"})
	git(t, f.owner, "config", "remote.origin.url", originURL)
	git(t, f.owner, "config", "url."+f.origin+".insteadOf", originURL)
	t.Chdir(f.owner)
	return f
}

// upstream commits files to the main branch, here and at the origin.
func (f *fixture) upstream(files map[string]string) {
	f.t.Helper()
	for name, content := range files {
		writeFile(f.t, filepath.Join(f.owner, name), content)
		git(f.t, f.owner, "add", "--", name)
	}
	git(f.t, f.owner, "commit", "--quiet", "-m", "change")
	git(f.t, f.owner, "push", "--quiet", "origin", "HEAD:main")
}

var gitExecPath = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("git", "--exec-path").Output()
	return strings.TrimSpace(string(out)), err
})

// hermetic keeps the developer's git configuration and key out of the test.
func hermetic(t *testing.T) {
	t.Helper()
	// The git on PATH may be a wrapper that takes long to start.
	execPath, err := gitExecPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", execPath+string(os.PathListSeparator)+os.Getenv("PATH"))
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
		"BOB_API_KEY", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_ASKPASS", "SSH_ASKPASS",
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_DEFAULT_REF_FORMAT",
	} {
		t.Setenv(name, "") // restores the variable after the test
		_ = os.Unsetenv(name)
	}
}

// result is how a command ended.
type result struct {
	code           int
	stdout, stderr string
}

func (r result) String() string {
	return fmt.Sprintf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
}

// factory runs a command.
func (f *fixture) factory(args ...string) result {
	f.t.Helper()
	return runMain(f.t.Context(), args...)
}

func runMain(ctx context.Context, args ...string) result {
	var stdout, stderr bytes.Buffer
	code := Main(ctx, args, &stdout, &stderr)
	return result{code, stdout.String(), stderr.String()}
}

// want fails the test unless a command ends with this exit code.
func (f *fixture) want(code int, args ...string) result {
	f.t.Helper()
	r := f.factory(args...)
	if r.code != code {
		f.t.Fatalf("factory %q: want exit code %d, got %v", args, code, r)
	}
	return r
}

// oneLine fails the test unless the text is one line that has all of these.
func oneLineWith(t *testing.T, text string, want ...string) {
	t.Helper()
	if strings.Count(text, "\n") != 1 || !strings.HasSuffix(text, "\n") {
		t.Errorf("not one line: %q", text)
	}
	contains(t, text, want...)
}

func contains(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("no %q in:\n%s", w, text)
		}
	}
}

func (f *fixture) store() *job.Store {
	f.t.Helper()
	id, err := gitx.Owner{Dir: f.owner}.RepoID(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	store, err := job.Open(filepath.Join(f.state, "factory"), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return store
}

// localDir is where the owner's own config for the repo is.
func (f *fixture) localDir() string {
	f.t.Helper()
	id, err := gitx.Owner{Dir: f.owner}.RepoID(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "factory", id)
}

func (f *fixture) job(id int) job.Job {
	f.t.Helper()
	j, err := f.store().Get(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

// path is a path in a job's directory.
func (f *fixture) path(id int, name string) string {
	f.t.Helper()
	return filepath.Join(f.store().Dir(id), name)
}

// add adds a job as it would be in a stage, with a plan that was approved.
func (f *fixture) add(feature string, stage job.Stage, edit ...func(*job.Job)) job.Job {
	f.t.Helper()
	store := f.store()
	j, err := store.Add(feature)
	if err != nil {
		f.t.Fatal(err)
	}
	h, err := store.Acquire(j.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	h.Job.Stage = stage
	if stage != job.Queued {
		writeFile(f.t, f.path(j.ID, "plan.md"), planText(feature))
		h.Job.PlanHash = plan.Hash([]byte(planText(feature)))
	}
	for _, e := range edit {
		e(&h.Job)
	}
	if err := h.Save(); err != nil {
		f.t.Fatal(err)
	}
	return h.Job
}

// tokenScale turns the old Bobcoin figures that the tests speak in into the
// tokens the runtime counts.
const tokenScale = 1000

// tokens is n old cost units in tokens.
func tokens(n float64) int64 { return int64(math.Round(n * tokenScale)) }

// answer is one answer a step was scripted to get, in the shape the fake bob
// used: Sh is a shell script that runs as a bash tool call, and Cost is
// scaled to the tokens the answer reports.
type answer struct {
	Sh, Final string
	Cost      float64
	Sleep     time.Duration
	Delay     time.Duration
	Stderr    string
	Exit      int
	NoResult  bool
	Status    string
}

// rule answers the steps whose prompt contains Match, with its answers in
// order; the last one repeats.
type rule struct {
	Match     string
	Responses []answer
}

// rules scripts the fake gateway. It starts a fresh record of its calls.
func (f *fixture) rules(list ...rule) {
	f.t.Helper()
	out := make([]fakegw.Rule, len(list))
	for i, r := range list {
		out[i] = fakegwRule(r)
	}
	f.gw.Script(out...)
}

// script makes the fake gateway answer planner calls in order.
func (f *fixture) script(responses ...answer) {
	f.t.Helper()
	f.rules(rule{Match: "ROLE: planner", Responses: responses})
}

func fakegwRule(r rule) fakegw.Rule {
	out := fakegw.Rule{Match: r.Match}
	last := 0
	for i, a := range r.Responses {
		if i == len(r.Responses)-1 {
			last = len(out.Responses)
		}
		out.Responses = append(out.Responses, fakegwAnswers(a)...)
	}
	if len(r.Responses) > 0 {
		out.RepeatFrom = &last
	}
	return out
}

// fakegwAnswers maps one scripted answer to the gateway requests it takes: a
// step that calls a tool is one request, and its final text another.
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
			out = append(out, bashCall("true", tok))
		}
		return append(out, failureResponse(a.Stderr))
	}
	cmd := sleepCommand(a.Sh, a.Sleep)
	switch {
	case a.Sleep > 0 && a.Final == "":
		return []fakegw.Response{bashCall(cmd, 0)}
	case cmd != "":
		return []fakegw.Response{bashCall(cmd, 0), {Final: a.Final, PromptTokens: tok}}
	default:
		return []fakegw.Response{{Final: a.Final, PromptTokens: tok}}
	}
}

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

func bashCall(command string, tok int64) fakegw.Response {
	args, _ := json.Marshal(map[string]string{"command": command})
	return fakegw.Response{
		ToolCalls:    []fakegw.ToolCall{{ID: "call_1", Name: "bash", Arguments: string(args)}},
		PromptTokens: tok,
	}
}

func failureResponse(stderr string) fakegw.Response {
	status := 400
	if strings.Contains(stderr, "API key") || stderr == "key rejected" {
		status = 401
	}
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": "scripted failure", "type": "fakegw_error"},
	})
	return fakegw.Response{Status: status, Body: string(body)}
}

// bobs makes the fake gateway write plans, build and pass every review.
func (f *fixture) bobs(workers ...answer) {
	f.t.Helper()
	f.team([]answer{onePiece}, workers...)
}

// onePiece is the manager's decision of a pass with one piece.
var onePiece = answer{Final: `{"failures": {}, "pieces": [{"instruction": "Do the work.", "area": "."}]}`}

// team is bobs with the manager's decisions too.
func (f *fixture) team(decisions []answer, workers ...answer) {
	f.t.Helper()
	f.teamCounting("", decisions, workers...)
}

// bobsCounting is bobs, with a manager that counts one failure of gate in
// each decision that it is red for.
func (f *fixture) bobsCounting(gate string, workers ...answer) {
	f.t.Helper()
	f.teamCounting(gate, []answer{onePiece}, workers...)
}

// teamCounting is team, with a manager that counts one failure of gate in
// each decision that it is red for, if gate is not "".
func (f *fixture) teamCounting(gate string, decisions []answer, workers ...answer) {
	f.t.Helper()
	if workers == nil {
		workers = []answer{{Sh: work, Cost: 0.5}}
	}
	rules := []rule{
		{Match: "ROLE: planner", Responses: []answer{{Final: f.plan("retry downloads"), Cost: 0.25}}},
		// The manager's integrity check finds nothing.
		{Match: "What you decide: the problems in the change that the gates do not show", Responses: []answer{{Final: `{"findings": []}`}}},
	}
	if gate != "" {
		key, err := json.Marshal(gate)
		if err != nil {
			f.t.Fatal(err)
		}
		// Only a decision with a red gate is asked for a count.
		rules = append(rules, rule{Match: "Give every one of them a count of at least 1", Responses: []answer{
			{Final: `{"failures": {` + string(key) + `: 1}, "pieces": [{"instruction": "Do the work.", "area": "."}]}`}}})
	}
	f.rules(append(rules,
		rule{Match: "What you decide: the work of this pass", Responses: decisions},
		rule{Match: "ROLE: worker", Responses: workers},
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)...)
}

// bobCalls are the requests the fake gateway answered.
func (f *fixture) bobCalls() []fakegw.Call { return f.gw.Calls() }

func prURL(id int) string { return fmt.Sprintf("https://git.example.com/team/repo/pull/%d", 100+id) }

// forge makes the fake gh answer as GitHub does for the first three jobs, none
// of which has a PR yet. Their PRs are in this state afterwards.
func (f *fixture) forge(state string) {
	f.t.Helper()
	rules := []fakebin.GHRule{{Match: "auth status"}}
	for id := 1; id <= 3; id++ {
		branch := fmt.Sprintf("factory/%d-", id)
		rules = append(rules,
			fakebin.GHRule{Match: "pr list --head " + branch, Responses: []fakebin.GHResponse{{Stdout: "[]"}}},
			fakebin.GHRule{Match: "--head " + branch, Responses: []fakebin.GHResponse{{Stdout: prURL(id) + "\n"}}},
			fakebin.GHRule{Match: "pr view " + prURL(id) + " --json state", Responses: []fakebin.GHResponse{{Stdout: `{"state":"` + state + `"}`}}})
	}
	fakebin.GHScript(f.t, rules)
}

// created are the branches that PRs were opened for.
func created(t *testing.T) (branches []string) {
	t.Helper()
	for _, c := range fakebin.GHCalls(t) {
		if i := slices.Index(c.Args, "--head"); i >= 0 && slices.Contains(c.Args, "create") {
			branches = append(branches, c.Args[i+1])
		}
	}
	return branches
}

// pushed are the branches of jobs at the origin.
func (f *fixture) pushed() []string {
	f.t.Helper()
	return strings.Fields(git(f.t, f.origin, "for-each-ref", "--format=%(refname:short)", "refs/heads/factory/"))
}

// waitFor returns the content of a file once it is a whole line.
func waitFor(t *testing.T, path string) string {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil && bytes.HasSuffix(b, []byte("\n")) {
			return strings.TrimSpace(string(b))
		}
	}
	t.Fatalf("%s was never written", path)
	return ""
}

// plan is the plan that bobs writes.
func (f *fixture) plan(title string) string {
	if f.gates == "" {
		return planText(title)
	}
	return strings.Replace(planText(title), "- `true`: green at base, must pass", f.gates, 1)
}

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
