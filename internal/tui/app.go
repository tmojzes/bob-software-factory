// Package tui is the terminal user interface of the factory: a live table of
// the jobs, with the engine embedded in the same process.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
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
	m := newModel(ctx, e, cfg)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx))
	if _, err := p.Run(); err != nil {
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
	// running means an engine run is going, and stop ends it.
	running bool
	stop    context.CancelFunc
}

func newModel(ctx context.Context, e *engine.Engine, cfg config.Config) model {
	return model{
		ctx:    ctx,
		engine: e,
		cfg:    cfg,
		jobs:   newJobs(e.Store),
		keys:   defaultKeys(),
		note:   "press r to run the jobs",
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
		m.running, m.stop = false, nil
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
		if m.stop != nil {
			m.stop()
		}
		return m, tea.Quit
	case key.Matches(msg, m.keys.run):
		return m.start()
	case key.Matches(msg, m.keys.stop):
		if !m.running {
			m.note = "no run is going"
			return m, nil
		}
		m.stop()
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

// start begins a run of the embedded engine in a goroutine of the Bubble Tea
// program. The run's own context is a child of the TUI's, so quitting, or the
// owner's Ctrl-C, stops it too.
func (m model) start() (tea.Model, tea.Cmd) {
	if m.running {
		m.note = "a run is already going; press s to stop it"
		return m, nil
	}
	if m.engine.Runner == nil {
		m.note = "no key: set " + proc.KeyVariable + " in the environment, then start the tui again"
		return m, nil
	}
	ctx, stop := context.WithCancel(m.ctx)
	m.running, m.stop = true, stop
	m.note = "running jobs..."
	return m, runCmd(ctx, m.engine)
}

// runCmd runs the engine, in the goroutine Bubble Tea gives a command.
func runCmd(ctx context.Context, e *engine.Engine) tea.Cmd {
	return func() tea.Msg { return runDoneMsg{err: e.Run(ctx)} }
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
