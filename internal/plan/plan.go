// Package plan parses and validates a job's plan.md. Bob writes the plan and
// the owner edits it by hand, so formatting is tolerated and structure is not.
package plan

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/config"
)

//go:embed template.md
var templateText string

// Section headings, in template order. Parse requires each one exactly once.
const (
	secGoal       = "Goal"
	secOutOfScope = "Out of scope"
	secGates      = "Gates"
	secCriteria   = "Acceptance criteria"
	secProof      = "Proof"
	secSteps      = "Steps"
	secUnproven   = "Unproven cloud behaviour"
	secGateFiles  = "Gate files"
	secProtected  = "Protected paths"
	secQuestions  = "Open questions"
)

var required = []string{
	secGoal, secOutOfScope, secGates, secCriteria, secProof, secSteps,
	secUnproven, secGateFiles, secProtected, secQuestions,
}

// bullet matches a list item: "- ", "* ", "1. " or "1) ", then the text.
var bullet = regexp.MustCompile(`^(?:[-*]|\d+[.)])\s+(.*)$`)

// ProtectedPath is a protected repo path that the job must change, and why.
type ProtectedPath struct {
	Path, Reason string
}

// Plan is a structurally valid plan.md.
type Plan struct {
	Title, Goal, OutOfScope string
	// Gates has one entry per line of the Gates section, in the plan's order.
	Gates           []Gate
	Criteria, Proof []string
	Steps           []string
	Unproven        []string
	// GateFiles are the entries of the Gate files section. They protect the
	// files the gates depend on, with the syntax of the config's protected.
	GateFiles []string
	Protected []ProtectedPath
	// Unassigned holds the commands of red gates that have no choice yet.
	Unassigned []string
	// Unanswered holds the questions whose A: line is empty.
	Unanswered []string
}

// Template returns the plan template that the planner prompt embeds.
func Template() string {
	return templateText
}

// Hash returns the hex SHA-256 of data.
func Hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Extract drops any text before the first line that starts with "# ".
// It returns message unchanged when there is no such line.
func Extract(message string) string {
	offset := 0
	for _, line := range strings.SplitAfter(message, "\n") {
		if strings.HasPrefix(line, "# ") {
			return message[offset:]
		}
		offset += len(line)
	}
	return message
}

// Parse reads a plan.md. It reports missing or duplicate sections, an empty
// goal, malformed gate lines, criteria without matching proofs, no steps,
// invalid gate files and unsafe protected paths. Open
// questions without answers are not an error here; see Approvable.
func Parse(md string) (Plan, error) {
	lines := splitLines(md)
	first := 0
	for first < len(lines) && lines[first] == "" {
		first++
	}
	if first == len(lines) || !strings.HasPrefix(lines[first], "# ") {
		return Plan{}, errors.New("plan must start with a '# ' title line")
	}
	p := Plan{Title: strings.TrimSpace(lines[first][2:])}
	if p.Title == "" {
		return Plan{}, errors.New("plan title is empty")
	}

	body, err := splitSections(lines[first+1:])
	if err != nil {
		return Plan{}, err
	}
	for _, name := range required {
		if _, ok := body[key(name)]; !ok {
			return Plan{}, fmt.Errorf("missing section %q", heading(name))
		}
	}
	section := func(name string) []string { return body[key(name)] }

	if p.Goal = prose(section(secGoal)); p.Goal == "" {
		return Plan{}, fmt.Errorf("%q is empty", heading(secGoal))
	}
	if !isNone(section(secOutOfScope)) {
		p.OutOfScope = prose(section(secOutOfScope))
	}

	if p.Gates, p.Unassigned, err = gates(section(secGates)); err != nil {
		return Plan{}, fmt.Errorf("%q: %w", heading(secGates), err)
	}

	if p.Criteria, err = texts(section(secCriteria)); err != nil {
		return Plan{}, fmt.Errorf("%q: %w", heading(secCriteria), err)
	}
	if len(p.Criteria) == 0 {
		return Plan{}, fmt.Errorf("%q has no criteria", heading(secCriteria))
	}
	if p.Proof, err = texts(section(secProof)); err != nil {
		return Plan{}, fmt.Errorf("%q: %w", heading(secProof), err)
	}
	for i := range p.Criteria {
		if i >= len(p.Proof) {
			return Plan{}, fmt.Errorf("criterion %d has no proof", i+1)
		}
	}
	if len(p.Proof) > len(p.Criteria) {
		return Plan{}, fmt.Errorf("proof %d has no criterion", len(p.Criteria)+1)
	}

	if p.Steps, err = texts(section(secSteps)); err != nil {
		return Plan{}, fmt.Errorf("%q: %w", heading(secSteps), err)
	}
	if len(p.Steps) == 0 {
		return Plan{}, fmt.Errorf("%q has no steps", heading(secSteps))
	}

	if p.Unproven, err = texts(section(secUnproven)); err != nil {
		return Plan{}, fmt.Errorf("%q: %w", heading(secUnproven), err)
	}
	if p.GateFiles, err = gateFiles(section(secGateFiles)); err != nil {
		return Plan{}, fmt.Errorf("%q: %w", heading(secGateFiles), err)
	}
	if p.Protected, err = protected(section(secProtected)); err != nil {
		return Plan{}, fmt.Errorf("%q: %w", heading(secProtected), err)
	}
	if p.Unanswered, err = unanswered(section(secQuestions)); err != nil {
		return Plan{}, fmt.Errorf("%q: %w", heading(secQuestions), err)
	}
	return p, nil
}

