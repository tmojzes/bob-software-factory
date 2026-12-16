package forge

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/check"
)

// maxBody is the longest PR body Body gives, and the longest Upsert sends.
// GitHub allows 65,536 characters, but it counts UTF-16 units where Go counts
// runes, so the limit is applied to both: size is the larger of the two.
const maxBody = 65_000

// maxCommand is how much of a gate's command the non-passing gate lines
// show; the details summaries clip commands to 100 (see checkDetails).
const maxCommand = 300

// Evidence is what the owner reads to decide on a PR. Everything in it is
// data: the plan, command output and Bob's words are shown, never obeyed.
type Evidence struct {
	PlanMD, Goal, ProtectedDiff string
	Unproven                    []string
	Checks                      []check.Outcome
	// NotThisTask holds, by command, the gates the plan lets the job leave
	// failing. The body marks them.
	NotThisTask map[string]bool
	// CheckTails holds the end of each gate's output, by command.
	CheckTails map[string]string
	// Verdicts holds each reviewer's full message by reviewer name. The first
	// line of a message is its verdict.
	Verdicts map[string]string
}

// Body writes the PR description for e. It is at most 65,000 characters, by
// Go's count and by GitHub's. When the evidence is longer, output tails are
// cut first (largest first), then the plan, then the protected diff; each
// says that it was cut. The gates line, the verdicts, the unproven behaviour
// and the goal stay, unless they alone are too long, and then verdicts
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
	return fmt.Sprintf("_%s cut: %d characters omitted from the %s._\n", c.what, dropped, end)
}

// layout is the body, with what has been cut so far.
type layout struct {
	e                          Evidence
	tails                      map[int]*cut // by index in e.Checks
	diff, plan                 *cut
	verdictsShort              bool
	unprovenShown, checksShown int // -1 shows all
}

