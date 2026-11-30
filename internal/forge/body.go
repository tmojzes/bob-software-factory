package forge

import (
	"fmt"
	"html"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/check"
)

// maxBody is the longest PR body Body gives, and the longest Upsert sends.
// GitHub allows 65,536 characters, but it counts UTF-16 units where Go counts
// runes, so the limit is applied to both: size is the larger of the two.
const maxBody = 65_000

// maxCommand is how much of a check's command the table shows.
const maxCommand = 300

// Evidence is what the owner reads to decide on a PR. Everything in it is
// data: the spec, command output and Bob's words are shown, never obeyed.
type Evidence struct {
	SpecMD        string
	ProtectedDiff string
	Unproven      []string
	Checks        []check.Outcome
	// CheckTails holds the end of each check's output, by command.
	CheckTails map[string]string
	// Verdicts holds each reviewer's full message by reviewer name. The first
	// line of a message is its verdict.
	Verdicts map[string]string
	Rounds   int
	Cost     float64
}

// Body writes the PR description for e. It is at most 65,000 characters, by
// Go's count and by GitHub's. When the evidence is longer, output tails are
// cut first (largest first), then the protected diff, then the spec; each
// says that it was cut. The check table, the verdicts, the unproven behaviour,
// rounds and cost stay, unless they alone are too long, and then verdicts
// shrink to their first line, and after that the lists say how many items
// they leave out.
func Body(e Evidence) string {
	l := newLayout(e)
	if l.fits() {
		return l.render()
	}
	for _, c := range l.cutOrder() {
		if l.cutToFit(c) {
			return l.render()
		}
	}
	l.verdictsShort = true
	if l.fits() {
		return l.render()
	}
	l.unprovenShown = l.largestFit(&l.unprovenShown, len(e.Unproven))
	if l.fits() {
		return l.render()
	}
	l.checksShown = l.largestFit(&l.checksShown, len(e.Checks))
	if l.fits() {
		return l.render()
	}
	// Reached only by a pathological verdict list: keep the start, whole lines.
	return hardCut(l.render())
}

// size is the length that counts against the limit: UTF-16 units, which are
// never fewer than runes.
func size(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}

// cut is a text that can be shortened. Cutting keeps whole lines.
type cut struct {
	text []rune
	// keep is how many characters are kept at most; len(text) keeps all.
	keep int
	// fromEnd keeps the end of the text instead of its start.
	fromEnd bool
	what    string
}

func newCut(s, what string, fromEnd bool) *cut {
	r := []rune(s)
	return &cut{text: r, keep: len(r), fromEnd: fromEnd, what: what}
}

// kept is the text that is left, and how many characters were dropped.
func (c *cut) kept() (string, int) {
	if c.keep >= len(c.text) {
		return string(c.text), 0
	}
	if c.keep <= 0 {
		return "", len(c.text)
	}
	var s string
	if c.fromEnd {
		s = string(c.text[len(c.text)-c.keep:])
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	} else {
		s = string(c.text[:c.keep])
		if i := strings.LastIndexByte(s, '\n'); i >= 0 {
			s = s[:i]
		}
	}
	return s, len(c.text) - utf8.RuneCountInString(s)
}

// note says that text was dropped, or is "".
func (c *cut) note(dropped int) string {
	if dropped == 0 {
		return ""
	}
	end := "end"
	if c.fromEnd {
		end = "start"
	}
	return fmt.Sprintf("_%s cut: %d characters omitted from the %s. The full text is in the job folder._\n", c.what, dropped, end)
}

// layout is the body, with what has been cut so far.
type layout struct {
	e                          Evidence
	tails                      map[int]*cut // by index in e.Checks
	diff, spec                 *cut
	verdictsShort              bool
	unprovenShown, checksShown int // -1 shows all
}

func newLayout(e Evidence) *layout {
	l := &layout{
		e:             e,
		tails:         map[int]*cut{},
		diff:          newCut(e.ProtectedDiff, "Protected diff", false),
		spec:          newCut(e.SpecMD, "Spec", false),
		unprovenShown: -1,
		checksShown:   -1,
	}
	seen := map[string]bool{}
	for i, c := range e.Checks {
		tail := e.CheckTails[c.Command]
		if tail == "" || seen[c.Command] {
			continue
		}
		seen[c.Command] = true
		l.tails[i] = newCut(tail, "Output", true)
	}
	return l
}

func (l *layout) fits() bool { return size(l.render()) <= maxBody }

