package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// TestAgentView replays a past step's recorded events from its transcript
// JSONL into the agent view, without an engine: the view shows the tool call,
// its result and the final text, in the order they happened, and while the
// step runs it shows the steer input line.
func TestAgentView(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("watch a build")
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Job.Stage, h.Job.Round = job.Done, 1
	if err := h.Save(); err != nil {
		h.Release()
		t.Fatal(err)
	}
	h.Release()
	if j, err = store.Get(j.ID); err != nil {
		t.Fatal(err)
	}

	// The build's transcript, recorded as the runtime records it.
	path := filepath.Join(store.RoundDir(j.ID, 1), "build.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	tr, err := runtime.OpenTranscript(path)
	if err != nil {
		t.Fatal(err)
	}
	call := runtime.ToolCall{ID: "call_1", Name: "bash", Arguments: `{"command":"go test ./..."}`}
	for _, ev := range []runtime.Event{
		{Kind: "model", Text: "I will run the tests."},
		{Kind: "tool-call", Text: call.Name, ToolCall: call},
		{Kind: "tool-result", Text: "ok  example.com/pkg  1.0s", ToolCall: call},
		// The final turn is emitted twice, as the runtime does: model text
		// and then the final event.
		{Kind: "model", Text: "Done: the tests pass."},
		{Kind: "final", Text: "Done: the tests pass."},
	} {
		if err := tr.AppendEvent(ev); err != nil {
			t.Fatal(err)
		}
	}

	var m agentModel
	m.attach(store, j, true)

	view := m.View()
	for _, want := range []string{"go test ./...", "ok  example.com/pkg", "Done: the tests pass."} {
		if !strings.Contains(view, want) {
			t.Errorf("the view has no %q:\n%s", want, view)
		}
	}
	callAt := strings.Index(view, "go test ./...")
	resultAt := strings.Index(view, "ok  example.com/pkg")
	finalAt := strings.Index(view, "Done: the tests pass.")
	if callAt < 0 || callAt >= resultAt || resultAt >= finalAt {
		t.Errorf("the view is out of order (call %d, result %d, final %d):\n%s", callAt, resultAt, finalAt, view)
	}
	if n := strings.Count(view, "Done: the tests pass."); n != 1 {
		t.Errorf("the final text appears %d times, want once:\n%s", n, view)
	}
	if !strings.Contains(view, "steer>") {
		t.Errorf("the view has no steer input line while the step runs:\n%s", view)
	}
}

// TestAgentSteer pins that enter on the steer line calls the engine's Steer
// with the open job and the typed note, and that the view says whether the
// note was accepted or dropped.
func TestAgentSteer(t *testing.T) {
	var gotJob int
	var gotNote string
	accepted := true
	m := newAgent()
	m.job, m.running = 7, true
	m.steer = func(id int, note string) bool {
		gotJob, gotNote = id, note
		return accepted
	}

	m.input = []rune("  try the other way  ")
	m, handled := m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if !handled {
		t.Fatal("enter on the steer line was not handled")
	}
	if gotJob != 7 || gotNote != "try the other way" {
		t.Errorf("Steer called with (%d, %q), want (7, %q)", gotJob, gotNote, "try the other way")
	}
	if !strings.Contains(m.View(), "queued for the next turn") {
		t.Errorf("the view does not say the note was queued:\n%s", m.View())
	}
	if string(m.input) != "" {
		t.Errorf("the input was not cleared after steering: %q", string(m.input))
	}

	accepted = false
	m.input = []rune("one more thing")
	m, _ = m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(m.View(), "dropped") {
		t.Errorf("the view does not say the note was dropped:\n%s", m.View())
	}
}

// A steer note the engine could not deliver before the last turn reaches the
// view as an engine notice, because the TUI discards the engine's Out.
func TestAgentNotice(t *testing.T) {
	m := newAgent()
	m.job, m.running = 3, true
	m.feed(engine.StepEvent{Job: 3, Notice: `the note "too late" arrived after the step's last turn, so it was not delivered`})
	if view := m.View(); !strings.Contains(view, "not delivered") || !strings.Contains(view, "too late") {
		t.Errorf("the view does not show the engine's notice:\n%s", view)
	}
	// A notice for another job does not leak into this view.
	m.feed(engine.StepEvent{Job: 4, Notice: "another job's note"})
	if view := m.View(); strings.Contains(view, "another job's note") {
		t.Errorf("another job's notice reached the view:\n%s", view)
	}
}
