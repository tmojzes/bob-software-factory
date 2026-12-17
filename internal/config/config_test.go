package config

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	example = `base: main
gates: [task build, task test, task lint, task vuln]
reviewers: [spec, concurrency, security, resource-safety]
models: { manager: premium, worker: premium-fast, reviewer: premium-shell }
limits: { workers: 6, stall-passes: 5, step-timeout: 45m, step-turns: 200 }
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
	if l.Workers != 6 || l.StallPasses != 5 || l.StepTimeout != 45*time.Minute || l.StepTurns != 200 {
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
	want := Limits{Tasks: 3, Workers: 4, StallPasses: 3, StepTimeout: 45 * time.Minute, StepTurns: 200}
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

func TestParseTasks(t *testing.T) {
	base := "gates: [x]\n" + modelsBlock
	if cfg := mustParse(t, base); cfg.Limits.Tasks != 3 {
		t.Errorf("default: tasks = %d, want 3", cfg.Limits.Tasks)
	}
	if cfg := mustParse(t, base+"limits: { workers: 2 }\n"); cfg.Limits.Tasks != 3 {
		t.Errorf("other limits: tasks = %d, want 3", cfg.Limits.Tasks)
	}
	if cfg := mustParse(t, base+"limits: { tasks: 5 }\n"); cfg.Limits.Tasks != 5 || cfg.Limits.Workers != 4 {
		t.Errorf("explicit: limits = %+v, want 5 tasks and 4 workers", cfg.Limits)
	}
	for _, n := range []string{"0", "-1"} {
		_, err := Parse([]byte(base + "limits: { tasks: " + n + " }\n"))
		if err == nil || err.Error() != "limits.tasks: must be at least 1" {
			t.Errorf("tasks %s: err = %v", n, err)
		}
	}
}

func TestParseWorkerLimits(t *testing.T) {
	base := "gates: [x]\n" + modelsBlock
	cfg := mustParse(t, base)
	if cfg.Limits.Workers != 4 || cfg.Limits.StallPasses != 3 {
		t.Errorf("defaults: workers = %d, stall-passes = %d, want 4 and 3", cfg.Limits.Workers, cfg.Limits.StallPasses)
	}
	cfg = mustParse(t, base+"limits: { workers: 2, stall-passes: 7 }\n")
	if cfg.Limits.Workers != 2 || cfg.Limits.StallPasses != 7 {
		t.Errorf("explicit: workers = %d, stall-passes = %d, want 2 and 7", cfg.Limits.Workers, cfg.Limits.StallPasses)
	}
	cfg = mustParse(t, base+"limits: { workers: 1 }\n")
	if cfg.Limits.Workers != 1 || cfg.Limits.StallPasses != 3 {
		t.Errorf("one key: workers = %d, stall-passes = %d, want 1 and 3", cfg.Limits.Workers, cfg.Limits.StallPasses)
	}
	for _, c := range []struct{ src, want string }{
		{"limits: { workers: 0 }", "limits.workers"},
		{"limits: { workers: -1 }", "limits.workers"},
		{"limits: { stall-passes: 0 }", "limits.stall-passes"},
		{"limits: { stall-passes: -2 }", "limits.stall-passes"},
	} {
		_, err := Parse([]byte(base + c.src + "\n"))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one naming %s", c.src, err, c.want)
		}
	}
}

func TestParseRefusesRounds(t *testing.T) {
	_, err := Parse([]byte("gates: [x]\n" + modelsBlock + "limits: { rounds: 2 }\n"))
	if err == nil || !strings.Contains(err.Error(), "rounds") || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want rounds refused as an unknown field", err)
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
	if want := (Limits{Tasks: 3, Workers: 4, StallPasses: 3, StepTimeout: 45 * time.Minute, StepTurns: 200}); cfg.Limits != want {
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
	old := "language: go\nchecks: [task test]\nmodels: { builder: b, reviewer: r, spec-writer: s, tester: t }\n" +
		"limits: { step-tokens: 5, job-tokens: 9, step-cost: 1, job-cost: 2 }\n"
	_, err := Parse([]byte(old))
	if err == nil || !strings.HasPrefix(err.Error(), "the config is from an older factory, change: ") {
		t.Fatalf("err = %v", err)
	}
	// In the order the file would have them.
	want := []string{
		"language: remove it; the factory works on any repo",
		"checks: rename it to gates",
		"models.builder: rename it to models.worker",
		"models.spec-writer: remove it; plans are written on models.manager",
		"models.tester: remove it; failed gates are read on models.manager",
		"models.manager: add it; it writes the plans and reads failed gates (models.reviewer's model did that before, unless models.spec-writer or models.tester named another)",
		"limits.step-tokens: remove it; the factory has no token limits",
		"limits.job-tokens: remove it; the factory has no token limits",
		"limits.step-cost: remove it; the factory has no token limits",
		"limits.job-cost: remove it; the factory has no token limits",
		"protected: add [Taskfile.yml, .golangci.yml] to keep what language: go protected",
	}
	if got := changes(t, old); !reflect.DeepEqual(got, want) {
		t.Errorf("changes =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	mustParse(t, upgrade(t, old))
	// A config whose only old key is a limit is told of the manager, too.
	if got := changes(t, "gates: [x]\nmodels: { worker: w }\nlimits: { step-tokens: 5 }\n"); len(got) != 2 || !strings.HasPrefix(got[0], "models.manager: add it") {
		t.Errorf("changes = %q", got)
	}
	// Each of the token limits is named when it is the only change.
	for _, key := range []string{"step-tokens: 5", "job-tokens: unlimited", "step-cost: 1", "job-cost: 1"} {
		_, err := Parse([]byte("gates: [x]\n" + modelsBlock + "limits: { " + key + " }\n"))
		if err == nil || !strings.Contains(err.Error(), "the factory has no token limits") || strings.Contains(err.Error(), "models.manager") {
			t.Errorf("%s: err = %v", key, err)
		}
	}
}

// oldGoInit is what init wrote for a Go repo before.
const oldGoInit = `# For the factory. It counts once it is on the base branch at origin.
language: go
base: main
# A job must make each of these pass, unless its plan sets aside a gate that is
# red on the base. Each runs in a fresh checkout.
checks:
  - task build
  - task test
