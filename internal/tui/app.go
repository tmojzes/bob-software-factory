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
	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// pollEvery is how often the jobs table reads the store again.
const pollEvery = time.Second

// Run runs the TUI until the owner quits or ctx is done. The engine is the
// command's own instance, and stays in this process: Task 14 steers a running
// step through it, which needs that one instance and not a copy.
func Run(ctx context.Context, e *engine.Engine, cfg config.Config) error {
	// The TUI owns the terminal, and a line the engine writes under it would
	// corrupt the view. Task 14 feeds those lines into the job view instead.
	e.Out = io.Discard
	run := &runner{}
	m := newModel(ctx, e, cfg, run)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx))
	_, err := p.Run()
	// Bubble Tea does not wait for a command's goroutine, and the engine may
	// still be unwinding: cancel it, and do not return until its step is gone.
	// The engine kills the step's process group synchronously after its
	// context fires, so leaving earlier could orphan a build, check or agent.
	run.stop()
	run.wait()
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
	keys   keyMap

	screen screen
	note   string
	// running means an engine run is going, and run stops and waits for it.
	running bool
	run     *runner
}

func newModel(ctx context.Context, e *engine.Engine, cfg config.Config, run *runner) model {
	return model{
		ctx:    ctx,
		engine: e,
		cfg:    cfg,
		jobs:   newJobs(e.Store),
		keys:   defaultKeys(),
		note:   "press r to run the jobs",
		run:    run,
	}
}

// Init starts the poll of the store.
func (m model) Init() tea.Cmd { return poll() }

// poll is the next reading of the jobs table.
func poll() tea.Cmd {
	return tea.Tick(pollEvery, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		return m.key(msg)
	case tickMsg:
		m.jobs.reload()
		return m, poll()
	case runDoneMsg:
		m.running = false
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
		// it here too lets the engine start unwinding at once.
		m.run.stop()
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
		return m, nil
	case key.Matches(msg, m.keys.back):
		m.screen = jobsScreen
		return m, nil
	case key.Matches(msg, m.keys.up):
		if m.jobs.selected > 0 {
			m.jobs.selected--
		}
		return m, nil
	case key.Matches(msg, m.keys.down):
		if m.jobs.selected+1 < len(m.jobs.rows) {
			m.jobs.selected++
		}
		return m, nil
	}
	return m, nil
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
	if m.screen == jobScreen && len(m.jobs.rows) > 0 {
		b.WriteString(m.jobView())
	} else {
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
	b.WriteString("\nr: run  s: stop  up/down: choose  enter: open  q: quit\n")
	return b.String()
}

// jobView is the job detail view. Task 14 renders the agent's live turns
// here; until then it is a placeholder that names the job.
func (m model) jobView() string {
	r := m.jobs.rows[m.jobs.selected]
	var b strings.Builder
	fmt.Fprintf(&b, "job %d: %s\n\nstage %s, %d tokens\n", r.ID, r.Feature, r.Stage, r.Cost)
	if r.NeedsYou != "" {
		fmt.Fprintf(&b, "needs you: %s\n", r.NeedsYou)
	}
	b.WriteString("\nthe job view is rendered by the next task\n")
	return b.String()
}

// oneLine is an error as one line, as the status line shows it.
func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

// keyMap is the TUI's keys.
type keyMap struct {
	quit, run, stop, open, back, up, down key.Binding
}

func defaultKeys() keyMap {
	return keyMap{
		quit: key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
		run:  key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "run")),
		stop: key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "stop")),
		open: key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open")),
		back: key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		up:   key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("up/down", "choose")),
		down: key.NewBinding(key.WithKeys("down", "j")),
	}
}
