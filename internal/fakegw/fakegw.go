// Package fakegw is the fake Bob gateway that tests run their runtime
// against: an httptest server speaking OpenAI chat completions, with the
// validator quirks of the gateway profile it is given and scriptable answers.
//
// A test calls New, then Script. New uses t.Cleanup to close the server, so it
// cannot be used in a test that calls t.Parallel, or in its subtests.
package fakegw

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/gateway"
)

// Rule answers the requests whose last user message contains Match, as far as
// the rule is the first one that does. Its Responses are handed out in order,
// one per request, and the last one repeats. An empty Match matches every
// request. A rule without responses answers with an empty success.
//
// RepeatFrom makes the exhausted responses start again at that index instead
// of repeating the last one. A step that takes several requests, such as a
// tool call and then the answer, is then repeated whole, as a caller that
// scripts answers rather than requests wants. Nil keeps the last-response
// behaviour.
type Rule struct {
	Match      string
	Responses  []Response
	RepeatFrom *int
}

// Response is one answer of the fake gateway.
type Response struct {
	// Final is the final text of the answer, in message.content or in the
	// content deltas of a stream.
	Final string
	// Reasoning is the reasoning of the answer, in message.reasoning_content
	// or in the reasoning_content deltas before the content, as the real
	// gateway sends it.
	Reasoning string
	// ToolCalls are the calls of the answer. They are data only: the runtime
	// under test decides whether to run them, and the fake never runs
	// anything.
	ToolCalls []ToolCall
	// PromptTokens and CompletionTokens are the usage of the answer.
	PromptTokens, CompletionTokens int64
	// Status is the HTTP status of the answer. Zero is 200, unless Body is
	// set, and then it is also 200.
	Status int
	// Body is a raw body, written as it is with Status. A Status with an
	// empty Body writes an empty body.
	Body string
	// Stream answers with SSE chunks even if the request did not ask for a
	// stream. A request with stream set is always answered with SSE.
	Stream bool
	// Delay waits before the answer, for a step that a test needs to still be
	// running. The wait ends with the request's context, as a real gateway's
	// answer would.
	Delay time.Duration
}

// ToolCall is one tool call of an answer: its id, the tool's name, and the
// call's JSON arguments as a string, exactly as the gateway sends them.
type ToolCall struct {
	ID, Name, Arguments string
}

// Call is what one chat completion request asked: its model, its last user
// message, which is what the rules match against, and every message it sent,
// so a test can see the history a resumed step replayed.
type Call struct {
	Model    string
	User     string
	Messages []Message
}

// Message is one message a request carried, as the caller sent it.
type Message struct {
	Role       string
	Content    string
	ToolCallID string
	ToolCalls  []ToolCall
}

// Server is a fake gateway. URL is the base the runtime points its profile at:
// the server answers chat completions on any path under it.
type Server struct {
	URL string

	profile gateway.Profile

	mu    sync.Mutex
	rules []Rule
	next  []int // next[i] is the response of rules[i] the next request gets
	calls []Call
}

// New starts a fake gateway that validates requests like profile's gateway,
// and closes it when t ends.
func New(t testing.TB, profile gateway.Profile) *Server {
	t.Helper()
	s := &Server{profile: profile}
	ts := httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(ts.Close)
	s.URL = ts.URL
	return s
}

// Script makes the server follow rules, and starts a fresh record of calls
// and responses.
func (s *Server) Script(rules ...Rule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules = append([]Rule(nil), rules...)
	s.next = make([]int, len(rules))
	s.calls = nil
}

// Calls returns the requests the server has answered since the last Script,
// in the order it recorded them.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// chatRequest is what the handler reads of one request.
type chatRequest struct {
	model        string
	lastUser     string
	messages     []Message
	stream       bool
	includeUsage bool
	doc          map[string]any
}

// handle answers one chat completion request.
func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "fakegw: only POST chat completions", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "reading the request: "+err.Error())
		return
	}
	req, err := decodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "the request is not a chat completion: "+err.Error())
		return
	}
	s.record(req)
	if detail := pairingProblem(req.doc); detail != "" {
		writeError(w, http.StatusBadRequest, detail)
		return
	}
	if detail := s.profileProblem(req.doc); detail != "" {
		writeProblem(w, detail)
		return
	}
	resp := s.nextResponse(req.lastUser)
	if resp.Delay > 0 {
		timer := time.NewTimer(resp.Delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
	}
	if resp.Status != 0 || resp.Body != "" {
		status := resp.Status
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		// A client that has gone away is no failure of the fake.
		_, _ = io.WriteString(w, resp.Body)
		return
	}
	if req.stream || resp.Stream {
		s.writeStream(w, req, resp)
		return
	}
	s.writeCompletion(w, req, resp)
}

