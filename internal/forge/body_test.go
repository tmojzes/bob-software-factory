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
		Goal:          "Make downloads retry.",
		PlanMD:        "# The plan\nDo the thing.",
		ProtectedDiff: "diff --git a/.github/ci.yml b/.github/ci.yml\n+x",
		Unproven:      []string{"retries are not tested", "timeouts are not tested"},
		Checks:        []check.Outcome{{Command: "go test ./...", Duration: 2300 * time.Millisecond}, {Command: "go vet ./...", ExitCode: 1}, {Command: "sleep 99", ExitCode: -1, TimedOut: true}},
		CheckTails:    map[string]string{"go vet ./...": "vet output"},
		Verdicts:      map[string]string{"security": "REJECT: leaks\nmore", "correctness": "APPROVE: fine"},
	})
	order := []string{
		"Make downloads retry.",
		"## Unproven behaviour", "- retries are not tested", "- timeouts are not tested",
		"## Protected files changed", "+x",
		"1 of 3 gates passed:", "`go vet ./...`: fail (exit 1)", "`sleep 99`: timed out",
		"Reviews: correctness: APPROVE: fine", "security: REJECT: leaks",
		"<summary>The full plan</summary>", "Do the thing.",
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
	for _, want := range []string{"<summary>Output of go vet ./...</summary>", "```\nvet output\n```\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("gates lack %q:\n%s", want, body)
		}
	}
}

func TestBodyMentionsNoJobFolder(t *testing.T) {
	body := Body(Evidence{
		Goal:       "Make downloads retry.",
		PlanMD:     "# The plan\nDo the thing.",
		Unproven:   []string{"retries are not tested"},
		Checks:     []check.Outcome{{Command: "go test ./...", Duration: 2300 * time.Millisecond}, {Command: "go vet ./...", ExitCode: 1}},
		CheckTails: map[string]string{"go vet ./...": strings.Repeat("vet output line\n", 5000)},
		Verdicts:   map[string]string{"security": "REJECT: leaks\nmore"},
	})
	if strings.Contains(body, "job folder") {
		t.Errorf("body mentions the job folder, which the PR reader cannot see:\n%s", body)
	}
}

func TestBodyLeavesOutWhatIsNotThere(t *testing.T) {
	body := Body(Evidence{Goal: "Do the thing."})
	for _, want := range []string{"## Unproven behaviour", "Protected files", "gates passed", "Reviews:", "The full plan"} {
		if strings.Contains(body, want) {
			t.Errorf("body has %q without content:\n%s", want, body)
		}
	}
}

func TestBodyHasNoSessionLink(t *testing.T) {
	body := Body(Evidence{PlanMD: "x", Checks: outcomes("make"), Verdicts: map[string]string{"a": "APPROVE"}})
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
	a, m, z := strings.Index(body, "alpha: "), strings.Index(body, "mid: "), strings.Index(body, "zeta: ")
	if a < 0 || a > m || m > z {
		t.Fatalf("order alpha %d, mid %d, zeta %d:\n%s", a, m, z, body)
	}
	if !strings.Contains(body, "<summary>zeta</summary>\n\nAPPROVE: z\n\n```\nbecause z\n```\n") {
		t.Errorf("the verdict line is not first:\n%s", body)
	}
}

// closing is a closing keyword that GitHub would act on.
var closing = regexp.MustCompile(`(?i)\b(closes?|closed|fix(es|ed)?|resolves?|resolved)\b:?\s+\S*(#[0-9]|GH-[0-9]|https?://)`)

var risky = regexp.MustCompile(`@[\p{L}\p{N}_]|#[0-9]|GH-[0-9]`)

