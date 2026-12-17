// Package tui is the terminal user interface of the factory: a live table of
// the jobs, with the engine embedded in the same process.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// pollEvery is how often the jobs table reads the store again.
const pollEvery = time.Second

// Run runs the TUI until the owner quits or ctx is done. The engine is the
// command's own instance, and stays in this process: Task 14 steers a running
// step through it, which needs that one instance and not a copy.
func Run(ctx context.Context, e *engine.Engine, cfg config.Config) error {
	// The TUI owns the terminal, and a line the engine writes under it would
	// corrupt the view. The agent view gets the steps' own events instead, so
	// this stays discarded.
	e.Out = io.Discard
	feed := newEventFeed()
	e.SetBus(feed.Event)
	run := &runner{}
	m := newModel(ctx, e, cfg, run, feed.ch())
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx))
	_, err := p.Run()
	// Bubble Tea does not wait for a command's goroutine, and the engine may
	// still be unwinding: cancel it, and do not return until its step is gone.
	// The engine kills the step's process group synchronously after its
	// context fires, so leaving earlier could orphan a build, gate or agent.
	run.stop()
	run.wait()
	// A ready-gate action may still be in flight: a publish can be mid-push.
	// Cancel it, so its git or gh sees the context and stops.
	if m.actionCancel != nil {
		m.actionCancel()
	}
	// No step is left to send an event; closing the feed ends the command
	// that waits on it.
	e.SetBus(nil)
	feed.close()
	if err != nil {
		return err
	}
	return ctx.Err()
}

// screen is which view the TUI shows.
type screen int

const (
	jobsScreen screen = iota
	jobScreen
	readyScreen
	memoryScreen
)

// tickMsg asks for the jobs table to be read again.
type tickMsg struct{}

// runDoneMsg is the end of an engine run.
type runDoneMsg struct{ err error }

// model is the Bubble Tea model of the TUI. It is a value, as Bubble Tea
// wants; the engine it holds is the command's own pointer.
type model struct {
	ctx    context.Context
	engine *engine.Engine
	cfg    config.Config
	jobs   jobsModel
	agent  agentModel
	ready  readyModel
	memory memoryModel
	keys   keyMap

	screen screen
	note   string
	// running means an engine run is going, and run stops and waits for it.
	running bool
	run     *runner
	// actionCancel ends a ready-gate action still in flight. Quitting cancels
	// it, so a publish's push or gh does not outlive the owner's answer.
	actionCancel context.CancelFunc
	// events is the engine's steps' live events, drained one command at a
	// time.
	events <-chan engine.StepEvent
}

func newModel(ctx context.Context, e *engine.Engine, cfg config.Config, run *runner, events <-chan engine.StepEvent) model {
	m := model{
		ctx:    ctx,
		engine: e,
		cfg:    cfg,
		jobs:   newJobs(e.Store),
		agent:  newAgent(),
		keys:   defaultKeys(),
		note:   "press r to run the jobs",
		run:    run,
		events: events,
	}
	// Steering goes through this same engine instance: its channels are per
	// instance, and this one is what Run executes the steps on.
	m.agent.steer = e.Steer
	// The gate's three transitions go through the same instance too, but on a
	// context of their own: quitting cancels a publish still on its way.
	actionCtx, actionCancel := context.WithCancel(ctx)
	m.actionCancel = actionCancel
	m.ready.wire(actionCtx, e)
	m.memory = newMemory(e.FactoryRoot())
	return m
}

// Init starts the poll of the store and the wait for the first live event.
func (m model) Init() tea.Cmd {
	if m.events == nil {
		return poll()
	}
	return tea.Batch(poll(), waitForEvent(m.events))
}

// poll is the next reading of the jobs table.
func poll() tea.Cmd {
	return tea.Tick(pollEvery, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch m.screen {
		case jobScreen:
			if agent, handled := m.agent.key(msg); handled {
				m.agent = agent
				return m, nil
			}
		case readyScreen:
			if ready, cmd, handled := m.ready.key(msg); handled {
				m.ready = ready
				// The engine call runs in cmd, not here: a publish pushes
				// and opens the PR, and the loop must keep running.
				return m, cmd
			}
		case memoryScreen:
			if mem, handled := m.memory.key(msg); handled {
				m.memory = mem
				return m, nil
			}
		}
		return m.key(msg)
	case readyProofMsg:
		// The proof was read off the loop; stale loads of another job are
		// ignored by apply.
		m.ready.apply(msg.proof)
		return m, nil
	case readyDoneMsg:
		m.ready.done(msg)
		m.jobs.reload()
		return m, nil
	case memoryLoadedMsg:
		m.memory.apply(msg.state)
		return m, nil
	case stepEventMsg:
		m.agent.feed(engine.StepEvent(msg))
		return m, waitForEvent(m.events)
	case tickMsg:
		m.jobs.reload()
		m.refreshAgent()
		return m, poll()
	case runDoneMsg:
		m.running, m.agent.running = false, false
		switch {
		case msg.err == nil:
			m.note = "the run ended: nothing is left to do"
		case errors.Is(msg.err, context.Canceled):
			m.note = "the run was stopped; its jobs stay where they are"
		default:
			m.note = "run: " + oneLine(msg.err)
		}
		m.jobs.reload()
	}
	return m, nil
}