// decodeRequest reads the fields the fake cares about, and keeps the decoded
// body for the profile's validation.
func decodeRequest(body []byte) (*chatRequest, error) {
	var d map[string]any
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, err
	}
	req := &chatRequest{doc: d}
	req.model, _ = d["model"].(string)
	req.stream, _ = d["stream"].(bool)
	if opts := object(d["stream_options"]); opts != nil {
		req.includeUsage, _ = opts["include_usage"].(bool)
	}
	for _, m := range jsonList(d["messages"]) {
		msg := object(m)
		sent := Message{
			Role:       stringField(msg, "role"),
			Content:    contentText(msg["content"]),
			ToolCallID: stringField(msg, "tool_call_id"),
		}
		if sent.Role == "user" {
			req.lastUser = sent.Content
		}
		for _, tc := range jsonList(msg["tool_calls"]) {
			call := object(tc)
			fn := object(call["function"])
			sent.ToolCalls = append(sent.ToolCalls, ToolCall{
				ID:        stringField(call, "id"),
				Name:      stringField(fn, "name"),
				Arguments: stringField(fn, "arguments"),
			})
		}
		req.messages = append(req.messages, sent)
	}
	return req, nil
}

// stringField is m[name] as a string, or "" when it is absent or not one.
func stringField(m map[string]any, name string) string {
	s, _ := m[name].(string)
	return s
}

// contentText is a message content as text: a string, or the text parts of a
// multimodal content array.
func contentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, part := range c {
			p := object(part)
			if s, ok := p["text"].(string); ok {
				b.WriteString(s)
			}
		}
		return b.String()
	}
	return ""
}

// pairingProblem is why the messages are not a valid conversation, or "" if
// they are: every assistant tool call must be answered by a tool message
// carrying its id before the next turn, which is what the real gateway
// requires and refuses with HTTP 400. A test script asking for an unpaired
// call still gets it back — the runtime under test decides whether to run it.
func pairingProblem(d map[string]any) string {
	pending := map[string]bool{}
	for i, m := range jsonList(d["messages"]) {
		msg := object(m)
		switch role, _ := msg["role"].(string); role {
		case "assistant":
			if len(pending) > 0 {
				return fmt.Sprintf("messages[%d]: the assistant's tool calls have no tool results", i)
			}
			for _, tc := range jsonList(msg["tool_calls"]) {
				pending[stringField(object(tc), "id")] = true
			}
		case "tool":
			id := stringField(msg, "tool_call_id")
			if !pending[id] {
				return fmt.Sprintf("messages[%d]: tool message answers no pending call id %q", i, id)
			}
			delete(pending, id)
		default:
			if len(pending) > 0 {
				return fmt.Sprintf("messages[%d]: the assistant's tool calls have no tool results", i)
			}
		}
	}
	if len(pending) > 0 {
		return "the assistant's last tool calls have no tool results"
	}
	return ""
}

// profileProblem is why profile's gateway would refuse the request, or "" if
// it would accept it. It mirrors the fields the profile's transport strips:
// the gateway rejects what it will not take.
func (s *Server) profileProblem(d map[string]any) string {
	if s.profile.StripStrict {
		for i, tool := range jsonList(d["tools"]) {
			fn := object(object(tool)["function"])
			if _, ok := fn["strict"]; ok {
				return fmt.Sprintf("tools[%d].function.strict is not accepted by the %s gateway", i, s.profile.Name)
			}
		}
	}
	if s.profile.StripReasoning {
		if _, ok := d["reasoning_effort"]; ok {
			return fmt.Sprintf("reasoning_effort is not accepted by the %s gateway", s.profile.Name)
		}
		for i, m := range jsonList(d["messages"]) {
			msg := object(m)
			for _, key := range []string{"reasoning", "reasoning_content"} {
				if _, ok := msg[key]; ok {
					return fmt.Sprintf("messages[%d].%s is not accepted by the %s gateway", i, key, s.profile.Name)
				}
			}
		}
	}
	return ""
}

// record adds the request to the calls, before anything can refuse it.
func (s *Server) record(req *chatRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, Call{
		Model:    req.model,
		User:     req.lastUser,
		Messages: append([]Message(nil), req.messages...),
	})
}

// nextResponse is the response of the first rule that matches user, or a 500
// naming the text when no rule does.
func (s *Server) nextResponse(user string) Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, rule := range s.rules {
		if !strings.Contains(user, rule.Match) {
			continue
		}
		if len(rule.Responses) == 0 {
			return Response{}
		}
		n := s.next[i]
		if n >= len(rule.Responses) {
			if rule.RepeatFrom != nil && *rule.RepeatFrom >= 0 && *rule.RepeatFrom < len(rule.Responses) {
				n = *rule.RepeatFrom
			} else {
				n = len(rule.Responses) - 1
			}
		}
		s.next[i] = n + 1
		return rule.Responses[n]
	}
	return Response{Status: http.StatusInternalServerError, Body: errorBody(
		fmt.Sprintf("fakegw: no rule matches the last user message %q", user))}
}

// The completion bodies. They follow the OpenAI shape the real gateway serves,
// which is what the runtime under test parses.

type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

func newUsage(resp Response) usage {
	return usage{
		PromptTokens:     resp.PromptTokens,
		CompletionTokens: resp.CompletionTokens,
		TotalTokens:      resp.PromptTokens + resp.CompletionTokens,
	}
}

