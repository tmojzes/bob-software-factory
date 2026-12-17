package tui

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// TestAgentView replays a past step's recorded events from its transcript
// JSONL into the agent view, without an engine: the view shows the tool call,
// its result and the final text, in the order they happened, and while the
// job works it shows the steer input line.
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
	h.Job.Stage, h.Job.Pass = job.Working, 1
	h.Job.Notes = []string{"keep the old API"}
	if err := h.Save(); err != nil {
		h.Release()
		t.Fatal(err)
	}
	h.Release()
	if j, err = store.Get(j.ID); err != nil {
		t.Fatal(err)
	}

	// A worker's transcript, recorded as the runtime records it.
	path := filepath.Join(store.PassDir(j.ID, 1), "worker-1.jsonl")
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
	m.attach(store, j, false)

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
	if !strings.Contains(view, "note for the manager's next decision>") {
		t.Errorf("the view has no steer input line while the job works:\n%s", view)
	}
	// The notes the job has kept, such as one no decision took in time.
	if !strings.Contains(view, "notes the job reads next:\n  - keep the old API") {
		t.Errorf("the view does not show the job's notes:\n%s", view)
	}
}

// TestAgentSteer pins that enter on the steer line calls the engine's Steer
// with the open job and the typed note, and that the view says whether the
// note was accepted or dropped.
func TestAgentSteer(t *testing.T) {
	var gotJob int
	var gotNote string
	var refused error
	m := newAgent()
	m.job, m.steering = 7, true
	m.steer = func(id int, note string) error {
		gotJob, gotNote = id, note
		return refused
	}

	m.input = []rune("  try the other way  ")
	m, handled := m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if !handled {
		t.Fatal("enter on the steer line was not handled")
	}
	if gotJob != 7 || gotNote != "try the other way" {
		t.Errorf("Steer called with (%d, %q), want (7, %q)", gotJob, gotNote, "try the other way")
	}
	if !strings.Contains(m.View(), "queued for the manager's next decision") {
		t.Errorf("the view does not say the note was queued:\n%s", m.View())
	}
	if string(m.input) != "" {
		t.Errorf("the input was not cleared after steering: %q", string(m.input))
	}

	refused = errors.New("job 7 is in stage stuck, so no decision is coming for it")
	m.input = []rune("one more thing")
	m, _ = m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(m.View(), "dropped: job 7 is in stage stuck") {
		t.Errorf("the view does not say why the note was dropped:\n%s", m.View())
	}

	// No run in this tui: the owner is told to start one.
	refused = engine.ErrNoRun
	m.input = []rune("one more thing")
	m, _ = m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(m.View(), "dropped") || !strings.Contains(m.View(), "press r") {
		t.Errorf("the view does not say to start a run:\n%s", m.View())
	}
}

