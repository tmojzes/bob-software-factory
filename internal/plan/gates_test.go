package plan

import (
	"reflect"
	"strings"
	"testing"
)

// planWithGates is a valid plan whose Gates section is body.
func planWithGates(body string) string {
	return setSection(setSection(fullPlan, "Open questions", "- none"), "Gates", body+"\n")
}

func TestGatesSectionRoundTrips(t *testing.T) {
	for _, cmd := range []string{
		"task test", "echo `date`: a, b", "x``y", "- not a list", "`", "a`", "`a", " a ", " a", "a  b", "x```y``z",
		"go test ./... | grep 'ok'", "echo \"hi\" > /dev/null",
	} {
		t.Run(cmd, func(t *testing.T) {
			section := GatesSection([]GateState{{cmd, true}}, nil)
			if strings.Contains(section, "\n") {
				t.Fatalf("section %q has more than one line", section)
			}
			got, err := Parse(planWithGates(section))
			if err != nil {
				t.Fatalf("Parse with %q: %v", section, err)
			}
			if want := []Gate{{Command: cmd, MustPass: true}}; !reflect.DeepEqual(got.Gates, want) {
				t.Errorf("Gates = %#v, want %#v (section %q)", got.Gates, want, section)
			}
		})
	}
}

func TestGatesSectionLines(t *testing.T) {
	states := []GateState{{"task test", true}, {"task lint", false}, {"task vet", false}, {"task build", false}}
	kept := []Gate{
		{Command: "task lint", RedAtBase: true, Reason: "lint debt is fixed separately"},
		{Command: "task vet", RedAtBase: true, MustPass: true},
	}
	want := strings.Join([]string{
		"- `task test`: green at base, must pass",
		"- `task lint`: red at base, not this task: lint debt is fixed separately",
		"- `task vet`: red at base, must pass",
		"- `task build`: red at base, <must pass | not this task: reason>",
	}, "\n")
	if got := GatesSection(states, kept); got != want {
		t.Errorf("GatesSection =\n%s\nwant\n%s", got, want)
	}
}

func TestParseGates(t *testing.T) {
	got, err := Parse(planWithGates(strings.Join([]string{
		"- `task test`: green at base, must pass",
		"- `task lint`: red at base, must pass",
		"- `task vet`: red at base, not this task: vet debt: fixed later, maybe",
	}, "\n")))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := []Gate{
		{Command: "task test", MustPass: true},
		{Command: "task lint", RedAtBase: true, MustPass: true},
		{Command: "task vet", RedAtBase: true, Reason: "vet debt: fixed later, maybe"},
	}
	if !reflect.DeepEqual(got.Gates, want) {
		t.Errorf("Gates = %#v, want %#v", got.Gates, want)
	}
	if len(got.Unassigned) != 0 {
		t.Errorf("Unassigned = %q, want none", got.Unassigned)
	}
	if err := got.Approvable(); err != nil {
		t.Errorf("Approvable: %v", err)
	}

	got, err = Parse(planWithGates("- `task test`: green at base, must pass\n- `task lint`: red at base, <must pass | not this task: reason>"))
	if err != nil {
		t.Fatalf("Parse with a placeholder: %v", err)
	}
	if !reflect.DeepEqual(got.Unassigned, []string{"task lint"}) {
		t.Errorf("Unassigned = %q, want [task lint]", got.Unassigned)
	}
	if err := got.Approvable(); err == nil || !strings.Contains(err.Error(), "gates need a choice before approval: task lint") {
		t.Errorf("Approvable = %v, want an error naming task lint", err)
	}
}

func TestParseGatesErrors(t *testing.T) {
	for name, line := range map[string]string{
		"no reason":          "- `task lint`: red at base, not this task",
		"empty reason":       "- `task lint`: red at base, not this task:   ",
		"unknown state":      "- `task lint`: amber at base, must pass",
		"no choice":          "- `task lint`: red at base",
		"unknown choice":     "- `task lint`: red at base, maybe",
		"no code span":       "- task lint: red at base, must pass",
		"none":               "- none",
		"unclosed span":      "- `task lint: red at base, must pass",
		"span of another n":  "- ``task lint`: red at base, must pass",
		"no colon":           "- `task lint` red at base, must pass",
		"empty command":      "- ``: red at base, must pass",
		"green placeholder":  "- `task lint`: green at base, <must pass | not this task: reason>",
		"prose in the list":  "Some prose.",
		"text after the tag": "- `task lint`: red at base, must pass please",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(planWithGates("- `task test`: green at base, must pass\n" + line))
			if err == nil {
				t.Fatalf("Parse(%q): no error", line)
			}
			if !strings.Contains(err.Error(), "## Gates") {
				t.Errorf("error %q does not name ## Gates", err)
			}
			if name != "prose in the list" && !strings.Contains(err.Error(), strings.TrimSpace(line[2:])) {
				t.Errorf("error %q does not name the line %q", err, line[2:])
			}
		})
	}
	if _, err := Parse(planWithGates("")); err == nil || !strings.Contains(err.Error(), "no gates") {
		t.Errorf("Parse with no gates: err = %v", err)
	}
}

