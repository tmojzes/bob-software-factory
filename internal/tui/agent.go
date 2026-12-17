package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/clean"
	"github.com/tmojzes/bob-software-factory/internal/decide"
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

// planTranscript is the planner's transcript, in the job's directory, as
// planstep.go names it. The others are in the directories of the passes.
const planTranscript = "plan-events.jsonl"

// decisionsFile is the manager's decision log, in the job's directory.
const decisionsFile = "decisions.jsonl"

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
	// running means a step of the job is running now, so its turns come live.
	running bool
	// steering means the job is working, so the steer line shows: a note
	// goes to the manager's next decision.
	steering bool
	lines    []agentLine
	// input is the steer line's text, typed a key at a time, and result says
	// what became of the last note.
	input  []rune
	result string
	// notes are the notes the job has kept for its next decision or its
	// workers, such as one that came too late for a decision.
	notes []string
	// steer is the engine's Steer, or nil. The model keeps the function and
	// not the engine so that the view has no engine in it.
	steer func(id int, note string) error
}

// The kinds of a line the view shows, which decide its prefix.
type lineKind int

const (
	lineText lineKind = iota
	lineHeader
	lineCall
	lineResult
	lineFinal
	// lineDetail is what a step's header is followed by: a decision's
	// summary, or a piece's instruction.
	lineDetail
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
	m.job, m.running, m.steering, m.notes = j.ID, running, j.Stage == job.Working, j.Notes
	m.loadSteps(stepTranscripts(store, j, running))
}

// reset clears the view for another job.
func (m *agentModel) reset() {
	m.job, m.running, m.steering, m.notes = 0, false, false, nil
	m.lines = nil
	m.input = nil
	m.result = ""
}

// stepTranscript is one step of the job, and its transcript file if it has
// one to replay. Detail says what the step was for: the summary of a
// manager's decision, or a worker's piece.
type stepTranscript struct {
	Name   string
	Path   string
	Detail string
}

// stepTranscripts lists the steps of the job's passes, oldest first, for
// replay: in each pass the manager's decisions with a summary of each, the
// workers with their pieces' instructions, then the reviewers. A running
// step's transcript is left out: the runtime is appending to it now, and its
// turns come from the engine's bus instead. Reading it here could cut a line
// the runtime is writing. So the pass that a run is working on is listed, but
// not replayed.
func stepTranscripts(store *job.Store, j job.Job, running bool) []stepTranscript {
	var steps []stepTranscript
	if !running || j.Stage != job.Planning {
		steps = append(steps, stepTranscript{"plan", filepath.Join(store.Dir(j.ID), planTranscript), ""})
	}
	records, _ := decide.Read(filepath.Join(store.Dir(j.ID), decisionsFile))
	for pass := 1; pass <= j.Pass; pass++ {
		live := running && j.Stage == job.Working && pass == j.Pass
		steps = append(steps, passSteps(store.PassDir(j.ID, pass), j, pass, live, records)...)
	}
	return steps
}