func (m model) key(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.quit):
		// Run cancels and waits for the run after the program returns; doing
		// it here too lets the engine start unwinding at once. An action still
		// in flight is cancelled the same way.
		m.run.stop()
		if m.actionCancel != nil {
			m.actionCancel()
		}
		return m, tea.Quit
	case key.Matches(msg, m.keys.run):
		return m.start()
	case key.Matches(msg, m.keys.stop):
		if !m.running {
			m.note = "no run is going"
			return m, nil
		}
		m.run.stop()
		m.note = "stopping the run..."
		return m, nil
	case key.Matches(msg, m.keys.open):
		if m.screen == jobScreen {
			return m, nil
		}
		if len(m.jobs.rows) == 0 {
			m.note = "there is no job to open"
			return m, nil
		}
		m.screen = jobScreen
		m.openJob()
		return m, nil
	case key.Matches(msg, m.keys.gate):
		// The ready gate is of the selected job, from either view that shows
		// it; there is nothing to gate on the memory screen.
		if m.screen == jobsScreen || m.screen == jobScreen {
			cmd := m.openReady()
			return m, cmd
		}
		return m, nil
	case key.Matches(msg, m.keys.memory):
		if m.screen == jobsScreen {
			cmd := m.openMemory()
			return m, cmd
		}
		return m, nil
	case key.Matches(msg, m.keys.back):
		m.screen = jobsScreen
		return m, nil
	case key.Matches(msg, m.keys.up):
		// The job view is of the job that was opened; moving the selection
		// under it would show another job's row above these turns.
		if m.screen == jobsScreen && m.jobs.selected > 0 {
			m.jobs.selected--
		}
		return m, nil
	case key.Matches(msg, m.keys.down):
		if m.screen == jobsScreen && m.jobs.selected+1 < len(m.jobs.rows) {
			m.jobs.selected++
		}
		return m, nil
	}
	return m, nil
}

// openJob attaches the agent view to the selected job: its finished steps are
// replayed from their transcripts, and its live turns follow from the engine's
// bus.
func (m *model) openJob() {
	r := m.jobs.rows[m.jobs.selected]
	j, err := m.engine.Store.Get(r.ID)
	if err != nil {
		m.note = "job: " + oneLine(err)
		return
	}
	m.agent.attach(m.engine.Store, j, m.engine.Stepping(j.ID))
}

// openReady shows the gate for the selected job, if it is the stage where the
// owner opens the PR, and returns the command that reads its proof: the diff
// is git work, so it does not run in the update loop.
func (m *model) openReady() tea.Cmd {
	if len(m.jobs.rows) == 0 {
		m.note = "there is no job to open"
		return nil
	}
	id := m.jobs.rows[m.jobs.selected].ID
	j, err := m.engine.Store.Get(id)
	if err != nil {
		m.note = "job: " + oneLine(err)
		return nil
	}
	if j.Stage != job.Ready {
		m.note = fmt.Sprintf("job %d is in stage %s: only a job that is ready has this gate", j.ID, j.Stage)
		return nil
	}
	m.ready.begin(j)
	m.note = "loading the proof..."
	m.screen = readyScreen
	return proofCmd(m.engine.Store, j, m.ready.diffFn)
}

// openMemory shows the memory view and returns the command that reads its
// files off the update loop.
func (m *model) openMemory() tea.Cmd {
	m.memory.begin()
	m.note = ""
	m.screen = memoryScreen
	return memoryCmd(m.memory.root)
}

// refreshAgent keeps the view honest: its turns come live while a step of the
// open job runs, the steer line shows exactly while the job is working, and
// the job's notes are as it has saved them.
func (m *model) refreshAgent() {
	if m.screen != jobScreen || m.agent.job == 0 {
		m.agent.running, m.agent.steering = false, false
		return
	}
	m.agent.running = m.engine.Stepping(m.agent.job)
	j, err := m.engine.Store.Get(m.agent.job)
	m.agent.steering = err == nil && j.Stage == job.Working
	if err == nil {
		m.agent.notes = j.Notes
	}
}

