package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/shared"

	"github.com/tmojzes/bob-software-factory/internal/gateway"
	"github.com/tmojzes/bob-software-factory/internal/tools"
)

// Request is one step: the agent, the model it talks to, the directory its
// tools act on, and the budgets it runs under.
type Request struct {
	Agent  Agent
	Model  string
	Dir    string
	Prompt string
	// Prime is the first user message of a fresh step, and Prompt the second.
	Prime string
	// ReadOnly leaves the write and bash tools out of the set.
	ReadOnly bool
	// Protected are the paths writes are refused on, and AllowedProtected the
	// spec's allowances.
	Protected, AllowedProtected []string
	// MaxTokens bounds the tokens billed and MaxTurns the model responses. A
	// value of zero or less is no limit.
	MaxTokens int64
	MaxTurns  int
	// Timeout is the step's wall clock. Zero is no limit.
	Timeout time.Duration
	// Steer carries owner notes, drained between turns into user messages.
	Steer <-chan string
	// TranscriptPath is the step's JSONL log, and Resume replays it instead of
	// starting over.
	TranscriptPath string
	Resume         bool
	// PIDFile records the process group of the step's bash tool while it runs,
	// for proc.KillStale, so a killed factory's child can be reaped. Empty
	// keeps none. A read-only step runs no bash, so it needs none.
	PIDFile string
	// Bus receives the step's events as they happen; nil is no viewer.
	Bus Bus
	// Notes appends an agent's note to its memory. Nil leaves the notes tool
	// out of the set.
	Notes func(string) error
}

// Result is what a step produced: its final text and what it used.
type Result struct {
	Final string
	Usage Usage
}

// Bus is a live viewer of a step's events.
type Bus interface {
	Event(e Event)
}

// Runner runs steps against one gateway, holding its key in memory only.
type Runner struct {
	profile gateway.Profile
	client  openai.Client
}

// The kinds of the events a step emits.
const (
	kindModel      = "model"
	kindToolCall   = "tool-call"
	kindToolResult = "tool-result"
	kindFinal      = "final"
)

// The backoff of a rate-limited call: it starts small and doubles up to a cap,
// and the step's wall clock bounds the retries.
const (
	initialBackoff = 500 * time.Millisecond
	maxBackoff     = 8 * time.Second
)

// sleepFor waits for d, or until ctx ends. It is a variable so a test can run
// a backoff without waiting for it.
var sleepFor = func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// NewRunner returns a runner for the gateway profile p, authenticating with
// key. The key is held in the transport and never logged.
func NewRunner(p gateway.Profile, key string) *Runner {
	// Warm the one-time User-Agent probe here, so the step's first model call
	// does not pay for it.
	_ = gateway.DefaultUserAgent()

	opts := []option.RequestOption{
		option.WithAPIKey(key),
		option.WithHTTPClient(&http.Client{Transport: gateway.NewTransport(p, key, nil)}),
		// The loop does its own rate-limit backoff, so a call is one HTTP
		// request and the usage counts what was really spent.
		option.WithMaxRetries(0),
	}
	if base := p.ModelBase(); base != "" {
		opts = append(opts, option.WithBaseURL(base))
	}
	return &Runner{profile: p, client: openai.NewClient(opts...)}
}

