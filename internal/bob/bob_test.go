package bob

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/proc"
)

func TestMain(m *testing.M) { os.Exit(fakebin.Run(m)) }

// everything is a rule that answers every prompt with the responses.
func everything(responses ...fakebin.Response) []fakebin.Rule {
	return []fakebin.Rule{{Match: "", Responses: responses}}
}

// setup puts the fake bob on PATH and scripts it.
func setup(t *testing.T, rules []fakebin.Rule) {
	t.Helper()
	fakebin.Build(t)
	fakebin.Script(t, rules)
}

func request(t *testing.T) Request {
	t.Helper()
	return Request{Dir: t.TempDir(), Prompt: "ROLE: tester", MaxCost: 5, MaxTurns: 200, Timeout: time.Minute}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestArgs(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "ok"}))
	req := request(t)
	req.Prompt = "ROLE: tester\nbuild it"
	if _, err := (Runner{}).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	req.ReadOnly = true
	if _, err := (Runner{}).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	calls := fakebin.Calls(t)
	if len(calls) != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	base := []string{"run", "--format", "stream-json", "--trust", "--command-security", "--max-cost", "5", "--max-turns", "200"}
	if !slices.Equal(calls[0].Args, base) {
		t.Errorf("args = %v, want %v", calls[0].Args, base)
	}
	readOnly := append(slices.Clone(base), "--disable-tool-groups", "edit,execute,mcp,browser,subagent,subtask,mode")
	if !slices.Equal(calls[1].Args, readOnly) {
		t.Errorf("read-only args = %v, want %v", calls[1].Args, readOnly)
	}
	if calls[0].Prompt != req.Prompt {
		t.Errorf("prompt on stdin = %q, want %q", calls[0].Prompt, req.Prompt)
	}
	want, _ := filepath.EvalSymlinks(req.Dir)
	if got, _ := filepath.EvalSymlinks(calls[0].Dir); got != want {
		t.Errorf("working directory = %s, want %s", got, want)
	}
}

func TestResumeArg(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "ok"}))
	req := request(t)
	first, err := (Runner{}).Run(context.Background(), req)
	if err != nil || first.TaskID == "" {
		t.Fatalf("first run: %+v, %v", first, err)
	}
	req.Resume = first.TaskID
	second, err := (Runner{}).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if second.TaskID != first.TaskID {
		t.Errorf("task id = %q, want %q", second.TaskID, first.TaskID)
	}
	args := fakebin.Calls(t)[1].Args
	if i := slices.Index(args, "--resume"); i < 0 || args[i+1] != first.TaskID {
		t.Errorf("args = %v, want --resume %s", args, first.TaskID)
	}
}

func TestFinalText(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "VERDICT: PASS", Cost: 0.04}))
	req := request(t)
	res, err := (Runner{}).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// The fake streams reasoning, text before a tool call and the answer in
	// fragments; only the answer is final.
	if res.Final != "VERDICT: PASS" {
		t.Errorf("Final = %q", res.Final)
	}
	if res.TaskID == "" || !near(res.Cost, 0.04) {
		t.Errorf("result = %+v", res)
	}

	// A resumed task replays the user messages of the earlier runs first.
	req.Resume = res.TaskID
	res, err = (Runner{}).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Final != "VERDICT: PASS" {
		t.Errorf("Final after resume = %q", res.Final)
	}
}

func TestParseFinalText(t *testing.T) {
	p := parseEvents(lines(
		`{"type":"message","role":"user","content":"earlier prompt"}`,
		`{"type":"message","role":"assistant","content":"text before the tool"}`,
		`{"type":"tool_use","tool_name":"execute_command","tool_id":"t1","parameters":{"command":"ls"}}`,
		`{"type":"tool_result","tool_id":"t1","status":"success","output":"a.txt"}`,
		`{"type":"message","isReasoning":true,"role":"assistant","content":"Hmm"}`,
		`{"type":"message","role":"assistant","content":"VER"}`,
		`{"type":"message","isReasoning":true,"role":"assistant","content":"more"}`,
		`{"type":"message","role":"assistant","content":"DICT: PAS"}`,
		`{"type":"message","role":"assistant","content":"S"}`,
		`{"type":"result","status":"success","stats":{"task_id":"abc","session_costs":0.25}}`,
	))
	if p.final != "VERDICT: PASS" || p.taskID != "abc" || p.session != 0.25 || !p.haveResult {
		t.Errorf("parsed = %+v", p)
	}
}