// Approvable reports an error while a red gate has no choice or an open
// question lacks an answer.
func (p Plan) Approvable() error {
	if len(p.Unassigned) > 0 {
		return fmt.Errorf("gates need a choice before approval: %s", strings.Join(p.Unassigned, "; "))
	}
	if len(p.Unanswered) > 0 {
		return fmt.Errorf("open questions need answers before approval: %s", strings.Join(p.Unanswered, "; "))
	}
	return nil
}

func heading(name string) string { return "## " + name }

func key(name string) string { return strings.ToLower(name) }

// splitLines normalises line endings and trailing blanks.
func splitLines(md string) []string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r")
	}
	return lines
}

// splitSections maps each section's lowercased name to its body lines. Text
// before the first heading is ignored. A "## " line inside a fenced code
// block is body text, not a heading.
func splitSections(lines []string) (map[string][]string, error) {
	sections := map[string][]string{}
	heads := headings(lines)
	for k, h := range heads {
		title := strings.TrimSpace(lines[h][3:])
		if _, dup := sections[key(title)]; dup {
			return nil, fmt.Errorf("duplicate section %q", heading(title))
		}
		end := len(lines)
		if k+1 < len(heads) {
			end = heads[k+1]
		}
		sections[key(title)] = append([]string{}, lines[h+1:end]...)
	}
	return sections, nil
}

// headings returns the index of each section heading ("## " lines) in lines,
// which must have no trailing white space. Text before the first heading is
// not scanned for fences. After it, a "## " line inside a fenced code block is
// not a heading. Parse and the functions that replace a section all find
// headings with this, so that they read the same sections.
func headings(lines []string) []int {
	var out []int
	var fence string
	for i, line := range lines {
		if fence == "" && strings.HasPrefix(line, "## ") {
			out = append(out, i)
			continue
		}
		if len(out) == 0 {
			continue
		}
		switch {
		case fence == "":
			fence = fenceOpening(line)
		case closesFence(line, fence):
			fence = ""
		}
	}
	return out
}

// fenceOpening returns the marker (``` or ~~~, at least three) that opens a
// fenced code block on line, or "" if line opens none.
func fenceOpening(line string) string {
	t := strings.TrimLeft(line, " ")
	if !strings.HasPrefix(t, "```") && !strings.HasPrefix(t, "~~~") {
		return ""
	}
	c := t[:1]
	return strings.Repeat(c, len(t)-len(strings.TrimLeft(t, c)))
}

func closesFence(line, fence string) bool {
	t := strings.TrimSpace(line)
	return len(t) >= len(fence) && strings.Trim(t, fence[:1]) == ""
}

// isNone reports whether the section's only content is "- none".
func isNone(lines []string) bool {
	var got []string
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			got = append(got, t)
		}
	}
	if len(got) != 1 {
		return false
	}
	t := got[0]
	if m := bullet.FindStringSubmatch(t); m != nil {
		t = m[1]
	}
	return strings.EqualFold(strings.TrimSpace(t), "none")
}

