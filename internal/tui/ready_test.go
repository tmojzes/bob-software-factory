package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

// TestReadyView renders the proof of a job at the ready gate from the files
// the engine wrote: the diff, every review of every pass, and the gates of
// the checked pass. Without an engine, the three actions are stubs: each one
// asks for confirmation first, and then calls the stub with the job and, for a
// rework, the note that was typed.
func TestReadyView(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("open the ready gate")
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Job.Stage, h.Job.Pass = job.Ready, 1
	h.Job.CheckedHead, h.Job.CheckedBase = "abc123", "base456"
	if err := h.Save(); err != nil {
		h.Release()
		t.Fatal(err)
	}
	h.Release()
	if j, err = store.Get(j.ID); err != nil {
		t.Fatal(err)
	}

	pass := store.PassDir(j.ID, 1)
	checks := filepath.Join(pass, "gates")
	if err := os.MkdirAll(checks, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"review-arch.md": "VERDICT: PASS\n\nLooks good.\n",
		"review-sec.md":  "VERDICT: CHANGES\n\nFix the token handling.\n",
	} {
		if err := os.WriteFile(filepath.Join(pass, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	outcomes := []check.Outcome{{Command: "go test ./...", ExitCode: 0, OutputPath: filepath.Join(checks, "1.log")}}
	data, err := json.Marshal(outcomes)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checks, "checks.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checks, "1.log"), []byte("ok example.com/pkg 1.0s\nPASS\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotID int
	var published, dropped bool
	var reworkNote string
	var m readyModel
	m.diffFn = func(job.Job) (string, error) {
		return "diff --git a/login.go b/login.go\n+the new line\n", nil
	}
	m.attach(store, j)
	m.publish = func(id int) error { published, gotID = true, id; return nil }
	m.rework = func(id int, note string) error { gotID, reworkNote = id, note; return nil }
	m.drop = func(id int) error { dropped, gotID = true, id; return nil }

	view := m.View()
	for _, want := range []string{"diff --git a/login.go", "+the new line", "arch", "PASS", "Looks good.", "sec", "CHANGES", "Fix the token handling.", "go test ./...", "ok example.com/pkg"} {
		if !strings.Contains(view, want) {
			t.Errorf("the view has no %q:\n%s", want, view)
		}
	}

	// p asks before it publishes, and the engine call runs in the command,
	// not in the update loop.
	var cmd tea.Cmd
	m, cmd, _ = m.key(keyRune('p'))
	if cmd != nil {
		t.Fatal("p returned a command before the confirmation")
	}
	if published {
		t.Fatal("publish ran without confirmation")
	}
	if !strings.Contains(m.View(), "publish") {
		t.Errorf("the view does not ask whether to publish:\n%s", m.View())
	}
	m, cmd, _ = m.key(keyRune('y'))
	if cmd == nil {
		t.Fatal("confirming publish returned no command")
	}
	if published {
		t.Fatal("publish ran in Update, not in its command")
	}
	if !strings.Contains(m.View(), "publishing") {
		t.Errorf("the view does not say the publish is in progress:\n%s", m.View())
	}
	raw := cmd()
	done, ok := raw.(readyDoneMsg)
	if !ok {
		t.Fatalf("the publish command returned %T, not readyDoneMsg", raw)
	}
	if !published || gotID != j.ID {
		t.Fatalf("publish = %v for job %d, want true for %d", published, gotID, j.ID)
	}
	m.done(done)

	// r takes a note, and asks before it reworks.
	m, cmd, _ = m.key(keyRune('r'))
	if cmd != nil {
		t.Fatal("r returned a command before the note")
	}
	for _, r := range "make it faster" {
		m, cmd, _ = m.key(keyRune(r))
		if cmd != nil {
			t.Fatal("typing the note returned a command")
		}
	}
	m, cmd, _ = m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("enter on the note returned a command")
	}
	if reworkNote != "" {
		t.Fatal("rework ran without confirmation")
	}
	m, cmd, _ = m.key(keyRune('y'))
	if cmd == nil {
		t.Fatal("confirming rework returned no command")
	}
	if reworkNote != "" {
		t.Fatal("rework ran in Update, not in its command")
	}
	raw = cmd()
	done, ok = raw.(readyDoneMsg)
	if !ok {
		t.Fatalf("the rework command returned %T, not readyDoneMsg", raw)
	}
	if reworkNote != "make it faster" || gotID != j.ID {
		t.Fatalf("Rework got job %d note %q, want %d and %q", gotID, reworkNote, j.ID, "make it faster")
	}
	m.done(done)

	// d asks before it drops.
	m, cmd, _ = m.key(keyRune('d'))
	if cmd != nil {
		t.Fatal("d returned a command before the confirmation")
	}
	if dropped {
		t.Fatal("drop ran without confirmation")
	}
	m, cmd, _ = m.key(keyRune('y'))
	if cmd == nil {
		t.Fatal("confirming drop returned no command")
	}
	if dropped {
		t.Fatal("drop ran in Update, not in its command")
	}
	raw = cmd()
	done, ok = raw.(readyDoneMsg)
	if !ok {
		t.Fatalf("the drop command returned %T, not readyDoneMsg", raw)
	}
	if !dropped {
		t.Fatal("drop did not run after confirmation")
	}
	m.done(done)
}

// TestReadyViewMarksGatesSetAside marks a gate that the approved plan sets
// aside as not this task, under the gates heading, as the PR body does.
func TestReadyViewMarksGatesSetAside(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("leave lint red")
	if err != nil {
		t.Fatal(err)
	}
	planMD := "# Leave lint red\n\n## Goal\nLint may stay red.\n\n## Out of scope\n- none\n\n## Gates\n" +
		"- `go test ./...`: green at base, must pass\n- `lint`: red at base, not this task: old failures\n- `vet`: red at base, must pass\n\n" +
		"## Acceptance criteria\n1. It works.\n\n## Proof\n1. go test ./...\n\n## Steps\n1. Do it.\n\n" +
		"## Unproven cloud behaviour\n- none\n\n## Gate files\n- none\n\n## Protected paths\n- none\n\n## Open questions\n- none\n"
	if _, err := plan.Parse(planMD); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Dir(j.ID), "plan.md"), []byte(planMD), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := store.Acquire(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Job.Stage, h.Job.Pass, h.Job.PlanHash = job.Ready, 3, plan.Hash([]byte(planMD))
	if err := h.Save(); err != nil {
		h.Release()
		t.Fatal(err)
	}
	h.Release()
	if j, err = store.Get(j.ID); err != nil {
		t.Fatal(err)
	}
	// An older pass's gates are not the gate's.
	stale := filepath.Join(store.PassDir(j.ID, 2), "gates")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "checks.json"), []byte(`[{"command":"stale gate","exitCode":1}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	checks := filepath.Join(store.PassDir(j.ID, 3), "gates")
	if err := os.MkdirAll(checks, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal([]check.Outcome{{Command: "go test ./..."}, {Command: "lint", ExitCode: 1}, {Command: "vet"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checks, "checks.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	var m readyModel
	m.attach(store, j)
	_, gates, ok := strings.Cut(m.View(), "\ngates:\n")
	if !ok {
		t.Fatalf("the view has no gates heading:\n%s", m.View())
	}
	gates, _, _ = strings.Cut(gates, "\nreviews:")
	for _, want := range []string{"PASS go test ./... (exit 0)\n", "FAIL lint (exit 1) (not this task)\n", "PASS vet (exit 0)\n"} {
		if !strings.Contains(gates, want) {
			t.Errorf("the gates have no %q:\n%s", want, gates)
		}
	}
	if strings.Contains(gates, "stale gate") {
		t.Errorf("the gates are of an older pass:\n%s", gates)
	}
	if strings.Count(gates, "not this task") != 1 {
		t.Errorf("only lint is set aside:\n%s", gates)
	}
}

// TestReadyActionRunsInACommand pins the gate's lifecycle: confirming an
// action sets an in-progress line and returns a command, and the engine call
// happens only when that command runs. A publish pushes and opens a PR, so
// running it in Update would freeze the poll, the view and the quit key.
func TestReadyActionRunsInACommand(t *testing.T) {
	var called bool
	var gotID int
	m := readyModel{}
	m.job, m.title = 7, "a ready job"
	m.publish = func(id int) error { called, gotID = true, id; return nil }

	// The confirmation itself runs nothing and returns no command.
	m, cmd, handled := m.key(keyRune('p'))
	if !handled || cmd != nil {
		t.Fatalf("p: handled %v, command %v; want handled with no command", handled, cmd)
	}
	m, cmd, handled = m.key(keyRune('y'))
	if !handled {
		t.Fatal("y was not handled")
	}
	if called {
		t.Fatal("publish ran in Update instead of its command")
	}
	if cmd == nil {
		t.Fatal("confirming publish returned no command")
	}
	if !strings.Contains(m.View(), "publishing") {
		t.Errorf("the view does not say the action is in progress:\n%s", m.View())
	}
	msg, ok := cmd().(readyDoneMsg)
	if !ok {
		t.Fatalf("the command returned %T, not readyDoneMsg", msg)
	}
	if !called || gotID != 7 {
		t.Fatalf("publish = %v for job %d, want true for 7", called, gotID)
	}
	m.done(msg)
	if m.pending {
		t.Error("the action is still pending after its result")
	}
	if !strings.Contains(m.View(), "published") {
		t.Errorf("the view does not say the job was published:\n%s", m.View())
	}
}

// TestReadyProofLoadsInACommand pins that the diff and the proof files are
// read in a command, not in the update loop.
func TestReadyProofLoadsInACommand(t *testing.T) {
	store, err := job.Open(t.TempDir(), "repo")
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Add("load a proof")
	if err != nil {
		t.Fatal(err)
	}

	var diffed bool
	cmd := proofCmd(store, j, func(job.Job) (string, error) {
		diffed = true
		return "diff --git a/x b/x\n", nil
	})
	if diffed {
		t.Fatal("the proof was read in Update, not in its command")
	}
	msg, ok := cmd().(readyProofMsg)
	if !ok {
		t.Fatalf("the command returned %T, not readyProofMsg", msg)
	}
	if !diffed {
		t.Fatal("the command did not read the diff")
	}

	m := readyModel{}
	m.begin(j)
	if !strings.Contains(m.View(), "loading") {
		t.Errorf("the view does not say the proof is loading:\n%s", m.View())
	}
	m.apply(msg.proof)
	if m.loading {
		t.Error("still loading after the proof arrived")
	}
	if !strings.Contains(m.View(), "diff --git a/x b/x") {
		t.Errorf("the view does not show the loaded proof:\n%s", m.View())
	}
}

// keyRune is a key press of one printable character.
func keyRune(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}