func TestNonJSONLinesIgnored(t *testing.T) {
	p := parseEvents(lines(
		`Bob Shell 2.1.0`,
		`{not json`,
		``,
		`[1,2,3]`,
		`"just a string"`,
		`{"type":"message","role":"assistant","content":"fine"}`,
		`{"type":"message","role":"assistant","content":["not","a","string"]}`,
		`{"type":"result","status":"success","stats":{"task_id":"abc","session_costs":1}}`,
	))
	if p.final != "fine" || p.taskID != "abc" || !p.haveResult || p.severe {
		t.Errorf("parsed = %+v", p)
	}
}

func lines(l ...string) string { return strings.Join(l, "\n") + "\n" }

func TestCostLimitDespiteSuccess(t *testing.T) {
	// Bob's text is translated, so the wording of the error plays no part: what
	// counts is whether this call's budget is used up.
	for _, tc := range []struct {
		name   string
		event  string
		stderr string
		cost   float64
		want   error
	}{
		{name: "english cost limit", event: "The task reached the cost limit of 1 (spent: 1.2).", cost: 1.2, want: ErrCostLimit},
		{name: "translated cost limit", event: "Die Aufgabe hat das Kostenlimit von 1 erreicht.", cost: 1.2, want: ErrCostLimit},
		{name: "exactly at the cap", event: "limit", cost: 1, want: ErrCostLimit},
		{name: "english turn limit", event: "The task reached the maximum of 200 turns.", cost: 0.3, want: ErrTurnLimit},
		{name: "translated turn limit", event: "La tarea alcanzo el maximo de 200 turnos.", cost: 0.3, want: ErrTurnLimit},
		{name: "turn limit wording at the cost cap", event: "The task reached the maximum of 200 turns.", cost: 1.5, want: ErrCostLimit},
		// Noise on stderr does not turn a limit into an outage.
		{name: "turn limit with noisy stderr", event: "The task reached the maximum of 200 turns.", stderr: "retrying after ETIMEDOUT\n", cost: 0.3, want: ErrTurnLimit},
		{name: "cost limit with noisy stderr", event: "The task reached the cost limit.", stderr: "retrying after ETIMEDOUT\n", cost: 9, want: ErrCostLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t, everything(fakebin.Response{Final: "partial", ErrorEvent: tc.event, Stderr: tc.stderr, Cost: tc.cost}))
			req := request(t)
			req.MaxCost = 1
			res, err := (Runner{}).Run(context.Background(), req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for _, other := range []error{ErrCostLimit, ErrTurnLimit, ErrUnavailable, ErrFailed} {
				if other != tc.want && errors.Is(err, other) {
					t.Errorf("err also matches %v", other)
				}
			}
			if !near(res.Cost, tc.cost) || res.TaskID == "" {
				t.Errorf("result = %+v, want cost %v and a task id", res, tc.cost)
			}
		})
	}
}

func TestOverspendWithoutErrorIsSuccess(t *testing.T) {
	// --max-cost is not checked in the turn that finishes the task (probe 5).
	setup(t, everything(fakebin.Response{Final: "done", Cost: 2.5}))
	req := request(t)
	req.MaxCost = 1
	res, err := (Runner{}).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !near(res.Cost, 2.5) || res.Final != "done" {
		t.Errorf("result = %+v", res)
	}
}

