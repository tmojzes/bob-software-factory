package fakegw

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/gateway"
)

// newServer starts a fake gateway that validates like the named profile.
func newServer(t *testing.T, name string) *Server {
	t.Helper()
	p, ok := gateway.ProfileByName(name)
	if !ok {
		t.Fatalf("no %s profile", name)
	}
	return New(t, p)
}

// postChat posts body to the server's chat completions path.
func postChat(t *testing.T, s *Server, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(s.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// readAll reads the response body.
func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// doc decodes body as a JSON object.
func doc(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, body)
	}
	return m
}

// field is a member of m, as a JSON object.
func field(t *testing.T, m map[string]any, name string) map[string]any {
	t.Helper()
	v, ok := m[name].(map[string]any)
	if !ok {
		t.Fatalf("%q is not a JSON object: %v", name, m[name])
	}
	return v
}

// list is a member of m, as a JSON array.
func list(t *testing.T, m map[string]any, name string) []any {
	t.Helper()
	v, ok := m[name].([]any)
	if !ok {
		t.Fatalf("%q is not a JSON array: %v", name, m[name])
	}
	return v
}

// text is a member of m, as a string.
func text(t *testing.T, m map[string]any, name string) string {
	t.Helper()
	v, ok := m[name].(string)
	if !ok {
		t.Fatalf("%q is not a string: %v", name, m[name])
	}
	return v
}

func TestScriptedConversation(t *testing.T) {
	s := newServer(t, "litellm")
	s.Script(Rule{Match: "write the file", Responses: []Response{
		{ToolCalls: []ToolCall{{ID: "call_1", Name: "bash", Arguments: `{"command":"touch out"}`}}},
		{Final: "all done", PromptTokens: 11, CompletionTokens: 7},
	}})

	first := postChat(t, s, `{"model":"test-model","messages":[{"role":"user","content":"please write the file"}]}`)
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first status %d: %s", first.StatusCode, readAll(t, first))
	}
	firstDoc := doc(t, readAll(t, first))
	choice := list(t, firstDoc, "choices")[0].(map[string]any)
	if got := text(t, choice, "finish_reason"); got != "tool_calls" {
		t.Errorf("first finish_reason %q, want tool_calls", got)
	}
	msg := field(t, choice, "message")
	if got := text(t, msg, "role"); got != "assistant" {
		t.Errorf("first role %q, want assistant", got)
	}
	tc := list(t, msg, "tool_calls")[0].(map[string]any)
	if got := text(t, tc, "id"); got != "call_1" {
		t.Errorf("tool call id %q, want call_1", got)
	}
	fn := field(t, tc, "function")
	if got := text(t, fn, "name"); got != "bash" {
		t.Errorf("tool name %q, want bash", got)
	}
	if got := text(t, fn, "arguments"); got != `{"command":"touch out"}` {
		t.Errorf("tool arguments %q", got)
	}

	second := postChat(t, s, `{"model":"test-model","messages":[
		{"role":"user","content":"please write the file"},
		{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"touch out\"}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"created"}
	]}`)
	if second.StatusCode != http.StatusOK {
		t.Fatalf("second status %d: %s", second.StatusCode, readAll(t, second))
	}
	secondDoc := doc(t, readAll(t, second))
	secondChoice := list(t, secondDoc, "choices")[0].(map[string]any)
	if got := text(t, secondChoice, "finish_reason"); got != "stop" {
		t.Errorf("second finish_reason %q, want stop", got)
	}
	if got := text(t, field(t, secondChoice, "message"), "content"); got != "all done" {
		t.Errorf("second content %q, want all done", got)
	}
	usage := field(t, secondDoc, "usage")
	if got := usage["prompt_tokens"]; got != float64(11) {
		t.Errorf("prompt_tokens %v, want 11", got)
	}
	if got := usage["completion_tokens"]; got != float64(7) {
		t.Errorf("completion_tokens %v, want 7", got)
	}

	calls := s.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	for i, c := range calls {
		if c.Model != "test-model" {
			t.Errorf("call %d model %q, want test-model", i, c.Model)
		}
		if c.User != "please write the file" {
			t.Errorf("call %d user %q", i, c.User)
		}
	}

	// The second call carried the whole conversation, tool call and result
	// included, which is what a resume replays.
	sent := calls[1].Messages
	if len(sent) != 3 {
		t.Fatalf("second call carried %d messages, want 3: %+v", len(sent), sent)
	}
	if sent[0].Role != "user" || sent[0].Content != "please write the file" {
		t.Errorf("first message = %+v", sent[0])
	}
	if sent[1].Role != "assistant" || len(sent[1].ToolCalls) != 1 || sent[1].ToolCalls[0].Name != "bash" {
		t.Errorf("second message = %+v, want the assistant's tool call", sent[1])
	}
	if sent[2].Role != "tool" || sent[2].ToolCallID != "call_1" || sent[2].Content != "created" {
		t.Errorf("third message = %+v, want the tool result", sent[2])
	}
}

