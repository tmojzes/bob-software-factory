package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/fakegw"
	"github.com/tmojzes/bob-software-factory/internal/gateway"
)

// newTestRunner starts a fake gateway that validates like the litellm
// profile, points that profile at it, and builds a runner for it.
func newTestRunner(t *testing.T) (*Runner, *fakegw.Server) {
	t.Helper()
	p, ok := gateway.ProfileByName("litellm")
	if !ok {
		t.Fatal("no litellm profile")
	}
	s := fakegw.New(t, p)
	p.Base = s.URL
	return NewRunner(p, "test-key"), s
}

// stepRequest is a request for a writable step in dir, with its transcript in
// a separate temporary directory.
func stepRequest(t *testing.T, dir, transcript string) Request {
	t.Helper()
	return Request{
		Agent:          Builder,
		Model:          "test-model",
		Dir:            dir,
		Prime:          "prime text",
		Prompt:         "do the work",
		MaxTurns:       10,
		Timeout:        30 * time.Second,
		TranscriptPath: transcript,
	}
}

// readTranscript opens the transcript at path.
func readTranscript(t *testing.T, path string) *Transcript {
	t.Helper()
	tr, err := OpenTranscript(path)
	if err != nil {
		t.Fatalf("OpenTranscript(%q): %v", path, err)
	}
	return tr
}

// eventKinds is the kinds of events in order.
func eventKinds(events []Event) []string {
	kinds := make([]string, len(events))
	for i, e := range events {
		kinds[i] = e.Kind
	}
	return kinds
}

// busRecorder collects the events a step emits.
type busRecorder struct {
	mu     sync.Mutex
	events []Event
}

func (b *busRecorder) Event(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, e)
}

func (b *busRecorder) Events() []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Event(nil), b.events...)
}

func TestRunToolLoop(t *testing.T) {
	runner, s := newTestRunner(t)
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{
		{ToolCalls: []fakegw.ToolCall{{
			ID: "call_1", Name: "bash", Arguments: `{"command":"echo hi > made.txt"}`,
		}}},
		{Final: "all done", PromptTokens: 12, CompletionTokens: 5},
	}})

	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	bus := &busRecorder{}
	req := stepRequest(t, dir, path)
	req.Bus = bus

	res, err := runner.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Final != "all done" {
		t.Errorf("Final = %q, want %q", res.Final, "all done")
	}
	wantUsage := Usage{PromptTokens: 12, CompletionTokens: 5, Turns: 2, Calls: 2}
	if res.Usage != wantUsage {
		t.Errorf("Usage = %+v, want %+v", res.Usage, wantUsage)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "made.txt")); err != nil {
		t.Fatalf("the tool did not create made.txt: %v", err)
	} else if strings.TrimSpace(string(b)) != "hi" {
		t.Errorf("made.txt = %q, want hi", b)
	}

	tr := readTranscript(t, path)
	messages := tr.Messages()
	if len(messages) != 5 {
		t.Fatalf("%d messages, want 5: %+v", len(messages), messages)
	}
	wantRoles := []string{"user", "user", "assistant", "tool", "assistant"}
	for i, want := range wantRoles {
		if messages[i].Role != want {
			t.Errorf("message %d role = %q, want %q", i, messages[i].Role, want)
		}
	}
	if messages[2].ToolCalls[0].Name != "bash" {
		t.Errorf("assistant tool call = %+v, want bash", messages[2].ToolCalls)
	}
	if messages[3].ToolCallID != "call_1" {
		t.Errorf("tool result call id = %q, want call_1", messages[3].ToolCallID)
	}
	if messages[4].Content != "all done" {
		t.Errorf("final message = %q, want all done", messages[4].Content)
	}

	kinds := eventKinds(tr.Events())
	wantKinds := []string{"model", "tool-call", "tool-result", "model", "final"}
	if strings.Join(kinds, ",") != strings.Join(wantKinds, ",") {
		t.Errorf("transcript events = %v, want %v", kinds, wantKinds)
	}
	if got := eventKinds(bus.Events()); strings.Join(got, ",") != strings.Join(wantKinds, ",") {
		t.Errorf("bus events = %v, want %v", got, wantKinds)
	}
}

