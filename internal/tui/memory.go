package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/clean"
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
	// loading means the files are being read off the update loop.
	loading bool
}

// memoryState is what reading the memory files gives, off the update loop.
type memoryState struct {
	repo, learned string
	text          string
	items         []memory.LearnedItem
	err           error
}

// memoryLoadedMsg is the files a memoryCmd read.
type memoryLoadedMsg struct{ state memoryState }

// newMemory reads the factory's memory files under root. It runs before the
// program starts, so the read is no one's update loop.
func newMemory(root string) memoryModel {
	m := memoryModel{root: root}
	m.apply(loadMemory(root))
	return m
}

// loadMemory reads repo.md and the pending suggestions.
func loadMemory(root string) memoryState {
	s := memoryState{repo: memory.RepoPath(root), learned: memory.LearnedPath(root)}
	data, err := os.ReadFile(s.repo)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.err = err
		return s
	}
	// The editor shows repo.md, and a repository or an agent may have written
	// anything into it; control characters are never meaningful in memory.
	s.text = clean.String(string(data))
	s.items, s.err = pendingItems(s.learned)
	return s
}

// memoryCmd reads the memory files off the update loop, so a slow disk does
// not freeze the view.
func memoryCmd(root string) tea.Cmd {
	return func() tea.Msg { return memoryLoadedMsg{state: loadMemory(root)} }
}

// begin shows the memory screen while its files are read.
func (m *memoryModel) begin() {
	m.repo = memory.RepoPath(m.root)
	m.loading = true
	m.err = nil
	m.result = ""
}

// apply takes what loadMemory read and makes the editor hold repo.md.
func (m *memoryModel) apply(s memoryState) {
	m.repo, m.learned = s.repo, s.learned
	m.editor = textarea.New()
	m.editor.Focus()
	m.editor.SetWidth(memoryWidth)
	m.editor.SetHeight(memoryHeight)
	m.editor.CharLimit = 0
	m.editor.SetValue(s.text)
	m.items = s.items
	m.err = s.err
	m.loading = false
	m.clampSelected()
}

// pendingItems reads learned.jsonl and keeps the items that no promotion line
// names. Every line is read: a promotion is another line, never a rewrite, so
// the file is the record of both what was learned and what was promoted.
func pendingItems(learnedPath string) ([]memory.LearnedItem, error) {
	items, err := memory.Learned(learnedPath)
	if err != nil {
		return nil, err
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
	return pending, nil
}

// reloadItems reads learned.jsonl again after a promotion.
func (m *memoryModel) reloadItems() {
	items, err := pendingItems(m.learned)
	if err != nil {
		m.err = err
		m.items = nil
		return
	}
	m.items = items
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
	}
	if m.loading {
		// The editor is not there yet.
		return m, true
	}
	switch msg.Type {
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
		m.editor.SetValue(clean.String(string(data)))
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
	if m.loading {
		b.WriteString("reading the memory files...\n")
		return b.String()
	}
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
		fmt.Fprintf(&b, "  %s %s (%s)\n", mark,
			clean.String(clipText(squash(item.Text), maxSuggestionShown)), clean.String(item.Source))
	}
	if m.err != nil {
		fmt.Fprintf(&b, "\nmemory: %s\n", clean.String(oneLine(m.err)))
	}
	if m.result != "" {
		fmt.Fprintf(&b, "\n%s\n", clean.String(m.result))
	}
	return b.String()
}

// squash is text as one line, so that a suggestion takes one row.
func squash(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
