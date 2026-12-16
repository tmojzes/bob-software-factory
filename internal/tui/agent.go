package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/clean"
	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// The kind of each event of a step, as internal/runtime/runner.go names it.
const (
	eventModel      = "model"
	eventToolCall   = "tool-call"
	eventToolResult = "tool-result"
	eventFinal      = "final"
)

// The names of the files the engine gives a step's transcript, in the job's
// directory: planstep.go, buildstep.go and checkstep.go.
const (
	planTranscript   = "plan-events.jsonl"
	buildTranscript  = "build.jsonl"
	testerTranscript = "tester.jsonl"
)

// maxEventText is how much of one event's text the view keeps. A tool result
// can be a whole test log; the transcript keeps all of it.
const maxEventText = 2000

// agentModel is the job detail view: the turns of the job's agents, past ones
// replayed from their transcripts and the running step's as they happen, with
// a line to steer it. It holds no engine, so a test can drive it with recorded
// events; the steer function is wired in by the model that has one.
type agentModel struct {
	// job is the open job, or 0 when none is.
	job int
	// running means a step of the job is running now, so the steer line shows.
	running bool
	lines   []agentLine
	// input is the steer line's text, typed a key at a time, and result says
	// what became of the last note.
	input  []rune
	result string
	// steer is the engine's Steer, or nil. The model keeps the function and
	// not the engine so that the view has no engine in it.
	steer func(id int, note string) bool
}

// The kinds of a line the view shows, which decide its prefix.
type lineKind int

const (
	lineText lineKind = iota
	lineHeader
	lineCall
	lineResult
	lineFinal
	// lineNotice is the engine's own word about the step, such as a steer
	// note that arrived after its last turn.
	lineNotice
)

// agentLine is one line of the view, in the order it happened.
type agentLine struct {
	kind lineKind
	text string
}

func newAgent() agentModel { return agentModel{} }

// attach opens a job in the view: the steps that have finished are replayed
// from their transcripts, and the running step's turns arrive live. running
// says whether a step of the job is going now.
func (m *agentModel) attach(store *job.Store, j job.Job, running bool) {
	m.reset()
	m.job, m.running = j.ID, running
	m.loadSteps(stepTranscripts(store, j, running))
}

// reset clears the view for another job.
func (m *agentModel) reset() {
	m.job, m.running = 0, false
	m.lines = nil
	m.input = nil
	m.result = ""
}

// stepTranscript is one finished step's transcript file, and a name for it.
type stepTranscript struct {
	Name string
	Path string
}

// stepTranscripts lists the transcripts of the job's steps that have
// finished, oldest first, for replay. A running step's transcript is left
// out: the runtime is appending to it now, and its turns come from the
// engine's bus instead. Reading it here could cut a line the runtime is
// writing.
func stepTranscripts(store *job.Store, j job.Job, running bool) []stepTranscript {
	var steps []stepTranscript
	// The stage whose step a run is in now, if one is.
	livePlan := running && j.Stage == job.Planning
	liveBuild := running && j.Stage == job.Building
	liveTester := running && j.Stage == job.Checking
	liveReviews := running && j.Stage == job.Reviewing

	if !livePlan {
		steps = append(steps, stepTranscript{"plan", filepath.Join(store.Dir(j.ID), planTranscript)})
	}
	for round := 1; round <= j.Round; round++ {
		dir := store.RoundDir(j.ID, round)
		if !liveBuild || round != j.Round {
			steps = append(steps, stepTranscript{fmt.Sprintf("build, round %d", round), filepath.Join(dir, buildTranscript)})
		}
		if !liveTester || round != j.Round {
			steps = append(steps, stepTranscript{fmt.Sprintf("tester, round %d", round), filepath.Join(dir, testerTranscript)})
		}
		if liveReviews && round == j.Round {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // no round directory, so no reviews to replay
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "review-") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			reviewer := strings.TrimSuffix(strings.TrimPrefix(name, "review-"), ".jsonl")
			steps = append(steps, stepTranscript{
				fmt.Sprintf("reviewer %s, round %d", reviewer, round),
				filepath.Join(dir, name),
			})
		}
	}
	return steps
}

// loadSteps replays finished steps from their transcripts, in order. A
// transcript that cannot be read is named in the view, not fatal to it.
func (m *agentModel) loadSteps(steps []stepTranscript) {
	for _, step := range steps {
		tr, err := runtime.OpenTranscript(step.Path)
		if err != nil {
			m.lines = append(m.lines, agentLine{lineText, "cannot read " + step.Name + ": " + err.Error()})
			continue
		}
		events := tr.Events()
		if len(events) == 0 {
			continue
		}
		m.lines = append(m.lines, agentLine{lineHeader, step.Name})
		for _, ev := range events {
			m.appendEvent("", ev)
		}
	}
}

// feed adds one live event, if it is of the open job. The agent's name
// prefixes its lines, because the reviewers of a round run at once and their
// events interleave.
func (m *agentModel) feed(se engine.StepEvent) {
	if m.job == 0 || se.Job != m.job {
		return
	}
	if se.Notice != "" {
		// The engine's own word about the step, not a turn of the agent.
		m.lines = append(m.lines, agentLine{lineNotice, clip(se.Notice)})
		return
	}
	prefix := ""
	if se.Agent != "" {
		prefix = string(se.Agent) + ": "
	}
	m.appendEvent(prefix, se.Event)
}

