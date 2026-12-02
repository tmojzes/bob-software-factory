// Command bob is a scriptable stand-in for `bob run`, for tests. It reads a
// script of rules (see internal/fakebin) and answers like Bob Shell 2.1.0 does
// in headless mode (docs/bob-probe.md). It fails loudly, with exit status 99
// and a message on stderr, whenever it cannot do what the test asked for.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// The environment variables that tell the fake where its script and its state
// are. internal/fakebin sets them.
const (
	envScript = "FAKEBIN_SCRIPT"
	envState  = "FAKEBIN_STATE"
)

// These mirror fakebin.Rule, fakebin.Response and fakebin.Call. The script is
// decoded strictly, so a field that only one side knows is an error.
type rule struct {
	Match     string
	Responses []response
}

type response struct {
	Sh, Final, Stderr string
	Cost              float64
	Exit              int
	Sleep             time.Duration
	ErrorEvent        string
	NoResult          bool
	Status            string
}

type call struct {
	Args        []string
	Dir, Prompt string
}

// task is what a finished run leaves behind for a later --resume.
type task struct {
	Cost    float64
	Prompts []string
}

const exitFake = 99

// unmatchedFile is where calls that no rule matches are recorded, for the
// test that scripted the fake.
const unmatchedFile = "unmatched"

func main() {
	code, err := run()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake bob:", err)
		code = exitFake
	}
	os.Exit(code)
}

func run() (int, error) {
	maxCost, resume, err := parseArgs(os.Args[1:])
	if err != nil {
		return 0, err
	}
	stdin, err := io.ReadAll(os.Stdin)
	if err != nil {
		return 0, err
	}
	prompt := string(stdin)
	if strings.TrimSpace(prompt) == "" {
		// What the real Bob says when it is given no prompt.
		fmt.Fprintln(os.Stderr, "Error: Invalid --prompt: Too small: expected string to have >=1 characters")
		return 1, nil
	}
	state := os.Getenv(envState)
	scriptPath := os.Getenv(envScript)
	if state == "" || scriptPath == "" {
		return 0, fmt.Errorf("%s and %s must be set (fakebin.Script does that)", envScript, envState)
	}
	rules, err := loadScript(scriptPath)
	if err != nil {
		return 0, err
	}
	dir, err := os.Getwd()
	if err != nil {
		return 0, err
	}

	p, err := begin(state, rules, call{Args: os.Args[1:], Dir: dir, Prompt: prompt}, resume)
	if err != nil {
		var refused refusal
		if errors.As(err, &refused) {
			fmt.Fprintln(os.Stderr, "Error:", refused.msg)
			return 1, nil
		}
		return 0, err
	}
	return p.emit(maxCost, prompt)
}

func parseArgs(args []string) (maxCost, resume string, err error) {
	if len(args) == 0 || args[0] != "run" {
		return "", "", fmt.Errorf("expected the subcommand run, got %q", args)
	}
	var format string
	var trust, security bool
	for i := 1; i < len(args); i++ {
		value := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", args[i])
			}
			i++
			return args[i], nil
		}
		switch args[i] {
		case "--format":
			format, err = value()
		case "--trust":
			trust = true
		case "--command-security":
			security = true
		case "--max-cost":
			maxCost, err = value()
		case "--max-turns", "--disable-tool-groups":
			_, err = value()
		case "--resume":
			resume, err = value()
		default:
			err = fmt.Errorf("unknown argument %q", args[i])
		}
		if err != nil {
			return "", "", err
		}
	}
	if format != "stream-json" || !trust || !security {
		return "", "", errors.New("the factory must pass --format stream-json --trust --command-security")
	}
	if _, err := strconv.ParseFloat(maxCost, 64); err != nil {
		return "", "", fmt.Errorf("--max-cost is required and must be a number, got %q", maxCost)
	}
	return maxCost, resume, nil
}

func loadScript(path string) ([]rule, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rules []rule
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rules); err != nil {
		return nil, fmt.Errorf("script %s: %w", path, err)
	}
	return rules, nil
}

// refusal is an answer a real Bob gives (exit 1 and a message), not a
// problem of the test.
type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

// plan is what one run will do.
type plan struct {
	resp   response
	taskID string
	// total is the task's cost including this run.
	total float64
	// earlier are the prompts of the task's earlier runs, replayed as events.
	earlier []string
}

// begin records the call, picks the response and updates the counters and the
// task, all under one lock so that concurrent fakes count correctly.
func begin(state string, rules []rule, c call, resume string) (plan, error) {
	unlock, err := lock(filepath.Join(state, "lock"))
	if err != nil {
		return plan{}, err
	}
	defer unlock()

	if err := appendJSON(filepath.Join(state, "calls.jsonl"), c); err != nil {
		return plan{}, err
	}
	index := -1
	for i, r := range rules {
		if strings.Contains(c.Prompt, r.Match) {
			index = i
			break
		}
	}
	if index < 0 {
		if err := appendJSON(filepath.Join(state, unmatchedFile), firstLine(c.Prompt)); err != nil {
			return plan{}, err
		}
		return plan{}, fmt.Errorf("no rule matches the prompt %q", firstLine(c.Prompt))
	}
	responses := rules[index].Responses
	if len(responses) == 0 {
		responses = []response{{}}
	}
	n, err := bump(filepath.Join(state, fmt.Sprintf("rule-%d", index)))
	if err != nil {
		return plan{}, err
	}
	p := plan{resp: responses[min(n, len(responses)-1)]}

	var t task
	if resume != "" {
		p.taskID = resume
		b, err := os.ReadFile(taskFile(state, resume))
		if errors.Is(err, os.ErrNotExist) {
			return plan{}, refusal{fmt.Sprintf("task %s not found", resume)}
		}
		if err != nil {
			return plan{}, err
		}
		if err := json.Unmarshal(b, &t); err != nil {
			return plan{}, err
		}
	} else {
		seq, err := bump(filepath.Join(state, "tasks"))
		if err != nil {
			return plan{}, err
		}
		p.taskID = fmt.Sprintf("fake-task-%04d", seq+1)
	}
	p.earlier = t.Prompts
	p.total = t.Cost + p.resp.Cost
	t.Cost = p.total
	t.Prompts = append(t.Prompts, c.Prompt)
	b, err := json.Marshal(t)
	if err != nil {
		return plan{}, err
	}
	return p, os.WriteFile(taskFile(state, p.taskID), b, 0o600)
}