// Run drives one step: it calls the model, executes the tools it asks for,
// replays or records the conversation, and stops at the step's limits with the
// matching sentinel.
func (r *Runner) Run(ctx context.Context, req Request) (Result, error) {
	if req.TranscriptPath == "" {
		return Result{}, errors.New("runtime: the step has no transcript path")
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	transcript, err := openStepTranscript(req.TranscriptPath, req.Resume)
	if err != nil {
		return Result{}, err
	}

	var messages []Message
	if req.Resume {
		messages = transcript.Messages()
	}
	if len(messages) == 0 {
		for _, text := range []string{req.Prime, req.Prompt} {
			if text == "" {
				continue
			}
			if err := transcript.AppendMessage(Message{Role: "user", Content: text}); err != nil {
				return Result{}, err
			}
			messages = append(messages, Message{Role: "user", Content: text})
		}
	}
	if len(messages) == 0 {
		return Result{}, fmt.Errorf("%w: the step has no prompt", ErrFailed)
	}

	set := tools.NewSet(req.Dir, req.ReadOnly, req.Protected, req.AllowedProtected, req.Notes).WithPIDFile(req.PIDFile)
	toolDefs, err := openaiTools(set.Defs())
	if err != nil {
		return Result{}, err
	}

	emit := func(kind, text string, call ToolCall) error {
		e := Event{Time: time.Now(), Kind: kind, Text: text, ToolCall: call}
		if err := transcript.AppendEvent(e); err != nil {
			return err
		}
		if req.Bus != nil {
			req.Bus.Event(e)
		}
		return nil
	}
	appendMessage := func(m Message) error {
		if err := transcript.AppendMessage(m); err != nil {
			return err
		}
		messages = append(messages, m)
		return nil
	}

	steer := req.Steer
	// drainSteer appends every note already queued as a user message, without
	// waiting. A closed channel is emptied once and then disabled, so the loop
	// cannot spin on its zero value.
	drainSteer := func() error {
		for {
			select {
			case note, ok := <-steer:
				if !ok {
					steer = nil
					return nil
				}
				if note == "" {
					continue
				}
				if err := appendMessage(Message{Role: "user", Content: note}); err != nil {
					return err
				}
			default:
				return nil
			}
		}
	}
	usage := Usage{}
	for {
		if err := ctx.Err(); err != nil {
			return Result{Usage: usage}, stepContextError(err)
		}
		if req.MaxTurns > 0 && usage.Turns >= req.MaxTurns {
			return Result{Usage: usage}, ErrTurnLimit
		}
		if req.MaxTokens > 0 && usage.Total() >= req.MaxTokens {
			return Result{Usage: usage}, ErrCostLimit
		}

		params, err := r.params(req.Model, messages, toolDefs)
		if err != nil {
			return Result{Usage: usage}, err
		}
		resp, err := r.complete(ctx, params, &usage)
		if err != nil {
			return Result{Usage: usage}, err
		}

		usage.Turns++
		usage.PromptTokens += resp.Usage.PromptTokens
		usage.CompletionTokens += resp.Usage.CompletionTokens
		usage.CachedTokens += resp.Usage.PromptTokensDetails.CachedTokens
		if len(resp.Choices) == 0 {
			return Result{Usage: usage}, fmt.Errorf("%w: the gateway answered no choices", ErrFailed)
		}

		assistant := assistantMessage(resp)
		if err := appendMessage(assistant); err != nil {
			return Result{Usage: usage}, err
		}
		if err := emit(kindModel, assistant.Content, ToolCall{}); err != nil {
			return Result{Usage: usage}, err
		}

		if len(assistant.ToolCalls) == 0 {
			res := Result{Final: assistant.Content, Usage: usage}
			if err := emit(kindFinal, res.Final, ToolCall{}); err != nil {
				return Result{Usage: usage}, err
			}
			return res, nil
		}

		for _, call := range assistant.ToolCalls {
			if err := emit(kindToolCall, call.Name, call); err != nil {
				return Result{Usage: usage}, err
			}
			out, err := set.Execute(ctx, call.Name, call.Arguments)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return Result{Usage: usage}, stepContextError(ctxErr)
				}
				return Result{Usage: usage}, fmt.Errorf("%w: tool %s: %w", ErrFailed, call.Name, err)
			}
			if err := emit(kindToolResult, out, call); err != nil {
				return Result{Usage: usage}, err
			}
			if err := appendMessage(Message{Role: "tool", Content: out, ToolCallID: call.ID}); err != nil {
				return Result{Usage: usage}, err
			}
		}

		// Notes that arrived while the turn ran join the next one.
		if err := drainSteer(); err != nil {
			return Result{Usage: usage}, err
		}
	}
}