type message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []toolCall `json:"tool_calls,omitempty"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function functionCall `json:"function"`
}

type functionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func (resp Response) toolCalls() []toolCall {
	calls := make([]toolCall, len(resp.ToolCalls))
	for i, tc := range resp.ToolCalls {
		calls[i] = toolCall{
			ID:       tc.ID,
			Type:     "function",
			Function: functionCall{Name: tc.Name, Arguments: tc.Arguments},
		}
	}
	return calls
}

func (resp Response) finishReason() string {
	if len(resp.ToolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

type completionChoice struct {
	Index        int     `json:"index"`
	Message      message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

type completion struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
	Usage   usage              `json:"usage"`
}

// writeCompletion answers with one chat.completion.
func (s *Server) writeCompletion(w http.ResponseWriter, req *chatRequest, resp Response) {
	body := completion{
		ID:      "chatcmpl-fakegw",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.model,
		Choices: []completionChoice{{
			Index: 0,
			Message: message{
				Role:             "assistant",
				Content:          resp.Final,
				ReasoningContent: resp.Reasoning,
				ToolCalls:        resp.toolCalls(),
			},
			FinishReason: resp.finishReason(),
		}},
		Usage: newUsage(resp),
	}
	w.Header().Set("Content-Type", "application/json")
	// A client that has gone away is no failure of the fake.
	_ = json.NewEncoder(w).Encode(body)
}

// The streaming bodies: chat.completion.chunk objects in SSE data lines.

type delta struct {
	Role             string          `json:"role,omitempty"`
	Content          string          `json:"content,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        []deltaToolCall `json:"tool_calls,omitempty"`
}

type deltaToolCall struct {
	Index    int          `json:"index"`
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function functionCall `json:"function"`
}

type chunkChoice struct {
	Index        int     `json:"index"`
	Delta        delta   `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

type chunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []chunkChoice `json:"choices"`
	Usage   *usage        `json:"usage,omitempty"`
}

// writeStream answers with SSE chunks: the role, the reasoning, the content
// or the tool calls, the finish, the usage when the request asked for it, and
// the [DONE] sentinel.
func (s *Server) writeStream(w http.ResponseWriter, req *chatRequest, resp Response) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flush, _ := w.(http.Flusher)
	send := func(c chunk) {
		b, err := json.Marshal(c)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flush != nil {
			flush.Flush()
		}
	}

	base := chunk{
		ID:      "chatcmpl-fakegw",
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   req.model,
	}
	chunks := []chunk{
		{Choices: []chunkChoice{{Delta: delta{Role: "assistant"}}}},
	}
	if resp.Reasoning != "" {
		chunks = append(chunks, chunk{Choices: []chunkChoice{{Delta: delta{ReasoningContent: resp.Reasoning}}}})
	}
	if calls := resp.toolCalls(); len(calls) > 0 {
		streamCalls := make([]deltaToolCall, len(calls))
		for i, tc := range calls {
			streamCalls[i] = deltaToolCall{Index: i, ID: tc.ID, Type: tc.Type, Function: tc.Function}
		}
		chunks = append(chunks, chunk{Choices: []chunkChoice{{Delta: delta{ToolCalls: streamCalls}}}})
	} else {
		chunks = append(chunks, chunk{Choices: []chunkChoice{{Delta: delta{Content: resp.Final}}}})
	}
	finish := resp.finishReason()
	chunks = append(chunks, chunk{Choices: []chunkChoice{{FinishReason: &finish}}})
	if req.includeUsage {
		u := newUsage(resp)
		chunks = append(chunks, chunk{Choices: []chunkChoice{}, Usage: &u})
	}
	for _, c := range chunks {
		c.ID = base.ID
		c.Object = base.Object
		c.Created = base.Created
		c.Model = base.Model
		send(c)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flush != nil {
		flush.Flush()
	}
}

// writeError writes a JSON error body.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// A client that has gone away is no failure of the fake.
	_, _ = io.WriteString(w, errorBody(message))
}

// errorBody is a JSON error object.
func errorBody(message string) string {
	b, err := json.Marshal(map[string]any{
		"error": map[string]any{"message": message, "type": "fakegw_error"},
	})
	if err != nil {
		return `{"error":{"message":"fakegw"}}`
	}
	return string(b)
}

// writeProblem is the 422 the real gateway answers with when its validator
// refuses a request: an RFC 7807 problem document.
func writeProblem(w http.ResponseWriter, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	body, err := json.Marshal(map[string]any{
		"type":   "invalid_request_error",
		"title":  "Unprocessable Entity",
		"status": http.StatusUnprocessableEntity,
		"detail": detail,
	})
	if err != nil {
		return
	}
	// A client that has gone away is no failure of the fake.
	_, _ = w.Write(body)
}

// object is v as a JSON object, or nil if it is not one.
func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// jsonList is v as a JSON array, or nil if it is not one.
func jsonList(v any) []any {
	l, _ := v.([]any)
	return l
}
