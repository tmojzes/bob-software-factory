package bob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// The ways a run can end without succeeding. A cancelled context is
// context.Canceled and a timeout is proc.ErrTimeout; neither is ErrFailed.
var (
	// ErrCostLimit: Bob stopped because the cost of the run used up MaxCost.
	ErrCostLimit = errors.New("bob stopped at its cost limit")
	// ErrTurnLimit: Bob stopped at its turn limit, or for another reason that
	// it reported as an error although the run produced a result.
	ErrTurnLimit = errors.New("bob stopped at its turn limit")
	// ErrUnavailable: no key, key rejected, no credit, or no network.
	ErrUnavailable = errors.New("bob is unavailable")
	// ErrFailed: Bob failed or gave no usable result.
	ErrFailed = errors.New("bob failed")
)

// Request is one `bob run`.
type Request struct {
	// Dir is the working directory.
	Dir string
	// Prompt goes to Bob on standard input.
	Prompt string
	// Resume is the task to continue. Empty starts a new task.
	Resume string
	// LogPath receives Bob's events as they arrive and gets `.stderr` added
	// for Bob's standard error. Both are appended to, with mode 0600. Empty
	// keeps no log.
	LogPath string
	// PIDFile records the process group while Bob runs, for proc.KillStale.
	PIDFile string
	// ReadOnly takes away Bob's tools for editing, running commands and more,
	// which leaves it able to read.
	ReadOnly bool
	// MaxCost is the most this run should spend, in Bobcoins, and must be at
	// least 0.000001 (Bob's precision), because Bob may read zero as unlimited. It is not a hard
	// cap: Bob tests it only when the task would take another turn, so a task
	// can overspend by one turn, and one that finishes in the turn that
	// crosses it ends as a success with its real cost.
	MaxCost float64
	// PriorCost is what the task being resumed has spent so far. Bob counts
	// it against --max-cost, so with MaxCostCumulativeOnResume the flag gets
	// PriorCost + MaxCost. It is ignored for a new task.
	PriorCost float64
	// MaxTurns must be positive, for the same reason as MaxCost.
	MaxTurns int
	// Timeout is how long Bob may run.
	Timeout time.Duration
}

// Result is what Bob reported. TaskID and Cost come from the result event,
// the only place Bob prints them, so a run that ends without one has neither.
// Result is filled as far as Bob got when Run also returns an error.
type Result struct {
	// TaskID is the task to resume.
	TaskID string
	// Final is Bob's last message.
	Final string
	// Cost is what this run spent, not the task's total. It can exceed
	// MaxCost (see Request.MaxCost).
	Cost float64
}

// Runner runs Bob Shell.
type Runner struct{}

const readOnlyGroups = "edit,execute,mcp,browser,subagent,subtask,mode"