func TestUnavailable(t *testing.T) {
	for _, pattern := range unavailablePatterns {
		t.Run(pattern, func(t *testing.T) {
			setup(t, everything(
				fakebin.Response{Stderr: "Error: " + pattern + "\n", Exit: 1, NoResult: true},
				fakebin.Response{ErrorEvent: "Request Failed: " + pattern, NoResult: true},
				fakebin.Response{ErrorEvent: pattern, Cost: 0.2, Exit: 1},
				fakebin.Response{ErrorEvent: pattern, Cost: 0.2},
			))
			req := request(t)
			for i, where := range []string{"stderr", "error event, no result", "error event, exit 1", "error event with a result"} {
				res, err := (Runner{}).Run(context.Background(), req)
				if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrFailed) {
					t.Errorf("%s: err = %v, want ErrUnavailable", where, err)
				}
				if i >= 2 && !near(res.Cost, 0.2) {
					t.Errorf("%s: cost = %v, want 0.2", where, res.Cost)
				}
			}
		})
	}
}

func TestPatternsOnlyCountInBobsOwnOutput(t *testing.T) {
	setup(t, everything(
		// A tool that fails to connect, and a model that mentions it.
		fakebin.Response{Sh: "echo 'dial tcp: ECONNREFUSED'; echo 'Budget Exceeded' >&2", Final: "ECONNREFUSED is a network error", Cost: 0.1},
		// Noise on stderr does not undo a task that ended cleanly.
		fakebin.Response{Stderr: "retrying after ETIMEDOUT\n", Final: "done", Cost: 0.1},
	))
	req := request(t)
	for range 2 {
		if _, err := (Runner{}).Run(context.Background(), req); err != nil {
			t.Errorf("err = %v, want success", err)
		}
	}
}

func TestFailed(t *testing.T) {
	var stderr strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&stderr, "stderr line %d\n", i)
	}
	for _, tc := range []struct {
		name string
		resp fakebin.Response
	}{
		{"non-zero exit, no result", fakebin.Response{Stderr: stderr.String(), Exit: 2, NoResult: true}},
		{"exit 0 but no result", fakebin.Response{Stderr: stderr.String(), NoResult: true}},
		{"error event but no result", fakebin.Response{Stderr: stderr.String(), ErrorEvent: "boom", NoResult: true}},
		{"non-zero exit after a result", fakebin.Response{Stderr: stderr.String(), Exit: 3, Cost: 0.3}},
		{"result is not success", fakebin.Response{Stderr: stderr.String(), Status: "error", Cost: 0.3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t, everything(tc.resp))
			_, err := (Runner{}).Run(context.Background(), request(t))
			if !errors.Is(err, ErrFailed) {
				t.Fatalf("err = %v, want ErrFailed", err)
			}
			for _, other := range []error{ErrCostLimit, ErrTurnLimit, ErrUnavailable} {
				if errors.Is(err, other) {
					t.Errorf("err also matches %v", other)
				}
			}
			// The last 20 lines of stderr, no more.
			msg := err.Error()
			if !strings.Contains(msg, "stderr line 30") || !strings.Contains(msg, "stderr line 11") || strings.Contains(msg, "stderr line 10\n") {
				t.Errorf("err = %q, want stderr lines 11 to 30", msg)
			}
		})
	}
}

func TestFailedKeepsCost(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "x", Exit: 3, Cost: 0.3}))
	res, err := (Runner{}).Run(context.Background(), request(t))
	if !errors.Is(err, ErrFailed) || !near(res.Cost, 0.3) || res.TaskID == "" {
		t.Errorf("result = %+v, err = %v", res, err)
	}
}

func TestNoResultMeansNoTaskIDAndNoCost(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "x", Cost: 0.3, NoResult: true}))
	res, err := (Runner{}).Run(context.Background(), request(t))
	if !errors.Is(err, ErrFailed) {
		t.Fatalf("err = %v", err)
	}
	if res != (Result{}) {
		t.Errorf("result = %+v, want the zero Result", res)
	}
}

func maxCostFlag(t *testing.T, call fakebin.Call) string {
	t.Helper()
	i := slices.Index(call.Args, "--max-cost")
	if i < 0 {
		t.Fatalf("no --max-cost in %v", call.Args)
	}
	return call.Args[i+1]
}