func TestRunSteering(t *testing.T) {
	runner, s := newTestRunner(t)
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{
		{ToolCalls: []fakegw.ToolCall{{ID: "call_1", Name: "bash", Arguments: `{"command":"true"}`}}},
		{Final: "done"},
	}})

	steer := make(chan string, 1)
	steer <- "remember the spec"
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	req := stepRequest(t, dir, path)
	req.Steer = steer

	if _, err := runner.Run(context.Background(), req); err != nil {
		t.Fatalf("Run: %v", err)
	}

	calls := s.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	second := calls[1].Messages
	if len(second) == 0 {
		t.Fatal("the second call carried no messages")
	}
	last := second[len(second)-1]
	if last.Role != "user" || last.Content != "remember the spec" {
		t.Errorf("last message of the second call = %+v, want the steer note as a user message", last)
	}

	messages := readTranscript(t, path).Messages()
	noteAt := -1
	for i, m := range messages {
		if m.Role == "user" && m.Content == "remember the spec" {
			noteAt = i
		}
	}
	if noteAt < 0 {
		t.Fatal("the steer note is not in the transcript")
	}
	if noteAt != len(messages)-2 {
		t.Errorf("note at message %d of %d: want it before the final assistant message", noteAt, len(messages))
	}
}

func TestRunRateLimit(t *testing.T) {
	runner, s := newTestRunner(t)
	const body = `{"error":{"message":"slow down","type":"rate_limit_error"}}`
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{
		{Status: 429, Body: body},
		{Status: 429, Body: body},
		{Final: "ok", PromptTokens: 3, CompletionTokens: 2},
	}})

	oldSleep := sleepFor
	t.Cleanup(func() { sleepFor = oldSleep })
	var delays []time.Duration
	sleepFor = func(ctx context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}

	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	res, err := runner.Run(context.Background(), stepRequest(t, dir, path))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Final != "ok" {
		t.Errorf("Final = %q, want ok", res.Final)
	}
	if got := len(s.Calls()); got < 3 {
		t.Errorf("%d calls, want at least 3", got)
	}
	if res.Usage.Calls < 3 {
		t.Errorf("Usage.Calls = %d, want at least 3", res.Usage.Calls)
	}
	if res.Usage.Turns != 1 {
		t.Errorf("Usage.Turns = %d, want 1", res.Usage.Turns)
	}
	if len(delays) != 2 {
		t.Errorf("%d backoffs, want 2", len(delays))
	}
}

func TestRunRateLimitExhausted(t *testing.T) {
	runner, s := newTestRunner(t)
	const body = `{"error":{"message":"slow down","type":"rate_limit_error"}}`
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{{Status: 429, Body: body}}})

	oldSleep := sleepFor
	t.Cleanup(func() { sleepFor = oldSleep })
	sleepFor = func(ctx context.Context, d time.Duration) error {
		<-ctx.Done()
		return ctx.Err()
	}

	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	req := stepRequest(t, dir, path)
	req.Timeout = 25 * time.Millisecond

	_, err := runner.Run(context.Background(), req)
	if !errors.Is(err, ErrRateLimit) {
		t.Fatalf("Run error = %v, want ErrRateLimit", err)
	}
	if errors.Is(err, ErrTimeout) {
		t.Errorf("Run error = %v, a rate-limited step must not read as a plain timeout", err)
	}
}

func TestRunBadToolArgs(t *testing.T) {
	runner, s := newTestRunner(t)
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{
		{ToolCalls: []fakegw.ToolCall{{
			ID: "call_1", Name: "bash", Arguments: "{not json",
		}}},
		{Final: "recovered"},
	}})

	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	res, err := runner.Run(context.Background(), stepRequest(t, dir, path))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Final != "recovered" {
		t.Errorf("Final = %q, want recovered", res.Final)
	}

	messages := readTranscript(t, path).Messages()
	var result string
	for _, m := range messages {
		if m.Role == "tool" {
			result = m.Content
		}
	}
	if !strings.HasPrefix(result, "ERROR:") {
		t.Errorf("tool result = %q, want an ERROR string", result)
	}
	calls := s.Calls()
	second := calls[len(calls)-1].Messages
	last := second[len(second)-1]
	if last.Role != "tool" || !strings.HasPrefix(last.Content, "ERROR:") {
		t.Errorf("last message of the second call = %+v, want the ERROR tool result", last)
	}
}

