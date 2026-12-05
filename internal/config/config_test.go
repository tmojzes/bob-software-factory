package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	example = `language: go
base: main
checks: [task build, task test, task lint, task vuln]
reviewers: [spec, concurrency, security, resource-safety]
models: { builder: premium, reviewer: premium-shell }
limits: { rounds: 2, step-timeout: 45m, step-tokens: 400000, step-turns: 200, job-tokens: 2000000 }
protected: [.factory.yml, .factory/, Taskfile.yml, .golangci.yml]
`
	// modelsBlock is the required models of a config that is about another
	// key.
	modelsBlock = "models: { builder: builder-model, reviewer: reviewer-model }\n"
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
	if l.Rounds != 2 || l.StepTimeout != 45*time.Minute || l.StepTokens != 400000 || l.StepTurns != 200 || l.JobTokens != 2000000 {
		t.Errorf("limits = %+v", l)
	}
	if cfg.Base != "main" {
		t.Errorf("base = %q", cfg.Base)
	}
	want := []string{"task build", "task test", "task lint", "task vuln"}
	if !reflect.DeepEqual(cfg.Checks, want) {
		t.Errorf("checks = %q", cfg.Checks)
	}
	if wantM := (Models{Builder: "premium", Reviewer: "premium-shell", SpecWriter: "premium-shell", Tester: "premium-shell"}); cfg.Models != wantM {
		t.Errorf("models = %+v, want %+v", cfg.Models, wantM)
	}
}

func TestParseDefaults(t *testing.T) {
	cfg := mustParse(t, "language: go\nchecks: [go test ./...]\n"+modelsBlock)
	if cfg.Base != "main" {
		t.Errorf("base = %q, want main", cfg.Base)
	}
	if want := []string{"spec", "concurrency", "security"}; !reflect.DeepEqual(cfg.Reviewers, want) {
		t.Errorf("reviewers = %q, want %q", cfg.Reviewers, want)
	}
	want := Limits{Rounds: 2, StepTimeout: 45 * time.Minute, StepTokens: 400000, StepTurns: 200, JobTokens: 2000000}
	if cfg.Limits != want {
		t.Errorf("limits = %+v, want %+v", cfg.Limits, want)
	}
	if wantP := []string{".factory.yml", ".factory/", "Taskfile.yml", ".golangci.yml"}; !reflect.DeepEqual(cfg.Protected, wantP) {
		t.Errorf("protected = %q, want %q", cfg.Protected, wantP)
	}
}

func TestAlwaysProtected(t *testing.T) {
	cfg := mustParse(t, "language: go\nchecks: [go test ./...]\n"+modelsBlock+"protected: [Makefile]\n")
	for _, p := range []string{".factory.yml", ".factory/reviewers/x.md", "Makefile"} {
		if len(cfg.ProtectedMatches([]string{p})) != 1 {
			t.Errorf("%q not protected", p)
		}
	}
}

func TestRoundsZeroIsKept(t *testing.T) {
	cfg := mustParse(t, "language: go\nchecks: [go test ./...]\n"+modelsBlock+"limits: {rounds: 0}\n")
	if cfg.Limits.Rounds != 0 {
		t.Errorf("rounds = %d, want 0", cfg.Limits.Rounds)
	}
}

func TestUnlimitedTokens(t *testing.T) {
	cfg := mustParse(t, "language: go\nchecks: [x]\n"+modelsBlock+"limits: {step-tokens: unlimited, job-tokens: unlimited}\n")
	if cfg.Limits.StepTokens != Unlimited || cfg.Limits.JobTokens != Unlimited {
		t.Errorf("limits = %+v, want both token budgets Unlimited", cfg.Limits)
	}
	if cfg.Limits.StepTurns != 200 || cfg.Limits.Rounds != 2 {
		t.Errorf("other limits changed: %+v", cfg.Limits)
	}
	cfg = mustParse(t, "language: go\nchecks: [x]\n"+modelsBlock+"limits: {step-tokens: 7000, job-tokens: unlimited}\n")
	if cfg.Limits.StepTokens != 7000 || cfg.Limits.JobTokens != Unlimited {
		t.Errorf("limits = %+v, want step-tokens 7000 and job-tokens Unlimited", cfg.Limits)
	}
}

func TestTokenLimits(t *testing.T) {
	cfg := mustParse(t, "language: go\nchecks: [x]\n"+modelsBlock)
	l := cfg.Limits
	if l.StepTokens != 400000 || l.JobTokens != 2000000 {
		t.Errorf("tokens = %d/%d, want 400000/2000000", l.StepTokens, l.JobTokens)
	}
	if l.Rounds != 2 || l.StepTurns != 200 || l.StepTimeout != 45*time.Minute {
		t.Errorf("other limits changed: %+v", l)
	}
	cfg = mustParse(t, "language: go\nchecks: [x]\n"+modelsBlock+"limits: {step-tokens: 1000, job-tokens: 5000}\n")
	if cfg.Limits.StepTokens != 1000 || cfg.Limits.JobTokens != 5000 {
		t.Errorf("limits = %+v, want step-tokens 1000 and job-tokens 5000", cfg.Limits)
	}
}

