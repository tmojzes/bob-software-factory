package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/memory"
)

// TestMemoryView curates the owner's memory from files, without an engine:
// repo.md is shown in an editor and saved with the save key; the pending
// learned suggestions render, and the promote key appends one to repo.md and
// records the promotion as another line of learned.jsonl, which keeps every
// line. A promoted item is no longer pending.
func TestMemoryView(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	repoPath := memory.RepoPath(root)
	if err := os.WriteFile(repoPath, []byte("# Repo memory\n\n- tests need network\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	learnedPath := memory.LearnedPath(root)
	for _, item := range []struct{ source, text string }{
		{"rework", "always run gofmt"},
		{"reject", "name the branch after the job"},
	} {
		if err := memory.Learn(learnedPath, item.source, item.text); err != nil {
			t.Fatal(err)
		}
	}

	m := newMemory(root)
	view := m.View()
	for _, want := range []string{"tests need network", "always run gofmt", "name the branch after the job"} {
		if !strings.Contains(view, want) {
			t.Errorf("the view has no %q:\n%s", want, view)
		}
	}

	// The promote key appends the first pending item to repo.md.
	before, err := memory.Learned(learnedPath)
	if err != nil {
		t.Fatal(err)
	}
	m, handled := m.key(tea.KeyMsg{Type: tea.KeyCtrlP})
	if !handled {
		t.Fatal("the promote key was not handled")
	}
	data, err := os.ReadFile(repoPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "always run gofmt") {
		t.Errorf("repo.md has no promoted item:\n%s", data)
	}
	after, err := memory.Learned(learnedPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+1 {
		t.Errorf("learned.jsonl has %d items, want %d: every line is kept, and the promotion is one more", len(after), len(before)+1)
	}
	// The promoted item is no longer pending; the other still is.
	if len(m.items) != 1 || m.items[0].Text != "name the branch after the job" {
		t.Errorf("pending items = %+v, want only %q", m.items, "name the branch after the job")
	}

	// Editing repo.md in the textarea and pressing the save key writes it.
	m2 := newMemory(root)
	for _, r := range "new rule" {
		m2, _ = m2.key(keyRune(r))
	}
	m2, handled = m2.key(tea.KeyMsg{Type: tea.KeyCtrlS})
	if !handled {
		t.Fatal("the save key was not handled")
	}
	data, err = os.ReadFile(repoPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "new rule") {
		t.Errorf("repo.md was not saved with the edit:\n%s", data)
	}
}
