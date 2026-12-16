// Package runtime runs an agent step: the types a step exchanges, the ways it
// fails, and the transcript an interrupted step resumes from.
package runtime

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// Agent is the role a step runs as.
type Agent string

const (
	Planner Agent = "planner"
	Builder Agent = "builder"
	Tester  Agent = "tester"
	// Manager makes the decisions of a managed job.
	Manager Agent = "manager"
	// GateFinder reads a repo for `factory init` and proposes its gates.
	GateFinder Agent = "gate-finder"
)

// Worker is the agent that does piece k of a pass.
func Worker(k int) Agent {
	return Agent("worker-" + strconv.Itoa(k))
}

// Reviewer is the agent that reviews the named aspect of a change.
func Reviewer(name string) Agent {
	return Agent("reviewer-" + name)
}

// The ways a step can end without succeeding. A cancelled context is
// context.Canceled; a step that runs past its wall clock is ErrTimeout.
var (
	// ErrUnavailable: the gateway is unreachable, its key was rejected, there
	// is no credit, or it answered with an error page.
	ErrUnavailable = errors.New("gateway is unavailable")
	// ErrRateLimit: the gateway is rate limiting, so the step backed off and
	// retried until its wall clock ran out.
	ErrRateLimit = errors.New("gateway rate limited the step")
	// ErrTurnLimit: the step used up its turn budget.
	ErrTurnLimit = errors.New("step reached its turn limit")
	// ErrFailed: the step failed or gave no usable result.
	ErrFailed = errors.New("step failed")
	// ErrTimeout aliases proc.ErrTimeout, which the engine already checks.
	ErrTimeout = proc.ErrTimeout
)

// Usage is what a step has used so far.
type Usage struct {
	PromptTokens     int64
	CompletionTokens int64
	// CachedTokens is the part of PromptTokens the gateway served its cache.
	CachedTokens int64
	// Turns is the number of model responses, and Calls the number of HTTP
	// requests made to get them.
	Turns int
	Calls int
}

// Total is the tokens billed: prompt and completion. Cached tokens are part
// of the prompt and are not counted again.
func (u Usage) Total() int64 {
	return u.PromptTokens + u.CompletionTokens
}

// ToolCall is one call of a tool by the model.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Message is one message of a conversation, as the chat completions API has
// it.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Name       string     `json:"name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

// Event is one thing that happened during a step, for a viewer and the
// transcript.
type Event struct {
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"`
	Text     string    `json:"text"`
	ToolCall ToolCall  `json:"tool_call"`
}

// classifyHTTP turns a failed gateway response into the step's error
// taxonomy.
func classifyHTTP(status int, body string) error {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%w: key rejected (HTTP %d)", ErrUnavailable, status)
	case status == http.StatusPaymentRequired:
		return fmt.Errorf("%w: no credit (HTTP %d)", ErrUnavailable, status)
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("%w (HTTP %d)", ErrRateLimit, status)
	case status >= 500:
		return fmt.Errorf("%w: gateway error (HTTP %d)", ErrUnavailable, status)
	case looksLikeHTML(body):
		return fmt.Errorf("%w: gateway answered an HTML page (HTTP %d)", ErrUnavailable, status)
	default:
		return fmt.Errorf("%w (HTTP %d)", ErrFailed, status)
	}
}

// looksLikeHTML reports whether body is an HTML page, such as a proxy's error
// page, rather than an API response.
func looksLikeHTML(body string) bool {
	body = strings.ToLower(strings.TrimSpace(body))
	return strings.HasPrefix(body, "<!doctype html") || strings.HasPrefix(body, "<html")
}
