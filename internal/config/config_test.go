package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

const example = `base: main
checks: [task build, task test, task lint, task vuln]
reviewers: [spec, concurrency, security, resource-safety]
limits: { rounds: 2, step-timeout: 45m, step-cost: 5, step-turns: 200, job-cost: 20 }
protected: [.factory.yml, .factory/, Taskfile.yml, .golangci.yml]
`

func mustParse(t *testing.T, src string) Config {
	t.Helper()
	cfg, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

func TestParseExample(t *testing.T) {
	cfg := mustParse(t, example)
	l := cfg.Limits
	if l.Rounds != 2 || l.StepTimeout != 45*time.Minute || l.StepCost != 5 || l.StepTurns != 200 || l.JobCost != 20 {
		t.Errorf("limits = %+v", l)
	}
	if cfg.Base != "main" {
		t.Errorf("base = %q", cfg.Base)
	}
	want := []string{"task build", "task test", "task lint", "task vuln"}
	if !reflect.DeepEqual(cfg.Checks, want) {
		t.Errorf("checks = %q", cfg.Checks)
	}
}

func TestParseDefaults(t *testing.T) {
	cfg := mustParse(t, "checks: [go test ./...]\n")
	if cfg.Base != "main" {
		t.Errorf("base = %q, want main", cfg.Base)
	}
	if want := []string{"spec", "concurrency", "security"}; !reflect.DeepEqual(cfg.Reviewers, want) {
		t.Errorf("reviewers = %q, want %q", cfg.Reviewers, want)
	}
	want := Limits{Rounds: 2, StepTimeout: 45 * time.Minute, StepCost: 5, StepTurns: 200, JobCost: 20}
	if cfg.Limits != want {
		t.Errorf("limits = %+v, want %+v", cfg.Limits, want)
	}
	if wantP := []string{".factory.yml", ".factory/", "Taskfile.yml", ".golangci.yml"}; !reflect.DeepEqual(cfg.Protected, wantP) {
		t.Errorf("protected = %q, want %q", cfg.Protected, wantP)
	}
}

func TestAlwaysProtected(t *testing.T) {
	cfg := mustParse(t, "checks: [go test ./...]\nprotected: [Makefile]\n")
	for _, p := range []string{".factory.yml", ".factory/reviewers/x.md", "Makefile"} {
		if len(cfg.ProtectedMatches([]string{p})) != 1 {
			t.Errorf("%q not protected", p)
		}
	}
}

func TestRoundsZeroIsKept(t *testing.T) {
	cfg := mustParse(t, "checks: [go test ./...]\nlimits: {rounds: 0}\n")
	if cfg.Limits.Rounds != 0 {
		t.Errorf("rounds = %d, want 0", cfg.Limits.Rounds)
	}
}

func TestUnlimitedCost(t *testing.T) {
	cfg := mustParse(t, "checks: [x]\nlimits: {step-cost: unlimited, job-cost: unlimited}\n")
	if cfg.Limits.StepCost != Unlimited || cfg.Limits.JobCost != Unlimited {
		t.Errorf("limits = %+v, want both costs Unlimited", cfg.Limits)
	}
	if cfg.Limits.StepTurns != 200 || cfg.Limits.Rounds != 2 {
		t.Errorf("other limits changed: %+v", cfg.Limits)
	}
	cfg = mustParse(t, "checks: [x]\nlimits: {step-cost: 7.5, job-cost: unlimited}\n")
	if cfg.Limits.StepCost != 7.5 || cfg.Limits.JobCost != Unlimited {
		t.Errorf("limits = %+v, want step-cost 7.5 and job-cost Unlimited", cfg.Limits)
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string // field named in the error
	}{
		{"empty checks", "checks: []\n", "checks"},
		{"missing checks", "base: main\n", "checks"},
		{"empty input", "", "checks"},
		{"unknown key", "checks: [x]\nbogus: 1\n", "bogus"},
		{"unknown limit", "checks: [x]\nlimits: {bogus: 1}\n", "bogus"},
		{"negative rounds", "checks: [x]\nlimits: {rounds: -1}\n", "limits.rounds"},
		{"negative job-cost", "checks: [x]\nlimits: {job-cost: -1}\n", "limits.job-cost"},
		{"negative step-turns", "checks: [x]\nlimits: {step-turns: -1}\n", "limits.step-turns"},
		{"negative step-timeout", "checks: [x]\nlimits: {step-timeout: -1m}\n", "limits.step-timeout"},
		{"zero step-timeout", "checks: [x]\nlimits: {step-timeout: 0s}\n", "limits.step-timeout"},
		{"zero step-cost", "checks: [x]\nlimits: {step-cost: 0}\n", "limits.step-cost"},
		{"nan step-cost", "checks: [x]\nlimits: {step-cost: .nan}\n", "limits.step-cost"},
		{"inf job-cost", "checks: [x]\nlimits: {job-cost: .inf}\n", "limits.job-cost"},
		{"zero job-cost", "checks: [x]\nlimits: {job-cost: 0}\n", "limits.job-cost"},
		{"zero step-turns", "checks: [x]\nlimits: {step-turns: 0}\n", "limits.step-turns"},
		{"other word for step-cost", "checks: [x]\nlimits: {step-cost: infinite}\n", "limits.step-cost"},
		{"capitalised unlimited", "checks: [x]\nlimits: {job-cost: Unlimited}\n", "limits.job-cost"},
		{"quoted number job-cost", "checks: [x]\nlimits: {job-cost: '20'}\n", "limits.job-cost"},
		{"unlimited step-turns", "checks: [x]\nlimits: {step-turns: unlimited}\n", "unlimited"},
		{"bad duration", "checks: [x]\nlimits: {step-timeout: soon}\n", "limits.step-timeout"},
		{"bad reviewer", "checks: [x]\nreviewers: [Spec]\n", "reviewers"},
		{"empty reviewers", "checks: [x]\nreviewers: []\n", "reviewers"},
		{"bad protected glob", "checks: [x]\nprotected: ['[']\n", "protected"},
		{"trailing-slash glob", "checks: [x]\nprotected: ['docs/*/']\n", "protected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.src))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

func TestProtectedMatches(t *testing.T) {
	cfg := mustParse(t, "checks: [x]\nprotected: [Taskfile.yml, 'docs/*.md', .factory/]\n")
	cases := []struct {
		path string
		want bool
	}{
		{".factory/", true},
		{".factory/reviewers/x.md", true},
		{".FACTORY/state.json", true},
		{"taskfile.YML", true},
		{"Taskfile.yml", true},
		{"cmd/Taskfile.yml", false},
		{"docs/guide.MD", true},
		{"docs/sub/guide.md", false},
		{"src/main.go", false},
		{"./Taskfile.yml", true},
		{".factory.yml", true},
	}
	for _, tc := range cases {
		if got := len(cfg.ProtectedMatches([]string{tc.path})) == 1; got != tc.want {
			t.Errorf("ProtectedMatches(%q) matched = %v, want %v", tc.path, got, tc.want)
		}
	}
}
