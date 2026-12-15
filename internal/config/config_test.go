package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	example = `base: main
gates: [task build, task test, task lint, task vuln]
reviewers: [spec, concurrency, security, resource-safety]
models: { manager: premium, worker: premium-fast, reviewer: premium-shell }
limits: { rounds: 2, step-timeout: 45m, step-turns: 200 }
protected: [.factory.yml, .factory/, Taskfile.yml, .golangci.yml]
`
	// modelsBlock is the required models of a config that is about another
	// key.
	modelsBlock = "models: { manager: manager-model, worker: worker-model }\n"
)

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
	if l.Rounds != 2 || l.StepTimeout != 45*time.Minute || l.StepTurns != 200 {
		t.Errorf("limits = %+v", l)
	}
	if cfg.Base != "main" {
		t.Errorf("base = %q", cfg.Base)
	}
	want := []string{"task build", "task test", "task lint", "task vuln"}
	if !reflect.DeepEqual(cfg.Gates, want) {
		t.Errorf("gates = %q", cfg.Gates)
	}
	if wantM := (Models{Manager: "premium", Worker: "premium-fast", Reviewer: "premium-shell"}); cfg.Models != wantM {
		t.Errorf("models = %+v, want %+v", cfg.Models, wantM)
	}
}

func TestParseDefaults(t *testing.T) {
	cfg := mustParse(t, "gates: [go test ./...]\n"+modelsBlock)
	if cfg.Base != "main" {
		t.Errorf("base = %q, want main", cfg.Base)
	}
	if want := []string{"spec", "concurrency", "security"}; !reflect.DeepEqual(cfg.Reviewers, want) {
		t.Errorf("reviewers = %q, want %q", cfg.Reviewers, want)
	}
	want := Limits{Rounds: 2, StepTimeout: 45 * time.Minute, StepTurns: 200}
	if cfg.Limits != want {
		t.Errorf("limits = %+v, want %+v", cfg.Limits, want)
	}
	if len(cfg.Protected) != 0 {
		t.Errorf("protected = %q, want none", cfg.Protected)
	}
}

func TestAlwaysProtected(t *testing.T) {
	cfg := mustParse(t, "gates: [go test ./...]\n"+modelsBlock+"protected: [Makefile]\n")
	for _, p := range []string{".factory.yml", ".factory/reviewers/x.md", ".github/workflows/ci.yml", "Makefile"} {
		if len(cfg.ProtectedMatches([]string{p})) != 1 {
			t.Errorf("%q not protected", p)
		}
	}
}

func TestRoundsZeroIsKept(t *testing.T) {
	cfg := mustParse(t, "gates: [go test ./...]\n"+modelsBlock+"limits: {rounds: 0}\n")
	if cfg.Limits.Rounds != 0 {
		t.Errorf("rounds = %d, want 0", cfg.Limits.Rounds)
	}
}

func TestParseRefusesTokenLimits(t *testing.T) {
	for _, key := range []string{"step-tokens: 5", "job-tokens: unlimited", "step-cost: 1", "job-cost: 1"} {
		_, err := Parse([]byte("gates: [x]\n" + modelsBlock + "limits: { " + key + " }\n"))
		if err == nil || !strings.Contains(err.Error(), "the factory has no token limits") {
			t.Errorf("%s: err = %v", key, err)
		}
	}
}

func TestModelsRequired(t *testing.T) {
	for name, src := range map[string]string{
		"missing block":   "gates: [x]\n",
		"missing worker":  "gates: [x]\nmodels: {manager: m}\n",
		"missing manager": "gates: [x]\nmodels: {worker: w}\n",
		"empty manager":   "gates: [x]\nmodels: {manager: '', worker: w}\n",
	} {
		_, err := Parse([]byte(src))
		if err == nil || !strings.Contains(err.Error(), "models.manager and models.worker: both are required") {
			t.Errorf("%s: err = %v, want one naming models.manager and models.worker", name, err)
		}
	}
	cfg := mustParse(t, "gates: [x]\n"+modelsBlock)
	if want := (Models{Manager: "manager-model", Worker: "worker-model", Reviewer: "manager-model"}); cfg.Models != want {
		t.Errorf("models = %+v, want %+v", cfg.Models, want)
	}
	cfg = mustParse(t, "gates: [x]\nmodels: {manager: m, worker: w, reviewer: r}\n")
	if want := (Models{Manager: "m", Worker: "w", Reviewer: "r"}); cfg.Models != want {
		t.Errorf("models = %+v, want %+v", cfg.Models, want)
	}
	_, err := Parse([]byte("gates: [x]\nmodels: {manager: m, worker: w, reviewer: ''}\n"))
	if err == nil || !strings.Contains(err.Error(), "models.reviewer") {
		t.Errorf("err = %v, want one naming models.reviewer", err)
	}
}