func TestLargeMaxCostIsAPlainNumber(t *testing.T) {
	// What `unlimited` becomes in .factory.yml.
	setup(t, everything(fakebin.Response{Final: "x", Cost: 0.04}))
	req := request(t)
	req.MaxCost = 1e9
	if _, err := (Runner{}).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := maxCostFlag(t, fakebin.Calls(t)[0]); got != "1000000000" {
		t.Errorf("--max-cost = %s, want 1000000000", got)
	}
}

func TestResumeCost(t *testing.T) {
	for _, tc := range []struct {
		name      string
		facts     Facts
		prior     float64
		wantCost  float64
		wantLimit string
	}{
		{"cumulative", Facts{CostCumulativeOnResume: true, MaxCostCumulativeOnResume: true}, 0.04, 0.05, "5.04"},
		{"nothing cumulative", Facts{}, 0.04, 0.09, "5"},
		{"only the cost is cumulative", Facts{CostCumulativeOnResume: true}, 0.04, 0.05, "5"},
		{"only the limit is cumulative", Facts{MaxCostCumulativeOnResume: true}, 0.04, 0.09, "5.04"},
		{"prior above the total is not negative", Facts{CostCumulativeOnResume: true, MaxCostCumulativeOnResume: true}, 7, 0, "12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetFactsForTest(t, tc.facts)
			setup(t, everything(fakebin.Response{Final: "x", Cost: 0.04}, fakebin.Response{Final: "x", Cost: 0.05}))
			req := request(t)
			first, err := (Runner{}).Run(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			req.Resume, req.PriorCost = first.TaskID, tc.prior
			second, err := (Runner{}).Run(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if !near(second.Cost, tc.wantCost) {
				t.Errorf("cost = %v, want %v", second.Cost, tc.wantCost)
			}
			if got := maxCostFlag(t, fakebin.Calls(t)[1]); got != tc.wantLimit {
				t.Errorf("--max-cost = %s, want %s", got, tc.wantLimit)
			}
			// A fresh task has no earlier spend, whatever PriorCost says.
			req.Resume = ""
			if _, err := (Runner{}).Run(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if got := maxCostFlag(t, fakebin.Calls(t)[2]); got != "5" {
				t.Errorf("fresh task: --max-cost = %s, want 5", got)
			}
		})
	}
}

func TestCostLimitUsesTheFlagThatWasPassed(t *testing.T) {
	// Resumed with 0.9 spent and 1 more allowed: the limit is 1.9 and the
	// task's total of 1.95 has used it up.
	setup(t, everything(fakebin.Response{Final: "x", Cost: 0.9}, fakebin.Response{Final: "x", ErrorEvent: "stopped", Cost: 1.05}))
	req := request(t)
	req.MaxCost = 1
	first, err := (Runner{}).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Resume, req.PriorCost = first.TaskID, first.Cost
	res, err := (Runner{}).Run(context.Background(), req)
	if !errors.Is(err, ErrCostLimit) || !near(res.Cost, 1.05) {
		t.Errorf("result = %+v, err = %v", res, err)
	}
}

func TestRequestMustBeBounded(t *testing.T) {
	for name, change := range map[string]func(*Request){
		"zero max cost":     func(r *Request) { r.MaxCost = 0 },
		"negative max cost": func(r *Request) { r.MaxCost = -1 },
		"NaN max cost":      func(r *Request) { r.MaxCost = math.NaN() },
		// Bob reads a --max-cost of 0 as no cap, and costs have six decimals.
		"rounds to zero":           func(r *Request) { r.MaxCost = 5e-17 },
		"just below 5e-7":          func(r *Request) { r.MaxCost = 4.9e-7 },
		"rounds to zero on resume": func(r *Request) { r.MaxCost, r.Resume, r.PriorCost = 5e-17, "task-1", 1 },
		"zero max turns":           func(r *Request) { r.MaxTurns = 0 },
		"negative prior":           func(r *Request) { r.PriorCost = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			setup(t, everything(fakebin.Response{Final: "x"}))
			req := request(t)
			change(&req)
			_, err := (Runner{}).Run(context.Background(), req)
			if err == nil || errors.Is(err, ErrFailed) {
				t.Errorf("err = %v, want a refusal", err)
			}
			if calls := fakebin.Calls(t); len(calls) != 0 {
				t.Errorf("Bob was started: %+v", calls)
			}
		})
	}
}

func TestBackgroundProcess(t *testing.T) {
	req := request(t)
	pidFile := filepath.Join(t.TempDir(), "sleep.pid")
	setup(t, everything(fakebin.Response{Sh: "sleep 300 & echo $! > " + pidFile, Final: "ok"}))

	begin := time.Now()
	if _, err := (Runner{}).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begin); d > 10*time.Second {
		t.Errorf("Run took %s", d)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d is still running", pid)
		}
	}
}

