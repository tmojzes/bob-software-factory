package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/memory"
)

// promoteSource marks a learned item that the owner promoted into repo.md.
// memory.Learn appends one such line, so learned.jsonl keeps every line and
// the pending list hides an item once a later line names it.
const promoteSource = "promote"

// The editor's size while the view does not know the terminal's. It is a
// textarea, so a longer file scrolls.
const (
	memoryWidth  = 80
	memoryHeight = 12
	// maxSuggestionShown is how much of one learned item the list shows.
	maxSuggestionShown = 200
)

// memoryModel curates the factory's memory: repo.md in an editor that the
// save key writes, and the pending learned suggestions, which the promote key
// appends to repo.md. Both are files in the factory root, outside any job, so
// no test needs an engine.
type memoryModel struct {
	root    string
	repo    string
	learned string
	editor  textarea.Model
	// items are the learned suggestions that are not promoted yet, and
	// selected is the one a promote acts on.
	items    []memory.LearnedItem
	selected int
	err      error
	result   string
}

// newMemory reads the factory's memory files under root.
func newMemory(root string) memoryModel {
	m := memoryModel{root: root}
	m.reload()
	return m
}

// reload reads repo.md into the editor and the pending suggestions again.
func (m *memoryModel) reload() {
	m.repo = memory.RepoPath(m.root)
	m.learned = memory.LearnedPath(m.root)
	m.result = ""
	m.editor = textarea.New()
	m.editor.Focus()
	m.editor.SetWidth(memoryWidth)
	m.editor.SetHeight(memoryHeight)
	m.editor.CharLimit = 0
	data, err := os.ReadFile(m.repo)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// The editor is still usable, so the view can say what is wrong.
		m.err = err
		m.items = nil
		return
	}
	m.err = nil
	m.editor.SetValue(string(data))
	m.reloadItems()
}

// reloadItems reads learned.jsonl again and keeps the items that no promotion
// line names. Every line is read: a promotion is another line, never a
// rewrite, so the file is the record of both what was learned and what was
// promoted.
func (m *memoryModel) reloadItems() {
	items, err := memory.Learned(m.learned)
	if err != nil {
		m.err = err
		m.items = nil
		return
	}
	promoted := make(map[string]bool)
	for _, item := range items {
		if item.Source == promoteSource {
			promoted[item.Text] = true
		}
	}
	pending := make([]memory.LearnedItem, 0, len(items))
	for _, item := range items {
		if item.Source == promoteSource || promoted[item.Text] {
			continue
		}
		pending = append(pending, item)
	}
	m.items = pending
	m.clampSelected()
}

// clampSelected keeps the selection on an item there is.
func (m *memoryModel) clampSelected() {
	if len(m.items) == 0 {
		m.selected = 0
		return
	}
	m.selected = min(max(m.selected, 0), len(m.items)-1)
}

// key handles a key in the memory view. handled is false for a key the TUI
// owns (escape and Ctrl-C), so those still work; every other key edits the
// editor, and the two the view owns take precedence.
func (m memoryModel) key(msg tea.KeyMsg) (memoryModel, bool) {
	switch msg.Type {
	case tea.KeyCtrlC, tea.KeyEsc:
		return m, false
	case tea.KeyCtrlS:
		m.save()
		return m, true
	case tea.KeyCtrlP:
		m.promote()
		return m, true
	case tea.KeyTab:
		if len(m.items) > 0 {
			m.selected = (m.selected + 1) % len(m.items)
		}
		return m, true
	}
	m.editor, _ = m.editor.Update(msg)
	return m, true
}

// save writes what the editor holds to repo.md.
func (m *memoryModel) save() {
	if err := os.MkdirAll(filepath.Dir(m.repo), 0o700); err != nil {
		m.err = err
		return
	}
	if err := os.WriteFile(m.repo, []byte(m.editor.Value()), 0o600); err != nil {
		m.err = err
		return
	}
	m.err = nil
	m.result = "saved " + m.repo
}

// promote appends the selected suggestion to repo.md and records the
// promotion in learned.jsonl. The editor's unsaved text is written first, so
// the owner's edits are not lost.
func (m *memoryModel) promote() {
	if len(m.items) == 0 {
		m.result = "there is no suggestion to promote"
		return
	}
	item := m.items[m.selected]
	if err := m.writeRepo(m.editor.Value(), item.Text); err != nil {
		m.err = err
		return
	}
	if err := memory.Learn(m.learned, promoteSource, item.Text); err != nil {
		m.err = err
		return
	}
	m.err = nil
	if data, err := os.ReadFile(m.repo); err == nil {
		m.editor.SetValue(string(data))
	}
	m.result = "promoted into repo.md: " + squash(item.Text)
	m.reloadItems()
}

// writeRepo writes edited, then add, as repo.md, each on its own line.
func (m *memoryModel) writeRepo(edited, add string) error {
	if err := os.MkdirAll(filepath.Dir(m.repo), 0o700); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString(edited)
	if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(add)
	if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
		b.WriteByte('\n')
	}
	return os.WriteFile(m.repo, []byte(b.String()), 0o600)
}

// View renders the editor, then the pending suggestions.
func (m memoryModel) View() string {
	var b strings.Builder
	fmt.Fprintf(&b, "memory: %s\n\n", m.repo)
	b.WriteString(m.editor.View())
	b.WriteString("\n\nlearned suggestions:\n")
	if len(m.items) == 0 {
		b.WriteString("  (nothing is pending)\n")
	}
	for i, item := range m.items {
		mark := " "
		if i == m.selected {
			mark = ">"
		}
		fmt.Fprintf(&b, "  %s %s (%s)\n", mark, clipText(squash(item.Text), maxSuggestionShown), item.Source)
	}
	if m.err != nil {
		fmt.Fprintf(&b, "\nmemory: %s\n", oneLine(m.err))
	}
	if m.result != "" {
		fmt.Fprintf(&b, "\n%s\n", m.result)
	}
	return b.String()
}

// squash is text as one line, so that a suggestion takes one row.
func squash(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
