package plan

import (
	"errors"
	"fmt"
	"strings"
)

// GateState is a gate's state at a base commit.
type GateState struct {
	Command string
	Green   bool
}

// Gate is one line of the Gates section.
type Gate struct {
	Command   string
	RedAtBase bool
	MustPass  bool
	// Reason is set only for a gate that is not this task.
	Reason string
}

const (
	greenAtBase = "green at base"
	redAtBase   = "red at base"
	mustPass    = "must pass"
	notThisTask = "not this task"
	// choicePlaceholder stands where a red gate has no choice yet.
	choicePlaceholder = "<must pass | not this task: reason>"
)

// GatesSection renders the body of the Gates section: one line per state, in
// order. A green gate must pass. A red gate keeps its choice from kept when
// kept has one for it, and gets the placeholder otherwise.
func GatesSection(states []GateState, kept []Gate) string {
	return renderGates(resolve(states, kept))
}

// Reconcile rebuilds the Gates section of p for states, which are the gates
// of the config and their states at the base. It also returns the commands of
// the red gates that have no choice. A choice survives only for a gate that
// was red and still is.
func Reconcile(p Plan, states []GateState) (section string, unassigned []string) {
	gates := resolve(states, p.Gates)
	for _, g := range gates {
		if g.RedAtBase && !g.MustPass && g.Reason == "" {
			unassigned = append(unassigned, g.Command)
		}
	}
	return renderGates(gates), unassigned
}

// resolve gives each state its gate. A gate without a choice has no MustPass
// and no Reason.
func resolve(states []GateState, kept []Gate) []Gate {
	out := make([]Gate, len(states))
	for i, s := range states {
		out[i] = Gate{Command: s.Command, RedAtBase: !s.Green, MustPass: s.Green}
		if s.Green {
			continue
		}
		for _, k := range kept {
			if k.Command == s.Command && k.RedAtBase && (k.MustPass || k.Reason != "") {
				out[i].MustPass, out[i].Reason = k.MustPass, k.Reason
				break
			}
		}
	}
	return out
}

func renderGates(gates []Gate) string {
	lines := make([]string, len(gates))
	for i, g := range gates {
		state, choice := greenAtBase, mustPass
		if g.RedAtBase {
			state = redAtBase
		}
		switch {
		case g.MustPass:
		case g.Reason != "":
			choice = notThisTask + ": " + g.Reason
		default:
			choice = choicePlaceholder
		}
		lines[i] = fmt.Sprintf("- %s: %s, %s", codeSpan(g.Command), state, choice)
	}
	return strings.Join(lines, "\n")
}

// codeSpan writes s as a CommonMark code span. The span opens and closes with
// a run of backticks one longer than any run in s, and gets a space inside
// each end where parsing would otherwise lose a backtick or a space of s.
func codeSpan(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") ||
		(strings.HasPrefix(s, " ") && strings.HasSuffix(s, " ")) {
		s = " " + s + " "
	}
	return fence + s + fence
}

// readCodeSpan reads a code span at the start of s. It returns the command
// and the text after the span.
func readCodeSpan(s string) (command, rest string, err error) {
	if !strings.HasPrefix(s, "`") {
		return "", "", errors.New("the command must be a code span, in backticks")
	}
	n := len(s) - len(strings.TrimLeft(s, "`"))
	for i := n; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		end := i + len(s[i:]) - len(strings.TrimLeft(s[i:], "`"))
		if end-i == n {
			command = s[n:i]
			if len(command) >= 2 && command[0] == ' ' && command[len(command)-1] == ' ' && strings.Trim(command, " ") != "" {
				command = command[1 : len(command)-1]
			}
			if strings.TrimSpace(command) == "" {
				return "", "", errors.New("the command is empty")
			}
			return command, s[end:], nil
		}
		i = end
	}
	return "", "", fmt.Errorf("the code span has no closing run of %d backticks", n)
}

// gates reads the Gates section. It also returns the commands of the red
// gates that still hold the placeholder.
func gates(lines []string) (out []Gate, unassigned []string, err error) {
	its, err := items(lines)
	if err != nil {
		return nil, nil, err
	}
	for _, it := range its {
		text := it.full()
		g, placeholder, err := gateLine(text)
		if err != nil {
			return nil, nil, fmt.Errorf("line %q: %w", text, err)
		}
		if placeholder {
			unassigned = append(unassigned, g.Command)
		}
		out = append(out, g)
	}
	if len(out) == 0 {
		return nil, nil, errors.New("no gates")
	}
	return out, unassigned, nil
}