func taskFile(state, id string) string {
	return filepath.Join(state, "task-"+filepath.Base(id)+".json")
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func lock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil // closing releases the lock
}

// bump returns the number in the file, then stores one more. A missing file
// counts as 0. The caller holds the lock.
func bump(path string) (int, error) {
	var n int
	b, err := os.ReadFile(path)
	if err == nil {
		n, err = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	return n, os.WriteFile(path, []byte(strconv.Itoa(n+1)), 0o600)
}

func appendJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}

// event is one line of `--format stream-json`.
type event struct {
	Type        string  `json:"type"`
	Timestamp   string  `json:"timestamp"`
	Severity    string  `json:"severity,omitempty"`
	IsReasoning bool    `json:"isReasoning,omitempty"`
	Role        string  `json:"role,omitempty"`
	Content     string  `json:"content,omitempty"`
	Message     string  `json:"message,omitempty"`
	ToolName    string  `json:"tool_name,omitempty"`
	ToolID      string  `json:"tool_id,omitempty"`
	Parameters  any     `json:"parameters,omitempty"`
	Status      string  `json:"status,omitempty"`
	Output      string  `json:"output,omitempty"`
	Stats       *result `json:"stats,omitempty"`
}

type result struct {
	TaskID       string  `json:"task_id"`
	DurationMS   int64   `json:"duration_ms"`
	SessionCosts float64 `json:"session_costs"`
	MaxCost      float64 `json:"max_cost"`
	ToolCalls    int     `json:"tool_calls"`
}

func send(e event) error {
	e.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return err
	}
	// One write per event, so a reader sees whole lines as they arrive.
	_, err := os.Stdout.Write(b.Bytes())
	return err
}

func message(role, text string, reasoning bool) event {
	return event{Type: "message", Role: role, Content: text, IsReasoning: reasoning}
}

// emit writes the events of one run: replayed user messages on resume, the
// prompt, reasoning, some text and a tool call that the final text must not
// include, then the final text in two fragments, an error event if asked to,
// and the result.
func (p plan) emit(maxCost, prompt string) (int, error) {
	begin := time.Now()
	r := p.resp
	var events []event
	for _, earlier := range p.earlier {
		events = append(events, message("user", earlier, false))
	}
	events = append(events,
		message("user", prompt, false),
		message("assistant", "Thinking about", true),
		message("assistant", " the task.", true),
		message("assistant", "Let me look at the repo first.", false),
	)
	for _, e := range events {
		if err := send(e); err != nil {
			return 0, err
		}
	}

	tool := event{Type: "tool_use", ToolName: "read_file", ToolID: "tool-1", Parameters: map[string]string{"path": "README.md"}}
	if r.Sh != "" {
		tool.ToolName, tool.Parameters = "execute_command", map[string]string{"command": r.Sh}
	}
	if err := send(tool); err != nil {
		return 0, err
	}
	output, err := runSh(r.Sh)
	if err != nil {
		return 0, err
	}
	if err := send(event{Type: "tool_result", ToolID: "tool-1", Status: "success", Output: output}); err != nil {
		return 0, err
	}

	time.Sleep(r.Sleep)

	first, second := halves(r.Final)
	for _, text := range []string{first, second} {
		if text != "" {
			if err := send(message("assistant", text, false)); err != nil {
				return 0, err
			}
		}
	}
	if r.ErrorEvent != "" {
		if err := send(event{Type: "error", Severity: "error", Message: r.ErrorEvent}); err != nil {
			return 0, err
		}
	}
	if !r.NoResult {
		limit, _ := strconv.ParseFloat(maxCost, 64)
		status := r.Status
		if status == "" {
			status = "success"
		}
		stats := &result{TaskID: p.taskID, DurationMS: time.Since(begin).Milliseconds(), SessionCosts: p.total, MaxCost: limit, ToolCalls: 1}
		if err := send(event{Type: "result", Status: status, Stats: stats}); err != nil {
			return 0, err
		}
	}
	fmt.Fprint(os.Stderr, r.Stderr)
	return r.Exit, nil
}

// runSh runs the script as the tool call would and returns what it printed.
// It starts no process group of its own, so a background job stays in the
// fake's group, as it would with Bob. The output goes to a file, so that a
// job left behind does not keep the fake waiting.
func runSh(script string) (string, error) {
	if script == "" {
		return "", nil
	}
	f, err := os.CreateTemp(os.Getenv(envState), "sh-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	cmd := exec.Command("sh", "-c", script)
	cmd.Stdout, cmd.Stderr = f, f
	runErr := cmd.Run()
	out, err := os.ReadFile(f.Name())
	if err != nil {
		return "", err
	}
	if runErr != nil {
		return "", fmt.Errorf("the Sh script failed (%w): %s\n%s", runErr, script, out)
	}
	return string(out), nil
}

// halves cuts s in two at a character boundary, as Bob's fragments cut words.
func halves(s string) (string, string) {
	i := len(s) / 2
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i], s[i:]
}
