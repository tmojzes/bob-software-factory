package forge

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tmojzes/bob-software-factory/internal/check"
)

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func fits(t *testing.T, body string) {
	t.Helper()
	if n := utf8.RuneCountInString(body); n > 65_000 {
		t.Errorf("body has %d characters", n)
	}
	if n := utf16Len(body); n > 65_000 {
		t.Errorf("body has %d UTF-16 units", n)
	}
}

func outcomes(commands ...string) []check.Outcome {
	var all []check.Outcome
	for _, c := range commands {
		all = append(all, check.Outcome{Command: c, Duration: 1500 * time.Millisecond})
	}
	return all
}

func TestBodyOrder(t *testing.T) {
	body := Body(Evidence{
		SpecMD:        "# The spec\nDo the thing.",
		ProtectedDiff: "diff --git a/.github/ci.yml b/.github/ci.yml\n+x",
		Unproven:      []string{"retries are not tested", "timeouts are not tested"},
		Checks:        []check.Outcome{{Command: "go test ./...", Duration: 2300 * time.Millisecond}, {Command: "go vet ./...", ExitCode: 1}, {Command: "sleep 99", ExitCode: -1, TimedOut: true}},
		Verdicts:      map[string]string{"security": "REJECT: leaks\nmore", "correctness": "APPROVE: fine"},
		Rounds:        3,
		Cost:          1.25,
	})
	order := []string{
		"## Protected files changed", "+x",
		"## Unproven behaviour", "- retries are not tested", "- timeouts are not tested",
		"## Spec", "Do the thing.",
		"## Checks", "| Command | Result | Time |", "go test ./...", "go vet ./...", "sleep 99",
		"## Review verdicts", "correctness", "APPROVE: fine", "security", "REJECT: leaks",
		"## Rounds and cost", "Rounds: 3", "Cost: $1.25",
	}
	last := -1
	for _, want := range order {
		i := strings.Index(body, want)
		if i < 0 {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
		if i < last {
			t.Errorf("%q comes before what it should follow:\n%s", want, body)
		}
		last = i
	}
	for _, want := range []string{"| pass | 2.3s |", "| fail (exit 1) |", "| timed out |"} {
		if !strings.Contains(body, want) {
			t.Errorf("table lacks %q:\n%s", want, body)
		}
	}
}

func TestBodyLeavesOutWhatIsNotThere(t *testing.T) {
	body := Body(Evidence{Checks: outcomes("make"), Verdicts: map[string]string{"a": "APPROVE"}, Rounds: 1})
	if strings.Contains(body, "Protected files") || strings.Contains(body, "## Spec") {
		t.Errorf("body has sections without content:\n%s", body)
	}
	if !strings.Contains(body, "## Unproven behaviour") || !strings.Contains(body, "None reported.") {
		t.Errorf("the unproven section must always be there:\n%s", body)
	}
}

func TestBodyHasNoSessionLink(t *testing.T) {
	body := Body(Evidence{SpecMD: "x", Checks: outcomes("make"), Verdicts: map[string]string{"a": "APPROVE"}})
	if strings.Contains(body, "claude.ai") || strings.Contains(body, "Claude-Session") {
		t.Errorf("body mentions a session:\n%s", body)
	}
}

func TestBodyShowsVerdictsInNameOrderVerdictLineFirst(t *testing.T) {
	body := Body(Evidence{Verdicts: map[string]string{
		"zeta":  "\n\nAPPROVE: z\nbecause z",
		"alpha": "REJECT: a\nbecause a",
		"mid":   "APPROVE: m",
	}})
	a, m, z := strings.Index(body, "### alpha"), strings.Index(body, "### mid"), strings.Index(body, "### zeta")
	if a < 0 || a > m || m > z {
		t.Fatalf("order alpha %d, mid %d, zeta %d:\n%s", a, m, z, body)
	}
	if !strings.Contains(body, "### zeta\n\nAPPROVE: z\nbecause z") {
		t.Errorf("the verdict line is not first:\n%s", body)
	}
}

// openFence returns the fence that a Markdown line starts or closes, as
// CommonMark has it, independent of the implementation.
var testFenceLine = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")

// outside returns the lines of body that are not in a fenced code block,
// and whether a fence was still open at the end.
func outside(body string) (text string, open bool) {
	var kept []string
	var fence string
	for line := range strings.SplitSeq(body, "\n") {
		m := testFenceLine.FindStringSubmatch(line)
		switch {
		case fence != "":
			if m != nil && m[1][0] == fence[0] && len(m[1]) >= len(fence) && strings.TrimSpace(m[2]) == "" {
				fence = ""
			}
		case m != nil && !(m[1][0] == '`' && strings.Contains(m[2], "`")):
			fence = m[1]
		default:
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n"), fence != ""
}

// closing is a closing keyword that GitHub would act on.
var closing = regexp.MustCompile(`(?i)\b(closes?|closed|fix(es|ed)?|resolves?|resolved)\b:?\s+\S*(#[0-9]|GH-[0-9]|https?://)`)

var risky = regexp.MustCompile(`@[\p{L}\p{N}_]|#[0-9]|GH-[0-9]`)

func TestBodyFencesOutputLongerThanAnyBacktickRun(t *testing.T) {
	tail := "line\n````\nmore ``` here\n"
	diff := "+++ b/x\n+```\n+@types/node #12\n"
	spec := "# Spec\n`````\nnested\n"
	body := Body(Evidence{
		ProtectedDiff: diff, SpecMD: spec,
		Checks:     outcomes("make test"),
		CheckTails: map[string]string{"make test": tail},
	})
	for _, want := range []string{
		"``````\n" + strings.TrimSuffix(spec, "\n") + "\n``````\n",
		"````diff\n" + strings.TrimSuffix(diff, "\n") + "\n````\n",
		"`````\n" + strings.TrimSuffix(tail, "\n") + "\n`````\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	text, open := outside(body)
	if open {
		t.Error("a fence is left open")
	}
	if risky.MatchString(text) {
		t.Errorf("text outside fences can notify or link: %q", risky.FindString(text))
	}
}

func TestBodyNeutralisesWhatBobWrote(t *testing.T) {
	body := Body(Evidence{
		Unproven: []string{"@alice must check #12\nand more"},
		Checks:   outcomes("make"),
		Verdicts: map[string]string{
			"a": "REJECT: @alice and @acme/team, closes #34, Fixes owner/repo#5, resolved GH-6\nresolves https://github.com/o/r/issues/9\n```\n@keep #1 inside\n```\nafter @bob #2",
			"b": "APPROVE\n```go\n@bob #2 and the fence is never closed",
			"c": "APPROVE: @carol",
		},
		Rounds: 2,
	})
	text, open := outside(body)
	if open {
		t.Fatalf("a fence is left open:\n%s", body)
	}
	if m := risky.FindString(text); m != "" {
		t.Errorf("text outside fences has %q:\n%s", m, text)
	}
	if m := closing.FindString(text); m != "" {
		t.Errorf("a closing reference survives: %q\n%s", m, text)
	}
	if !strings.Contains(body, "@keep #1 inside") {
		t.Errorf("the text inside a fence was changed:\n%s", body)
	}
	if !strings.Contains(text, "@\u200balice") || !strings.Contains(text, "#\u200b12") {
		t.Errorf("mentions are not neutralised the documented way:\n%s", text)
	}
	// What follows Bob's unclosed fence is still outside any fence.
	if !strings.Contains(text, "## Rounds and cost") || !strings.Contains(text, "Rounds: 2") {
		t.Errorf("the rest of the body was swallowed:\n%s", body)
	}
}

func TestBodyShowsEachTailOnce(t *testing.T) {
	body := Body(Evidence{
		Checks:     outcomes("a", "b", "a"),
		CheckTails: map[string]string{"a": "TAIL-A", "b": "TAIL-B", "ghost": "TAIL-GHOST"},
	})
	if strings.Count(body, "TAIL-A") != 1 || strings.Count(body, "TAIL-B") != 1 || strings.Contains(body, "TAIL-GHOST") {
		t.Errorf("tails:\n%s", body)
	}
}

func TestBodyEscapesCommandsInTheTable(t *testing.T) {
	body := Body(Evidence{Checks: outcomes("echo a | wc -l\nmake `x`")})
	if !strings.Contains(body, "``echo a \\| wc -l make `x```") && !strings.Contains(body, "`` echo a \\| wc -l make `x` ``") {
		t.Errorf("command is not safe in a table cell:\n%s", body)
	}
	if n := strings.Count(body, "\n|"); n != 3 {
		t.Errorf("table has %d rows (header, rule, one check):\n%s", n, body)
	}
}

func evidenceOf(tails, diff, spec int) Evidence {
	e := Evidence{
		ProtectedDiff: strings.Repeat("+diff line\n", diff/11),
		SpecMD:        strings.Repeat("spec line\n", spec/10),
		Checks:        outcomes("check one", "check two", "check three"),
		CheckTails:    map[string]string{},
		Verdicts:      map[string]string{"alpha": "APPROVE: ok\nreasons", "beta": "REJECT: no\nreasons"},
		Unproven:      []string{"unproven one", "unproven two"},
		Rounds:        4,
		Cost:          2.5,
	}
	for _, c := range e.Checks {
		e.CheckTails[c.Command] = strings.Repeat("output line\n", tails/12/3)
	}
	return e
}

func mustKeep(t *testing.T, body string) {
	t.Helper()
	for _, want := range []string{
		"check one", "check two", "check three", "APPROVE: ok", "REJECT: no", "reasons",
		"unproven one", "unproven two", "Rounds: 4", "Cost: $2.50",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lost %q", want)
		}
	}
}

func TestBodyLimit(t *testing.T) {
	e := evidenceOf(300_000, 0, 100_000)
	body := Body(e)
	fits(t, body)
	mustKeep(t, body)
	if !strings.Contains(body, "cut") || !strings.Contains(body, "job folder") {
		t.Errorf("no note that text was cut:\n%.2000s", body)
	}
}

func TestBodyCutsTailsThenDiffThenSpec(t *testing.T) {
	const full = "output line"
	cases := []struct {
		name                      string
		tails, diff, spec         int
		tailCut, diffCut, specCut bool
	}{
		{"tails alone are too long", 300_000, 20_000, 20_000, true, false, false},
		{"tails gone, diff too long", 3_000, 100_000, 20_000, true, true, false},
		{"tails and diff gone, spec too long (the order is strict, so a short diff goes too)", 3_000, 100_000, 100_000, true, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := evidenceOf(c.tails, c.diff, c.spec)
			body := Body(e)
			fits(t, body)
			mustKeep(t, body)
			tailsKept := strings.Count(body, full) == strings.Count(strings.Join(mapValues(e.CheckTails), ""), full)
			diffKept := strings.Count(body, "+diff line\n") == strings.Count(e.ProtectedDiff, "+diff line\n")
			specKept := strings.Count(body, "spec line\n") == strings.Count(e.SpecMD, "spec line\n")
			if c.tails == 0 {
				tailsKept = true
			}
			if tailsKept == c.tailCut || diffKept == c.diffCut || specKept == c.specCut {
				t.Errorf("kept tails %t, diff %t, spec %t; cut wanted %t, %t, %t", tailsKept, diffKept, specKept, c.tailCut, c.diffCut, c.specCut)
			}
		})
	}
}

func mapValues(m map[string]string) []string {
	var v []string
	for _, s := range m {
		v = append(v, s)
	}
	return v
}

func TestBodyCutsTheLargestTailFirstAndKeepsItsEnd(t *testing.T) {
	e := Evidence{
		Checks: outcomes("big", "small"),
		CheckTails: map[string]string{
			"big":   strings.Repeat("old line\n", 10_000) + "THE LAST LINE\n",
			"small": strings.Repeat("small line\n", 2_000),
		},
		Verdicts: map[string]string{"a": "APPROVE"},
	}
	body := Body(e)
	fits(t, body)
	if !strings.Contains(body, "THE LAST LINE") {
		t.Error("the end of the output was cut instead of the start")
	}
	if strings.Count(body, "small line\n") != 2_000 {
		t.Errorf("the small tail was cut while the big one could give: %d lines left", strings.Count(body, "small line\n"))
	}
	if strings.Count(body, "old line\n") >= 10_000 {
		t.Error("the big tail was not cut")
	}
}

func TestBodyCountsUTF16(t *testing.T) {
	e := evidenceOf(0, 0, 0)
	e.SpecMD = strings.Repeat("😀", 40_000) // 40,000 characters, 80,000 UTF-16 units
	body := Body(e)
	fits(t, body)
	mustKeep(t, body)
	if !strings.Contains(body, "😀") {
		t.Error("the whole spec was dropped")
	}
	if !utf8.ValidString(body) {
		t.Error("the body is not valid UTF-8")
	}
}

func TestBodyReducesVerdictsToTheirFirstLineWhenNothingElseCanGo(t *testing.T) {
	e := Evidence{Checks: outcomes("make"), Verdicts: map[string]string{}, Rounds: 2, Cost: 1}
	for i := range 30 {
		e.Verdicts[fmt.Sprintf("reviewer-%02d", i)] = fmt.Sprintf("APPROVE: number %d\n%s", i, strings.Repeat("a long explanation\n", 300))
	}
	body := Body(e)
	fits(t, body)
	for i := range 30 {
		if !strings.Contains(body, fmt.Sprintf("### reviewer-%02d\n\nAPPROVE: number %d\n", i, i)) {
			t.Errorf("verdict %d is gone", i)
		}
	}
	if strings.Contains(body, "a long explanation") {
		t.Error("verdicts were not reduced")
	}
	if !strings.Contains(body, "Rounds: 2") || !strings.Contains(body, "Cost: $1.00") {
		t.Error("rounds and cost were cut")
	}
}

func TestBodyKeepsVerdictsWhole(t *testing.T) {
	e := evidenceOf(300_000, 100_000, 100_000)
	body := Body(e)
	if !strings.Contains(body, "reasons") {
		t.Error("verdicts were reduced although cutting other text was enough")
	}
}

func TestBodyNeverExceedsTheLimit(t *testing.T) {
	e := Evidence{Verdicts: map[string]string{"a": "APPROVE"}}
	for i := range 20_000 {
		e.Unproven = append(e.Unproven, fmt.Sprintf("behaviour %d is not proven", i))
	}
	e.Checks = outcomes()
	for i := range 3_000 {
		e.Checks = append(e.Checks, check.Outcome{Command: fmt.Sprintf("check number %d", i)})
	}
	body := Body(e)
	fits(t, body)
	if _, open := outside(body); open {
		t.Error("a fence is left open")
	}
}