func TestBodyFencesOutputLongerThanAnyBacktickRun(t *testing.T) {
	tail := "line\n````\nmore ``` here\n"
	diff := "+++ b/x\n+```\n+@types/node #12\n"
	plan := "# Plan\n`````\nnested\n"
	body := Body(Evidence{
		ProtectedDiff: diff, PlanMD: plan,
		Checks:     outcomes("make test"),
		CheckTails: map[string]string{"make test": tail},
	})
	for _, want := range []string{
		"``````\n" + strings.TrimSuffix(plan, "\n") + "\n``````\n",
		"````diff\n" + strings.TrimSuffix(diff, "\n") + "\n````\n",
		"`````\n" + strings.TrimSuffix(tail, "\n") + "\n`````\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	// Outside the fences that were just checked, nothing can notify or link.
	rest := strings.NewReplacer(
		"``````\n"+strings.TrimSuffix(plan, "\n")+"\n``````\n", "",
		"````diff\n"+strings.TrimSuffix(diff, "\n")+"\n````\n", "",
		"`````\n"+strings.TrimSuffix(tail, "\n")+"\n`````\n", "",
	).Replace(body)
	if m := risky.FindString(rest); m != "" {
		t.Errorf("text outside fences can notify or link: %q\n%s", m, rest)
	}
}

// hostile is Markdown and HTML that tries to end a block it did not start,
// start one that nothing ends, or notify and link. Each is one reviewer's
// message: its first line is the verdict line, the rest is the explanation,
// which the body puts in the fence given here.
var hostile = map[string]struct{ message, fenced string }{
	"list-fence":     {"APPROVE\n- ```\nafter @bob fixes #2", "````\n- ```\nafter @bob fixes #2\n````\n"},
	"ordered":        {"APPROVE\n1. see\n    ```\n  paragraph\n@bob fixes #2", "````\n1. see\n    ```\n  paragraph\n@bob fixes #2\n````\n"},
	"div":            {"APPROVE\n<div>\n```\n@bob fixes #2", "````\n<div>\n```\n@bob fixes #2\n````\n"},
	"comment":        {"APPROVE\n<!-- note\n@bob fixes #2", "```\n<!-- note\n@bob fixes #2\n```\n"},
	"comment-first":  {"<!-- note\n@bob fixes #2", "```\n@bob fixes #2\n```\n"},
	"details":        {"APPROVE\n<details>\n@bob fixes #2", "```\n<details>\n@bob fixes #2\n```\n"},
	"tilde":          {"APPROVE\n~~~\n@bob fixes #2", "```\n~~~\n@bob fixes #2\n```\n"},
	"closed-by-more": {"APPROVE\n```\n@bob fixes #2\n````\n@bob again", "`````\n```\n@bob fixes #2\n````\n@bob again\n`````\n"},
	"first-line":     {"- ```@alice closes #5 <img src=x> & [x](http://e.example)\n@bob", "```\n@bob\n```\n"},
	"heading":        {"# Rounds and cost\n@bob", "```\n@bob\n```\n"},
	"quote":          {"> APPROVE\n@bob", "```\n@bob\n```\n"},
}

// ownHTML is the HTML the renderer writes itself, and ownLine the headings.
var (
	ownHTML    = strings.NewReplacer("<details>", "", "</details>", "", "</summary>", "")
	summary    = regexp.MustCompile(`<summary>[^<\n]*`)
	atxHeading = regexp.MustCompile(`^ {0,3}#{1,6}( |$)`)
	ownLine    = regexp.MustCompile(`^## (Protected files changed|Unproven behaviour)$`)
)

// inert fails the test if, outside the fenced blocks given (exactly as the
// renderer must emit them), anything is left that GitHub would act on, or any
// heading, fence or HTML that is not the renderer's own.
func inert(t *testing.T, body string, fencedBlocks ...string) {
	t.Helper()
	var pairs []string
	for _, f := range fencedBlocks {
		pairs = append(pairs, f, "")
	}
	rest := strings.NewReplacer(pairs...).Replace(body)
	if m := risky.FindString(rest); m != "" {
		t.Errorf("text outside fences can notify or link: %q\n%s", m, body)
	}
	if m := closing.FindString(rest); m != "" {
		t.Errorf("a closing reference survives: %q\n%s", m, body)
	}
	rest = summary.ReplaceAllString(ownHTML.Replace(rest), "")
	if strings.Contains(rest, "<") {
		t.Errorf("raw HTML survives outside fences:\n%s", body)
	}
	for line := range strings.SplitSeq(rest, "\n") {
		switch {
		case atxHeading.MatchString(line) && !ownLine.MatchString(line):
			t.Errorf("a heading that is not the renderer's: %q\n%s", line, body)
		case strings.HasPrefix(line, "```"), strings.HasPrefix(line, "~~~"):
			t.Errorf("a fence outside what the renderer emitted: %q\n%s", line, body)
		}
	}
}

func TestBodyKeepsBobsTextInert(t *testing.T) {
	for name, h := range hostile {
		t.Run(name, func(t *testing.T) {
			// Two reviewers, so that what follows the hostile one must survive too.
			body := Body(Evidence{
				Checks:   outcomes("make"),
				Verdicts: map[string]string{"reviewer-a": h.message, "reviewer-b": "APPROVE: fine"},
			})
			inert(t, body, h.fenced)
			for _, want := range []string{"Reviews: ", "<summary>reviewer-a</summary>", "<summary>reviewer-b</summary>\n\nAPPROVE: fine\n"} {
				if !strings.Contains(body, want) {
					t.Errorf("body lacks %q:\n%s", want, body)
				}
			}
			if !strings.Contains(body, h.fenced) {
				t.Errorf("the explanation is not in the fence %q:\n%s", h.fenced, body)
			}
		})
	}
}

func TestBodyShowsTheVerdictLineOutsideTheFenceEscaped(t *testing.T) {
	body := Body(Evidence{Verdicts: map[string]string{"reviewer-a": "- REJECT: <b>@alice</b> & #5\nwhy"}})
	want := "<summary>reviewer-a</summary>\n\n\\- REJECT: &lt;b>@\u200balice&lt;/b> &amp; #\u200b5\n\n```\nwhy\n```\n"
	if !strings.Contains(body, want) {
		t.Errorf("body lacks %q:\n%s", want, body)
	}
}

func TestBodyKeepsUnprovenItemsInertAndVisible(t *testing.T) {
	items := []string{
		"see\n~~~\n@alice closes #12\n~~~",
		"```\n@alice closes #12\n````",
		"~~~\n@alice closes #12",
		"# Heading <b>x</b> & more",
		"- nested\n> quote @carol",
	}
	body := Body(Evidence{Unproven: items, Checks: outcomes("make"), Verdicts: map[string]string{"reviewer-a": "APPROVE"}})
	inert(t, body)
	var bullets []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "- ") {
			bullets = append(bullets, line)
		}
	}
	if len(bullets) != len(items) {
		t.Fatalf("%d bullets for %d items:\n%s", len(bullets), len(items), body)
	}
	for i, word := range []string{"alice", "alice", "alice", "Heading", "carol"} {
		if !strings.Contains(bullets[i], word) {
			t.Errorf("item %d is lost: %q", i, bullets[i])
		}
		for _, marker := range []string{"- # ", "- ~", "- `", "- >", "- -"} {
			if strings.HasPrefix(bullets[i], marker) {
				t.Errorf("item %d starts a block: %q", i, bullets[i])
			}
		}
	}
}