// gateLine reads "`command`: <state>, <choice>".
func gateLine(text string) (g Gate, placeholder bool, err error) {
	command, rest, err := readCodeSpan(text)
	if err != nil {
		return Gate{}, false, err
	}
	g.Command = command
	rest, ok := strings.CutPrefix(rest, ":")
	if !ok {
		return Gate{}, false, errors.New("write '- `command`: green at base, must pass'")
	}
	state, choice, ok := strings.Cut(rest, ",")
	if !ok {
		return Gate{}, false, errors.New("write the state and the choice: '- `command`: red at base, must pass'")
	}
	switch state = strings.TrimSpace(state); {
	case strings.EqualFold(state, greenAtBase):
	case strings.EqualFold(state, redAtBase):
		g.RedAtBase = true
	default:
		return Gate{}, false, fmt.Errorf("unknown state %q: write %q or %q", state, greenAtBase, redAtBase)
	}

	choice = strings.TrimSpace(choice)
	if after, isNot := cutFoldPrefix(choice, notThisTask); isNot {
		reason, ok := strings.CutPrefix(strings.TrimSpace(after), ":")
		if reason = strings.TrimSpace(reason); !ok || reason == "" {
			return Gate{}, false, fmt.Errorf("%q needs a reason: write '%s: reason'", notThisTask, notThisTask)
		}
		g.Reason = reason
		return g, false, nil
	}
	switch {
	case strings.EqualFold(choice, mustPass):
		g.MustPass = true
	case g.RedAtBase && choice == choicePlaceholder:
		return g, true, nil
	default:
		return Gate{}, false, fmt.Errorf("unknown choice %q: write %q or '%s: reason'", choice, mustPass, notThisTask)
	}
	return g, false, nil
}

// cutFoldPrefix is strings.CutPrefix, ignoring case.
func cutFoldPrefix(s, prefix string) (after string, found bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

// CheckGates reports why the plan's Gates section does not match states, the
// gates of the config and their states at the base. A gate must be there once
// in the config's order, as it is at the base. A green gate must pass. A red
// gate must pass or be not this task, with a reason.
func (p Plan) CheckGates(states []GateState) error {
	have := map[string]bool{}
	for _, g := range p.Gates {
		have[g.Command] = true
	}
	want := map[string]bool{}
	for _, s := range states {
		want[s.Command] = true
		if !have[s.Command] {
			return fmt.Errorf("gate %q is missing from the Gates section", s.Command)
		}
	}
	for _, g := range p.Gates {
		if !want[g.Command] {
			return fmt.Errorf("gate %q is not a gate of the config", g.Command)
		}
	}
	if len(p.Gates) != len(states) {
		return fmt.Errorf("the Gates section has %d lines for %d gates; write each gate once", len(p.Gates), len(states))
	}
	for i, s := range states {
		if p.Gates[i].Command != s.Command {
			return fmt.Errorf("gate %q is out of order: the config has %q there", p.Gates[i].Command, s.Command)
		}
	}
	for i, s := range states {
		g := p.Gates[i]
		switch {
		case g.RedAtBase == s.Green:
			return fmt.Errorf("gate %q is %s, but it is %s", s.Command, stateWord(g.RedAtBase), stateWord(!s.Green))
		case s.Green && !g.MustPass:
			return fmt.Errorf("gate %q is green at the base, so it must pass", s.Command)
		case !s.Green && !g.MustPass && g.Reason == "":
			return fmt.Errorf("gate %q needs a choice: %q or '%s: reason'", s.Command, mustPass, notThisTask)
		}
	}
	return nil
}

func stateWord(red bool) string {
	if red {
		return redAtBase
	}
	return greenAtBase
}

// ReplaceGates returns md with the body of its Gates section replaced by
// section. The heading and the other sections stay as they are.
func ReplaceGates(md, section string) (string, error) {
	lines := strings.Split(md, "\n")
	var fence string
	start, end := -1, len(lines)
	for i, line := range lines {
		line = strings.TrimRight(line, " \t\r")
		if fence != "" {
			if closesFence(line, fence) {
				fence = ""
			}
			continue
		}
		if title, ok := strings.CutPrefix(line, "## "); ok {
			switch {
			case key(strings.TrimSpace(title)) == key(secGates) && start >= 0:
				return "", fmt.Errorf("duplicate section %q", heading(secGates))
			case key(strings.TrimSpace(title)) == key(secGates):
				start = i
			case start >= 0 && end == len(lines):
				end = i
			}
			continue
		}
		fence = fenceOpening(line)
	}
	if start < 0 {
		return "", fmt.Errorf("missing section %q", heading(secGates))
	}
	out := append([]string(nil), lines[:start+1]...)
	out = append(out, strings.Split(strings.TrimSpace(section), "\n")...)
	out = append(out, "")
	return strings.Join(append(out, lines[end:]...), "\n"), nil
}