func TestOldCostKeysRejected(t *testing.T) {
	for key, replacement := range map[string]string{"step-cost": "step-tokens", "job-cost": "job-tokens"} {
		_, err := Parse([]byte("language: go\nchecks: [x]\n" + modelsBlock + "limits: {" + key + ": 5}\n"))
		if err == nil {
			t.Fatalf("%s: expected an error", key)
		}
		for _, want := range []string{"limits." + key, "Bobcoin", "limits." + replacement} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not name %q", key, err, want)
			}
		}
	}
}

func TestModelsRequired(t *testing.T) {
	for name, src := range map[string]string{
		"missing block":    "language: go\nchecks: [x]\n",
		"missing reviewer": "language: go\nchecks: [x]\nmodels: {builder: b}\n",
		"missing builder":  "language: go\nchecks: [x]\nmodels: {reviewer: r}\n",
		"empty builder":    "language: go\nchecks: [x]\nmodels: {builder: '', reviewer: r}\n",
	} {
		_, err := Parse([]byte(src))
		if err == nil || !strings.Contains(err.Error(), "models.builder") || !strings.Contains(err.Error(), "models.reviewer") {
			t.Errorf("%s: err = %v, want one naming models.builder and models.reviewer", name, err)
		}
	}
	cfg := mustParse(t, "language: go\nchecks: [x]\n"+modelsBlock)
	if want := (Models{Builder: "builder-model", Reviewer: "reviewer-model", SpecWriter: "reviewer-model", Tester: "reviewer-model"}); cfg.Models != want {
		t.Errorf("models = %+v, want %+v", cfg.Models, want)
	}
	cfg = mustParse(t, "language: go\nchecks: [x]\nmodels: {builder: b, reviewer: r, spec-writer: s, tester: t}\n")
	if want := (Models{Builder: "b", Reviewer: "r", SpecWriter: "s", Tester: "t"}); cfg.Models != want {
		t.Errorf("models = %+v, want %+v", cfg.Models, want)
	}
	for _, key := range []string{"spec-writer", "tester"} {
		_, err := Parse([]byte("language: go\nchecks: [x]\nmodels: {builder: b, reviewer: r, " + key + ": ''}\n"))
		if err == nil || !strings.Contains(err.Error(), "models."+key) {
			t.Errorf("%s: err = %v, want one naming models.%s", key, err, key)
		}
	}
}

func TestAutoPublish(t *testing.T) {
	for src, want := range map[string]bool{
		"language: go\nchecks: [x]\n" + modelsBlock:                           false,
		"language: go\nchecks: [x]\n" + modelsBlock + "auto-publish: true\n":  true,
		"language: go\nchecks: [x]\n" + modelsBlock + "auto-publish: false\n": false,
	} {
		if got := mustParse(t, src).AutoPublish; got != want {
			t.Errorf("auto-publish = %v, want %v", got, want)
		}
	}
}

