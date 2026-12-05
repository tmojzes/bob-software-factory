package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/review"
)

// The files and directories of the proof, as buildstep.go, checkstep.go and
// engine.go name them.
const (
	roundsDirName = "rounds"
	checksDirName = "checks"
	checksJSON    = "checks.json"
	reviewPrefix  = "review-"
	// verifyDirName is the engine's own checkout, which holds the commit that
	// passed the checks.
	verifyDirName = "verify"
)

// How much of the proof the view shows. The files keep all of it.
const (
	maxDiffShown      = 8000
	maxReviewShown    = 2000
	maxCheckTailLines = 20
	maxCheckTailBytes = 8 << 10
)

// readyModel is the gate before publishing: the proof of a job at Ready, and
// the owner's three answers to it. It reads the files the engine already
// wrote, and calls through function fields, so a test drives it with fixtures
// and stubs and needs no engine.
type readyModel struct {
	// job is the job at the gate, or 0 when none is.
	job   int
	title string

	diff      string
	diffErr   error
	reviews   []readyReview
	checks    []readyCheck
	checksErr error

	// The engine's side, wired by wire. A test sets its own.
	diffFn  func(job.Job) (string, error)
	publish func(id int) error
	rework  func(id int, note string) error
	drop    func(id int) error

	mode   readyMode
	action readyAction
	// note is the rework note, typed a key at a time.
	note   []rune
	result string
}

// readyMode is whether the view is looking, confirming, or taking a note.
type readyMode int

const (
	readyBrowse readyMode = iota
	readyNote
	readyConfirm
)

// readyAction is the action that is being confirmed.
type readyAction int

const (
	actionNone readyAction = iota
	actionPublish
	actionRework
	actionDrop
)

// readyReview is one review of one round.
type readyReview struct {
	round   int
	name    string
	verdict string
	text    string
}

// readyCheck is one check of the checked round, with the end of its output.
type readyCheck struct {
	status  string
	command string
	how     string
	tail    string
}

// wire gives the gate the engine's three transitions and the diff of the
// checked commit, from the job's verify checkout. It keeps the functions and
// not the engine, as the agent view does, so the view itself has no engine.
func (m *readyModel) wire(ctx context.Context, e *engine.Engine) {
	m.publish = func(id int) error { return e.Publish(ctx, id) }
	m.rework = func(id int, note string) error { return e.Rework(ctx, id, note) }
	m.drop = func(id int) error { return e.Drop(ctx, id) }
	m.diffFn = func(j job.Job) (string, error) { return diffOf(ctx, e.Store, j) }
}

// diffOf is the patch from the checked base to the checked commit in the
// job's verify checkout: what the reviewers read, and what publishing sends.
func diffOf(ctx context.Context, store *job.Store, j job.Job) (string, error) {
	if j.CheckedBase == "" {
		return "", errors.New("the job has no checked base commit to compare with")
	}
	dir := filepath.Join(store.Dir(j.ID), verifyDirName)
	return (&gitx.Checkout{Dir: dir}).Diff(ctx, j.CheckedBase)
}

// attach opens the job at the gate and reads its proof from the engine's
// files: every review of every round, and the checks of the checked round.
func (m *readyModel) attach(store *job.Store, j job.Job) {
	m.reset()
	m.job, m.title = j.ID, job.Title(j.Feature)
	m.reviews = readReviews(store, j.ID)
	m.checks, m.checksErr = readChecks(store, j)
	if m.diffFn != nil {
		m.diff, m.diffErr = m.diffFn(j)
	}
}

// reset clears the view for another job. The wired functions stay.
func (m *readyModel) reset() {
	m.job, m.title = 0, ""
	m.diff, m.diffErr = "", nil
	m.reviews, m.checks, m.checksErr = nil, nil, nil
	m.mode, m.action = readyBrowse, actionNone
	m.note, m.result = nil, ""
}