func TestUnpairedToolCallRejected(t *testing.T) {
	s := newServer(t, "litellm")
	s.Script(Rule{Match: "", Responses: []Response{{Final: "ok"}}})

	// The assistant calls a tool and no tool message answers it, which the
	// real gateway refuses the same way.
	resp := postChat(t, s, `{"model":"m","messages":[
		{"role":"user","content":"go"},
		{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{}"}}]}
	]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", resp.StatusCode, readAll(t, resp))
	}
	if got := doc(t, readAll(t, resp))["error"]; got == nil {
		t.Error("no error object in the refusal")
	}
	if got := len(s.Calls()); got != 1 {
		t.Errorf("%d calls recorded, want 1", got)
	}

	// The same turn with its tool result is accepted.
	resp = postChat(t, s, `{"model":"m","messages":[
		{"role":"user","content":"go"},
		{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"ok"}
	]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("paired status %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
}

func TestProfileValidation(t *testing.T) {
	const strict = `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"bash","strict":true,"parameters":{}}}]}`
	const reasoning = `{"model":"m","reasoning_effort":"high",
		"messages":[{"role":"user","content":"hi"}]}`

	cases := []struct {
		name       string
		profile    string
		body       string
		wantStatus int
		wantType   string
	}{
		{"bob rejects strict", "bob", strict, http.StatusUnprocessableEntity, "application/problem+json"},
		{"bob rejects reasoning_effort", "bob", reasoning, http.StatusUnprocessableEntity, "application/problem+json"},
		{"litellm accepts strict", "litellm", strict, http.StatusOK, "application/json"},
		{"litellm accepts reasoning_effort", "litellm", reasoning, http.StatusOK, "application/json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer(t, tc.profile)
			s.Script(Rule{Match: "", Responses: []Response{{Final: "ok"}}})
			resp := postChat(t, s, tc.body)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", resp.StatusCode, tc.wantStatus, readAll(t, resp))
			}
			if got := resp.Header.Get("Content-Type"); got != tc.wantType {
				t.Errorf("Content-Type %q, want %q", got, tc.wantType)
			}
			if tc.wantStatus == http.StatusUnprocessableEntity {
				problem := doc(t, readAll(t, resp))
				if got := problem["status"]; got != float64(http.StatusUnprocessableEntity) {
					t.Errorf("problem status %v", got)
				}
				if text(t, problem, "detail") == "" {
					t.Error("no problem detail")
				}
			}
		})
	}
}

func TestStreaming(t *testing.T) {
	s := newServer(t, "litellm")
	s.Script(Rule{Match: "", Responses: []Response{{
		Reasoning: "let me think", Final: "hello there",
		PromptTokens: 9, CompletionTokens: 4,
	}}})

	resp := postChat(t, s, `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp))
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Errorf("Content-Type %q, want text/event-stream", got)
	}

	var reasoning, content strings.Builder
	reasoningAt, contentAt := -1, -1
	sawRole, done := false, false
	finish := ""
	var usage map[string]any
	for i, line := range strings.Split(readAll(t, resp), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			done = true
			continue
		}
		chunk := doc(t, data)
		if got := text(t, chunk, "object"); got != "chat.completion.chunk" {
			t.Errorf("chunk object %q", got)
		}
		if u, ok := chunk["usage"].(map[string]any); ok {
			usage = u
		}
		for _, c := range list(t, chunk, "choices") {
			choice := c.(map[string]any)
			delta := field(t, choice, "delta")
			if role, _ := delta["role"].(string); role != "" {
				if role != "assistant" {
					t.Errorf("role %q, want assistant", role)
				}
				sawRole = true
			}
			if r, _ := delta["reasoning_content"].(string); r != "" {
				reasoning.WriteString(r)
				if reasoningAt == -1 {
					reasoningAt = i
				}
			}
			if ct, _ := delta["content"].(string); ct != "" {
				content.WriteString(ct)
				if contentAt == -1 {
					contentAt = i
				}
			}
			if f, ok := choice["finish_reason"].(string); ok {
				finish = f
			}
		}
	}
	if !sawRole {
		t.Error("no role chunk")
	}
	if got := reasoning.String(); got != "let me think" {
		t.Errorf("reasoning %q, want let me think", got)
	}
	if got := content.String(); got != "hello there" {
		t.Errorf("content %q, want hello there", got)
	}
	if reasoningAt == -1 || contentAt == -1 || reasoningAt >= contentAt {
		t.Errorf("reasoning at %d, content at %d: want reasoning first", reasoningAt, contentAt)
	}
	if finish != "stop" {
		t.Errorf("finish_reason %q, want stop", finish)
	}
	if !done {
		t.Error("no [DONE]")
	}
	if usage == nil {
		t.Fatal("no usage chunk")
	}
	if got := usage["prompt_tokens"]; got != float64(9) {
		t.Errorf("prompt_tokens %v, want 9", got)
	}
	if got := usage["completion_tokens"]; got != float64(4) {
		t.Errorf("completion_tokens %v, want 4", got)
	}
	if got := usage["total_tokens"]; got != float64(13) {
		t.Errorf("total_tokens %v, want 13", got)
	}
}

func TestStreamingWithoutIncludeUsage(t *testing.T) {
	s := newServer(t, "litellm")
	s.Script(Rule{Match: "", Responses: []Response{{Final: "hello"}}})
	resp := postChat(t, s, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp))
	}
	for _, line := range strings.Split(readAll(t, resp), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		if _, ok := doc(t, strings.TrimPrefix(line, "data: "))["usage"]; ok {
			t.Error("usage chunk sent without include_usage")
		}
	}
}

func TestErrorStatus(t *testing.T) {
	s := newServer(t, "litellm")
	const body = `{"error":{"message":"rate limited","type":"rate_limit_error"}}`
	s.Script(Rule{Match: "slow down", Responses: []Response{{Status: http.StatusTooManyRequests, Body: body}}})

	resp := postChat(t, s, `{"model":"m","messages":[{"role":"user","content":"slow down"}]}`)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", resp.StatusCode)
	}
	if got := readAll(t, resp); got != body {
		t.Errorf("body %q, want %q", got, body)
	}
}

func TestRulesFirstMatchWinsAndLastRepeats(t *testing.T) {
	s := newServer(t, "litellm")
	s.Script(
		Rule{Match: "alpha", Responses: []Response{{Final: "one"}, {Final: "two"}}},
		Rule{Match: "", Responses: []Response{{Final: "other"}}},
	)
	for i, want := range []string{"one", "two", "two", "other"} {
		user := "alpha"
		if i == 3 {
			user = "beta"
		}
		resp := postChat(t, s, `{"model":"m","messages":[{"role":"user","content":"`+user+`"}]}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp))
		}
		d := doc(t, readAll(t, resp))
		choice := list(t, d, "choices")[0].(map[string]any)
		if got := text(t, field(t, choice, "message"), "content"); got != want {
			t.Errorf("answer %d %q, want %q", i, got, want)
		}
	}
}