func TestLogWritten(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "ok", Stderr: "warning\n"}))
	req := request(t)
	req.LogPath = filepath.Join(t.TempDir(), "step.log")
	for range 2 {
		if _, err := (Runner{}).Run(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	log := readFile(t, req.LogPath)
	if n := strings.Count(log, `"type":"result"`); n != 2 || !strings.Contains(log, `"type":"tool_use"`) {
		t.Errorf("log should hold the events of both runs, got %d results:\n%s", n, log)
	}
	if got := readFile(t, req.LogPath+".stderr"); got != "warning\nwarning\n" {
		t.Errorf("stderr log = %q", got)
	}
	for _, path := range []string{req.LogPath, req.LogPath + ".stderr"} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", path, fi, err)
		}
	}
}

func TestLogArrivesWhileBobRuns(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "ok", Sleep: 3 * time.Second}))
	req := request(t)
	req.LogPath = filepath.Join(t.TempDir(), "step.log")
	done := make(chan error, 1)
	go func() { _, err := (Runner{}).Run(context.Background(), req); done <- err }()
	defer func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for end := time.Now().Add(2500 * time.Millisecond); ; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(req.LogPath)
		if strings.Contains(string(b), `"type":"tool_result"`) {
			if strings.Contains(string(b), `"type":"result"`) {
				t.Fatal("the result was already there")
			}
			return
		}
		if time.Now().After(end) {
			t.Fatal("no events in the log while Bob was still running")
		}
	}
}

func TestLogMissingDirectoryIsAnError(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "ok"}))
	req := request(t)
	req.LogPath = filepath.Join(t.TempDir(), "no", "such", "dir", "step.log")
	if _, err := (Runner{}).Run(context.Background(), req); err == nil {
		t.Error("want an error")
	}
	if calls := fakebin.Calls(t); len(calls) != 0 {
		t.Errorf("Bob was started: %+v", calls)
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

func TestLongLine(t *testing.T) {
	// The fake splits the final text in two, so each event line is 5 MB.
	final := strings.Repeat("x", 10<<20)
	setup(t, everything(fakebin.Response{Final: final}))
	req := request(t)
	req.LogPath = filepath.Join(t.TempDir(), "step.log")
	res, err := (Runner{}).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Final != final {
		t.Errorf("Final has %d bytes, want %d", len(res.Final), len(final))
	}
}

func TestCancelled(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "x", Sleep: time.Minute}))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	begin := time.Now()
	_, err := (Runner{}).Run(ctx, request(t))
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrFailed) || errors.Is(err, proc.ErrTimeout) {
		t.Errorf("err = %v, want context.Canceled only", err)
	}
	if d := time.Since(begin); d > 20*time.Second {
		t.Errorf("Run took %s", d)
	}
}

func TestTimeout(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "x", Sleep: time.Minute}))
	req := request(t)
	req.Timeout = 500 * time.Millisecond
	_, err := (Runner{}).Run(context.Background(), req)
	if !errors.Is(err, proc.ErrTimeout) || errors.Is(err, ErrFailed) {
		t.Errorf("err = %v, want proc.ErrTimeout only", err)
	}
}