// cutOrder lists what may be cut, in the order of cutting: tails by size,
// largest first, then the protected diff, then the spec.
func (l *layout) cutOrder() []*cut {
	var tails []*cut
	for _, c := range l.tails {
		tails = append(tails, c)
	}
	sort.SliceStable(tails, func(i, j int) bool { return len(tails[i].text) > len(tails[j].text) })
	return append(tails, l.diff, l.spec)
}

// cutToFit cuts c as little as it takes to make the body fit and reports
// whether that was possible. If not, c is cut entirely.
func (l *layout) cutToFit(c *cut) bool {
	if len(c.text) == 0 {
		return false
	}
	full := c.keep
	c.keep = 0
	if !l.fits() {
		return false
	}
	lo, hi := 0, full-1 // lo fits; full does not
	for lo < hi {
		mid := (lo + hi + 1) / 2
		c.keep = mid
		if l.fits() {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	c.keep = lo
	return true
}

// largestFit finds the largest number of items, up to max, that the body can
// show in the list that shown counts, and returns it.
func (l *layout) largestFit(shown *int, max int) int {
	lo, hi := 0, max
	for lo < hi {
		mid := (lo + hi + 1) / 2
		*shown = mid
		if l.fits() {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

func hardCut(s string) string {
	const note = "\n\n_The rest was cut to fit the limit. The full text is in the job folder._\n"
	r := []rune(s)
	for len(r) > 0 && size(string(r))+size(note)+len(openFence(string(r))) > maxBody {
		r = r[:len(r)-max(1, (size(string(r))+size(note)-maxBody)/2)]
	}
	s = string(r)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if fence := openFence(s); fence != "" {
		s += "\n" + fence
	}
	return s + note
}

func (l *layout) render() string {
	var sections []string
	if protected := l.diff; len(protected.text) > 0 {
		kept, dropped := protected.kept()
		s := "## Protected files changed\n\nThe build changed files the factory protects. Read this diff first.\n\n"
		s += fenced(kept, "diff") + protected.note(dropped)
		sections = append(sections, s)
	}
	sections = append(sections, l.unproven())
	if len(l.spec.text) > 0 {
		kept, dropped := l.spec.kept()
		sections = append(sections, "## Spec\n\n"+fenced(kept, "")+l.spec.note(dropped))
	}
	sections = append(sections, l.checks(), l.verdicts(), l.roundsAndCost())
	return strings.Join(sections, "\n")
}

func (l *layout) unproven() string {
	s := "## Unproven behaviour\n\n"
	items := l.e.Unproven
	if len(items) == 0 {
		return s + "None reported.\n"
	}
	omitted := 0
	if l.unprovenShown >= 0 && l.unprovenShown < len(items) {
		items, omitted = items[:l.unprovenShown], len(items)-l.unprovenShown
	}
	for _, item := range items {
		s += "- " + oneLine(neutralise(item)) + "\n"
	}
	if omitted > 0 {
		s += fmt.Sprintf("\n_%d more items omitted. The full list is in the job folder._\n", omitted)
	}
	return s
}

func (l *layout) checks() string {
	s := "## Checks\n\n"
	if len(l.e.Checks) == 0 {
		return s + "No checks ran.\n"
	}
	rows := l.e.Checks
	omitted := 0
	if l.checksShown >= 0 && l.checksShown < len(rows) {
		rows, omitted = rows[:l.checksShown], len(rows)-l.checksShown
	}
	s += "| Command | Result | Time |\n|---|---|---|\n"
	for _, c := range rows {
		s += fmt.Sprintf("| %s | %s | %s |\n", cell(c.Command), result(c), c.Duration.Round(100*time.Millisecond))
	}
	if omitted > 0 {
		s += fmt.Sprintf("\n_%d more checks omitted. They are in the job folder._\n", omitted)
	}
	for i, c := range rows {
		tail, ok := l.tails[i]
		if !ok {
			continue
		}
		kept, dropped := tail.kept()
		s += "\n<details>\n<summary>Output of " + html.EscapeString(oneLine(neutralise(clip(c.Command, 100)))) + "</summary>\n\n"
		if kept != "" {
			s += fenced(kept, "")
		}
		s += tail.note(dropped) + "\n</details>\n"
	}
	return s
}

func result(c check.Outcome) string {
	switch {
	case c.TimedOut:
		return "timed out"
	case c.ExitCode != 0:
		return fmt.Sprintf("fail (exit %d)", c.ExitCode)
	}
	return "pass"
}

func (l *layout) verdicts() string {
	s := "## Review verdicts\n\n"
	if len(l.e.Verdicts) == 0 {
		return s + "No reviewer gave a verdict.\n"
	}
	names := make([]string, 0, len(l.e.Verdicts))
	for name := range l.e.Verdicts {
		names = append(names, name)
	}
	slices.Sort(names)
	for i, name := range names {
		message := strings.TrimSpace(l.e.Verdicts[name])
		if l.verdictsShort {
			message, _, _ = strings.Cut(message, "\n")
		}
		if i > 0 {
			s += "\n"
		}
		s += "### " + oneLine(neutralise(name)) + "\n\n" + neutralise(message) + "\n"
	}
	return s
}

func (l *layout) roundsAndCost() string {
	return fmt.Sprintf("## Rounds and cost\n\n- Rounds: %d\n- Cost: $%.2f\n", l.e.Rounds, l.e.Cost)
}

// fenced puts text in a code fence longer than any run of backticks in it, so
// that nothing in text can end the fence.
func fenced(text, info string) string {
	fence := strings.Repeat("`", max(3, longestRun(text, '`')+1))
	return fence + info + "\n" + strings.TrimSuffix(text, "\n") + "\n" + fence + "\n"
}

func longestRun(s string, ch rune) int {
	longest, run := 0, 0
	for _, r := range s {
		if r == ch {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

// cell shows a command as code inside a table cell.
func cell(command string) string {
	command = strings.ReplaceAll(clip(oneLine(command), maxCommand), "|", `\|`)
	ticks := strings.Repeat("`", longestRun(command, '`')+1)
	if strings.HasPrefix(command, "`") || strings.HasSuffix(command, "`") {
		command = " " + command + " "
	}
	return ticks + command + ticks
}

// clip shortens s to n characters.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// oneLine joins the lines of s and drops control characters.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

const zeroWidthSpace = "​"

var (
	fenceLine   = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	mention     = regexp.MustCompile(`@([\p{L}\p{N}_])`)
	issueRef    = regexp.MustCompile(`#([0-9])`)
	ghRef       = regexp.MustCompile(`(?i)(GH-)([0-9])`)
	closesLink  = regexp.MustCompile(`(?i)\b([cfr])(lose[sd]?|ix(?:e[sd])?|esolve[sd]?)\b(:?\s+<?https?://)`)
	neutralised = []struct {
		re   *regexp.Regexp
		with string
	}{
		{mention, "@" + zeroWidthSpace + "$1"},
		{issueRef, "#" + zeroWidthSpace + "$1"},
		{ghRef, "${1}" + zeroWidthSpace + "$2"},
		{closesLink, "$1" + zeroWidthSpace + "$2$3"},
	}
)

// defuse puts a zero-width space into the mentions, references and closing
// links in s.
func defuse(s string) string {
	for _, n := range neutralised {
		s = n.re.ReplaceAllString(s, n.with)
	}
	return s
}

// neutralise defuses what GitHub would act on in text that Bob wrote, outside
// code fences: a mention would notify someone, a reference would link, and a
// closing keyword with a reference would close an issue when the PR merges.
// A zero-width space does it. A fence that the text leaves open is closed, so
// that it cannot swallow what follows.
func neutralise(s string) string {
	lines := strings.Split(s, "\n")
	var fence string
	for i, line := range lines {
		if fence != "" {
			fence = stillOpen(fence, line)
			continue
		}
		if f := opens(line); f != "" {
			fence = f
			continue
		}
		lines[i] = defuse(line)
	}
	if fence != "" {
		lines = append(lines, fence)
	}
	return strings.Join(lines, "\n")
}

// openFence reports the fence that s leaves open, or "".
func openFence(s string) string {
	var fence string
	for line := range strings.SplitSeq(s, "\n") {
		if fence != "" {
			fence = stillOpen(fence, line)
		} else {
			fence = opens(line)
		}
	}
	return fence
}

// opens returns the fence that line opens, or "".
func opens(line string) string {
	m := fenceLine.FindStringSubmatch(line)
	if m == nil || (m[1][0] == '`' && strings.Contains(m[2], "`")) {
		return ""
	}
	return m[1]
}

// stillOpen returns fence if line does not close it, and "" if it does.
func stillOpen(fence, line string) string {
	m := fenceLine.FindStringSubmatch(line)
	if m != nil && m[1][0] == fence[0] && len(m[1]) >= len(fence) && strings.TrimSpace(m[2]) == "" {
		return ""
	}
	return fence
}