// Run runs `bob run` for r and tells how it ended. The BOB_API_KEY of the
// environment is what Bob uses; it is never logged, and where it would appear
// in the log, the result or an error, it is replaced by [redacted].
func (Runner) Run(ctx context.Context, r Request) (Result, error) {
	// Bob reads a --max-cost of 0 as no cap and takes six decimals, so what
	// matters is the value it will be given: a residue like 5e-17 from
	// subtracting costs rounds to 0.
	maxCost := round6(r.MaxCost)
	if !(maxCost > 0) || math.IsInf(maxCost, 0) {
		return Result{}, fmt.Errorf("bob: MaxCost must be at least 0.000001, got %v (Bob may read zero as unlimited)", r.MaxCost)
	}
	if r.MaxTurns <= 0 {
		return Result{}, fmt.Errorf("bob: MaxTurns must be positive, got %d (Bob may read zero as unlimited)", r.MaxTurns)
	}
	if r.PriorCost < 0 || math.IsNaN(r.PriorCost) || math.IsInf(r.PriorCost, 0) {
		return Result{}, fmt.Errorf("bob: PriorCost must not be negative, got %v", r.PriorCost)
	}

	facts := CurrentFacts()
	limit := maxCost
	if r.Resume != "" && facts.MaxCostCumulativeOnResume {
		limit = round6(limit + r.PriorCost)
	}
	args := []string{"bob", "run", "--format", "stream-json", "--trust", "--command-security",
		"--max-cost", strconv.FormatFloat(limit, 'f', -1, 64), "--max-turns", strconv.Itoa(r.MaxTurns)}
	if r.ReadOnly {
		args = append(args, "--disable-tool-groups", readOnlyGroups)
	}
	if r.Resume != "" {
		args = append(args, "--resume", r.Resume)
	}

	key, haveKey := os.LookupEnv(proc.KeyVariable)
	redact := newRedactor(key)
	cmd := proc.Cmd{
		Dir:     r.Dir,
		Args:    args,
		Stdin:   strings.NewReader(r.Prompt),
		Timeout: r.Timeout,
		PIDFile: r.PIDFile,
	}
	if haveKey {
		cmd.Env = []string{proc.KeyVariable + "=" + key}
	}
	var log *logWriter
	if r.LogPath != "" {
		f, err := os.OpenFile(r.LogPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return Result{}, fmt.Errorf("bob: %w", err)
		}
		log = &logWriter{f: f, redact: redact}
		cmd.Stdout = log
	}

	res, runErr := proc.Run(ctx, cmd)

	var logErr error
	if log != nil {
		logErr = errors.Join(log.finish(), appendFile(r.LogPath+".stderr", redact(res.Stderr)))
	}
	events := parseEvents(res.Stdout)
	out := events.result(r, facts)
	out.Final = redact(out.Final)
	if err := errors.Join(runErr, logErr); err != nil {
		return out, fmt.Errorf("bob: %w", err)
	}
	return out, events.classify(res, limit, redact)
}

// round6 drops the float noise from sums of costs, which Bob gives to six
// decimals.
func round6(x float64) float64 { return math.Round(x*1e6) / 1e6 }

// appendFile appends s to the file at path with mode 0600, if there is any.
func appendFile(path, s string) error {
	if s == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(s)
	return errors.Join(err, f.Close())
}

// parsed is what the events of one run add up to.
type parsed struct {
	haveResult bool
	taskID     string
	// session is session_costs of the result: the task's total.
	session float64
	// status is the status of the result event, if it had one.
	status string
	final  string
	// errors are the messages of all top-level error events, and severe is
	// whether any of them had severity error.
	errors []string
	severe bool
}

// event is the part of a stream-json line that is used. Content and Message
// are raw because other event types give them other shapes.
type event struct {
	Type        string          `json:"type"`
	Role        string          `json:"role"`
	IsReasoning bool            `json:"isReasoning"`
	Content     json.RawMessage `json:"content"`
	Severity    string          `json:"severity"`
	Message     json.RawMessage `json:"message"`
	Status      string          `json:"status"`
	Stats       *struct {
		TaskID       string  `json:"task_id"`
		SessionCosts float64 `json:"session_costs"`
	} `json:"stats"`
}

// parseEvents reads the stream-json output of Bob. Lines that are not events
// are skipped.
func parseEvents(stdout string) parsed {
	var p parsed
	var final strings.Builder
	for line := range strings.Lines(stdout) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var e event
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		switch {
		case e.Type == "tool_use", e.Type == "tool_result", e.Type == "message" && e.Role == "user":
			final.Reset()
		case e.Type == "message" && e.Role == "assistant" && !e.IsReasoning:
			var text string
			if json.Unmarshal(e.Content, &text) == nil {
				final.WriteString(text)
			}
		case e.Type == "error":
			p.errors = append(p.errors, text(e.Message))
			p.severe = p.severe || e.Severity == "error"
		case e.Type == "result":
			p.haveResult, p.status, p.taskID, p.session = true, e.Status, "", 0
			if e.Stats != nil {
				p.taskID, p.session = e.Stats.TaskID, e.Stats.SessionCosts
			}
		}
	}
	p.final = final.String()
	return p
}