// complete makes one model call, backing off and retrying while the gateway
// rate limits it. Every attempt is a call, and a successful response is a
// turn. The step's wall clock bounds the retries; with none, they continue
// until the step's context is done.
func (r *Runner) complete(ctx context.Context, params openai.ChatCompletionNewParams, usage *Usage) (*openai.ChatCompletion, error) {
	delay := initialBackoff
	// backingOff is true only while the step waits out a 429, so a wall clock
	// that runs out here is the rate limit's ErrRateLimit, not ErrTimeout.
	backingOff := false
	for {
		if err := ctx.Err(); err != nil {
			if backingOff {
				return nil, fmt.Errorf("%w: %w", ErrRateLimit, err)
			}
			return nil, stepContextError(err)
		}
		backingOff = false
		usage.Calls++
		resp, err := r.client.Chat.Completions.New(ctx, params)
		if err == nil {
			return resp, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, stepContextError(ctxErr)
		}
		classified := classifyCallError(err)
		if !errors.Is(classified, ErrRateLimit) {
			return nil, classified
		}
		backingOff = true
		if err := sleepFor(ctx, delay); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("%w: %w", ErrRateLimit, err)
			}
			return nil, stepContextError(err)
		}
		delay = min(delay*2, maxBackoff)
	}
}

// params builds the request for the conversation so far.
func (r *Runner) params(model string, messages []Message, toolDefs []openai.ChatCompletionToolUnionParam) (openai.ChatCompletionNewParams, error) {
	converted, err := openaiMessages(messages)
	if err != nil {
		return openai.ChatCompletionNewParams{}, err
	}
	return openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(model),
		Messages: converted,
		Tools:    toolDefs,
	}, nil
}

// openaiMessages converts the conversation into chat completion messages.
func openaiMessages(messages []Message) ([]openai.ChatCompletionMessageParamUnion, error) {
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(messages))
	for _, m := range messages {
		switch m.Role {
		case "system":
			u := openai.SystemMessage(m.Content)
			if m.Name != "" {
				u.OfSystem.Name = param.NewOpt(m.Name)
			}
			out = append(out, u)
		case "developer":
			u := openai.DeveloperMessage(m.Content)
			if m.Name != "" {
				u.OfDeveloper.Name = param.NewOpt(m.Name)
			}
			out = append(out, u)
		case "user":
			u := openai.UserMessage(m.Content)
			if m.Name != "" {
				u.OfUser.Name = param.NewOpt(m.Name)
			}
			out = append(out, u)
		case "assistant":
			u := openai.ChatCompletionMessageParamOfAssistant(m.Content)
			if m.Name != "" {
				u.OfAssistant.Name = param.NewOpt(m.Name)
			}
			for _, call := range m.ToolCalls {
				u.OfAssistant.ToolCalls = append(u.OfAssistant.ToolCalls,
					openai.ChatCompletionMessageToolCallUnionParam{
						OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
							ID: call.ID,
							Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
								Name:      call.Name,
								Arguments: call.Arguments,
							},
						},
					})
			}
			out = append(out, u)
		case "tool":
			out = append(out, openai.ToolMessage(m.Content, m.ToolCallID))
		case "function":
			out = append(out, openai.ChatCompletionMessageParamOfFunction(m.Content, m.Name))
		default:
			return nil, fmt.Errorf("runtime: message role %q is not a chat role", m.Role)
		}
	}
	return out, nil
}

// openaiTools converts the tool set's definitions into the request's tools.
func openaiTools(defs []tools.Def) ([]openai.ChatCompletionToolUnionParam, error) {
	out := make([]openai.ChatCompletionToolUnionParam, 0, len(defs))
	for _, d := range defs {
		var schema map[string]any
		if err := json.Unmarshal([]byte(d.Schema), &schema); err != nil {
			return nil, fmt.Errorf("runtime: tool %s has an invalid schema: %w", d.Name, err)
		}
		out = append(out, openai.ChatCompletionToolUnionParam{
			OfFunction: &openai.ChatCompletionFunctionToolParam{
				Function: shared.FunctionDefinitionParam{
					Name:        d.Name,
					Description: param.NewOpt(d.Description),
					Parameters:  shared.FunctionParameters(schema),
				},
			},
		})
	}
	return out, nil
}