func TestAutoPublish(t *testing.T) {
	for src, want := range map[string]bool{
		"gates: [x]\n" + modelsBlock:                           false,
		"gates: [x]\n" + modelsBlock + "auto-publish: true\n":  true,
		"gates: [x]\n" + modelsBlock + "auto-publish: false\n": false,
	} {
		if got := mustParse(t, src).AutoPublish; got != want {
			t.Errorf("auto-publish = %v, want %v", got, want)
		}
	}
}

func TestGatewayBlock(t *testing.T) {
	const base = "gates: [x]\n" + modelsBlock
	t.Setenv("BOB_GATEWAY_URL", "")
	bob := Gateway{Profile: "bob", Base: "https://api.us-east.bob.ibm.com"}
	if cfg := mustParse(t, base); cfg.Gateway != bob {
		t.Errorf("absent gateway = %+v, want %+v", cfg.Gateway, bob)
	}
	if cfg := mustParse(t, base+"gateway: {profile: bob}\n"); cfg.Gateway != bob {
		t.Errorf("explicit bob = %+v, want %+v", cfg.Gateway, bob)
	}
	if cfg := mustParse(t, base+"gateway: {base: https://bob.example}\n"); cfg.Gateway.Profile != "bob" || cfg.Gateway.Base != "https://bob.example" {
		t.Errorf("base override = %+v", cfg.Gateway)
	}
	if cfg := mustParse(t, base+"gateway: {profile: litellm, base: https://gateway.example}\n"); cfg.Gateway.Profile != "litellm" || cfg.Gateway.Base != "https://gateway.example" {
		t.Errorf("litellm with base = %+v", cfg.Gateway)
	}
	if cfg := mustParse(t, base+"gateway: {profile: bob, user_agent: bob-shell/9.9.9}\n"); cfg.Gateway.UserAgent != "bob-shell/9.9.9" {
		t.Errorf("user_agent = %q", cfg.Gateway.UserAgent)
	}

	_, err := Parse([]byte(base + "gateway: {profile: litellm}\n"))
	if err == nil {
		t.Fatal("litellm without a base: expected an error")
	}
	for _, want := range []string{"gateway.base", "BOB_GATEWAY_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}

	t.Setenv("BOB_GATEWAY_URL", "https://litellm.example")
	if cfg := mustParse(t, base+"gateway: {profile: litellm}\n"); cfg.Gateway.Base != "https://litellm.example" {
		t.Errorf("litellm base from the environment = %q, want https://litellm.example", cfg.Gateway.Base)
	}
	if cfg := mustParse(t, base+"gateway: {profile: litellm, base: https://config.example}\n"); cfg.Gateway.Base != "https://config.example" {
		t.Errorf("gateway.base = %q, want the config value to win over the environment", cfg.Gateway.Base)
	}

	_, err = Parse([]byte(base + "gateway: {profile: other}\n"))
	if err == nil || !strings.Contains(err.Error(), "gateway.profile") {
		t.Errorf("unknown profile: err = %v, want one naming gateway.profile", err)
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string // field named in the error
	}{
		{"empty gates", "gates: []\n", "gates"},
		{"missing gates", "base: main\n", "gates"},
		{"empty input", "", "gates"},
		{"unknown key", "gates: [x]\nbogus: 1\n", "bogus"},
		{"unknown limit", "gates: [x]\nlimits: {bogus: 1}\n", "bogus"},
		{"negative rounds", "gates: [x]\nlimits: {rounds: -1}\n", "limits.rounds"},
		{"negative step-turns", "gates: [x]\nlimits: {step-turns: -1}\n", "limits.step-turns"},
		{"negative step-timeout", "gates: [x]\nlimits: {step-timeout: -1m}\n", "limits.step-timeout"},
		{"zero step-timeout", "gates: [x]\nlimits: {step-timeout: 0s}\n", "limits.step-timeout"},
		{"zero step-turns", "gates: [x]\nlimits: {step-turns: 0}\n", "limits.step-turns"},
		{"unlimited step-turns", "gates: [x]\nlimits: {step-turns: unlimited}\n", "unlimited"},
		{"bad duration", "gates: [x]\nlimits: {step-timeout: soon}\n", "limits.step-timeout"},
		{"bad reviewer", "gates: [x]\nreviewers: [Spec]\n", "reviewers"},
		{"empty reviewers", "gates: [x]\nreviewers: []\n", "reviewers"},
		{"bad protected glob", "gates: [x]\nprotected: ['[']\n", "protected"},
		{"trailing-slash glob", "gates: [x]\nprotected: ['docs/*/']\n", "protected"},
		{"bad any-depth glob", "gates: [x]\nprotected: ['**/[']\n", "protected"},
		{"empty any-depth name", "gates: [x]\nprotected: ['**/']\n", "protected"},
		{"any-depth path", "gates: [x]\nprotected: ['**/a/b.js']\n", "protected"},
		{"any-depth path after ./", "gates: [x]\nprotected: ['./**/a/b.js']\n", "protected"},
		{"empty any-depth name after ./", "gates: [x]\nprotected: ['./**/']\n", "protected"},
		{"** inside", "gates: [x]\nprotected: ['src/**/x.js']\n", "**/"},
		{"** alone", "gates: [x]\nprotected: ['**']\n", "**/"},
		{"** at the end", "gates: [x]\nprotected: ['a**']\n", "**/"},
		{"** in an any-depth name", "gates: [x]\nprotected: ['**/a**']\n", "**/"},
		{"** in an any-depth name after ./", "gates: [x]\nprotected: ['./**/**.js']\n", "**/"},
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

// WithAlwaysProtected puts the paths the factory protects whatever the file
// says in front of the file's own, so a config cannot open them to an agent.
func TestWithAlwaysProtected(t *testing.T) {
	got := WithAlwaysProtected([]string{"Taskfile.yml"})
	want := []string{".factory.yml", ".factory/", ".github/workflows/", "Taskfile.yml"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("WithAlwaysProtected = %v, want %v", got, want)
	}
	// It does not share the caller's backing array.
	in := []string{"a"}
	out := WithAlwaysProtected(in)
	out[len(alwaysProtected)] = "changed"
	if in[0] != "a" {
		t.Error("WithAlwaysProtected shared the argument's backing array")
	}
}

func TestProtectedMatches(t *testing.T) {
	cfg := mustParse(t, "gates: [x]\n"+modelsBlock+"protected: [Taskfile.yml, 'docs/*.md', .factory/]\n")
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

// An entry that starts with **/ is a name at any depth.
func TestProtectedAnyDepth(t *testing.T) {
	cfg := mustParse(t, "gates: [x]\n"+modelsBlock+"protected: ['**/eslint.config.*', '**/Makefile']\n")
	for path, want := range map[string]bool{
		"eslint.config.js":           true,
		"src/eslint.config.ts":       true,
		"a/b/ESLint.Config.MJS":      true,
		"./eslint.config.cjs":        true,
		"makefile":                   true,
		"lib/sub/Makefile":           true,
		"eslint.config":              false,
		"xeslint.config.js":          false,
		"eslint.config.js/README.md": false,
		"src/eslint.config.d/x.js":   false,
		"Makefile.am":                false,
	} {
		if got := len(cfg.ProtectedMatches([]string{path})) == 1; got != want {
			t.Errorf("ProtectedMatches(%q) matched = %v, want %v", path, got, want)
		}
	}
}

// ./ before **/ is the same entry.
func TestProtectedAnyDepthDotSlash(t *testing.T) {
	cfg := mustParse(t, "gates: [x]\n"+modelsBlock+"protected: ['./**/eslint.config.*']\n")
	if len(cfg.ProtectedMatches([]string{"src/eslint.config.js"})) != 1 {
		t.Errorf("./**/eslint.config.* does not protect src/eslint.config.js")
	}
}

// YAML reads an unquoted **/ as an alias, so the error says to quote it.
func TestUnquotedAnyDepthHint(t *testing.T) {
	for _, src := range []string{
		"gates: [x]\nprotected: [**/eslint.config.*]\n",
		"gates: [x]\nprotected: [.npmrc, **/eslint.config.*]\n",
		"gates: [x]\nprotected:\n  - .npmrc\n  - **/eslint.config.*\n",
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "quote") || !strings.Contains(err.Error(), "**/") {
			t.Errorf("%q: err = %v, want one saying to quote **/", src, err)
		}
	}
	if _, err := Parse([]byte("gates: [x\n")); err == nil || strings.Contains(err.Error(), "quote") {
		t.Errorf("err = %v, want one without a hint", err)
	}
}

func TestParseGates(t *testing.T) {
	cfg := mustParse(t, "gates: [task lint, task test]\nmodels: { manager: m, worker: w }\n")
	if want := []string{"task lint", "task test"}; !reflect.DeepEqual(cfg.Gates, want) {
		t.Errorf("gates = %q, want %q", cfg.Gates, want)
	}
	if want := (Models{Manager: "m", Worker: "w", Reviewer: "m"}); cfg.Models != want {
		t.Errorf("models = %+v, want %+v", cfg.Models, want)
	}
	if len(cfg.Protected) != 0 || cfg.Base != "main" {
		t.Errorf("protected = %q, base = %q", cfg.Protected, cfg.Base)
	}
	if want := (Limits{Rounds: 2, StepTimeout: 45 * time.Minute, StepTurns: 200}); cfg.Limits != want {
		t.Errorf("limits = %+v, want %+v", cfg.Limits, want)
	}
}

func TestParseNeedsGatesAndModels(t *testing.T) {
	for src, want := range map[string]string{
		"models: { manager: m, worker: w }\n":  "gates: at least one gate is required",
		"gates: [x]\nmodels: { manager: m }\n": "models.manager and models.worker: both are required",
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want one containing %q", src, err, want)
		}
	}
}

func TestParseOldConfigListsEveryChange(t *testing.T) {
	old := "language: go\nchecks: [task test]\nmodels: { builder: b, reviewer: r, spec-writer: s, tester: t }\nlimits: { step-tokens: 5, job-tokens: 9 }\n"
	_, err := Parse([]byte(old))
	if err == nil {
		t.Fatal("an old config parsed")
	}
	for _, want := range []string{
		"the config is from an older factory",
		"language: remove it; the factory works on any repo",
		"checks: rename it to gates",
		"models.builder: rename it to models.worker",
		"models.spec-writer: remove it; plans and specs are written on models.manager",
		"models.tester: remove it; failed gates are read on models.manager",
		"limits.step-tokens: remove it; the factory has no token limits",
		"limits.job-tokens: remove it; the factory has no token limits",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to contain %q", err, want)
		}
	}
	// Each of the token limits is named when it is the only change.
	for _, key := range []string{"step-tokens: 5", "job-tokens: unlimited", "step-cost: 1", "job-cost: 1"} {
		_, err := Parse([]byte("gates: [x]\n" + modelsBlock + "limits: { " + key + " }\n"))
		if err == nil || !strings.Contains(err.Error(), "the factory has no token limits") {
			t.Errorf("%s: err = %v", key, err)
		}
	}
}

func TestAlwaysProtectedIsAddedTo(t *testing.T) {
	cfg := mustParse(t, "gates: [x]\nmodels: { manager: m, worker: w }\nprotected: [Taskfile.yml]\n")
	got := cfg.ProtectedMatches([]string{".github/workflows/ci.yml", "Taskfile.yml", ".factory/reviewers/a.md", "main.go"})
	want := []string{".github/workflows/ci.yml", "Taskfile.yml", ".factory/reviewers/a.md"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ProtectedMatches = %q, want %q", got, want)
	}
}