func TestCheckGates(t *testing.T) {
	states := []GateState{{"task test", true}, {"task lint", false}}
	check := func(body string) error {
		p, err := Parse(planWithGates(body))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		return p.CheckGates(states)
	}
	const test = "- `task test`: green at base, must pass"
	for _, ok := range []string{
		test + "\n- `task lint`: red at base, must pass",
		test + "\n- `task lint`: red at base, not this task: debt",
	} {
		if err := check(ok); err != nil {
			t.Errorf("CheckGates(%q) = %v, want nil", ok, err)
		}
	}
	for name, tc := range map[string]struct{ body, gate string }{
		"green marked not this task": {"- `task test`: green at base, not this task: slow\n- `task lint`: red at base, must pass", "task test"},
		"red written as green":       {test + "\n- `task lint`: green at base, must pass", "task lint"},
		"green written as red":       {"- `task test`: red at base, must pass\n- `task lint`: red at base, must pass", "task test"},
		"a gate missing":             {test, "task lint"},
		"a gate not in states":       {test + "\n- `task lint`: red at base, must pass\n- `task vet`: green at base, must pass", "task vet"},
		"another order":              {"- `task lint`: red at base, must pass\n" + test, "out of order"},
		"no choice yet":              {test + "\n- `task lint`: red at base, <must pass | not this task: reason>", "task lint"},
	} {
		t.Run(name, func(t *testing.T) {
			err := check(tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.gate) {
				t.Errorf("CheckGates = %v, want an error naming %q", err, tc.gate)
			}
		})
	}
}

func TestReconcile(t *testing.T) {
	parse := func(body string) Plan {
		p, err := Parse(planWithGates(body))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		return p
	}
	const (
		test       = "- `task test`: green at base, must pass"
		lintDebt   = "- `task lint`: red at base, not this task: debt"
		lintMust   = "- `task lint`: red at base, must pass"
		holder     = "<must pass | not this task: reason>"
		lintHolder = "- `task lint`: red at base, " + holder
	)
	for name, tc := range map[string]struct {
		plan       string
		states     []GateState
		want       string
		unassigned []string
	}{
		"a kept choice stays": {
			test + "\n" + lintDebt, []GateState{{"task test", true}, {"task lint", false}},
			test + "\n" + lintDebt, nil},
		"a kept must pass stays": {
			test + "\n" + lintMust, []GateState{{"task test", true}, {"task lint", false}},
			test + "\n" + lintMust, nil},
		"a red gate now green": {
			test + "\n" + lintDebt, []GateState{{"task test", true}, {"task lint", true}},
			test + "\n- `task lint`: green at base, must pass", nil},
		"a green gate now red": {
			test + "\n" + lintDebt, []GateState{{"task test", false}, {"task lint", false}},
			"- `task test`: red at base, " + holder + "\n" + lintDebt, []string{"task test"}},
		"a new red gate": {
			test, []GateState{{"task test", true}, {"task vet", false}},
			test + "\n- `task vet`: red at base, " + holder, []string{"task vet"}},
		"a new green gate": {
			test, []GateState{{"task test", true}, {"task vet", true}},
			test + "\n- `task vet`: green at base, must pass", nil},
		"a gate removed": {
			test + "\n" + lintDebt, []GateState{{"task test", true}},
			test, nil},
		"an unassigned gate stays so": {
			test + "\n" + lintHolder, []GateState{{"task test", true}, {"task lint", false}},
			test + "\n" + lintHolder, []string{"task lint"}},
		"the config's order wins": {
			test + "\n" + lintDebt, []GateState{{"task lint", false}, {"task test", true}},
			lintDebt + "\n" + test, nil},
	} {
		t.Run(name, func(t *testing.T) {
			section, unassigned := Reconcile(parse(tc.plan), tc.states)
			if section != tc.want {
				t.Errorf("section =\n%s\nwant\n%s", section, tc.want)
			}
			if !reflect.DeepEqual(unassigned, tc.unassigned) {
				t.Errorf("unassigned = %q, want %q", unassigned, tc.unassigned)
			}
			// What Reconcile writes parses and checks against the states.
			p, err := Parse(planWithGates(section))
			if err != nil {
				t.Fatalf("Parse(reconciled): %v", err)
			}
			if len(unassigned) == 0 {
				if err := p.CheckGates(tc.states); err != nil {
					t.Errorf("CheckGates(reconciled) = %v", err)
				}
			}
		})
	}
}

