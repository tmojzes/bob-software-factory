package spec

import (
	"reflect"
	"strings"
	"testing"
)

const fullSpec = `# Retry failed fetches

## Goal
Make the fetcher retry transient errors.
Two lines of goal.

## Out of scope
- Changing the cache.

## Acceptance criteria
1. Transient errors are retried up to 3 times.
2. Permanent errors fail at once.

## Proof
1. go test ./internal/fetch -run TestRetry
2) go test ./internal/fetch -run TestPermanent

## Unproven cloud behaviour
- Rate limits reset within a minute.

## Protected paths
- internal/spec/: owned by the spec package
- .factory.yml: the factory's own config

## Open questions
- Q: Which error codes are transient?
  A: 429 and 503 only.
- Q: Should the cache be warmed?
  A:
`

// sections are the required headings, in template order.
var sections = []string{
	"Goal", "Out of scope", "Acceptance criteria", "Proof",
	"Unproven cloud behaviour", "Protected paths", "Open questions",
}

// setSection replaces the body of heading in md with body.
func setSection(md, heading, body string) string {
	var out []string
	in := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(line, "## ") {
			in = line == "## "+heading
			out = append(out, line)
			if in {
				out = append(out, body)
			}
			continue
		}
		if !in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// removeSection drops heading and its whole body from md.
func removeSection(md, heading string) string {
	var out []string
	in := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(line, "## ") {
			in = line == "## "+heading
		}
		if !in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func TestParseFull(t *testing.T) {
	got, err := Parse(fullSpec)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := Spec{
		Title:      "Retry failed fetches",
		Goal:       "Make the fetcher retry transient errors.\nTwo lines of goal.",
		OutOfScope: "- Changing the cache.",
		Criteria: []string{
			"Transient errors are retried up to 3 times.",
			"Permanent errors fail at once.",
		},
		Proof: []string{
			"go test ./internal/fetch -run TestRetry",
			"go test ./internal/fetch -run TestPermanent",
		},
		Unproven: []string{"Rate limits reset within a minute."},
		Protected: []ProtectedPath{
			{Path: "internal/spec/", Reason: "owned by the spec package"},
			{Path: ".factory.yml", Reason: "the factory's own config"},
		},
		Unanswered: []string{"Should the cache be warmed?"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Parse =\n%#v\nwant\n%#v", got, want)
	}
}

func TestParseMissingSection(t *testing.T) {
	for _, name := range sections {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(removeSection(fullSpec, name))
			if err == nil {
				t.Fatalf("Parse without %q: no error", name)
			}
			if !strings.Contains(err.Error(), "## "+name) {
				t.Errorf("error %q does not name ## %s", err, name)
			}
		})
	}
}

func TestDuplicateSectionIsAnError(t *testing.T) {
	md := fullSpec + "\n## Goal\nAgain.\n"
	_, err := Parse(md)
	if err == nil || !strings.Contains(err.Error(), "## Goal") {
		t.Fatalf("Parse with duplicate Goal: err = %v", err)
	}
}

func TestProofMustMatchCriteria(t *testing.T) {
	md := setSection(fullSpec, "Acceptance criteria",
		"1. one\n2. two\n3. three\n")
	md = setSection(md, "Proof", "1. p1\n2. p2\n")
	_, err := Parse(md)
	if err == nil || !strings.Contains(err.Error(), "criterion 3") {
		t.Fatalf("Parse with 3 criteria and 2 proofs: err = %v", err)
	}
}

func TestNoneIsEmpty(t *testing.T) {
	md := setSection(fullSpec, "Out of scope", "- none")
	md = setSection(md, "Unproven cloud behaviour", "- none")
	md = setSection(md, "Protected paths", "- none")
	md = setSection(md, "Open questions", "- none")
	got, err := Parse(md)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.OutOfScope != "" {
		t.Errorf("OutOfScope = %q, want empty", got.OutOfScope)
	}
	if len(got.Unproven) != 0 || len(got.Protected) != 0 || len(got.Unanswered) != 0 {
		t.Errorf("lists not empty: %+v", got)
	}
}

func TestNoCriteriaIsAnError(t *testing.T) {
	md := setSection(fullSpec, "Acceptance criteria", "- none")
	md = setSection(md, "Proof", "- none")
	if _, err := Parse(md); err == nil || !strings.Contains(err.Error(), "## Acceptance criteria") {
		t.Fatalf("Parse with no criteria: err = %v", err)
	}
}

func TestEmptyGoalIsAnError(t *testing.T) {
	md := setSection(fullSpec, "Goal", "\n")
	if _, err := Parse(md); err == nil || !strings.Contains(err.Error(), "## Goal") {
		t.Fatalf("Parse with empty goal: err = %v", err)
	}
}

func TestApprovable(t *testing.T) {
	md := setSection(fullSpec, "Open questions", "- Q: Which API?\n  A:\n")
	got, err := Parse(md)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := got.Approvable(); err == nil || !strings.Contains(err.Error(), "Which API?") {
		t.Fatalf("Approvable with empty answer: err = %v", err)
	}

	md = setSection(fullSpec, "Open questions", "- Q: Which API?\n  A: REST\n")
	got, err = Parse(md)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := got.Approvable(); err != nil {
		t.Fatalf("Approvable with answer: %v", err)
	}
}

func TestProtectedRejectsWildAndEscape(t *testing.T) {
	bad := map[string]string{
		"wildcard":     "- src/*.go: reason",
		"absolute":     "- /etc/x: reason",
		"escape":       "- ../x: reason",
		"inner escape": "- a/../b: reason",
		"empty reason": "- src/a.go:",
		"not clean":    "- ./src/a.go: reason",
	}
	for name, line := range bad {
		t.Run(name, func(t *testing.T) {
			md := setSection(fullSpec, "Protected paths", line+"\n")
			if _, err := Parse(md); err == nil {
				t.Fatalf("Parse(%q): no error", line)
			}
		})
	}
}

func TestToleratesFormatting(t *testing.T) {
	md := strings.ReplaceAll(fullSpec, "\n", "\r\n")
	md = strings.ReplaceAll(md, "1. Transient", "1)   Transient")
	md = strings.ReplaceAll(md, "Rate limits reset within a minute.", "Rate limits reset within a minute.   ")
	md += "\r\n\r\n"
	got, err := Parse(md)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.Title != "Retry failed fetches" || len(got.Criteria) != 2 ||
		got.Criteria[0] != "Transient errors are retried up to 3 times." ||
		got.Unproven[0] != "Rate limits reset within a minute." {
		t.Errorf("Parse = %+v", got)
	}
}

func TestFencedHeadingIsNotASection(t *testing.T) {
	md := setSection(fullSpec, "Goal", "Show the layout:\n```md\n## Not a heading\n```\nDone.\n")
	got, err := Parse(md)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !strings.Contains(got.Goal, "## Not a heading") {
		t.Errorf("Goal = %q, want the fenced heading kept as body text", got.Goal)
	}
}

func TestExtractDropsPreamble(t *testing.T) {
	got := Extract("Sure!\n\n# Title\n## Goal\nx\n")
	if want := "# Title\n## Goal\nx\n"; got != want {
		t.Errorf("Extract = %q, want %q", got, want)
	}
	const plain = "no heading here"
	if got := Extract(plain); got != plain {
		t.Errorf("Extract(no heading) = %q, want input unchanged", got)
	}
}

func TestParseRequiresTitleFirst(t *testing.T) {
	if _, err := Parse("Sure!\n" + fullSpec); err == nil {
		t.Fatal("Parse with preamble: no error")
	}
}

func TestTemplateHasSectionsInOrder(t *testing.T) {
	tpl := Template()
	if !strings.HasPrefix(tpl, "# ") {
		t.Fatalf("template does not start with a title")
	}
	pos := 0
	for _, name := range sections {
		i := strings.Index(tpl[pos:], "## "+name+"\n")
		if i < 0 {
			t.Fatalf("template lacks ## %s after offset %d", name, pos)
		}
		pos += i + 1
	}
}

func TestHash(t *testing.T) {
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Hash([]byte("abc")); got != want {
		t.Errorf("Hash(abc) = %s, want %s", got, want)
	}
}