// passSteps lists the steps of one pass of job j. A live pass has no paths. The
// workers of the pass that the job's pieces are of come from them, with their
// tokens.
func passSteps(dir string, j job.Job, pass int, live bool, records []decide.Record) []stepTranscript {
	entries, _ := os.ReadDir(dir) // no pass directory: no transcripts yet
	var files []string
	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ".jsonl") {
			files = append(files, strings.TrimSuffix(name, ".jsonl"))
		}
	}
	// path is the transcript of a step, if it is to be replayed.
	path := func(name string) string {
		if live || !slices.Contains(files, name) {
			return ""
		}
		return filepath.Join(dir, name+".jsonl")
	}
	var steps []stepTranscript

	// The manager's decisions, in the order they were made, then any other
	// transcript of the manager, such as one whose reply was refused.
	var named []string
	var pieces []decide.Piece
	for _, r := range records {
		if r.Pass != pass {
			continue
		}
		named = append(named, r.Transcript())
		steps = append(steps, stepTranscript{
			Name:   managerStep(r.Transcript(), pass),
			Path:   path(r.Transcript()),
			Detail: "decided: " + r.Summary(),
		})
		if r.Kind == "next" {
			var n decide.Next
			if json.Unmarshal(r.Decision, &n) == nil {
				pieces = n.Pieces
			}
		}
	}
	for _, name := range files {
		if strings.HasPrefix(name, "manager-") && !slices.Contains(named, name) {
			steps = append(steps, stepTranscript{managerStep(name, pass), path(name), ""})
		}
	}

	// The workers. The job's own pieces are those of the pass that the job
	// says, which is not always its current one: the manager may have yet to
	// decide that. They have what each worker used, and a piece that was done
	// again has its own instruction there. Another pass is known only by its
	// decision.
	counted := pass == j.PiecesPass && len(j.Pieces) > 0
	workers := slices.Clone(j.Pieces)
	if !counted {
		workers = nil
		for k, p := range pieces {
			workers = append(workers, job.Piece{K: k + 1, Instruction: p.Instruction})
		}
	}
	for _, name := range files {
		n, ok := strings.CutPrefix(name, "worker-")
		if k, err := strconv.Atoi(n); ok && err == nil && !slices.ContainsFunc(workers, func(p job.Piece) bool { return p.K == k }) {
			workers = append(workers, job.Piece{K: k})
		}
	}
	slices.SortStableFunc(workers, func(a, b job.Piece) int { return a.K - b.K })
	for _, p := range workers {
		step := stepTranscript{Name: fmt.Sprintf("worker %d, pass %d", p.K, pass), Path: path(fmt.Sprintf("worker-%d", p.K))}
		if p.Instruction != "" {
			step.Detail = "piece: " + p.Instruction
			if counted {
				step.Detail += fmt.Sprintf(" (%d tokens)", p.Tokens)
			}
		}
		if step.Path != "" || step.Detail != "" {
			steps = append(steps, step)
		}
	}

	// The reviewers.
	for _, name := range files {
		if who, ok := strings.CutPrefix(name, "review-"); ok {
			steps = append(steps, stepTranscript{fmt.Sprintf("reviewer %s, pass %d", who, pass), path(name), ""})
		}
	}
	return steps
}

// managerStep is the name of a step of the manager in the view, from the name
// of its transcript: "manager next, pass 2", and for the integrity check of a
// head, "manager integrity of 0123456789ab, pass 2".
func managerStep(transcript string, pass int) string {
	what := strings.TrimPrefix(transcript, "manager-")
	if head, ok := strings.CutPrefix(what, "integrity-"); ok {
		what = "integrity of " + head
	}
	return fmt.Sprintf("manager %s, pass %d", what, pass)
}

// loadSteps replays steps from their transcripts, in order. A step with
// nothing to show is left out. A transcript that cannot be read is named in
// the view, not fatal to it.
func (m *agentModel) loadSteps(steps []stepTranscript) {
	for _, step := range steps {
		var events []runtime.Event
		if step.Path != "" {
			tr, err := runtime.ReadTranscript(step.Path)
			if err != nil {
				m.lines = append(m.lines, agentLine{lineText, "cannot read " + step.Name + ": " + err.Error()})
				continue
			}
			events = tr.Events()
		}
		if len(events) == 0 && step.Detail == "" {
			continue
		}
		m.lines = append(m.lines, agentLine{lineHeader, step.Name})
		if step.Detail != "" {
			m.lines = append(m.lines, agentLine{lineDetail, clip(step.Detail)})
		}
		for _, ev := range events {
			m.appendEvent("", ev)
		}
	}
}

// feed adds one live event, if it is of the open job. The agent's name
// prefixes its lines, because the reviewers of a pass run at once and their
// events interleave.
func (m *agentModel) feed(se engine.StepEvent) {
	if m.job == 0 || se.Job != m.job {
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
	if !m.steering {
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
		var err error
		if m.steer == nil {
			err = errors.New("there is no engine to steer")
		} else {
			err = m.steer(m.job, note)
		}
		switch {
		case err == nil:
			m.result = "the note was queued for the manager's next decision"
		case errors.Is(err, engine.ErrNoRun):
			m.result = "the note was dropped: no run is going in this tui, so no decision would read it: press r to run the jobs, then send it again"
		default:
			m.result = "the note was dropped: " + err.Error()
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
		case lineDetail:
			fmt.Fprintf(&b, "  %s\n", text)
		default:
			fmt.Fprintf(&b, "%s\n", text)
		}
	}
	if len(m.notes) > 0 {
		b.WriteString("\nnotes the job reads next:\n")
		for _, note := range m.notes {
			fmt.Fprintf(&b, "  - %s\n", clean.String(strings.Join(strings.Fields(note), " ")))
		}
	}
	if m.result != "" {
		fmt.Fprintf(&b, "\n%s\n", m.result)
	}
	if m.steering {
		fmt.Fprintf(&b, "\nnote for the manager's next decision> %s\n", string(m.input))
	} else {
		b.WriteString("\nthe job is not working, so there is nothing to steer\n")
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