// prose returns the section body with outer blank lines trimmed.
func prose(lines []string) string {
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// item is one list entry: its first line and any continuation lines.
type item struct {
	text string
	more []string
}

func (it item) full() string {
	return strings.TrimSpace(strings.Join(append([]string{it.text}, it.more...), " "))
}

// items splits a list section. Non-blank lines directly after an item are
// its continuation; other text is an error.
func items(lines []string) ([]item, error) {
	var out []item
	blank := false
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			blank = true
			continue
		}
		if m := bullet.FindStringSubmatch(t); m != nil {
			out = append(out, item{text: strings.TrimSpace(m[1])})
			blank = false
			continue
		}
		if len(out) == 0 || blank {
			return nil, fmt.Errorf("unexpected text %q; list items start with '- ' or '1. '", t)
		}
		out[len(out)-1].more = append(out[len(out)-1].more, t)
	}
	return out, nil
}

// texts returns the text of each list item, or nil for "- none".
func texts(lines []string) ([]string, error) {
	if isNone(lines) {
		return nil, nil
	}
	its, err := items(lines)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(its))
	for i, it := range its {
		out[i] = it.full()
	}
	return out, nil
}

func protected(lines []string) ([]ProtectedPath, error) {
	if isNone(lines) {
		return nil, nil
	}
	its, err := items(lines)
	if err != nil {
		return nil, err
	}
	var out []ProtectedPath
	for _, it := range its {
		p, reason, ok := strings.Cut(it.full(), ":")
		if !ok {
			return nil, fmt.Errorf("protected path %q needs a reason: write '- path: reason'", it.full())
		}
		p, reason = strings.TrimSpace(p), strings.TrimSpace(reason)
		if err := checkProtectedPath(p); err != nil {
			return nil, err
		}
		if reason == "" {
			return nil, fmt.Errorf("protected path %q has no reason", p)
		}
		out = append(out, ProtectedPath{Path: p, Reason: reason})
	}
	return out, nil
}

// gateFiles reads the Gate files section: one config protected entry per
// item. YAML-style quotes around an entry are dropped, so that '**/x' works.
func gateFiles(lines []string) ([]string, error) {
	entries, err := texts(lines)
	if err != nil {
		return nil, err
	}
	for i, e := range entries {
		if len(e) >= 2 && strings.ContainsRune(`'"`+"`", rune(e[0])) && e[len(e)-1] == e[0] {
			e = e[1 : len(e)-1]
		}
		if e == "" {
			return nil, errors.New("a gate file entry is empty")
		}
		if err := config.CheckProtectedEntry(e); err != nil {
			return nil, err
		}
		entries[i] = e
	}
	return entries, nil
}

// checkProtectedPath accepts an exact repo-relative path, or a directory
// written with a trailing slash.
func checkProtectedPath(p string) error {
	core := strings.TrimSuffix(p, "/")
	switch {
	case core == "":
		return fmt.Errorf("protected path %q is not a file or directory name", p)
	case strings.ContainsAny(core, "*?[]{}"):
		return fmt.Errorf("protected path %q: wildcards are not allowed; name an exact path or a directory ending in /", p)
	case path.IsAbs(core) || strings.HasPrefix(core, "~"):
		return fmt.Errorf("protected path %q must be relative to the repo root", p)
	case slices.Contains(strings.Split(core, "/"), ".."):
		return fmt.Errorf("protected path %q must not contain '..'", p)
	case core == "." || path.Clean(core) != core:
		return fmt.Errorf("protected path %q must be an exact repo-relative path", p)
	}
	return nil
}

// unanswered returns the question text of each open question whose answer is
// empty. Each item is "Q: question", then an optional "A: answer" line.
func unanswered(lines []string) ([]string, error) {
	if isNone(lines) {
		return nil, nil
	}
	its, err := items(lines)
	if err != nil {
		return nil, err
	}
	var open []string
	for _, it := range its {
		q, ok := strings.CutPrefix(it.text, "Q:")
		if !ok {
			return nil, fmt.Errorf("open question %q must start with 'Q:'", it.text)
		}
		question := []string{strings.TrimSpace(q)}
		var answer []string
		answered := false
		for _, l := range it.more {
			switch a, isAnswer := strings.CutPrefix(l, "A:"); {
			case isAnswer && !answered:
				answered = true
				answer = append(answer, strings.TrimSpace(a))
			case answered:
				answer = append(answer, l)
			default:
				question = append(question, l)
			}
		}
		text := strings.TrimSpace(strings.Join(question, " "))
		if text == "" {
			return nil, errors.New("open question has no text")
		}
		if strings.TrimSpace(strings.Join(answer, " ")) == "" {
			open = append(open, text)
		}
	}
	return open, nil
}