reviewers: [spec, concurrency, security]
models: { builder: premium-shell, reviewer: premium-shell }
limits: { step-timeout: 45m, step-tokens: 400000, step-turns: 200, job-tokens: 2000000 }
protected: [.factory.yml, .factory/, Taskfile.yml, .golangci.yml]
`

// A config that the old init wrote, changed as its one error says, is valid.
func TestParseOldInitConfigUpgrades(t *testing.T) {
	want := []string{
		"language: remove it; the factory works on any repo",
		"checks: rename it to gates",
		"models.builder: rename it to models.worker",
		"models.manager: add it; it writes the plans and reads failed gates (models.reviewer's model did that before, unless models.spec-writer or models.tester named another)",
		"limits.step-tokens: remove it; the factory has no token limits",
		"limits.job-tokens: remove it; the factory has no token limits",
	}
	if got := changes(t, oldGoInit); !reflect.DeepEqual(got, want) {
		t.Errorf("changes =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	cfg := mustParse(t, upgrade(t, oldGoInit))
	if !reflect.DeepEqual(cfg.Gates, []string{"task build", "task test"}) || cfg.Models != (Models{Manager: "premium-shell", Worker: "premium-shell", Reviewer: "premium-shell"}) {
		t.Errorf("config = %+v", cfg)
	}
}

// A config that relied on its language for its protected paths is told what
// they were, in YAML that can be pasted.
func TestParseOldLanguageKeepsItsProtectedPaths(t *testing.T) {
	for lang, paths := range map[string][]string{
		"go":         {"Taskfile.yml", ".golangci.yml"},
		"javascript": {"node_modules/x", "src/eslint.config.js", ".npmrc", ".yarn/releases/yarn.cjs", "pnpm-workspace.yaml", "a/b/.eslintrc.json"},
	} {
		old := "language: " + lang + "\nchecks: [task test]\nmodels: { builder: b, reviewer: r }\n"
		_, err := Parse([]byte(old))
		if err == nil || !strings.Contains(err.Error(), "protected: add [") || !strings.Contains(err.Error(), "to keep what language: "+lang+" protected") {
			t.Errorf("%s: err = %v", lang, err)
			continue
		}
		cfg := mustParse(t, upgrade(t, old))
		if got := cfg.ProtectedMatches(paths); !reflect.DeepEqual(got, paths) {
			t.Errorf("%s: protected %q of %q", lang, got, paths)
		}
		if got := cfg.ProtectedMatches([]string{"main.go", "src/index.js"}); len(got) != 0 {
			t.Errorf("%s: protected %q", lang, got)
		}
		// A config with its own list is not told.
		_, err = Parse([]byte(old + "protected: []\n"))
		if err == nil || strings.Contains(err.Error(), "protected:") {
			t.Errorf("%s: err = %v", lang, err)
		}
	}
}

// changes is the list of changes that Parse's error says src needs.
func changes(t *testing.T, src string) []string {
	t.Helper()
	_, err := Parse([]byte(src))
	if err == nil {
		t.Fatalf("it parsed:\n%s", src)
	}
	text, ok := strings.CutPrefix(err.Error(), "the config is from an older factory, change: ")
	if !ok {
		t.Fatalf("err = %v", err)
	}
	// A change may have "; " in it too, but not before a key.
	key := regexp.MustCompile(`^[a-z][a-z-]*(\.[a-z-]+)?: `)
	var out []string
	for _, part := range strings.Split(text, "; ") {
		if len(out) > 0 && !key.MatchString(part) {
			out[len(out)-1] += "; " + part
			continue
		}
		out = append(out, part)
	}
	return out
}

// upgrade makes every change that Parse's error lists, as it says, and
// returns the config that gives.
func upgrade(t *testing.T, src string) string {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}
	root := doc.Content[0]
	for _, change := range changes(t, src) {
		key, do, _ := strings.Cut(change, ": ")
		parent, name := root, key
		if outer, inner, ok := strings.Cut(key, "."); ok {
			parent, name = mapValue(t, root, outer), inner
		}
		i := slices.IndexFunc(parent.Content, func(n *yaml.Node) bool { return n.Value == name })
		switch {
		case strings.HasPrefix(do, "remove it"):
			parent.Content = slices.Delete(parent.Content, i, i+2)
		case strings.HasPrefix(do, "rename it to "):
			to := strings.TrimPrefix(do, "rename it to ")
			parent.Content[i].Value = to[strings.LastIndex(to, ".")+1:]
		case key == "models.manager" && strings.HasPrefix(do, "add it"):
			model := *mapValue(t, parent, "reviewer")
			parent.Content = append(parent.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, &model)
		case strings.HasPrefix(do, "add ["):
			var list yaml.Node
			if err := yaml.Unmarshal([]byte(do[len("add "):strings.Index(do, "]")+1]), &list); err != nil {
				t.Fatalf("%s: %v", change, err)
			}
			parent.Content = append(parent.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, list.Content[0])
		default:
			t.Fatalf("no way to make the change %q", change)
		}
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// mapValue is the value of a key of a mapping.
func mapValue(t *testing.T, m *yaml.Node, key string) *yaml.Node {
	t.Helper()
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	t.Fatalf("no %s", key)
	return nil
}

func TestAlwaysProtectedIsAddedTo(t *testing.T) {
	cfg := mustParse(t, "gates: [x]\nmodels: { manager: m, worker: w }\nprotected: [Taskfile.yml]\n")
	got := cfg.ProtectedMatches([]string{".github/workflows/ci.yml", "Taskfile.yml", ".factory/reviewers/a.md", "main.go"})
	want := []string{".github/workflows/ci.yml", "Taskfile.yml", ".factory/reviewers/a.md"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ProtectedMatches = %q, want %q", got, want)
	}
}

// CheckProtectedEntry gives the verdicts and messages that Parse gives for
// each entry of protected, without the key that Parse puts in front.
func TestCheckProtectedEntry(t *testing.T) {
	for _, entry := range []string{"Taskfile.yml", ".factory/", "docs/*.md", "**/eslint.config.*", "./**/eslint.config.*", "**/Makefile"} {
		if err := CheckProtectedEntry(entry); err != nil {
			t.Errorf("CheckProtectedEntry(%q) = %v, want nil", entry, err)
		}
	}
	for _, tc := range []struct{ entry, want string }{
		{"[", "is not a valid pattern"},
		{"docs/*/", "glob ending in /"},
		{"**/[", "is not a valid pattern"},
		{"**/", "must be **/ and a file name"},
		{"**/a/b.js", "must be **/ and a file name"},
		{"./**/a/b.js", "must be **/ and a file name"},
		{"src/**/x.js", "has ** where only **/ at the start"},
		{"**", "has ** where only **/ at the start"},
		{"**/a**", "has ** where only **/ at the start"},
	} {
		err := CheckProtectedEntry(tc.entry)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.entry) {
			t.Errorf("CheckProtectedEntry(%q) = %v, want an error naming the entry and %q", tc.entry, err, tc.want)
		}
		if strings.HasPrefix(err.Error(), "protected:") {
			t.Errorf("CheckProtectedEntry(%q) = %v, which names the config's key: a plan's Gate files use it too", tc.entry, err)
		}
		if _, perr := Parse([]byte("gates: [x]\n" + modelsBlock + "protected: [" + yamlQuote(tc.entry) + "]\n")); perr == nil || perr.Error() != "protected: "+err.Error() {
			t.Errorf("Parse(%q) = %v, want the message protected: %v", tc.entry, perr, err)
		}
	}
}

func yamlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// A gate that the Gates section of a plan could not hold on one line, or one
// that checks nothing, is refused, with the gate's number.
func TestGatesMustBeOneLineAndNotEmpty(t *testing.T) {
	for name, tc := range map[string]struct{ gates, want string }{
		"line break":       {`[x, "a\nb"]`, "gates: 2 has a line break; put a multi-line command in a script"},
		"carriage return":  {`["a\rb"]`, "gates: 1 has a line break; put a multi-line command in a script"},
		"block scalar":     {"\n  - x\n  - |\n    go vet ./...\n    go test ./...\n", "gates: 2 has a line break; put a multi-line command in a script"},
		"empty":            {`[x, ""]`, "gates: 2 is empty"},
		"only whitespace":  {`["  \t", x]`, "gates: 1 is empty"},
		"empty after good": {`[x, y, " "]`, "gates: 3 is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte("gates: " + tc.gates + "\n" + modelsBlock))
			if err == nil || err.Error() != tc.want {
				t.Errorf("Parse = %v, want %q", err, tc.want)
			}
		})
	}
	cfg := mustParse(t, "gates: [\" lead\", \"echo `date`: a, b\"]\n"+modelsBlock)
	if want := []string{" lead", "echo `date`: a, b"}; !reflect.DeepEqual(cfg.Gates, want) {
		t.Errorf("Gates = %q, want %q", cfg.Gates, want)
	}
}