func TestDeadlineIsATimeout(t *testing.T) {
	setup(t, everything(fakebin.Response{Final: "x", Sleep: time.Minute}))
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := (Runner{}).Run(ctx, request(t))
	if !errors.Is(err, proc.ErrTimeout) || errors.Is(err, ErrFailed) {
		t.Errorf("err = %v, want proc.ErrTimeout only", err)
	}
}

func TestKeyIsRedacted(t *testing.T) {
	for _, key := range []string{"sk-test-0123456789", `quo"te\back-slash-1`} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("BOB_API_KEY", key)
			setup(t, everything(
				// Failure text, the log and the stderr log.
				fakebin.Response{Stderr: "rejected key " + key + " here\n", ErrorEvent: "bad " + key, Exit: 1, NoResult: true},
				// A limit error, and a final text that repeats the key.
				fakebin.Response{ErrorEvent: "stopped " + key, Final: "the key is " + key, Cost: 0.1},
			))
			req := request(t)
			req.LogPath = filepath.Join(t.TempDir(), "step.log")

			_, err := (Runner{}).Run(context.Background(), req)
			if !errors.Is(err, ErrFailed) || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "[redacted]") {
				t.Errorf("err = %q", err)
			}
			res, err := (Runner{}).Run(context.Background(), req)
			if !errors.Is(err, ErrTurnLimit) || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "[redacted]") {
				t.Errorf("err = %q", err)
			}
			if strings.Contains(res.Final, key) || !strings.Contains(res.Final, "[redacted]") {
				t.Errorf("Final = %q", res.Final)
			}
			for _, path := range []string{req.LogPath, req.LogPath + ".stderr"} {
				content := readFile(t, path)
				if strings.Contains(content, key) || !strings.Contains(content, "[redacted]") {
					t.Errorf("%s:\n%s", path, content)
				}
			}
		})
	}
}

func TestBobGetsTheKey(t *testing.T) {
	for _, key := range []string{"sk-test-0123456789", "short"} {
		t.Setenv("BOB_API_KEY", key)
		t.Setenv("WANT_KEY", key)
		setup(t, everything(fakebin.Response{Sh: `test "$BOB_API_KEY" = "$WANT_KEY"`}))
		if _, err := (Runner{}).Run(context.Background(), request(t)); err != nil {
			t.Errorf("key %q: %v", key, err)
		}
	}
}

func TestBobGetsNoSessionMarker(t *testing.T) {
	t.Setenv("BOB_API_KEY", "sk-test-0123456789")
	t.Setenv("BOB_SESSION", "1")
	setup(t, everything(fakebin.Response{Sh: `test -n "$BOB_API_KEY" && test -z "${BOB_SESSION+x}"`}))
	if _, err := (Runner{}).Run(context.Background(), request(t)); err != nil {
		t.Errorf("%v", err)
	}
}

func TestShortKeyIsLeftAlone(t *testing.T) {
	t.Setenv("BOB_API_KEY", "abc1234") // 7 characters: too short to tell from other text
	setup(t, everything(fakebin.Response{Stderr: "abc1234\n", Exit: 1, NoResult: true}))
	_, err := (Runner{}).Run(context.Background(), request(t))
	if err == nil || !strings.Contains(err.Error(), "abc1234") {
		t.Errorf("err = %v", err)
	}
}

func TestLogWriterRedactsAcrossChunks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	redact := newRedactor("sk-test-0123456789")
	w := &logWriter{f: f, redact: redact}
	for _, chunk := range []string{`{"message":"key sk-te`, `st-01234`, "56789 end\"}\n{\"next\":", "1}\n", "tail without newline sk-test-0123456789"} {
		if n, err := w.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	want := "{\"message\":\"key [redacted] end\"}\n{\"next\":1}\ntail without newline [redacted]"
	if got := readFile(t, path); got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
}