// The job view lists a pass's manager decision with a summary, each worker
// with its piece, and each reviewer, from the decision log and the
// transcripts, whether or not the pass is being run.
func TestAgentViewListsDecisionsAndWorkers(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("retry downloads")
	if err != nil {
		t.Fatal(err)
	}
	j.Stage, j.Pass = job.Working, 1
	dir := store.PassDir(j.ID, 1)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	next := decide.Record{Pass: 1, Kind: "next", Decision: json.RawMessage(
		`{"pieces":[{"instruction":"Write a.txt","area":"."},{"instruction":"Write b.txt","area":"."}]}`)}
	integrity := decide.Record{Pass: 1, Kind: "integrity", Decision: json.RawMessage(`{"findings":[{"file":"a.txt","problem":"p"}]}`)}
	for _, r := range []decide.Record{next, integrity} {
		if err := decide.Append(filepath.Join(store.Dir(j.ID), "decisions.jsonl"), r); err != nil {
			t.Fatal(err)
		}
	}
	say := func(name, text string) {
		tr, err := runtime.OpenTranscript(filepath.Join(dir, name+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.AppendEvent(runtime.Event{Kind: "final", Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	say("manager-next", "I chose two pieces.")
	say("worker-1", "a.txt is written.")
	say("worker-2", "b.txt is written.")
	say("review-spec", "Nothing to change.")

	// Replayed, with the transcripts.
	var m agentModel
	m.attach(store, j, false)
	view := m.View()
	in := func(view string, want ...string) {
		t.Helper()
		at := 0
		for _, w := range want {
			i := strings.Index(view[at:], w)
			if i < 0 {
				t.Fatalf("no %q after the first %d bytes of:\n%s", w, at, view)
			}
			at += i + len(w)
		}
	}
	in(view, "manager next, pass 1", "decided: 2 pieces", "I chose two pieces.",
		"manager integrity, pass 1", "decided: 1 finding",
		"worker 1, pass 1", "piece: Write a.txt", "a.txt is written.",
		"worker 2, pass 1", "piece: Write b.txt", "b.txt is written.",
		"reviewer spec, pass 1", "Nothing to change.")

	// While the pass runs, it is listed, and its turns come live: the
	// transcripts are not read.
	m = agentModel{}
	m.attach(store, j, true)
	view = m.View()
	in(view, "manager next, pass 1", "decided: 2 pieces", "worker 1, pass 1", "piece: Write a.txt", "worker 2, pass 1", "piece: Write b.txt")
	for _, not := range []string{"I chose two pieces.", "a.txt is written."} {
		if strings.Contains(view, not) {
			t.Errorf("the running pass's transcript was replayed: %q in\n%s", not, view)
		}
	}
	in(view, "note for the manager's next decision>")
}

// Opening a job never changes a transcript: a worker that is writing one
// keeps appending after the viewer has read it.
func TestAgentViewDoesNotTouchATranscript(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("retry downloads")
	if err != nil {
		t.Fatal(err)
	}
	j.Stage, j.Pass = job.Working, 1
	path := filepath.Join(store.PassDir(j.ID, 1), "worker-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	tr, err := runtime.OpenTranscript(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendEvent(runtime.Event{Kind: "final", Text: "half done"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"event","event":{"kind":"mod`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Even when the viewer takes the pass for a finished one.
	var m agentModel
	m.attach(store, j, false)
	if !strings.Contains(m.View(), "half done") {
		t.Errorf("the complete line is not shown:\n%s", m.View())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("the viewer changed the transcript:\nbefore %q\nafter  %q", before, after)
	}
}

// One pass can have an integrity check for each of its heads. The job view
// shows each decision with the conversation of its own check, and lists the
// conversation of a check that has no decision, such as one that was stopped.
func TestAgentViewShowsEachIntegrityCheckWithItsOwnConversation(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("retry downloads")
	if err != nil {
		t.Fatal(err)
	}
	j.Stage, j.Pass = job.Working, 1
	dir := store.PassDir(j.ID, 1)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const first, second, third = "aaaaaaaaaaaa1111", "bbbbbbbbbbbb2222", "cccccccccccc3333"
	for _, c := range [][2]string{{first, `[{"file":"a.txt","problem":"p"}]`}, {second, `[]`}} {
		r := decide.Record{Pass: 1, Kind: "integrity", Head: c[0], Decision: json.RawMessage(`{"findings":` + c[1] + `}`)}
		if err := decide.Append(filepath.Join(store.Dir(j.ID), "decisions.jsonl"), r); err != nil {
			t.Fatal(err)
		}
	}
	say := func(head, text string) {
		tr, err := runtime.OpenTranscript(filepath.Join(dir, "manager-integrity-"+head[:12]+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.AppendEvent(runtime.Event{Kind: "final", Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	say(first, "The first head has a problem.")
	say(second, "The second head is fine.")
	say(third, "This check was stopped.")

	var m agentModel
	m.attach(store, j, false)
	view := m.View()
	at := 0
	for _, want := range []string{
		"manager integrity of aaaaaaaaaaaa, pass 1", "decided: 1 finding", "The first head has a problem.",
		"manager integrity of bbbbbbbbbbbb, pass 1", "decided: clean", "The second head is fine.",
		"manager integrity of cccccccccccc, pass 1", "This check was stopped.",
	} {
		i := strings.Index(view[at:], want)
		if i < 0 {
			t.Fatalf("no %q after the first %d bytes of:\n%s", want, at, view)
		}
		at += i + len(want)
	}
	if n := strings.Count(view, "The first head has a problem."); n != 1 {
		t.Errorf("the first check is shown %d times:\n%s", n, view)
	}
	if n := strings.Count(view, "The second head is fine."); n != 1 {
		t.Errorf("the second check is shown %d times:\n%s", n, view)
	}
}

// The workers of the current pass come from the job's pieces, with what each
// has used. A piece that the manager had done again after a conflict is
// listed with its own instruction. An earlier pass is listed from its
// decision, without figures: the job keeps only the pieces of its pass.
func TestAgentViewShowsAPieceDoneAgain(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("retry downloads")
	if err != nil {
		t.Fatal(err)
	}
	j.Stage, j.Pass, j.PiecesPass = job.Working, 2, 2
	j.Pieces = []job.Piece{
		{K: 1, Instruction: "Write one", State: "merged", Tokens: 12345},
		{K: 2, Instruction: "Write two", State: "conflict", Tokens: 700},
		{K: 3, Instruction: "Append two to one", State: "done", Tokens: 1000},
	}
	if err := os.MkdirAll(store.PassDir(j.ID, 2), 0o700); err != nil {
		t.Fatal(err)
	}
	for pass, pieces := range map[int]string{
		1: `[{"instruction":"Old a"}]`,
		2: `[{"instruction":"Write one"},{"instruction":"Write two"}]`,
	} {
		r := decide.Record{Pass: pass, Kind: "next", Decision: json.RawMessage(`{"pieces":` + pieces + `}`)}
		if err := decide.Append(filepath.Join(store.Dir(j.ID), "decisions.jsonl"), r); err != nil {
			t.Fatal(err)
		}
	}
	var m agentModel
	m.attach(store, j, false)
	view := m.View()
	at := 0
	for _, want := range []string{
		"worker 1, pass 1", "piece: Old a\n",
		"worker 1, pass 2", "piece: Write one (12345 tokens)",
		"worker 2, pass 2", "piece: Write two (700 tokens)",
		"worker 3, pass 2", "piece: Append two to one (1000 tokens)",
	} {
		i := strings.Index(view[at:], want)
		if i < 0 {
			t.Fatalf("no %q after the first %d bytes of:\n%s", want, at, view)
		}
		at += i + len(want)
	}
}

// A job that has gone on to the next pass keeps the pieces of the pass
// before. Its view lists them as the workers of that pass, with their
// figures, and no worker for the new pass, which the manager has not decided.
// It is so too while a run is in the new pass.
func TestAgentViewOfAPassWithoutADecisionYet(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("retry downloads")
	if err != nil {
		t.Fatal(err)
	}
	j.Stage, j.Pass, j.PiecesPass = job.Working, 2, 1
	j.Pieces = []job.Piece{{K: 1, Instruction: "Write one", State: "merged", Tokens: 12345}}
	dir := store.PassDir(j.ID, 1)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r := decide.Record{Pass: 1, Kind: "next", Decision: json.RawMessage(`{"pieces":[{"instruction":"Write one"}]}`)}
	if err := decide.Append(filepath.Join(store.Dir(j.ID), "decisions.jsonl"), r); err != nil {
		t.Fatal(err)
	}
	tr, err := runtime.OpenTranscript(filepath.Join(dir, "worker-1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendEvent(runtime.Event{Kind: "final", Text: "one is written."}); err != nil {
		t.Fatal(err)
	}
	for _, running := range []bool{false, true} {
		var m agentModel
		m.attach(store, j, running)
		view := m.View()
		for _, want := range []string{"worker 1, pass 1", "piece: Write one (12345 tokens)", "one is written."} {
			if !strings.Contains(view, want) {
				t.Errorf("running %v: no %q in:\n%s", running, want, view)
			}
		}
		if strings.Contains(view, "pass 2 ==") {
			t.Errorf("running %v: a step of pass 2 in:\n%s", running, view)
		}
	}
}