// text is a JSON string's value, or the JSON as it is for any other shape.
func text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// result is what Run returns: nothing without a result event.
func (p parsed) result(r Request, facts Facts) Result {
	if !p.haveResult {
		return Result{}
	}
	cost := p.session
	if r.Resume != "" && facts.CostCumulativeOnResume {
		cost = max(0, cost-r.PriorCost)
	}
	return Result{TaskID: p.taskID, Final: p.final, Cost: round6(cost)}
}

// classify tells how the run ended from the kind and number of its events,
// never from their wording, which Bob translates. limit is the --max-cost
// that was passed.
func (p parsed) classify(res proc.Result, limit float64, redact func(string) string) error {
	statusOK := p.status == "" || p.status == "success"
	// A task that ended cleanly stays a success, whatever its stderr says: a
	// retried request can leave a network error behind.
	if p.haveResult && statusOK && !p.severe && res.ExitCode == 0 {
		return nil
	}

	var why strings.Builder
	for _, msg := range p.errors {
		fmt.Fprintf(&why, "\nerror event: %s", msg)
	}
	if tail := lastLines(res.Stderr, 20); tail != "" {
		fmt.Fprintf(&why, "\nstderr (last 20 lines):\n%s", tail)
	}
	details := redact(why.String())

	// Only Bob's own output counts: a tool prints ECONNREFUSED too. A run
	// that ended with a result and an error event is judged by that event;
	// stderr noise from a retry does not turn its limit into an outage.
	stderr := res.Stderr
	if p.haveResult && p.severe {
		stderr = ""
	}
	for _, pattern := range unavailablePatterns {
		if strings.Contains(stderr, pattern) || slices.ContainsFunc(p.errors, func(m string) bool { return strings.Contains(m, pattern) }) {
			return fmt.Errorf("%w: output has %q%s", ErrUnavailable, pattern, details)
		}
	}
	switch {
	case p.haveResult && !statusOK:
		return fmt.Errorf("%w: result status is %q%s", ErrFailed, redact(p.status), details)
	case p.haveResult && p.severe && p.session >= limit:
		return fmt.Errorf("%w: spent %v of %v%s", ErrCostLimit, p.session, limit, details)
	case p.haveResult && p.severe:
		return fmt.Errorf("%w: ended with an error event at a cost of %v%s", ErrTurnLimit, p.session, details)
	case !p.haveResult:
		return fmt.Errorf("%w: no result event (exit status %d)%s", ErrFailed, res.ExitCode, details)
	default:
		return fmt.Errorf("%w: exit status %d%s", ErrFailed, res.ExitCode, details)
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// minKeyLength is the shortest BOB_API_KEY that gets redacted. A shorter value
// would also hit unrelated text.
const minKeyLength = 8

// newRedactor returns a function that replaces the key with [redacted], in the
// form it has as text and in the form it has inside a JSON string. Without a
// usable key it returns its argument unchanged.
func newRedactor(key string) func(string) string {
	if len(key) < minKeyLength {
		return func(s string) string { return s }
	}
	forms := []string{key}
	if b, err := json.Marshal(key); err == nil {
		if escaped := string(b[1 : len(b)-1]); escaped != key {
			forms = append(forms, escaped)
		}
	}
	var pairs []string
	for _, f := range forms {
		pairs = append(pairs, f, "[redacted]")
	}
	return strings.NewReplacer(pairs...).Replace
}

// logWriter writes Bob's output to the log a line at a time, with the key
// redacted. A key cannot be cut in two by a write boundary that way.
type logWriter struct {
	f      *os.File
	redact func(string) string
	// partial is the start of a line whose end has not arrived.
	partial []byte
	err     error
}

func (w *logWriter) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.partial = append(w.partial, p...)
			return n, w.err
		}
		w.emit(append(w.partial, p[:i+1]...))
		w.partial = w.partial[:0]
		p = p[i+1:]
	}
}

func (w *logWriter) emit(line []byte) {
	if w.err != nil {
		return
	}
	_, w.err = io.WriteString(w.f, w.redact(string(line)))
}

// finish writes what is left and closes the log.
func (w *logWriter) finish() error {
	if len(w.partial) > 0 {
		w.emit(w.partial)
	}
	return errors.Join(w.err, w.f.Close())
}