// readReviews reads every review-<name>.md of every round, oldest first.
func readReviews(store *job.Store, id int) []readyReview {
	root := filepath.Join(store.Dir(id), roundsDirName)
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var rounds []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		round, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		rounds = append(rounds, round)
	}
	sort.Ints(rounds)

	var reviews []readyReview
	for _, round := range rounds {
		dir := store.RoundDir(id, round)
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var names []string
		for _, file := range files {
			name := file.Name()
			if strings.HasPrefix(name, reviewPrefix) && strings.HasSuffix(name, ".md") {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			name = strings.TrimSuffix(strings.TrimPrefix(name, reviewPrefix), ".md")
			data, err := os.ReadFile(filepath.Join(dir, reviewPrefix+name+".md"))
			if err != nil {
				// Named in the view, not fatal to it: the rest of the proof
				// still tells the owner what there is.
				reviews = append(reviews, readyReview{round: round, name: name, verdict: "unreadable", text: err.Error()})
				continue
			}
			text := strings.TrimSpace(string(data))
			verdict, _ := review.ParseVerdict(text)
			reviews = append(reviews, readyReview{
				round:   round,
				name:    name,
				verdict: string(verdict),
				text:    text,
			})
		}
	}
	return reviews
}

// readChecks reads the outcomes of the checked round, with the end of each
// check's output. A round with no checks file has no checks; a file that
// cannot be read is an error the view names.
func readChecks(store *job.Store, j job.Job) ([]readyCheck, error) {
	if j.Round <= 0 {
		return nil, nil
	}
	dir := filepath.Join(store.RoundDir(j.ID, j.Round), checksDirName)
	path := filepath.Join(dir, checksJSON)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var outcomes []check.Outcome
	if err := json.Unmarshal(data, &outcomes); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	checks := make([]readyCheck, 0, len(outcomes))
	for i, o := range outcomes {
		path := o.OutputPath
		if path == "" {
			path = filepath.Join(dir, strconv.Itoa(i+1)+".log")
		}
		tail, _ := tailLines(path, maxCheckTailLines)
		status, how := "PASS", "exit "+strconv.Itoa(o.ExitCode)
		switch {
		case o.TimedOut:
			how = "timed out"
		case o.ExitCode < 0:
			how = "killed by a signal"
		}
		if !o.Passed() {
			status = "FAIL"
		}
		checks = append(checks, readyCheck{status: status, command: o.Command, how: how, tail: tail})
	}
	return checks, nil
}

// tailLines is the last at most n lines of a file, reading at most the last
// maxCheckTailBytes of it.
func tailLines(path string, n int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start := max(0, info.Size()-maxCheckTailBytes)
	data, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return "", err
	}
	text := strings.ToValidUTF8(strings.ReplaceAll(string(data), "\r\n", "\n"), "�")
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n"), nil
}

// key handles a key in the gate. handled is false for a key the TUI owns
// (escape, Ctrl-C, and q while browsing), so those still work.
func (m readyModel) key(msg tea.KeyMsg) (readyModel, bool) {
	switch m.mode {
	case readyNote:
		return m.noteKey(msg)
	case readyConfirm:
		return m.confirmKey(msg)
	}
	return m.browseKey(msg)
}

func (m readyModel) browseKey(msg tea.KeyMsg) (readyModel, bool) {
	switch msg.Type {
	case tea.KeyCtrlC, tea.KeyEsc:
		return m, false
	case tea.KeyRunes:
		switch string(msg.Runes) {
		case "p":
			m.action, m.mode = actionPublish, readyConfirm
			return m, true
		case "r":
			m.action, m.mode, m.note = actionRework, readyNote, nil
			return m, true
		case "d":
			m.action, m.mode = actionDrop, readyConfirm
			return m, true
		}
	}
	return m, false
}

func (m readyModel) noteKey(msg tea.KeyMsg) (readyModel, bool) {
	switch msg.Type {
	case tea.KeyCtrlC:
		return m, false
	case tea.KeyEsc:
		m.mode, m.note = readyBrowse, nil
		m.result = "rework cancelled"
		return m, true
	case tea.KeyEnter:
		if strings.TrimSpace(string(m.note)) == "" {
			m.result = "type what the builder should change first"
			return m, true
		}
		m.mode = readyConfirm
		return m, true
	case tea.KeyBackspace, tea.KeyCtrlH:
		if len(m.note) > 0 {
			m.note = m.note[:len(m.note)-1]
		}
		return m, true
	case tea.KeySpace:
		m.note = append(m.note, ' ')
		return m, true
	case tea.KeyRunes:
		m.note = append(m.note, msg.Runes...)
		return m, true
	}
	return m, true
}

