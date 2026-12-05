package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/memory"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// evilText is what an agent, a tool result, a diff or a repository can write: a
// color escape, an OSC 52 clipboard write and a bell.
const evilText = "evil\x1b[31mred\x1b[0m\x1b]52;c;ZXZpbA==\x07"

// assertStripped fails unless the view carries none of the terminal-driving
// bytes and still shows the visible text.
func assertStripped(t *testing.T, where, view string) {
	t.Helper()
	for _, bad := range []string{"\x1b[31m", "\x1b]52", "\a"} {
		if strings.Contains(view, bad) {
			t.Errorf("%s kept %q:\n%s", where, bad, view)
		}
	}
	if !strings.Contains(view, "red") {
		t.Errorf("%s lost the text that is meant to be read:\n%s", where, view)
	}
}

// Every view that prints text a repository or an agent wrote cleans it, as the
// CLI does: control characters, and with them escape sequences and OSC 52,
// never reach the terminal.
func TestViewsStripTerminalControl(t *testing.T) {
	t.Run("jobs", func(t *testing.T) {
		store, err := job.Open(t.TempDir(), "repo")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Add("retry " + evilText); err != nil {
			t.Fatal(err)
		}
		assertStripped(t, "jobs view", newJobs(store).View())
	})

	t.Run("agent", func(t *testing.T) {
		m := newAgent()
		m.job = 1
		m.appendEvent("", runtime.Event{Kind: "model", Text: evilText})
		assertStripped(t, "agent view", m.View())
	})

	t.Run("ready", func(t *testing.T) {
		m := readyModel{
			job:   1,
			title: evilText,
			diff:  evilText,
			checks: []readyCheck{{
				status: evilText, command: evilText, how: evilText, tail: evilText,
			}},
			reviews: []readyReview{{
				round: 1, name: evilText, verdict: evilText, text: evilText,
			}},
		}
		assertStripped(t, "ready view", m.View())
	})

	t.Run("memory", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "memory"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(memory.RepoPath(root), []byte("# memory\n\n"+evilText+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := memory.Learn(memory.LearnedPath(root), "rework", evilText); err != nil {
			t.Fatal(err)
		}
		assertStripped(t, "memory view", newMemory(root).View())
	})
}