func TestGatewayBlock(t *testing.T) {
	const base = "language: go\nchecks: [x]\n" + modelsBlock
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
		{"empty checks", "language: go\nchecks: []\n", "checks"},
		{"missing checks", "language: go\nbase: main\n", "checks"},
		{"empty input", "", "language"},
		{"unknown key", "language: go\nchecks: [x]\nbogus: 1\n", "bogus"},
		{"unknown limit", "language: go\nchecks: [x]\nlimits: {bogus: 1}\n", "bogus"},
		{"negative rounds", "language: go\nchecks: [x]\nlimits: {rounds: -1}\n", "limits.rounds"},
		{"negative job-tokens", "language: go\nchecks: [x]\nlimits: {job-tokens: -1}\n", "limits.job-tokens"},
		{"negative step-turns", "language: go\nchecks: [x]\nlimits: {step-turns: -1}\n", "limits.step-turns"},
		{"negative step-timeout", "language: go\nchecks: [x]\nlimits: {step-timeout: -1m}\n", "limits.step-timeout"},
		{"zero step-timeout", "language: go\nchecks: [x]\nlimits: {step-timeout: 0s}\n", "limits.step-timeout"},
		{"zero step-tokens", "language: go\nchecks: [x]\nlimits: {step-tokens: 0}\n", "limits.step-tokens"},
		{"fractional step-tokens", "language: go\nchecks: [x]\nlimits: {step-tokens: 7.5}\n", "limits.step-tokens"},
		{"inf job-tokens", "language: go\nchecks: [x]\nlimits: {job-tokens: .inf}\n", "limits.job-tokens"},
		{"zero job-tokens", "language: go\nchecks: [x]\nlimits: {job-tokens: 0}\n", "limits.job-tokens"},
		{"zero step-turns", "language: go\nchecks: [x]\nlimits: {step-turns: 0}\n", "limits.step-turns"},
		{"other word for step-tokens", "language: go\nchecks: [x]\nlimits: {step-tokens: infinite}\n", "limits.step-tokens"},
		{"capitalised unlimited", "language: go\nchecks: [x]\nlimits: {job-tokens: Unlimited}\n", "limits.job-tokens"},
		{"quoted number job-tokens", "language: go\nchecks: [x]\nlimits: {job-tokens: '20'}\n", "limits.job-tokens"},
		{"unlimited step-turns", "language: go\nchecks: [x]\nlimits: {step-turns: unlimited}\n", "unlimited"},
		{"bad duration", "language: go\nchecks: [x]\nlimits: {step-timeout: soon}\n", "limits.step-timeout"},
		{"bad reviewer", "language: go\nchecks: [x]\nreviewers: [Spec]\n", "reviewers"},
		{"empty reviewers", "language: go\nchecks: [x]\nreviewers: []\n", "reviewers"},
		{"bad protected glob", "language: go\nchecks: [x]\nprotected: ['[']\n", "protected"},
		{"trailing-slash glob", "language: go\nchecks: [x]\nprotected: ['docs/*/']\n", "protected"},
		{"bad any-depth glob", "language: go\nchecks: [x]\nprotected: ['**/[']\n", "protected"},
		{"empty any-depth name", "language: go\nchecks: [x]\nprotected: ['**/']\n", "protected"},
		{"any-depth path", "language: go\nchecks: [x]\nprotected: ['**/a/b.js']\n", "protected"},
		{"any-depth path after ./", "language: go\nchecks: [x]\nprotected: ['./**/a/b.js']\n", "protected"},
		{"empty any-depth name after ./", "language: go\nchecks: [x]\nprotected: ['./**/']\n", "protected"},
		{"** inside", "language: go\nchecks: [x]\nprotected: ['src/**/x.js']\n", "**/"},
		{"** alone", "language: go\nchecks: [x]\nprotected: ['**']\n", "**/"},
		{"** at the end", "language: go\nchecks: [x]\nprotected: ['a**']\n", "**/"},
		{"** in an any-depth name", "language: go\nchecks: [x]\nprotected: ['**/a**']\n", "**/"},
		{"** in an any-depth name after ./", "language: go\nchecks: [x]\nprotected: ['./**/**.js']\n", "**/"},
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
	want := []string{".factory.yml", ".factory/", "Taskfile.yml"}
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
	cfg := mustParse(t, "language: go\nchecks: [x]\n"+modelsBlock+"protected: [Taskfile.yml, 'docs/*.md', .factory/]\n")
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
	cfg := mustParse(t, "language: go\nchecks: [x]\n"+modelsBlock+"protected: ['**/eslint.config.*', '**/Makefile']\n")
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
	cfg := mustParse(t, "language: go\nchecks: [x]\n"+modelsBlock+"protected: ['./**/eslint.config.*']\n")
	if len(cfg.ProtectedMatches([]string{"src/eslint.config.js"})) != 1 {
		t.Errorf("./**/eslint.config.* does not protect src/eslint.config.js")
	}
}

// YAML reads an unquoted **/ as an alias, so the error says to quote it.
func TestUnquotedAnyDepthHint(t *testing.T) {
	for _, src := range []string{
		"language: go\nchecks: [x]\nprotected: [**/eslint.config.*]\n",
		"language: go\nchecks: [x]\nprotected: [.npmrc, **/eslint.config.*]\n",
		"language: go\nchecks: [x]\nprotected:\n  - .npmrc\n  - **/eslint.config.*\n",
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "quote") || !strings.Contains(err.Error(), "**/") {
			t.Errorf("%q: err = %v, want one saying to quote **/", src, err)
		}
	}
	if _, err := Parse([]byte("language: go\nchecks: [x\n")); err == nil || strings.Contains(err.Error(), "quote") {
		t.Errorf("err = %v, want one without a hint", err)
	}
}

