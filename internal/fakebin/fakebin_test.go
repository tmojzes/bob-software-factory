package fakebin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeRun is what one run of the fake bob printed.
type fakeRun struct {
	events []map[string]any
	stderr string
	exit   int
}

// finalText is what docs/bob-probe.md says the final text is: the assistant
// fragments that are not reasoning and come after the last tool or user event.
func (r fakeRun) finalText() string {
	var b strings.Builder
	for _, e := range r.events {
		switch {
		case e["type"] == "tool_use" || e["type"] == "tool_result" || e["role"] == "user":
			b.Reset()
		case e["type"] == "message" && e["isReasoning"] != true:
			b.WriteString(e["content"].(string))
		}
	}
	return b.String()
}

func (r fakeRun) result(t testing.TB) map[string]any {
	t.Helper()
	last := r.events[len(r.events)-1]
	if last["type"] != "result" {
		t.Fatalf("last event is %v, not a result", last["type"])
	}
	return last["stats"].(map[string]any)
}

var commonArgs = []string{"run", "--format", "stream-json", "--trust", "--command-security", "--max-cost", "5"}

func runBob(t testing.TB, dir, prompt string, extra ...string) fakeRun {
	t.Helper()
	cmd := exec.Command("bob", append(slices.Clone(commonArgs), extra...)...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	run := fakeRun{stderr: stderr.String()}
	if exit, ok := err.(*exec.ExitError); ok {
		run.exit = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(stdout.String()) {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		run.events = append(run.events, e)
	}
	return run
}

func TestFakeBobScripts(t *testing.T) {
	Build(t)
	Script(t, []Rule{
		{Match: "ROLE: a", Responses: []Response{{Final: "a1"}, {Final: "a2"}}},
		{Match: "ROLE: b", Responses: []Response{{Final: "b1"}}},
	})
	dir := t.TempDir()

	var got []string
	for _, prompt := range []string{"ROLE: a", "ROLE: b", "ROLE: a", "ROLE: a", "ROLE: b"} {
		got = append(got, runBob(t, dir, prompt).finalText())
	}
	// Rules count separately, and the last response repeats.
	if want := []string{"a1", "b1", "a2", "a2", "b1"}; !slices.Equal(got, want) {
		t.Errorf("finals = %v, want %v", got, want)
	}
}

func TestFakeBobCountsAcrossConcurrentProcesses(t *testing.T) {
	Build(t)
	const n = 4
	var responses []Response
	for i := range n {
		responses = append(responses, Response{Final: fmt.Sprintf("a%d", i)})
	}
	Script(t, []Rule{
		{Match: "ROLE: a", Responses: responses},
		{Match: "ROLE: b", Responses: responses},
	})
	dir := t.TempDir()

	finals := make([]string, 2*n)
	var wg sync.WaitGroup
	for i := range 2 * n {
		wg.Go(func() {
			prompt := "ROLE: a"
			if i%2 == 1 {
				prompt = "ROLE: b"
			}
			finals[i] = runBob(t, dir, prompt).finalText()
		})
	}
	wg.Wait()

	// Each rule handed out each of its responses exactly once.
	want := []string{"a0", "a1", "a2", "a3", "a0", "a1", "a2", "a3"}
	slices.Sort(finals)
	slices.Sort(want)
	if !slices.Equal(finals, want) {
		t.Errorf("finals = %v, want %v", finals, want)
	}
}

func TestFakeBobRecordsCalls(t *testing.T) {
	Build(t)
	Script(t, []Rule{{Match: "x"}})
	dir := t.TempDir()
	runBob(t, dir, "first x")
	runBob(t, dir, "second x", "--max-turns", "7")

	calls := Calls(t)
	if len(calls) != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	if calls[0].Prompt != "first x" || calls[1].Prompt != "second x" {
		t.Errorf("prompts = %q, %q", calls[0].Prompt, calls[1].Prompt)
	}
	if want := append(slices.Clone(commonArgs), "--max-turns", "7"); !slices.Equal(calls[1].Args, want) {
		t.Errorf("args = %v, want %v", calls[1].Args, want)
	}
	if got, want := evalDir(t, calls[0].Dir), evalDir(t, dir); got != want {
		t.Errorf("dir = %s, want %s", got, want)
	}
}

func writeFile(t testing.TB, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t testing.TB, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func evalDir(t testing.TB, dir string) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// recorder is a testing.TB that keeps the errors instead of failing.
type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func TestFakeBobFailsWithoutMatchingRule(t *testing.T) {
	Build(t)
	var rec *recorder
	t.Run("the test that scripts the fake", func(t *testing.T) {
		rec = &recorder{TB: t}
		Script(rec, []Rule{{Match: "ROLE: a"}})
		run := runBob(t, t.TempDir(), "ROLE: nobody\nsecond line")
		if run.exit != 99 || !strings.Contains(run.stderr, "no rule matches") || len(run.events) != 0 {
			t.Errorf("exit %d, stderr %q, events %v", run.exit, run.stderr, run.events)
		}
		// The call is still recorded, so a test can see what was asked.
		if calls := Calls(t); len(calls) != 1 || calls[0].Prompt != "ROLE: nobody\nsecond line" {
			t.Errorf("calls = %+v", calls)
		}
		// A test may script the fake again; the first script still counts.
		Script(rec, []Rule{{Match: ""}})
		runBob(t, t.TempDir(), "ROLE: a")
	})
	// A test that expects Bob to fail must not pass because of this call.
	if len(rec.errors) != 1 || !strings.Contains(rec.errors[0], "ROLE: nobody") {
		t.Errorf("errors of the test = %q", rec.errors)
	}
}

func TestScriptAcceptsMatchingCalls(t *testing.T) {
	Build(t)
	var rec *recorder
	t.Run("the test that scripts the fakes", func(t *testing.T) {
		rec = &recorder{TB: t}
		Script(rec, []Rule{{Match: "ROLE: a", Responses: []Response{{Exit: 1}}}})
		GHScript(rec, []GHRule{{Match: "pr", Responses: []GHResponse{{Exit: 1}}}})
		runBob(t, t.TempDir(), "ROLE: a")
		runGH(t, t.TempDir(), "", factoryEnvironment, "pr", "list")
	})
	if len(rec.errors) != 0 {
		t.Errorf("errors of the test = %q", rec.errors)
	}
}

func TestFakeBobFailsLoudlyOnBadInput(t *testing.T) {
	Build(t)
	Script(t, []Rule{{Match: ""}})
	for name, args := range map[string][]string{
		"unknown flag":       append(slices.Clone(commonArgs), "--surprise"),
		"no max cost":        {"run", "--format", "stream-json", "--trust", "--command-security"},
		"no trust":           {"run", "--format", "stream-json", "--command-security", "--max-cost", "1"},
		"wrong subcommand":   {"chat"},
		"flag without value": append(slices.Clone(commonArgs), "--resume"),
	} {
		cmd := exec.Command("bob", args...)
		cmd.Stdin = strings.NewReader("hello")
		out, err := cmd.CombinedOutput()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 99 {
			t.Errorf("%s: err = %v, output %q", name, err, out)
		}
	}
}

func TestFakeBobRejectsMisspeltScript(t *testing.T) {
	Build(t)
	Script(t, nil)
	// A field that only one side knows is a bug in the fakes.
	b := []byte(`[{"Match":"","Responses":[{"Fnal":"typo"}]}]`)
	script := filepath.Join(t.TempDir(), "s.json")
	writeFile(t, script, b)
	t.Setenv(envScript, script)
	run := runBob(t, t.TempDir(), "hi")
	if run.exit != 99 || !strings.Contains(run.stderr, "Fnal") {
		t.Errorf("exit %d, stderr %q", run.exit, run.stderr)
	}
}

func TestFakeBobEvents(t *testing.T) {
	Build(t)
	Script(t, []Rule{{Match: "x", Responses: []Response{{
		Final: "VERDICT: PASS", Cost: 0.25, Stderr: "warn\n", Exit: 3,
		ErrorEvent: "limit reached", Status: "success",
	}}}})
	run := runBob(t, t.TempDir(), "x")

	if run.exit != 3 || run.stderr != "warn\n" {
		t.Errorf("exit %d, stderr %q", run.exit, run.stderr)
	}
	if got := run.finalText(); got != "VERDICT: PASS" {
		t.Errorf("final = %q", got)
	}
	var types []string
	var reasoning, fragments int
	for _, e := range run.events {
		types = append(types, e["type"].(string))
		if e["type"] == "message" && e["role"] == "assistant" {
			fragments++
			if e["isReasoning"] == true {
				reasoning++
			}
		}
	}
	if reasoning == 0 || fragments-reasoning < 3 {
		t.Errorf("want reasoning and several assistant fragments, got %d of %d", reasoning, fragments)
	}
	n := len(types)
	if types[0] != "message" || types[n-2] != "error" || types[n-1] != "result" {
		t.Errorf("event types = %v", types)
	}
	stats := run.result(t)
	if stats["session_costs"] != 0.25 || stats["max_cost"] != 5.0 || stats["task_id"] == "" {
		t.Errorf("stats = %v", stats)
	}
	errEvent := run.events[n-2]
	if errEvent["severity"] != "error" || errEvent["message"] != "limit reached" {
		t.Errorf("error event = %v", errEvent)
	}
}

func TestFakeBobNoResult(t *testing.T) {
	Build(t)
	Script(t, []Rule{{Match: "x", Responses: []Response{{Final: "done", NoResult: true}}}})
	run := runBob(t, t.TempDir(), "x")
	for _, e := range run.events {
		if e["type"] == "result" {
			t.Fatalf("got a result: %v", e)
		}
	}
}

func TestFakeBobResumeReplaysUserMessagesWithCumulativeCost(t *testing.T) {
	Build(t)
	Script(t, []Rule{
		{Match: "remember", Responses: []Response{{Final: "ok", Cost: 0.04}}},
		{Match: "what was", Responses: []Response{{Final: "heron", Cost: 0.05}}},
	})
	dir := t.TempDir()
	first := runBob(t, dir, "remember heron")
	id := first.result(t)["task_id"].(string)

	second := runBob(t, dir, "what was it", "--resume", id)
	if second.exit != 0 || second.finalText() != "heron" {
		t.Fatalf("exit %d, final %q, stderr %q", second.exit, second.finalText(), second.stderr)
	}
	var users []string
	for _, e := range second.events {
		if e["type"] == "message" && e["role"] == "user" {
			users = append(users, e["content"].(string))
		}
	}
	if want := []string{"remember heron", "what was it"}; !slices.Equal(users, want) {
		t.Errorf("user messages = %q, want %q", users, want)
	}
	stats := second.result(t)
	if stats["task_id"] != id {
		t.Errorf("task id changed: %v", stats["task_id"])
	}
	if got := stats["session_costs"].(float64); got < 0.0899 || got > 0.0901 {
		t.Errorf("session_costs = %v, want 0.09 (cumulative)", got)
	}
}

func TestFakeBobResumeUnknownTask(t *testing.T) {
	Build(t)
	Script(t, []Rule{{Match: ""}})
	run := runBob(t, t.TempDir(), "x", "--resume", "no-such-task")
	if run.exit != 1 || !strings.Contains(run.stderr, "no-such-task") {
		t.Errorf("exit %d, stderr %q", run.exit, run.stderr)
	}
}

func TestFakeBobSh(t *testing.T) {
	Build(t)
	Script(t, []Rule{
		{Match: "write", Responses: []Response{{Sh: "echo hi > made.txt; echo printed"}}},
		{Match: "fail", Responses: []Response{{Sh: "echo oops; exit 4"}}},
	})
	dir := t.TempDir()

	run := runBob(t, dir, "write")
	if got := readFile(t, filepath.Join(dir, "made.txt")); got != "hi\n" {
		t.Errorf("made.txt = %q", got)
	}
	var output any
	for _, e := range run.events {
		if e["type"] == "tool_result" {
			output = e["output"]
		}
	}
	if output != "printed\n" {
		t.Errorf("tool output = %q", output)
	}

	run = runBob(t, dir, "fail")
	if run.exit != 99 || !strings.Contains(run.stderr, "oops") {
		t.Errorf("exit %d, stderr %q", run.exit, run.stderr)
	}
}

func TestMain(m *testing.M) { os.Exit(Run(m)) }

// resolvesInside fails the test unless the bob that PATH finds is the fake
// in dir.
func resolvesInside(t testing.TB, dir string) {
	t.Helper()
	found, err := exec.LookPath("bob")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := evalDir(t, filepath.Dir(found)), evalDir(t, dir); got != want {
		t.Fatalf("bob resolves to %s, want the fake in %s", found, dir)
	}
}

func TestBuildDoesNotDependOnHome(t *testing.T) {
	var first string
	t.Run("first test points HOME and the caches elsewhere", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		first = Build(t)
		resolvesInside(t, first)
	})
	// HOME is back, and the temporary directory the first test used is gone.
	second := Build(t)
	if second != first {
		t.Errorf("Build gave %s, then %s", first, second)
	}
	resolvesInside(t, second)
}

func TestBuildRebuildsWhatWentMissing(t *testing.T) {
	dir := Build(t)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if again := Build(t); again != dir {
		t.Fatalf("Build gave %s, then %s", dir, again)
	}
	resolvesInside(t, dir)
	// Not just present: it must run.
	Script(t, []Rule{{Match: "x", Responses: []Response{{Final: "rebuilt"}}}})
	if got := runBob(t, t.TempDir(), "x").finalText(); got != "rebuilt" {
		t.Errorf("final = %q", got)
	}

	if err := os.Remove(filepath.Join(dir, "bob")); err != nil {
		t.Fatal(err)
	}
	Build(t)
	resolvesInside(t, dir)
}

func TestBuildIsNotShadowedByAnotherBob(t *testing.T) {
	decoys := t.TempDir()
	writeFile(t, filepath.Join(decoys, "bob"), []byte("#!/bin/sh\nexit 0\n"))
	if err := os.Chmod(filepath.Join(decoys, "bob"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", decoys)
	resolvesInside(t, Build(t))
}

func TestVerifyNamesWhatIsWrong(t *testing.T) {
	dir := Build(t)
	if err := verify(dir, []string{"bob"}); err != nil {
		t.Fatalf("verify of the built fakes: %v", err)
	}
	if err := verify(t.TempDir(), []string{"bob"}); err == nil {
		t.Error("an empty directory passed")
	}
	if err := verify(dir, []string{"bob", "gh", "nosuchfake"}); err == nil || !strings.Contains(err.Error(), "nosuchfake") {
		t.Errorf("a missing program passed: %v", err)
	}
	// PATH that does not lead to the fakes first.
	t.Setenv("PATH", t.TempDir())
	if err := verify(dir, []string{"bob"}); err == nil {
		t.Error("PATH without the fakes passed")
	}
	other := t.TempDir()
	writeFile(t, filepath.Join(other, "bob"), []byte("#!/bin/sh\n"))
	if err := os.Chmod(filepath.Join(other, "bob"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", other+string(os.PathListSeparator)+dir)
	if err := verify(dir, []string{"bob"}); err == nil {
		t.Error("a bob earlier on PATH passed")
	}
}