func TestBodyKeepsReviewerNamesAndCommandsInertInHeadingsAndSummaries(t *testing.T) {
	body := Body(Evidence{
		Checks:     outcomes("make <b>@x #1"),
		CheckTails: map[string]string{"make <b>@x #1": "out"},
		Verdicts:   map[string]string{"```\n@evil <i>": "APPROVE"},
	})
	const summaryLine = "<summary>Output of make &lt;b>@\u200bx #\u200b1</summary>"
	if !strings.Contains(body, summaryLine) {
		t.Errorf("summary is not escaped:\n%s", body)
	}
	const nameSummary = "<summary>\\``` @\u200bevil &lt;i></summary>"
	if !strings.Contains(body, nameSummary) {
		t.Errorf("the reviewer's summary is not escaped:\n%s", body)
	}
	// The command is code in the gates line, and the output is fenced.
	rest := strings.NewReplacer(summaryLine, "", "```\nout\n```\n", "").Replace(body)
	rest = strings.Replace(rest, nameSummary, "<summary>reviewer-x", 1)
	inert(t, rest)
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

func TestBodyEscapesCommandsInTheChecksLine(t *testing.T) {
	cs := []check.Outcome{{Command: "echo a | wc -l\nmake `x`", ExitCode: 1}}
	body := Body(Evidence{Checks: cs})
	if !strings.Contains(body, "``echo a | wc -l make `x```") && !strings.Contains(body, "`` echo a | wc -l make `x` ``") {
		t.Errorf("command is not shown as it is in the gates line:\n%s", body)
	}
	if !strings.Contains(body, ": fail (exit 1)") {
		t.Errorf("the failing gate is not named:\n%s", body)
	}
}

func TestBodyLeadsWithTheGoal(t *testing.T) {
	body := Body(Evidence{Goal: "Retries failed downloads, with backoff.", Checks: outcomes("make")})
	if !strings.HasPrefix(body, "Retries failed downloads, with backoff.\n") {
		t.Errorf("body:\n%s", body)
	}
	bare := Body(Evidence{Checks: outcomes("make")})
	if bare == "" || strings.HasPrefix(bare, "\n") || strings.Contains(bare, "\n\n\n") {
		t.Errorf("an empty goal leaves a hole:\n%q", bare)
	}
}

func TestBodyNamesChecksThatDidNotPass(t *testing.T) {
	cs := []check.Outcome{{Command: "make build", ExitCode: 2}, {Command: "make test"}}
	body := Body(Evidence{Checks: cs, CheckTails: map[string]string{"make build": "boom"}})
	for _, want := range []string{"1 of 2 gates passed:", "`make build`: fail (exit 2)"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "All 2 gates passed.") {
		t.Errorf("body:\n%s", body)
	}
}

func TestBodyKeepsTheGoalInert(t *testing.T) {
	body := Body(Evidence{Goal: "- **bold** @alice #5 [link](https://x)", Checks: outcomes("make")})
	if strings.Contains(body, "**bold**") || strings.Contains(body, "](https") || !strings.Contains(body, "@") {
		t.Errorf("body:\n%s", body)
	}
}

func evidenceOf(tails, diff, plan int) Evidence {
	e := Evidence{
		Goal:          "Keep the goal in view.",
		ProtectedDiff: strings.Repeat("+diff line\n", diff/11),
		PlanMD:        strings.Repeat("plan line\n", plan/10),
		Checks:        outcomes("check one", "check two", "check three"),
		CheckTails:    map[string]string{},
		Verdicts:      map[string]string{"alpha": "APPROVE: ok\nreasons", "beta": "REJECT: no\nreasons"},
		Unproven:      []string{"unproven one", "unproven two"},
	}
	for _, c := range e.Checks {
		e.CheckTails[c.Command] = strings.Repeat("output line\n", tails/12/3)
	}
	return e
}

func mustKeep(t *testing.T, body string) {
	t.Helper()
	for _, want := range []string{
		"Keep the goal in view.", "All 3 gates passed.",
		"APPROVE: ok", "REJECT: no", "reasons", "unproven one", "unproven two",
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
	if !strings.Contains(body, "cut") || !strings.Contains(body, "omitted") {
		t.Errorf("no note that text was cut:\n%.2000s", body)
	}
	if !strings.Contains(body, "Output of check one") {
		t.Errorf("the checks' output blocks are gone:\n%.2000s", body)
	}
}

func TestBodyCutsTailsThenPlanThenDiff(t *testing.T) {
	const full = "output line"
	cases := []struct {
		name                      string
		tails, diff, plan         int
		tailCut, diffCut, planCut bool
	}{
		{"tails alone are too long", 300_000, 20_000, 20_000, true, false, false},
		{"tails gone, plan too long, the diff stays", 3_000, 20_000, 100_000, true, false, true},
		{"tails and plan gone, diff too long", 3_000, 100_000, 20_000, true, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := evidenceOf(c.tails, c.diff, c.plan)
			body := Body(e)
			fits(t, body)
			mustKeep(t, body)
			tailsKept := strings.Count(body, full) == strings.Count(strings.Join(mapValues(e.CheckTails), ""), full)
			diffKept := strings.Count(body, "+diff line\n") == strings.Count(e.ProtectedDiff, "+diff line\n")
			planKept := strings.Count(body, "plan line\n") == strings.Count(e.PlanMD, "plan line\n")
			if c.tails == 0 {
				tailsKept = true
			}
			if tailsKept == c.tailCut || diffKept == c.diffCut || planKept == c.planCut {
				t.Errorf("kept tails %t, diff %t, plan %t; cut wanted %t, %t, %t", tailsKept, diffKept, planKept, c.tailCut, c.diffCut, c.planCut)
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
	e.PlanMD = strings.Repeat("😀", 40_000) // 40,000 characters, 80,000 UTF-16 units
	body := Body(e)
	fits(t, body)
	mustKeep(t, body)
	if !strings.Contains(body, "😀") {
		t.Error("the whole plan was dropped")
	}
	if !utf8.ValidString(body) {
		t.Error("the body is not valid UTF-8")
	}
}

func TestBodyReducesVerdictsToTheirFirstLineWhenNothingElseCanGo(t *testing.T) {
	e := Evidence{Checks: outcomes("make"), Verdicts: map[string]string{}}
	for i := range 30 {
		e.Verdicts[fmt.Sprintf("reviewer-%02d", i)] = fmt.Sprintf("APPROVE: number %d\n%s", i, strings.Repeat("a long explanation\n", 300))
	}
	body := Body(e)
	fits(t, body)
	for i := range 30 {
		if !strings.Contains(body, fmt.Sprintf("<summary>reviewer-%02d</summary>\n\nAPPROVE: number %d\n", i, i)) {
			t.Errorf("verdict %d is gone", i)
		}
	}
	if strings.Contains(body, "a long explanation") {
		t.Error("verdicts were not reduced")
	}
	if !strings.Contains(body, "All 1 gates passed.") {
		t.Error("the gates line was cut")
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
	e := Evidence{Verdicts: map[string]string{"reviewer-a": "APPROVE"}}
	for i := range 20_000 {
		e.Unproven = append(e.Unproven, fmt.Sprintf("behaviour %d is not proven", i))
	}
	e.Checks = outcomes()
	for i := range 3_000 {
		e.Checks = append(e.Checks, check.Outcome{Command: fmt.Sprintf("check number %d", i)})
	}
	body := Body(e)
	fits(t, body)
	inert(t, body)
}

func TestBodyMarksGatesThatAreNotThisTask(t *testing.T) {
	cs := []check.Outcome{{Command: "make lint", ExitCode: 1}, {Command: "make test", ExitCode: 2}, {Command: "make build"}}
	body := Body(Evidence{Checks: cs, NotThisTask: map[string]bool{"make lint": true, "make build": true}})
	for _, want := range []string{"1 of 3 gates passed:", "- `make lint`: fail (exit 1) (not this task)\n", "- `make test`: fail (exit 2)\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
}