func newLayout(e Evidence) *layout {
	l := &layout{
		e:             e,
		tails:         map[int]*cut{},
		diff:          newCut(e.ProtectedDiff, "Protected diff", false),
		plan:          newCut(e.PlanMD, "Plan", false),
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
// largest first, then the plan, then the protected diff, which is the last
// thing the owner should lose.
func (l *layout) cutOrder() []*cut {
	var tails []*cut
	for _, c := range l.tails {
		tails = append(tails, c)
	}
	sort.SliceStable(tails, func(i, j int) bool { return len(tails[i].text) > len(tails[j].text) })
	return append(tails, l.plan, l.diff)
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
	const note = "\n\n_The rest was cut to fit the limit._\n"
	r := []rune(s)
	for len(r) > 0 && size(string(r))+size(note) > maxBody {
		r = r[:len(r)-max(1, (size(string(r))+size(note)-maxBody)/2)]
	}
	s = string(r)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s + note
}

func (l *layout) render() string {
	var sections []string
	if goal := inline(clip(l.e.Goal, 1000)); goal != "" {
		sections = append(sections, goal+"\n")
	}
	if s := l.unproven(); s != "" {
		sections = append(sections, s)
	}
	if len(l.diff.text) > 0 {
		kept, dropped := l.diff.kept()
		s := "## Protected files changed\n\nThe build changed files the factory protects. Read this diff first.\n\n"
		if kept != "" {
			s += fenced(kept, "diff")
		}
		sections = append(sections, s+l.diff.note(dropped))
	}
	if s := l.checks(); s != "" {
		sections = append(sections, s)
	}
	if s := l.verdicts(); s != "" {
		sections = append(sections, s)
	}
	if len(l.plan.text) > 0 {
		kept, dropped := l.plan.kept()
		s := "<details>\n<summary>The full plan</summary>\n\n"
		if kept != "" {
			s += fenced(kept, "")
		}
		sections = append(sections, s+l.plan.note(dropped)+"\n</details>\n")
	}
	return strings.Join(sections, "\n")
}

func (l *layout) unproven() string {
	if len(l.e.Unproven) == 0 {
		return ""
	}
	s := "## Unproven behaviour\n\n"
	items := l.e.Unproven
	omitted := 0
	if l.unprovenShown >= 0 && l.unprovenShown < len(items) {
		items, omitted = items[:l.unprovenShown], len(items)-l.unprovenShown
	}
	for _, item := range items {
		s += "- " + inline(clip(item, 2000)) + "\n"
	}
	if omitted > 0 {
		s += fmt.Sprintf("\n_%d more items omitted._\n", omitted)
	}
	return s
}

func (l *layout) checks() string {
	if len(l.e.Checks) == 0 {
		return ""
	}
	rows := l.e.Checks
	omitted := 0
	if l.checksShown >= 0 && l.checksShown < len(rows) {
		rows, omitted = rows[:l.checksShown], len(rows)-l.checksShown
	}
	passed := 0
	for _, c := range l.e.Checks {
		if c.Passed() {
			passed++
		}
	}
	var s string
	if passed == len(l.e.Checks) {
		s = fmt.Sprintf("All %d gates passed", len(l.e.Checks))
		if omitted > 0 {
			s += fmt.Sprintf(", %d not shown", omitted)
		}
		s += ".\n"
	} else {
		s = fmt.Sprintf("%d of %d gates passed", passed, len(l.e.Checks))
		if omitted > 0 {
			s += fmt.Sprintf(", %d not shown", omitted)
		}
		s += ":\n"
		for _, c := range rows {
			if c.Passed() {
				continue
			}
			s += "- " + cell(c.Command) + ": " + result(c)
			if l.e.NotThisTask[c.Command] {
				s += " (not this task)"
			}
			s += "\n"
		}
	}
	return s + l.checkDetails(rows)
}

// checkDetails gives the output of each gate that has a tail, in a block of
// its own.
func (l *layout) checkDetails(rows []check.Outcome) string {
	s := ""
	for i, c := range rows {
		tail, ok := l.tails[i]
		if !ok {
			continue
		}
		kept, dropped := tail.kept()
		s += "\n<details>\n<summary>Output of " + inline(clip(c.Command, 100)) + "</summary>\n\n"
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
	if len(l.e.Verdicts) == 0 {
		return ""
	}
	names := make([]string, 0, len(l.e.Verdicts))
	for name := range l.e.Verdicts {
		names = append(names, name)
	}
	slices.Sort(names)
	line := make([]string, 0, len(names))
	blocks := make([]string, 0, len(names))
	for _, name := range names {
		verdict, rest, _ := strings.Cut(strings.TrimSpace(l.e.Verdicts[name]), "\n")
		line = append(line, inline(name)+": "+inline(clip(verdict, 200)))
		block := "<details>\n<summary>" + inline(name) + "</summary>\n\n" + inline(clip(verdict, 1000)) + "\n"
		if rest = strings.TrimSpace(rest); rest != "" && !l.verdictsShort {
			block += "\n" + fenced(rest, "")
		}
		blocks = append(blocks, block+"\n</details>\n")
	}
	return "Reviews: " + strings.Join(line, " · ") + "\n\n" + strings.Join(blocks, "\n")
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

// cell shows a command as code.
func cell(command string) string {
	command = defuse(clip(oneLine(command), maxCommand))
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

const zeroWidthSpace = "\u200b"

var (
	ghRef       = regexp.MustCompile(`(?i)(GH-)([0-9])`)
	closesLink  = regexp.MustCompile(`(?i)\b([cfr])(lose[sd]?|ix(?:e[sd])?|esolve[sd]?)\b(:?\s+<?https?://)`)
	listMarker  = regexp.MustCompile(`^([0-9]{1,9})([.)])`)
	htmlEscape  = strings.NewReplacer("&", "&amp;", "<", "&lt;")
	inlineMarks = strings.NewReplacer("[", `\[`, "*", `\*`, "(", `\(`, ")", `\)`)
)

// defuse puts a zero-width space after every @ and #, after GH- before a
// number, and into a closing keyword that is followed by a link, so that
// text cannot mention anyone, link an issue or close one.
func defuse(s string) string {
	s = strings.ReplaceAll(s, "@", "@"+zeroWidthSpace)
	s = strings.ReplaceAll(s, "#", "#"+zeroWidthSpace)
	s = ghRef.ReplaceAllString(s, "${1}"+zeroWidthSpace+"$2")
	return closesLink.ReplaceAllString(s, "$1"+zeroWidthSpace+"$2$3")
}

// inline is how text that Bob or a command produced appears outside a code
// fence: one line, with HTML, links, mentions, references and anything that
// would render as Markdown escaped, so that it can only be text.
func inline(s string) string {
	s = defuse(htmlEscape.Replace(oneLine(s)))
	s = inlineMarks.Replace(s)
	switch {
	case s == "":
	case strings.ContainsRune("-+*_>|=`~", rune(s[0])):
		s = `\` + s
	default:
		s = listMarker.ReplaceAllString(s, `$1\$2`)
	}
	return s
}

// clipUnits shortens s so that it has at most n UTF-16 units, ellipsis
// included.
func clipUnits(s string, n int) string {
	if size(s) <= n {
		return s
	}
	var b strings.Builder
	used := 1 // the ellipsis
	for _, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if used+w > n {
			break
		}
		b.WriteRune(r)
		used += w
	}
	return b.String() + "…"
}