// assistantMessage is the model's turn as a transcript message.
func assistantMessage(resp *openai.ChatCompletion) Message {
	m := Message{Role: "assistant"}
	if len(resp.Choices) == 0 {
		return m
	}
	msg := resp.Choices[0].Message
	m.Content = msg.Content
	for _, call := range msg.ToolCalls {
		m.ToolCalls = append(m.ToolCalls, ToolCall{
			ID:        call.ID,
			Name:      call.Function.Name,
			Arguments: call.Function.Arguments,
		})
	}
	return m
}

// classifyCallError maps a failed model call onto the step's taxonomy. An
// error that is not the gateway's own response is a gateway that could not be
// reached.
func classifyCallError(err error) error {
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		return classifyHTTP(apiErr.StatusCode, apiErr.RawJSON())
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// stepContextError is the error a step ends with when its context is done: a
// deadline is ErrTimeout, and a cancelled step stays context.Canceled.
func stepContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return err
}

// openStepTranscript opens the transcript of a step. A step that does not
// resume starts over: the previous attempt's log is discarded so the file is
// this run's conversation. A resume first drops the unfinished turn a kill can
// leave at the tail.
func openStepTranscript(path string, resume bool) (*Transcript, error) {
	if !resume {
		return freshTranscript(path)
	}
	if err := dropUnfinishedTurn(path); err != nil {
		return nil, err
	}
	tr, err := OpenTranscript(path)
	if err != nil {
		// A transcript that cannot be read is not a reason to halt the whole
		// run: the spec says such a step starts over, primed with memory and
		// told that earlier work may exist. The caller's resume request keeps
		// that telling; only this file is discarded.
		return freshTranscript(path)
	}
	return tr, nil
}

// freshTranscript discards the file at path and opens a new, empty one.
func freshTranscript(path string) (*Transcript, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("transcript %s: %w", path, err)
	}
	return OpenTranscript(path)
}

// dropUnfinishedTurn truncates the transcript before a trailing assistant turn
// whose tool calls have no tool results. A kill during tool execution leaves
// exactly that: the call is written before the tool runs, and its result only
// after it returns, so the last message is an assistant tool call the gateway
// would refuse to replay. The incomplete turn is dropped and the step
// continues from the last complete one. The tool may already have run, and
// running it again can repeat its effects; that is the accepted trade-off of
// resuming an interrupted step.
func dropUnfinishedTurn(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("transcript %s: %w", path, err)
	}
	// A final line without its newline is a record a kill caught mid-write.
	// OpenTranscript drops it too, so it cannot be the unfinished turn.
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = data[:bytes.LastIndexByte(data, '\n')+1]
	}

	type entry struct {
		start      int
		message    bool
		role       string
		toolCalls  []ToolCall
		toolCallID string
	}
	var entries []entry
	for off := 0; off < len(data); {
		end := off + bytes.IndexByte(data[off:], '\n') + 1
		var r record
		if err := json.Unmarshal(data[off:end], &r); err == nil && r.Type == "message" && r.Message != nil {
			entries = append(entries, entry{
				start:      off,
				message:    true,
				role:       r.Message.Role,
				toolCalls:  r.Message.ToolCalls,
				toolCallID: r.Message.ToolCallID,
			})
		} else {
			entries = append(entries, entry{start: off})
		}
		off = end
	}

	last := -1
	for i, e := range entries {
		if e.message && e.role == "assistant" {
			last = i
		}
	}
	if last < 0 || len(entries[last].toolCalls) == 0 {
		return nil
	}

	answered := map[string]bool{}
	for _, e := range entries[last+1:] {
		if e.message && e.role == "tool" {
			answered[e.toolCallID] = true
		}
	}
	for _, call := range entries[last].toolCalls {
		if answered[call.ID] {
			continue
		}
		if err := os.Truncate(path, int64(entries[last].start)); err != nil {
			return fmt.Errorf("transcript %s: %w", path, err)
		}
		return nil
	}
	return nil
}