// start begins a run of the embedded engine. The run's own context is a child
// of the TUI's, so quitting, or the owner's Ctrl-C, stops it too.
func (m model) start() (tea.Model, tea.Cmd) {
	if m.running {
		m.note = "a run is already going; press s to stop it"
		return m, nil
	}
	if m.engine.Runner == nil {
		m.note = "no key: set " + proc.KeyVariable + " in the environment, then start the tui again"
		return m, nil
	}
	m.running = true
	m.note = "running jobs..."
	return m, m.run.start(m.ctx, m.engine.Run)
}

// runner is at most one engine run of the TUI. The model starts it, and Run
// holds the same value so that it can cancel the run and wait for it to
// finish before the process exits: Bubble Tea does not wait for a command
// goroutine, and the engine's teardown must not be left behind.
type runner struct {
	mu sync.Mutex
	// cancel ends the run, and done is closed when it has finished.
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// start runs run in a goroutine of its own, and returns the command that
// reports its end to the program. run receives a context derived from ctx.
func (r *runner) start(ctx context.Context, run func(context.Context) error) tea.Cmd {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.mu.Lock()
	r.cancel, r.done, r.err = cancel, done, nil
	r.mu.Unlock()
	go func() {
		defer close(done)
		err := run(ctx)
		r.mu.Lock()
		r.err = err
		r.mu.Unlock()
	}()
	return func() tea.Msg {
		<-done
		r.mu.Lock()
		err := r.err
		r.mu.Unlock()
		return runDoneMsg{err: err}
	}
}

// stop cancels the run, if one is going. It is safe to call more than once.
func (r *runner) stop() {
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// wait returns when the latest run has finished. It returns at once if none
// was started.
func (r *runner) wait() {
	r.mu.Lock()
	done := r.done
	r.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (m model) View() string {
	var b strings.Builder
	switch {
	case m.screen == readyScreen:
		b.WriteString(m.ready.View())
	case m.screen == memoryScreen:
		b.WriteString(m.memory.View())
	case m.screen == jobScreen && len(m.jobs.rows) > 0:
		b.WriteString(m.jobView())
	default:
		b.WriteString("factory: jobs")
		if m.cfg.Base != "" {
			b.WriteString(" (base " + m.cfg.Base + ")")
		}
		b.WriteString("\n\n")
		b.WriteString(m.jobs.View())
	}
	if m.note != "" {
		fmt.Fprintf(&b, "\n%s\n", m.note)
	}
	switch m.screen {
	case jobScreen:
		b.WriteString("\nenter: send note  g: ready gate  esc: back  ctrl+c: quit\n")
	case readyScreen:
		if m.ready.loading || m.ready.pending {
			// The gate ignores every key but these two while it works.
			b.WriteString("\nesc: back  ctrl+c: quit\n")
		} else {
			b.WriteString("\np: publish  r: rework  d: drop  esc: back  ctrl+c: quit\n")
		}
	case memoryScreen:
		if m.memory.loading {
			b.WriteString("\nesc: back  ctrl+c: quit\n")
		} else {
			b.WriteString("\nctrl+s: save  tab: next suggestion  ctrl+p: promote  esc: back  ctrl+c: quit\n")
		}
	default:
		b.WriteString("\nr: run  s: stop  up/down: choose  enter: open  g: ready gate  m: memory  q: quit\n")
	}
	return b.String()
}

// jobView is the job detail view: the job's state, then its agent's turns.
func (m model) jobView() string {
	r := m.jobs.rows[m.jobs.selected]
	var b strings.Builder
	fmt.Fprintf(&b, "job %d: %s\n\nstage %s, %d tokens\n", r.ID, r.Feature, r.Stage, r.Cost)
	if r.NeedsYou != "" {
		fmt.Fprintf(&b, "needs you: %s\n", r.NeedsYou)
	}
	b.WriteString(m.agent.View())
	return b.String()
}

// oneLine is an error as one line, as the status line shows it.
func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

// keyMap is the TUI's keys.
type keyMap struct {
	quit, run, stop, open, gate, memory, back, up, down key.Binding
}

func defaultKeys() keyMap {
	return keyMap{
		quit:   key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
		run:    key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "run")),
		stop:   key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "stop")),
		open:   key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open")),
		gate:   key.NewBinding(key.WithKeys("g"), key.WithHelp("g", "ready gate")),
		memory: key.NewBinding(key.WithKeys("m"), key.WithHelp("m", "memory")),
		back:   key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		up:     key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("up/down", "choose")),
		down:   key.NewBinding(key.WithKeys("down", "j")),
	}
}
