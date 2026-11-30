// Package spec parses and validates a job's spec.md. Bob writes the spec and
// the owner edits it by hand, so formatting is tolerated and structure is not.
package spec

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
)

//go:embed template.md
var templateText string

// Section headings, in template order. Parse requires each one exactly once.
const (
	secGoal       = "Goal"
	secOutOfScope = "Out of scope"
	secCriteria   = "Acceptance criteria"
	secProof      = "Proof"
	secUnproven   = "Unproven cloud behaviour"
	secProtected  = "Protected paths"
	secQuestions  = "Open questions"
)

var required = []string{secGoal, secOutOfScope, secCriteria, secProof, secUnproven, secProtected, secQuestions}

// bullet matches a list item: "- ", "* ", "1. " or "1) ", then the text.
var bullet = regexp.MustCompile(`^(?:[-*]|\d+[.)])\s+(.*)$`)

// ProtectedPath is a protected repo path that the job must change, and why.
type ProtectedPath struct {
	Path, Reason string
}

// Spec is a structurally valid spec.md.
type Spec struct {
	Title, Goal, OutOfScope string
	Criteria, Proof         []string
	Unproven                []string
	Protected               []ProtectedPath
	// Unanswered holds the questions whose A: line is empty.
	Unanswered []string
}

// Template returns the spec template that the spec-writer prompt embeds.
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

// Parse reads a spec.md. It reports missing or duplicate sections, an empty
// goal, criteria without matching proofs and unsafe protected paths. Open
// questions without answers are not an error here; see Approvable.
func Parse(md string) (Spec, error) {
	lines := splitLines(md)
	first := 0
	for first < len(lines) && lines[first] == "" {
		first++
	}
	if first == len(lines) || !strings.HasPrefix(lines[first], "# ") {
		return Spec{}, errors.New("spec must start with a '# ' title line")
	}
	s := Spec{Title: strings.TrimSpace(lines[first][2:])}
	if s.Title == "" {
		return Spec{}, errors.New("spec title is empty")
	}

	body, err := splitSections(lines[first+1:])
	if err != nil {
		return Spec{}, err
	}
	for _, name := range required {
		if _, ok := body[key(name)]; !ok {
			return Spec{}, fmt.Errorf("missing section %q", heading(name))
		}
	}
	section := func(name string) []string { return body[key(name)] }

	if s.Goal = prose(section(secGoal)); s.Goal == "" {
		return Spec{}, fmt.Errorf("%q is empty", heading(secGoal))
	}
	if !isNone(section(secOutOfScope)) {
		s.OutOfScope = prose(section(secOutOfScope))
	}

	if s.Criteria, err = texts(section(secCriteria)); err != nil {
		return Spec{}, fmt.Errorf("%q: %w", heading(secCriteria), err)
	}
	if len(s.Criteria) == 0 {
		return Spec{}, fmt.Errorf("%q has no criteria", heading(secCriteria))
	}
	if s.Proof, err = texts(section(secProof)); err != nil {
		return Spec{}, fmt.Errorf("%q: %w", heading(secProof), err)
	}
	for i := range s.Criteria {
		if i >= len(s.Proof) {
			return Spec{}, fmt.Errorf("criterion %d has no proof", i+1)
		}
	}
	if len(s.Proof) > len(s.Criteria) {
		return Spec{}, fmt.Errorf("proof %d has no criterion", len(s.Criteria)+1)
	}

	if s.Unproven, err = texts(section(secUnproven)); err != nil {
		return Spec{}, fmt.Errorf("%q: %w", heading(secUnproven), err)
	}
	if s.Protected, err = protected(section(secProtected)); err != nil {
		return Spec{}, fmt.Errorf("%q: %w", heading(secProtected), err)
	}
	if s.Unanswered, err = unanswered(section(secQuestions)); err != nil {
		return Spec{}, fmt.Errorf("%q: %w", heading(secQuestions), err)
	}
	return s, nil
}

// Approvable reports an error while any open question still lacks an answer.
func (s Spec) Approvable() error {
	if len(s.Unanswered) == 0 {
		return nil
	}
	return fmt.Errorf("open questions need answers before approval: %s", strings.Join(s.Unanswered, "; "))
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
	var name, fence string
	for _, line := range lines {
		if fence == "" && strings.HasPrefix(line, "## ") {
			title := strings.TrimSpace(line[3:])
			name = key(title)
			if _, dup := sections[name]; dup {
				return nil, fmt.Errorf("duplicate section %q", heading(title))
			}
			sections[name] = []string{}
			continue
		}
		if name == "" {
			continue
		}
		switch {
		case fence == "":
			fence = fenceOpening(line)
		case closesFence(line, fence):
			fence = ""
		}
		sections[name] = append(sections[name], line)
	}
	return sections, nil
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