func TestLanguageRequired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "factory.yml")
	for name, src := range map[string]string{
		"missing": "checks: [x]\n",
		"empty":   "language: ''\nchecks: [x]\n",
		"other":   "language: rust\nchecks: [x]\n",
		"case":    "language: Go\nchecks: [x]\n",
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "language: go") || !strings.Contains(err.Error(), "language: javascript") {
			t.Errorf("%s: Parse: err = %v, want one saying to add language: go or language: javascript", name, err)
		}
		if _, err := ParseFile(path, []byte(src)); err == nil || strings.Count(err.Error(), path) != 1 || !strings.Contains(err.Error(), "language") {
			t.Errorf("%s: ParseFile: err = %v, want one naming %s and the language", name, err, path)
		}
	}
	for _, language := range []string{Go, JavaScript} {
		cfg := mustParse(t, "language: "+language+"\nchecks: [x]\n"+modelsBlock)
		if cfg.Language != language {
			t.Errorf("language = %q, want %q", cfg.Language, language)
		}
	}
	if Go != "go" || JavaScript != "javascript" {
		t.Errorf("Go = %q, JavaScript = %q", Go, JavaScript)
	}
}

func TestDefaultProtectedPerLanguage(t *testing.T) {
	goList := []string{".factory.yml", ".factory/", "Taskfile.yml", ".golangci.yml"}
	jsList := []string{".factory.yml", ".factory/", ".npmrc", ".yarnrc", ".yarnrc.yml", ".yarn/releases/", ".yarn/plugins/",
		".pnpmfile.*", "pnpm-workspace.yaml",
		"**/eslint.config.*", "**/.eslintrc*", "**/.eslintignore", "**/vitest.config.*", "**/vitest.workspace.*",
		"**/vite.config.*", "**/jest.config.*", "**/.mocharc*", "node_modules/"}
	for language, want := range map[string][]string{Go: goList, JavaScript: jsList} {
		if got := DefaultProtected(language); !reflect.DeepEqual(got, want) {
			t.Errorf("DefaultProtected(%s) = %q, want %q", language, got, want)
		}
		cfg := mustParse(t, "language: "+language+"\nchecks: [x]\n"+modelsBlock)
		if !reflect.DeepEqual(cfg.Protected, want) {
			t.Errorf("%s: protected = %q, want %q", language, cfg.Protected, want)
		}
		// The list is a copy.
		cfg.Protected[0] = "changed"
		if DefaultProtected(language)[0] != ".factory.yml" {
			t.Errorf("%s: changing a config changed the default list", language)
		}
		cfg = mustParse(t, "language: "+language+"\nchecks: [x]\n"+modelsBlock+"protected: [Makefile]\n")
		if !reflect.DeepEqual(cfg.Protected, []string{"Makefile"}) {
			t.Errorf("%s: protected = %q, want only Makefile", language, cfg.Protected)
		}
	}
	cfg := mustParse(t, "language: javascript\nchecks: [x]\n"+modelsBlock)
	for _, name := range []string{"package.json", "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "src/index.js",
		"src/package.json", "sub/.npmrc", "eslint.config", "src/vitest.ts"} {
		if hits := cfg.ProtectedMatches([]string{name}); len(hits) != 0 {
			t.Errorf("%s is protected by default, and must not be", name)
		}
	}
	// Every extension, at any depth: a tool may prefer one that the job adds.
	for _, name := range []string{".npmrc", ".yarnrc.yml", "eslint.config.mjs", ".mocharc.jsonc", "vite.config.cjs",
		"vitest.config.ts", "vitest.config.mts", "vite.config.ts", "eslint.config.ts", "jest.config.ts",
		"src/.eslintrc.json", "src/.eslintrc", "lib/deep/eslint.config.js", "packages/a/vitest.workspace.ts",
		"test/.mocharc.yml", "web/vite.config.js", "a/jest.config.mjs",
		// What the install reads, which may run code even without scripts.
		".eslintignore", "src/.eslintignore", ".yarnrc", ".pnpmfile.cjs", ".pnpmfile.mjs", ".pnpmfile.js", "pnpm-workspace.yaml",
		".yarn/releases/yarn-4.1.0.cjs", ".yarn/plugins/@yarnpkg/plugin-x.cjs",
		// A committed tool, which pnpm and Yarn may keep at install.
		"node_modules/.bin/eslint", "node_modules/vitest/vitest.mjs", "node_modules"} {
		if hits := cfg.ProtectedMatches([]string{name}); len(hits) != 1 {
			t.Errorf("%s is not protected by default", name)
		}
	}
}

func TestKnownLanguages(t *testing.T) {
	for _, language := range []string{Go, JavaScript} {
		if !Known(language) || len(DefaultProtected(language)) == 0 {
			t.Errorf("%s is not known, or has no default protected list", language)
		}
	}
	for _, language := range []string{"", "Go", "rust", "go/", "../go"} {
		if Known(language) || DefaultProtected(language) != nil {
			t.Errorf("%q is known", language)
		}
		if _, err := Parse([]byte("language: '" + language + "'\nchecks: [x]\n")); err == nil {
			t.Errorf("language %q parses", language)
		}
	}
}