func TestRunTurnAndTokenLimits(t *testing.T) {
	t.Run("turn limit", func(t *testing.T) {
		runner, s := newTestRunner(t)
		s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{
			{ToolCalls: []fakegw.ToolCall{{ID: "call_1", Name: "bash", Arguments: `{"command":"true"}`}}},
		}})

		dir := t.TempDir()
		path := filepath.Join(t.TempDir(), "step.jsonl")
		req := stepRequest(t, dir, path)
		req.MaxTurns = 3
		req.MaxTokens = 0

		res, err := runner.Run(context.Background(), req)
		if !errors.Is(err, ErrTurnLimit) {
			t.Fatalf("Run error = %v, want ErrTurnLimit", err)
		}
		if res.Usage.Turns != 3 {
			t.Errorf("Usage.Turns = %d, want 3", res.Usage.Turns)
		}
		if got := len(s.Calls()); got != 3 {
			t.Errorf("%d calls, want 3", got)
		}
		if len(readTranscript(t, path).Messages()) == 0 {
			t.Error("the transcript was not kept")
		}
	})

	t.Run("token limit", func(t *testing.T) {
		runner, s := newTestRunner(t)
		s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{
			{
				ToolCalls:        []fakegw.ToolCall{{ID: "call_1", Name: "bash", Arguments: `{"command":"true"}`}},
				PromptTokens:     60,
				CompletionTokens: 60,
			},
		}})

		dir := t.TempDir()
		path := filepath.Join(t.TempDir(), "step.jsonl")
		req := stepRequest(t, dir, path)
		req.MaxTurns = 10
		req.MaxTokens = 100

		res, err := runner.Run(context.Background(), req)
		if !errors.Is(err, ErrCostLimit) {
			t.Fatalf("Run error = %v, want ErrCostLimit", err)
		}
		if res.Usage.Turns != 1 {
			t.Errorf("Usage.Turns = %d, want 1", res.Usage.Turns)
		}
		if got := len(s.Calls()); got != 1 {
			t.Errorf("%d calls, want 1", got)
		}
		if len(readTranscript(t, path).Messages()) == 0 {
			t.Error("the transcript was not kept")
		}
	})
}

func TestRunResume(t *testing.T) {
	runner, s := newTestRunner(t)
	path := filepath.Join(t.TempDir(), "step.jsonl")
	dir := t.TempDir()

	// A step that calls a tool and then fails at the gateway, leaving a
	// transcript holding the conversation so far.
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{
		{ToolCalls: []fakegw.ToolCall{{ID: "call_1", Name: "bash", Arguments: `{"command":"true"}`}}},
		{Status: 500, Body: `{"error":{"message":"boom","type":"server_error"}}`},
	}})
	first := stepRequest(t, dir, path)
	if _, err := runner.Run(context.Background(), first); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("first Run error = %v, want ErrUnavailable", err)
	}
	if got := len(readTranscript(t, path).Messages()); got != 4 {
		t.Fatalf("%d messages after the interrupted step, want 4", got)
	}

	// Resume replays that conversation and continues from it.
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{{Final: "finished"}}})
	resumed := stepRequest(t, dir, path)
	resumed.Resume = true
	resumed.Prime = "new prime"
	resumed.Prompt = "new prompt"
	res, err := runner.Run(context.Background(), resumed)
	if err != nil {
		t.Fatalf("resumed Run: %v", err)
	}
	if res.Final != "finished" {
		t.Errorf("Final = %q, want finished", res.Final)
	}
	calls := s.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d calls after the resume, want 1", len(calls))
	}
	replayed := calls[0].Messages
	var contents []string
	for _, m := range replayed {
		contents = append(contents, m.Content)
	}
	joined := strings.Join(contents, "\n")
	if !strings.Contains(joined, "prime text") || !strings.Contains(joined, "do the work") {
		t.Errorf("replayed messages %v, want the old conversation", contents)
	}
	if strings.Contains(joined, "new prompt") || strings.Contains(joined, "new prime") {
		t.Errorf("replayed messages %v carry the new prompt", contents)
	}
	if last := replayed[len(replayed)-1]; last.Role != "tool" {
		t.Errorf("last replayed message = %+v, want the tool result", last)
	}

	// Without Resume the step starts over: only the new prompt is sent.
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{{Final: "fresh"}}})
	fresh := stepRequest(t, dir, path)
	fresh.Prime = ""
	fresh.Prompt = "start over"
	if _, err := runner.Run(context.Background(), fresh); err != nil {
		t.Fatalf("fresh Run: %v", err)
	}
	calls = s.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d calls after the fresh run, want 1", len(calls))
	}
	if got := calls[0].Messages; len(got) != 1 || got[0].Content != "start over" {
		t.Errorf("fresh call messages = %+v, want only the new prompt", got)
	}
}

