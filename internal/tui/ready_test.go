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
)

// TestReadyView renders the proof of a job at the ready gate from the files
// the engine wrote: the diff, every review of every round, and the checks of
// the checked round. Without an engine, the three actions are stubs: each one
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
	h.Job.Stage, h.Job.Round = job.Ready, 1
	h.Job.CheckedHead, h.Job.CheckedBase = "abc123", "base456"
	if err := h.Save(); err != nil {
		h.Release()
		t.Fatal(err)
	}
	h.Release()
	if j, err = store.Get(j.ID); err != nil {
		t.Fatal(err)
	}

	round := store.RoundDir(j.ID, 1)
	checks := filepath.Join(round, "checks")
	if err := os.MkdirAll(checks, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"review-arch.md": "VERDICT: PASS\n\nLooks good.\n",
		"review-sec.md":  "VERDICT: CHANGES\n\nFix the token handling.\n",
	} {
		if err := os.WriteFile(filepath.Join(round, name), []byte(text), 0o600); err != nil {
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

	// p asks before it publishes.
	m, _ = m.key(keyRune('p'))
	if published {
		t.Fatal("publish ran without confirmation")
	}
	if !strings.Contains(m.View(), "publish") {
		t.Errorf("the view does not ask whether to publish:\n%s", m.View())
	}
	m, _ = m.key(keyRune('y'))
	if !published || gotID != j.ID {
		t.Fatalf("publish = %v for job %d, want true for %d", published, gotID, j.ID)
	}

	// r takes a note, and asks before it reworks.
	m, _ = m.key(keyRune('r'))
	for _, r := range "make it faster" {
		m, _ = m.key(keyRune(r))
	}
	m, _ = m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if reworkNote != "" {
		t.Fatal("rework ran without confirmation")
	}
	m, _ = m.key(keyRune('y'))
	if reworkNote != "make it faster" || gotID != j.ID {
		t.Fatalf("Rework got job %d note %q, want %d and %q", gotID, reworkNote, j.ID, "make it faster")
	}

	// d asks before it drops.
	m, _ = m.key(keyRune('d'))
	if dropped {
		t.Fatal("drop ran without confirmation")
	}
	m, _ = m.key(keyRune('y'))
	if !dropped {
		t.Fatal("drop did not run after confirmation")
	}
}

// keyRune is a key press of one printable character.
func keyRune(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}