func (m readyModel) confirmKey(msg tea.KeyMsg) (readyModel, bool) {
	if msg.Type == tea.KeyCtrlC {
		return m, false
	}
	switch msg.String() {
	case "y", "Y":
		m.act()
	case "n", "N", "esc":
		m.action, m.mode = actionNone, readyBrowse
		m.result = "cancelled"
	}
	return m, true
}

// act performs the confirmed action through the wired function, and says what
// happened.
func (m *readyModel) act() {
	action, note, id := m.action, strings.TrimSpace(string(m.note)), m.job
	m.action, m.mode, m.note = actionNone, readyBrowse, nil
	switch action {
	case actionPublish:
		if m.publish == nil {
			m.result = "publish: there is no engine"
			return
		}
		if err := m.publish(id); err != nil {
			m.result = "publish: " + oneLine(err)
			return
		}
		m.result = fmt.Sprintf("job %d: published", id)
	case actionRework:
		if m.rework == nil {
			m.result = "rework: there is no engine"
			return
		}
		if err := m.rework(id, note); err != nil {
			m.result = "rework: " + oneLine(err)
			return
		}
		m.result = fmt.Sprintf("job %d: queued for rework", id)
	case actionDrop:
		if m.drop == nil {
			m.result = "drop: there is no engine"
			return
		}
		if err := m.drop(id); err != nil {
			m.result = "drop: " + oneLine(err)
			return
		}
		m.result = fmt.Sprintf("job %d: dropped", id)
	}
}

// question is the line that asks to confirm the pending action.
func (m readyModel) question() string {
	switch m.action {
	case actionPublish:
		return fmt.Sprintf("publish job %d: it opens the PR?", m.job)
	case actionRework:
		return fmt.Sprintf("send job %d back to the builder with that note?", m.job)
	case actionDrop:
		return fmt.Sprintf("drop job %d and remove its clone?", m.job)
	}
	return ""
}

// View renders the proof of the job at the gate.
func (m readyModel) View() string {
	if m.job == 0 {
		return "no job is at the ready gate\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ready: job %d, %s\n\n", m.job, m.title)

	b.WriteString("diff:\n")
	switch {
	case m.diffErr != nil:
		fmt.Fprintf(&b, "  cannot read the diff: %s\n", oneLine(m.diffErr))
	case strings.TrimSpace(m.diff) == "":
		b.WriteString("  (the diff is empty)\n")
	default:
		writeIndented(&b, clipText(m.diff, maxDiffShown), "  ")
	}

	b.WriteString("\nchecks:\n")
	switch {
	case m.checksErr != nil:
		fmt.Fprintf(&b, "  cannot read the checks: %s\n", oneLine(m.checksErr))
	case len(m.checks) == 0:
		b.WriteString("  (no checks are recorded)\n")
	}
	for _, c := range m.checks {
		fmt.Fprintf(&b, "  %s %s (%s)\n", c.status, c.command, c.how)
		if c.tail != "" {
			writeIndented(&b, c.tail, "    ")
		}
	}

	b.WriteString("\nreviews:\n")
	if len(m.reviews) == 0 {
		b.WriteString("  (no reviews are recorded)\n")
	}
	for _, r := range m.reviews {
		verdict := r.verdict
		if verdict == "" {
			verdict = "no verdict"
		}
		fmt.Fprintf(&b, "  round %d, %s: %s\n", r.round, r.name, verdict)
		writeIndented(&b, clipText(r.text, maxReviewShown), "    ")
	}

	if m.mode == readyConfirm {
		fmt.Fprintf(&b, "\n%s y/n\n", m.question())
	}
	if m.mode == readyNote {
		fmt.Fprintf(&b, "\nrework note> %s\n", string(m.note))
	}
	if m.result != "" {
		fmt.Fprintf(&b, "\n%s\n", m.result)
	}
	return b.String()
}

// writeIndented writes text line by line, each after indent.
func writeIndented(b *strings.Builder, text, indent string) {
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		fmt.Fprintf(b, "%s%s\n", indent, line)
	}
}

// clipText is text at most n runes, saying so when it cut it.
func clipText(text string, n int) string {
	r := []rune(text)
	if len(r) <= n {
		return text
	}
	return string(r[:n]) + " ...(truncated)"
}