func TestRunResumeAfterKillDuringTool(t *testing.T) {
	// A kill during tool execution leaves the assistant's tool call written and
	// its tool result missing. That tail is unusable — the gateway refuses an
	// unanswered call — so the resume drops the unfinished turn and continues
	// from the last complete one.
	calls := []ToolCall{
		{ID: "call_a", Name: "bash", Arguments: `{"command":"true"}`},
		{ID: "call_b", Name: "bash", Arguments: `{"command":"true"}`},
	}
	cases := []struct {
		name string
		tail []Message
	}{
		{name: "no tool result", tail: []Message{
			{Role: "assistant", ToolCalls: calls[:1]},
		}},
		{name: "one of two results", tail: []Message{
			{Role: "assistant", ToolCalls: calls},
			{Role: "tool", ToolCallID: "call_a", Content: "ok"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner, s := newTestRunner(t)
			path := filepath.Join(t.TempDir(), "step.jsonl")
			dir := t.TempDir()

			tr, err := OpenTranscript(path)
			if err != nil {
				t.Fatalf("OpenTranscript: %v", err)
			}
			for _, m := range append([]Message{
				{Role: "user", Content: "prime text"},
				{Role: "user", Content: "do the work"},
			}, tc.tail...) {
				if err := tr.AppendMessage(m); err != nil {
					t.Fatalf("AppendMessage: %v", err)
				}
			}

			s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{{Final: "done"}}})
			req := stepRequest(t, dir, path)
			req.Resume = true

			res, err := runner.Run(context.Background(), req)
			if err != nil {
				t.Fatalf("resumed Run: %v", err)
			}
			if res.Final != "done" {
				t.Errorf("Final = %q, want done", res.Final)
			}

			calls := s.Calls()
			if len(calls) != 1 {
				t.Fatalf("%d calls after the resume, want 1", len(calls))
			}
			sent := calls[0].Messages
			if len(sent) != 2 {
				t.Fatalf("%d messages replayed, want the two user messages: %+v", len(sent), sent)
			}
			for _, m := range sent {
				if m.Role == "assistant" || len(m.ToolCalls) > 0 {
					t.Errorf("the unfinished turn was replayed: %+v", m)
				}
			}
		})
	}
}

// An unusable transcript does not halt the run: the step starts over, primed
// with the memory and told that earlier work may exist.
func TestRunResumeUnusableTranscriptStartsOver(t *testing.T) {
	runner, s := newTestRunner(t)
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	if err := os.WriteFile(path, []byte("{not a record}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{{Final: "fresh"}}})
	req := stepRequest(t, dir, path)
	req.Resume = true
	res, err := runner.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("resumed Run on an unusable transcript: %v", err)
	}
	if res.Final != "fresh" {
		t.Errorf("Final = %q, want fresh", res.Final)
	}

	calls := s.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d calls after the resume, want 1", len(calls))
	}
	sent := calls[0].Messages
	if len(sent) != 2 || sent[0].Content != "prime text" || sent[1].Content != "do the work" {
		t.Errorf("messages = %+v, want the prime and the prompt fresh", sent)
	}
	// The unusable file was replaced by a readable transcript of the new step.
	tr, err := OpenTranscript(path)
	if err != nil {
		t.Fatalf("OpenTranscript after starting over: %v", err)
	}
	got := tr.Messages()
	if len(got) < 2 || got[0].Content != "prime text" || got[1].Content != "do the work" {
		t.Errorf("the new transcript messages = %+v, want the prime and the prompt", got)
	}
}

func TestRunSteerAfterEnd(t *testing.T) {
	runner, s := newTestRunner(t)
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{{Final: "done"}}})

	steer := make(chan string, 1)
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	req := stepRequest(t, dir, path)
	req.Steer = steer

	res, err := runner.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Final != "done" {
		t.Errorf("Final = %q, want done", res.Final)
	}
	// A note sent after the step ended has no reader; it is dropped safely.
	steer <- "too late"
	close(steer)
}

func TestRunReadOnly(t *testing.T) {
	runner, s := newTestRunner(t)
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{
		{ToolCalls: []fakegw.ToolCall{{
			ID: "call_1", Name: "write_file", Arguments: `{"path":"blocked.txt","content":"hi"}`,
		}}},
		{Final: "done"},
	}})

	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	req := stepRequest(t, dir, path)
	req.ReadOnly = true

	res, err := runner.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Final != "done" {
		t.Errorf("Final = %q, want done", res.Final)
	}
	if _, err := os.Stat(filepath.Join(dir, "blocked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a read-only step created blocked.txt (stat error %v)", err)
	}
	var result string
	for _, m := range readTranscript(t, path).Messages() {
		if m.Role == "tool" {
			result = m.Content
		}
	}
	if !strings.HasPrefix(result, "ERROR:") {
		t.Errorf("tool result = %q, want an ERROR string", result)
	}
}

func TestRunTimeout(t *testing.T) {
	runner, s := newTestRunner(t)
	s.Script(fakegw.Rule{Match: "", Responses: []fakegw.Response{{Final: "never"}}})

	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "step.jsonl")
	req := stepRequest(t, dir, path)
	req.Timeout = time.Nanosecond

	if _, err := runner.Run(context.Background(), req); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Run error = %v, want ErrTimeout", err)
	}
}