func TestReplaceGates(t *testing.T) {
	got, err := ReplaceGates(fullPlan, "- `x`: green at base, must pass")
	if err != nil {
		t.Fatalf("ReplaceGates: %v", err)
	}
	want := setSection(fullPlan, "Gates", "- `x`: green at base, must pass\n")
	if got != want {
		t.Errorf("ReplaceGates =\n%s\nwant\n%s", got, want)
	}
	p, err := Parse(got)
	if err != nil || len(p.Gates) != 1 || p.Title != "Retry failed fetches" || len(p.Steps) != 2 {
		t.Errorf("Parse(replaced) = %+v, %v", p, err)
	}

	last, err := ReplaceGates("# T\n\n## Goal\ng\n\n## Gates\nold\n", "new")
	if err != nil || last != "# T\n\n## Goal\ng\n\n## Gates\nnew\n" {
		t.Errorf("ReplaceGates of the last section = %q, %v", last, err)
	}

	fenced := "# T\n\n## Goal\n```\n## Gates\n```\n\n## Gates\nold\n\n## Steps\n1. s\n"
	got, err = ReplaceGates(fenced, "new")
	if err != nil || got != "# T\n\n## Goal\n```\n## Gates\n```\n\n## Gates\nnew\n\n## Steps\n1. s\n" {
		t.Errorf("ReplaceGates past a fenced heading = %q, %v", got, err)
	}

	for name, md := range map[string]string{
		"missing":   removeSection(fullPlan, "Gates"),
		"duplicate": fullPlan + "\n## Gates\n- `x`: green at base, must pass\n",
	} {
		if _, err := ReplaceGates(md, "x"); err == nil || !strings.Contains(err.Error(), "## Gates") {
			t.Errorf("ReplaceGates (%s): err = %v", name, err)
		}
	}
}

func TestParseGateFilesAndSteps(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"plain":   {"- Taskfile.yml\n- .golangci.yml", []string{"Taskfile.yml", ".golangci.yml"}},
		"quoted":  {"- '**/eslint.config.*'\n- \"scripts/\"", []string{"**/eslint.config.*", "scripts/"}},
		"spaced":  {"\n-   Makefile  \n\n", []string{"Makefile"}},
		"none":    {"- none", nil},
		"glob":    {"- docs/*.md", []string{"docs/*.md"}},
		"numbers": {"1. Taskfile.yml", []string{"Taskfile.yml"}},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := Parse(setSection(fullPlan, "Gate files", tc.body+"\n"))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if !reflect.DeepEqual(p.GateFiles, tc.want) {
				t.Errorf("GateFiles = %q, want %q", p.GateFiles, tc.want)
			}
		})
	}
	for _, entry := range []string{"**/a/b", "src/**/x.js", "docs/*/", "["} {
		_, err := Parse(setSection(fullPlan, "Gate files", "- "+entry+"\n"))
		if err == nil || !strings.Contains(err.Error(), entry) || !strings.Contains(err.Error(), "## Gate files") {
			t.Errorf("Parse with gate file %q: err = %v, want one naming ## Gate files and the entry", entry, err)
		}
		// The config's key is not what the owner reads under this heading.
		if err != nil && strings.Contains(err.Error(), "protected:") {
			t.Errorf("Parse with gate file %q: err = %v, which names the config's protected key", entry, err)
		}
	}
	if _, err := Parse(setSection(fullPlan, "Gate files", "text, not a list\n")); err == nil {
		t.Error("Parse with prose in Gate files: no error")
	}

	for _, body := range []string{"- none", "", "Do it."} {
		_, err := Parse(setSection(fullPlan, "Steps", body+"\n"))
		if err == nil || !strings.Contains(err.Error(), "## Steps") {
			t.Errorf("Parse with steps %q: err = %v, want one naming ## Steps", body, err)
		}
	}
	p, err := Parse(setSection(fullPlan, "Steps", "1. one\n   more of one\n2) two\n"))
	if err != nil || !reflect.DeepEqual(p.Steps, []string{"one more of one", "two"}) {
		t.Errorf("Steps = %q, %v", p.Steps, err)
	}
}

func TestPlanSectionOrder(t *testing.T) {
	tpl := Template()
	var headings []string
	for _, line := range strings.Split(tpl, "\n") {
		if h, ok := strings.CutPrefix(line, "## "); ok {
			headings = append(headings, h)
		}
	}
	if !reflect.DeepEqual(headings, sections) {
		t.Fatalf("template headings = %q, want %q", headings, sections)
	}
	if !reflect.DeepEqual(required, sections) {
		t.Errorf("required = %q, want %q", required, sections)
	}

	// Fill the placeholders in as a planner would, and the template parses.
	var kept []string
	for _, line := range strings.Split(tpl, "\n") {
		if !strings.HasPrefix(line, "<") {
			kept = append(kept, line)
		}
	}
	md := strings.Join(kept, "\n")
	md = strings.NewReplacer("<short title for the job>", "T", "<criterion>", "c", "<proof>", "p", "<step>", "s").Replace(md)
	md = setSection(md, "Goal", "g\n")
	md = setSection(md, "Gates", GatesSection([]GateState{{"task test", true}}, nil)+"\n")
	if _, err := Parse(md); err != nil {
		t.Fatalf("Parse(filled template): %v\n%s", err, md)
	}
}