// appendEvent adds one recorded event to the view, in order. prefix names the
// agent of a live event; a replayed event has none, since its step has a
// header.
func (m *agentModel) appendEvent(prefix string, ev runtime.Event) {
	// A model turn can be empty when the assistant only calls a tool; that is
	// no line of its own. A tool result is shown even when it is empty, so
	// that the call always has its answer in order.
	if ev.Text == "" && ev.Kind != eventToolCall && ev.Kind != eventToolResult {
		return
	}
	switch ev.Kind {
	case eventToolCall:
		text := prefix + "call " + ev.ToolCall.Name
		if args := strings.TrimSpace(ev.ToolCall.Arguments); args != "" {
			text += " " + args
		}
		m.lines = append(m.lines, agentLine{lineCall, clip(text)})
	case eventToolResult:
		m.lines = append(m.lines, agentLine{lineResult, clip(prefix + "result " + ev.Text)})
	case eventFinal:
		// The runtime emits the last turn's text twice: once as the model
		// event of the turn, and once as the final event. Mark the line that
		// is already there instead of saying it again.
		full := prefix + ev.Text
		if n := len(m.lines); n > 0 && m.lines[n-1].kind == lineText && m.lines[n-1].text == clip(full) {
			m.lines[n-1] = agentLine{lineFinal, clip(prefix + "final: " + ev.Text)}
			return
		}
		m.lines = append(m.lines, agentLine{lineFinal, clip(prefix + "final: " + ev.Text)})
	default: // eventModel, and any kind a later runtime adds
		m.lines = append(m.lines, agentLine{lineText, clip(prefix + ev.Text)})
	}
}

// clip is text at most maxEventText characters, saying so when it cut it.
func clip(text string) string {
	text = strings.TrimRight(text, "\n")
	r := []rune(text)
	if len(r) <= maxEventText {
		return text
	}
	return string(r[:maxEventText]) + " ...(truncated)"
}

// key handles a key in the job view. handled is false for a key the TUI owns
// (escape and Ctrl-C), and when no step runs, so the view's own keys still
// work then.
func (m agentModel) key(msg tea.KeyMsg) (agentModel, bool) {
	if !m.running {
		return m, false
	}
	switch msg.Type {
	case tea.KeyEsc, tea.KeyCtrlC:
		return m, false
	case tea.KeyEnter:
		note := strings.TrimSpace(string(m.input))
		m.input = nil
		if note == "" {
			return m, true
		}
		switch {
		case m.steer == nil:
			m.result = "the note was dropped: there is no engine to steer"
		case m.steer(m.job, note):
			m.result = "the note was queued for the next turn"
		default:
			m.result = "the note was dropped: no step of this job is running"
		}
		return m, true
	case tea.KeyBackspace, tea.KeyCtrlH:
		if len(m.input) > 0 {
			m.input = m.input[:len(m.input)-1]
		}
		return m, true
	case tea.KeySpace:
		m.input = append(m.input, ' ')
		return m, true
	case tea.KeyRunes:
		m.input = append(m.input, msg.Runes...)
		return m, true
	}
	// Another key, such as an arrow: the line is one line, so it does nothing.
	return m, true
}

// View renders the open job's turns, then what became of the last note, then
// the steer line while a step runs.
func (m agentModel) View() string {
	var b strings.Builder
	if m.job == 0 {
		return "no job is open\n"
	}
	if len(m.lines) == 0 {
		b.WriteString("no turns recorded yet\n")
	}
	for _, l := range m.lines {
		// Text of a model, a tool result or a transcript may hold anything a
		// repository or an agent wrote; it must not drive the terminal.
		text := clean.String(l.text)
		switch l.kind {
		case lineHeader:
			fmt.Fprintf(&b, "\n== %s ==\n", text)
		case lineCall, lineResult, lineFinal:
			fmt.Fprintf(&b, "  %s\n", text)
		case lineNotice:
			fmt.Fprintf(&b, "  note: %s\n", text)
		default:
			fmt.Fprintf(&b, "%s\n", text)
		}
	}
	if m.result != "" {
		fmt.Fprintf(&b, "\n%s\n", m.result)
	}
	if m.running {
		fmt.Fprintf(&b, "\nsteer> %s\n", string(m.input))
	} else {
		b.WriteString("\nno step is running, so there is nothing to steer\n")
	}
	return b.String()
}

// stepEventMsg is one live event that the engine's bus saw.
type stepEventMsg engine.StepEvent

// waitForEvent is the command that waits for the next live event. Update
// re-subscribes after each one, which is how Bubble Tea turns a channel into
// messages without a goroutine of the view's own.
func waitForEvent(events <-chan engine.StepEvent) tea.Cmd {
	return func() tea.Msg {
		se, ok := <-events
		if !ok {
			return nil
		}
		return stepEventMsg(se)
	}
}

// eventFeed is the sink the engine's bus writes to: it hands each live event
// to the TUI's program through a channel. A full channel drops the event
// rather than hold up the step. That is observation only, and the transcript
// keeps the event for the next replay.
type eventFeed struct {
	mu     sync.Mutex
	events chan engine.StepEvent
	closed bool
}

func newEventFeed() *eventFeed {
	return &eventFeed{events: make(chan engine.StepEvent, 1024)}
}

// Event is the engine's sink.
func (f *eventFeed) Event(se engine.StepEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	select {
	case f.events <- se:
	default:
	}
}

// ch is the channel the view's command waits on.
func (f *eventFeed) ch() <-chan engine.StepEvent { return f.events }

// close ends the feed once the engine has stopped, which ends the command
// waiting on it.
func (f *eventFeed) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.events)
	}
}
