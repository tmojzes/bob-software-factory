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
	"github.com/tmojzes/bob-software-factory/internal/clean"
	"github.com/tmojzes/bob-software-factory/internal/engine"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/review"
)

// The files and directories of the proof, as buildstep.go, checkstep.go and
// engine.go name them.
const (
	roundsDirName = "rounds"
	checksDirName = "checks"
	checksJSON    = "checks.json"
	planFileName  = "plan.md"
	reviewPrefix  = "review-"
	// verifyDirName is the engine's own checkout, which holds the commit that
	// passed the gates.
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
	// loading means the proof is being read, and pending means an action's
	// command is running. Neither blocks Update.
	loading bool
	pending bool
}

// readyProofMsg is the proof that a proofCmd read.
type readyProofMsg struct{ proof readyProof }

// readyDoneMsg is the end of an action that a command ran.
type readyDoneMsg struct {
	job    int
	action readyAction
	err    error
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

// readyCheck is one gate of the checked round, with the end of its output.
type readyCheck struct {
	status  string
	command string
	how     string
	tail    string
	// aside means that the approved plan lets the job leave the gate failing.
	aside bool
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

// readyProof is a job's proof, read away from the update loop.
type readyProof struct {
	job       job.Job
	diff      string
	diffErr   error
	reviews   []readyReview
	checks    []readyCheck
	checksErr error
}

// loadProof reads a job's proof from the engine's files: every review of
// every round, the gates of the checked round, and the diff from the verify
// checkout. It does file and git work, so Bubble Tea runs it in a command.
func loadProof(store *job.Store, j job.Job, diffFn func(job.Job) (string, error)) readyProof {
	p := readyProof{job: j, reviews: readReviews(store, j.ID)}
	p.checks, p.checksErr = readChecks(store, j)
	if diffFn != nil {
		p.diff, p.diffErr = diffFn(j)
	}
	return p
}

// proofCmd is the command that reads a job's proof off the update loop.
func proofCmd(store *job.Store, j job.Job, diffFn func(job.Job) (string, error)) tea.Cmd {
	return func() tea.Msg { return readyProofMsg{proof: loadProof(store, j, diffFn)} }
}

// attach opens the job at the gate and reads its proof at once. It is for a
// caller that is not the update loop, such as a test; openReady uses proofCmd.
func (m *readyModel) attach(store *job.Store, j job.Job) {
	m.begin(j)
	m.apply(loadProof(store, j, m.diffFn))
}

// begin shows the job while its proof is read.
func (m *readyModel) begin(j job.Job) {
	m.reset()
	m.job, m.title = j.ID, job.Title(j.Feature)
	m.loading = true
}

// apply takes the proof a command read, unless it is of another job by now.
func (m *readyModel) apply(p readyProof) {
	if p.job.ID != m.job {
		return
	}
	m.job, m.title = p.job.ID, job.Title(p.job.Feature)
	m.diff, m.diffErr = p.diff, p.diffErr
	m.reviews, m.checks, m.checksErr = p.reviews, p.checks, p.checksErr
	m.loading = false
}

// reset clears the view for another job. The wired functions stay.
func (m *readyModel) reset() {
	m.job, m.title = 0, ""
	m.diff, m.diffErr = "", nil
	m.reviews, m.checks, m.checksErr = nil, nil, nil
	m.mode, m.action = readyBrowse, actionNone
	m.note, m.result = nil, ""
	m.loading, m.pending = false, false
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
// gate's output. A round with no gates file has no gates; a file that
// cannot be read is an error the view names. A gate that the approved plan
// sets aside is marked so.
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
	aside := setAside(store, j)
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
		checks = append(checks, readyCheck{status: status, command: o.Command, how: how, tail: tail, aside: aside[o.Command]})
	}
	return checks, nil
}

// setAside are the gates that the job's approved plan lets it leave failing,
// by command. There are none if plan.md is not the approved plan, or cannot be
// read.
func setAside(store *job.Store, j job.Job) map[string]bool {
	data, err := os.ReadFile(filepath.Join(store.Dir(j.ID), planFileName))
	if err != nil || plan.Hash(data) != j.PlanHash {
		return nil
	}
	approved, err := plan.Parse(string(data))
	if err != nil {
		return nil
	}
	return engine.NotThisTask(approved)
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
// (escape, Ctrl-C, and q while browsing), so those still work. A command is
// returned when the key confirmed an action: the engine call runs in that
// command, not in Update, so the view keeps polling and rendering and Ctrl-C
// can still quit while a publish is on its way.
func (m readyModel) key(msg tea.KeyMsg) (readyModel, tea.Cmd, bool) {
	if m.loading {
		// The owner answers only what they have seen: no action before the
		// proof is there. Escape and Ctrl-C stay the TUI's.
		switch msg.Type {
		case tea.KeyCtrlC, tea.KeyEsc:
			return m, nil, false
		}
		return m, nil, true
	}
	if m.pending {
		// One action at a time. Escape and Ctrl-C stay the TUI's, so the
		// owner can leave or quit while it runs.
		switch msg.Type {
		case tea.KeyCtrlC, tea.KeyEsc:
			return m, nil, false
		}
		return m, nil, true
	}
	switch m.mode {
	case readyNote:
		return m.noteKey(msg)
	case readyConfirm:
		return m.confirmKey(msg)
	}
	return m.browseKey(msg)
}

func (m readyModel) browseKey(msg tea.KeyMsg) (readyModel, tea.Cmd, bool) {
	switch msg.Type {
	case tea.KeyCtrlC, tea.KeyEsc:
		return m, nil, false
	case tea.KeyRunes:
		switch string(msg.Runes) {
		case "p":
			m.action, m.mode = actionPublish, readyConfirm
			return m, nil, true
		case "r":
			m.action, m.mode, m.note = actionRework, readyNote, nil
			return m, nil, true
		case "d":
			m.action, m.mode = actionDrop, readyConfirm
			return m, nil, true
		}
	}
	return m, nil, false
}

func (m readyModel) noteKey(msg tea.KeyMsg) (readyModel, tea.Cmd, bool) {
	switch msg.Type {
	case tea.KeyCtrlC:
		return m, nil, false
	case tea.KeyEsc:
		m.mode, m.note = readyBrowse, nil
		m.result = "rework cancelled"
		return m, nil, true
	case tea.KeyEnter:
		if strings.TrimSpace(string(m.note)) == "" {
			m.result = "type what the builder should change first"
			return m, nil, true
		}
		m.mode = readyConfirm
		return m, nil, true
	case tea.KeyBackspace, tea.KeyCtrlH:
		if len(m.note) > 0 {
			m.note = m.note[:len(m.note)-1]
		}
		return m, nil, true
	case tea.KeySpace:
		m.note = append(m.note, ' ')
		return m, nil, true
	case tea.KeyRunes:
		m.note = append(m.note, msg.Runes...)
		return m, nil, true
	}
	return m, nil, true
}

func (m readyModel) confirmKey(msg tea.KeyMsg) (readyModel, tea.Cmd, bool) {
	if msg.Type == tea.KeyCtrlC {
		return m, nil, false
	}
	switch msg.String() {
	case "y", "Y":
		if !m.canAct() {
			action := m.action
			m.action, m.mode = actionNone, readyBrowse
			m.result = action.label() + ": there is no engine"
			return m, nil, true
		}
		m.pending, m.mode = true, readyBrowse
		return m, m.actionCmd(), true
	case "n", "N", "esc":
		m.action, m.mode = actionNone, readyBrowse
		m.result = "cancelled"
	}
	return m, nil, true
}

// actionCmd runs the confirmed action. It is a command, not a call in
// Update: Publish pushes the branch and opens the PR over the network, and
// the update loop must keep running while it does.
func (m readyModel) actionCmd() tea.Cmd {
	action, note, id := m.action, strings.TrimSpace(string(m.note)), m.job
	var run func() error
	switch action {
	case actionPublish:
		run = func() error { return m.publish(id) }
	case actionRework:
		run = func() error { return m.rework(id, note) }
	case actionDrop:
		run = func() error { return m.drop(id) }
	default:
		return nil
	}
	return func() tea.Msg { return readyDoneMsg{job: id, action: action, err: run()} }
}

// canAct tells whether the pending action has a wired function.
func (m readyModel) canAct() bool {
	switch m.action {
	case actionPublish:
		return m.publish != nil
	case actionRework:
		return m.rework != nil
	case actionDrop:
		return m.drop != nil
	}
	return false
}

// done records what an action did, once its command has run.
func (m *readyModel) done(msg readyDoneMsg) {
	if msg.job != m.job {
		return
	}
	m.pending = false
	m.mode, m.action, m.note = readyBrowse, actionNone, nil
	if msg.err != nil {
		m.result = msg.action.label() + ": " + oneLine(msg.err)
		return
	}
	switch msg.action {
	case actionPublish:
		m.result = fmt.Sprintf("job %d: published", msg.job)
	case actionRework:
		m.result = fmt.Sprintf("job %d: queued for rework", msg.job)
	case actionDrop:
		m.result = fmt.Sprintf("job %d: dropped", msg.job)
	}
}

// label is the action as a word, for a result line.
func (a readyAction) label() string {
	switch a {
	case actionPublish:
		return "publish"
	case actionRework:
		return "rework"
	case actionDrop:
		return "drop"
	}
	return "action"
}

// progress is what the view says while the action runs.
func (a readyAction) progress() string {
	switch a {
	case actionPublish:
		return "publishing: pushing the branch and opening the PR..."
	case actionRework:
		return "reworking: queueing the job for the builder..."
	case actionDrop:
		return "dropping: removing the job's clone..."
	}
	return "working..."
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
	fmt.Fprintf(&b, "ready: job %d, %s\n\n", m.job, clean.String(m.title))
	if m.loading {
		b.WriteString("loading the proof...\n")
		return b.String()
	}

	b.WriteString("diff:\n")
	switch {
	case m.diffErr != nil:
		fmt.Fprintf(&b, "  cannot read the diff: %s\n", clean.String(oneLine(m.diffErr)))
	case strings.TrimSpace(m.diff) == "":
		b.WriteString("  (the diff is empty)\n")
	default:
		writeIndented(&b, clipText(m.diff, maxDiffShown), "  ")
	}

	b.WriteString("\ngates:\n")
	switch {
	case m.checksErr != nil:
		fmt.Fprintf(&b, "  cannot read the gates: %s\n", clean.String(oneLine(m.checksErr)))
	case len(m.checks) == 0:
		b.WriteString("  (no gates are recorded)\n")
	}
	for _, c := range m.checks {
		mark := ""
		if c.aside {
			mark = " (not this task)"
		}
		fmt.Fprintf(&b, "  %s %s (%s)%s\n", clean.String(c.status), clean.String(c.command), clean.String(c.how), mark)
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
		fmt.Fprintf(&b, "  round %d, %s: %s\n", r.round, clean.String(r.name), clean.String(verdict))
		writeIndented(&b, clipText(r.text, maxReviewShown), "    ")
	}

	if m.pending {
		fmt.Fprintf(&b, "\n%s\n", m.action.progress())
	}
	if m.mode == readyConfirm {
		fmt.Fprintf(&b, "\n%s y/n\n", m.question())
	}
	if m.mode == readyNote {
		fmt.Fprintf(&b, "\nrework note> %s\n", string(m.note))
	}
	if m.result != "" {
		fmt.Fprintf(&b, "\n%s\n", clean.String(m.result))
	}
	return b.String()
}

// writeIndented writes text line by line, each after indent. The text is
// cleaned first, because a diff, a gate's output and a review are all text
// that a repository or an agent wrote.
func writeIndented(b *strings.Builder, text, indent string) {
	for _, line := range strings.Split(strings.TrimRight(clean.String(text), "\n"), "\n") {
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