// replaceSection returns md with the body of the section called name replaced
// by body. The heading and the other sections stay as they are. It finds the
// sections as Parse does.
func replaceSection(md, name, body string) (string, error) {
	lines := strings.Split(md, "\n")
	trimmed := make([]string, len(lines))
	for i, l := range lines {
		trimmed[i] = strings.TrimRight(l, " \t\r")
	}
	start, end := -1, len(lines)
	heads := headings(trimmed)
	for k, h := range heads {
		if key(strings.TrimSpace(trimmed[h][3:])) != key(name) {
			continue
		}
		if start >= 0 {
			return "", fmt.Errorf("duplicate section %q", heading(name))
		}
		start = h
		if k+1 < len(heads) {
			end = heads[k+1]
		}
	}
	if start < 0 {
		return "", fmt.Errorf("missing section %q", heading(name))
	}
	out := append([]string(nil), lines[:start+1]...)
	out = append(out, strings.Split(strings.TrimSpace(body), "\n")...)
	out = append(out, "")
	return strings.Join(append(out, lines[end:]...), "\n"), nil
}

// ReplaceSteps returns md with its Steps section rewritten as a numbered list
// of steps. Everything else stays as it is. A step of several lines is
// written as one line, as Parse reads it.
func ReplaceSteps(md string, steps []string) (string, error) {
	if len(steps) == 0 {
		return "", errors.New("a plan needs at least one step")
	}
	lines := make([]string, len(steps))
	for i, s := range fields(steps) {
		if s == "" {
			return "", fmt.Errorf("step %d is empty", i+1)
		}
		lines[i] = fmt.Sprintf("%d. %s", i+1, s)
	}
	// The steps must read back as they were written.
	read, err := texts(lines)
	if err != nil || !slices.Equal(read, fields(steps)) {
		return "", fmt.Errorf("the steps cannot be written as a list: %v", steps)
	}
	return replaceSection(md, secSteps, strings.Join(lines, "\n"))
}

// fields returns steps with each one's white space collapsed to single spaces.
func fields(steps []string) []string {
	out := make([]string, len(steps))
	for i, s := range steps {
		out[i] = strings.Join(strings.Fields(s), " ")
	}
	return out
}

// SameExceptSteps reports whether plans a and b are the same except for the
// Steps section. Both must parse, and everything else is compared as text: the
// title, any text before the first section, every section and any extra
// section. Only what cannot change the meaning is ignored: line endings,
// trailing spaces, runs of blank lines and the case of a heading. The raw
// plan goes to the builder and the reviewers, so Parse's reading is not
// enough.
func SameExceptSteps(a, b string) (bool, error) {
	if _, err := Parse(a); err != nil {
		return false, fmt.Errorf("first plan: %w", err)
	}
	if _, err := Parse(b); err != nil {
		return false, fmt.Errorf("second plan: %w", err)
	}
	return slices.Equal(withoutSteps(a), withoutSteps(b)), nil
}

// withoutSteps returns the lines of md without the body of the Steps section.
// Headings are lowercased, and a run of blank lines is one blank line. It finds
// the sections as Parse does.
func withoutSteps(md string) []string {
	lines := splitLines(md)
	isHead := map[int]bool{}
	for _, h := range headings(lines) {
		isHead[h] = true
	}
	var out []string
	inSteps := false
	for i, line := range lines {
		switch {
		case isHead[i]:
			title := strings.TrimSpace(line[3:])
			inSteps = key(title) == key(secSteps)
			out = append(out, "## "+key(title))
		case inSteps:
		case line == "" && (len(out) == 0 || out[len(out)-1] == ""):
		default:
			out = append(out, line)
		}
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}
