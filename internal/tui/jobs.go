package tui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/clean"
	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// jobsModel is the table of jobs that the TUI shows. It keeps the store and
// the rows last read from it; View renders only those rows, so it is pure and
// needs neither an engine nor a terminal.
type jobsModel struct {
	store    *job.Store
	rows     []engine.Row
	selected int
	err      error
}

// newJobs reads the store once, so that the first view is not empty.
func newJobs(store *job.Store) jobsModel {
	m := jobsModel{store: store}
	m.reload()
	return m
}

// reload reads the store's jobs again. It is the same data that `factory
// status` shows, and it does not lock: the engine saves jobs atomically.
func (m *jobsModel) reload() {
	jobs, err := m.store.List()
	if err != nil {
		m.err = err
		return
	}
	m.err = nil
	rows := make([]engine.Row, 0, len(jobs))
	for _, j := range jobs {
		row := engine.Row{
			ID:       j.ID,
			Feature:  job.Title(j.Feature),
			Stage:    string(j.Stage),
			Pass:     j.Pass,
			Phase:    phaseOf(j),
			Cost:     j.Cost,
			NeedsYou: needsYou(j),
		}
		var needs string
		if row.After, needs = engine.Waits(j, jobs); needs != "" {
			row.NeedsYou = needs
		}
		rows = append(rows, row)
	}
	m.rows = rows
	m.clamp()
}

// clamp keeps the selection on a row there is.
func (m *jobsModel) clamp() {
	if len(m.rows) == 0 {
		m.selected = 0
		return
	}
	m.selected = min(max(m.selected, 0), len(m.rows)-1)
}

// phaseOf is the phase of a job that is working, and "" for any other.
func phaseOf(j job.Job) string {
	if j.Stage == job.Working {
		return string(j.Phase)
	}
	return ""
}

// needsYou is what the owner has to do for the job. The wording is that of
// engine/status.go, so the TUI and `factory status` say the same thing.
func needsYou(j job.Job) string {
	switch {
	case j.PROutdated && (j.Stage == job.PlanReady || j.Stage == job.PROpen):
		return "approve plan (PR outdated)"
	case j.Stage == job.PlanReady:
		return "approve plan"
	case j.Stage == job.Ready:
		return "open the PR (yours)"
	case j.Stage == job.PROpen:
		return "review PR"
	case j.Stage == job.Stuck:
		return "read stuck.md"
	}
	return ""
}

// View renders the table of jobs.
func (m jobsModel) View() string {
	if m.err != nil {
		return fmt.Sprintf("jobs: %v\n", m.err)
	}
	if len(m.rows) == 0 {
		return "no jobs yet: `factory add \"<feature>\"` queues one\n"
	}
	cells := [][]string{{"", "ID", "FEATURE", "STAGE", "TOKENS", "NEEDS YOU"}}
	for i, r := range m.rows {
		mark := " "
		if i == m.selected {
			mark = ">"
		}
		cells = append(cells, []string{
			mark,
			strconv.Itoa(r.ID),
			clean.String(r.Feature),
			r.StageText(),
			strconv.FormatInt(r.Cost, 10),
			r.NeedsYou,
		})
	}
	return table(cells)
}

// table lays out the cells in columns, like the status table does.
func table(cells [][]string) string {
	var b strings.Builder
	for _, row := range cells {
		line := ""
		for i, cell := range row {
			width := 0
			for _, other := range cells {
				width = max(width, utf8.RuneCountInString(other[i]))
			}
			line += cell + strings.Repeat(" ", width-utf8.RuneCountInString(cell)+2)
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	return b.String()
}
