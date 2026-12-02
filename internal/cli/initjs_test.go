package cli

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/config"
)

// jsRepo is a fixture without .factory.yml or go.mod, and with this package.json.
func jsRepo(t *testing.T, packageJSON string) *fixture {
	t.Helper()
	f := newRepo(t)
	git(t, f.owner, "rm", "--quiet", "--", "go.mod")
	writeFile(t, filepath.Join(f.owner, "package.json"), packageJSON)
	return f
}

// tools makes npm, npx, pnpm, yarn and node record their calls, and pass.
func (f *fixture) tools() func() []string {
	f.t.Helper()
	calls := filepath.Join(f.t.TempDir(), "calls")
	for _, name := range []string{"npm", "npx", "pnpm", "yarn", "node"} {
		f.tool(name, `echo "`+name+` $*" >> '`+calls+"'\n")
	}
	return func() []string {
		f.t.Helper()
		if !exists(calls) {
			return nil
		}
		return strings.Split(strings.TrimSpace(readFile(f.t, calls)), "\n")
	}
}

func TestDetectLanguage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  string
	}{
		{"go", []string{"go.mod"}, config.Go},
		{"javascript", []string{"package.json"}, config.JavaScript},
		{"both", []string{"go.mod", "package.json"}, ""},
		{"neither", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tc.files {
				writeFile(t, filepath.Join(dir, name), "{}\n")
			}
			got, err := detectLanguage(dir)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "--language") {
					t.Fatalf("detectLanguage = %q, %v; want an error naming --language", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("detectLanguage = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestInitWritesLanguage(t *testing.T) {
	t.Run("go", func(t *testing.T) {
		f := newRepo(t)
		f.tried("go", "")
		f.want(0, "init")
		text, cfg := f.read()
		if cfg.Language != config.Go || !strings.Contains(text, "language: go\n") {
			t.Errorf("language = %q\n%s", cfg.Language, text)
		}
	})
	t.Run("mixed repo needs the flag", func(t *testing.T) {
		f := newRepo(t)
		writeFile(t, filepath.Join(f.owner, "package.json"), "{}\n")
		r := f.want(1, "init")
		contains(t, r.stderr, "--language")
		if exists(filepath.Join(f.owner, initFile)) {
			t.Error("a file was written")
		}
		f.tools()
		f.want(0, "init", "--language", "javascript")
		if _, cfg := f.read(); cfg.Language != config.JavaScript {
			t.Errorf("language = %q", cfg.Language)
		}
	})
}

func TestInitJavaScriptChecks(t *testing.T) {
	for _, tc := range []struct {
		name, packageJSON string
		files             []string
		want              []string
		say               string
	}{
		{"npm, vitest, eslint", `{"devDependencies": {"vitest": "1", "eslint": "9"}}`, []string{"package-lock.json"},
			[]string{"npm ci", "npx --no-install vitest run", "npx --no-install eslint ."}, ""},
		{"pnpm, jest", `{"devDependencies": {"jest": "29"}}`, []string{"pnpm-lock.yaml"},
			[]string{"pnpm install --frozen-lockfile", "npx --no-install jest --ci"}, ""},
		{"yarn 2+, mocha", `{"devDependencies": {"mocha": "10"}}`, []string{"yarn.lock", ".yarnrc.yml"},
			[]string{"yarn install --immutable", "npx --no-install mocha"}, ""},
		{"yarn 2+ by packageManager", `{"packageManager": "yarn@4.1.0"}`, []string{"yarn.lock"},
			[]string{"yarn install --immutable", "node --test"}, ""},
		{"yarn 1", `{"dependencies": {"mocha": "10"}}`, []string{"yarn.lock"},
			[]string{"yarn install --frozen-lockfile", "npx --no-install mocha"}, ""},
		{"no lockfile, no runner", `{}`, nil,
			[]string{"npm install", "node --test"}, "lockfile"},
		{"several lockfiles", `{}`, []string{"package-lock.json", "yarn.lock", "pnpm-lock.yaml"},
			[]string{"pnpm install --frozen-lockfile", "node --test"}, "pnpm-lock.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := jsRepo(t, tc.packageJSON)
			for _, name := range tc.files {
				writeFile(t, filepath.Join(f.owner, name), "")
			}
			calls := f.tools()
			r := f.want(0, "init")
			if got := calls(); !slices.Equal(got, tc.want) {
				t.Errorf("tried %q, want %q", got, tc.want)
			}
			text, cfg := f.read()
			if cfg.Language != config.JavaScript || !slices.Equal(cfg.Checks, tc.want) {
				t.Errorf("language %q, checks %q\n%s", cfg.Language, cfg.Checks, text)
			}
			for _, c := range cfg.Checks {
				if strings.Contains(c, " run ") && !strings.Contains(c, "vitest run") || strings.HasSuffix(c, " test") {
					t.Errorf("check %q uses a package.json script", c)
				}
			}
			if tc.say != "" {
				contains(t, r.stdout, tc.say)
			}
		})
	}
}

func TestInitJavaScriptFailingCheck(t *testing.T) {
	f := jsRepo(t, `{"devDependencies": {"eslint": "9"}}`)
	writeFile(t, filepath.Join(f.owner, "package-lock.json"), "")
	f.tools()
	f.tool("npx", `case "$*" in *eslint*) exit 1;; esac`)
	f.want(0, "init")
	text, cfg := f.read()
	if !slices.Equal(cfg.Checks, []string{"npm ci", "node --test"}) {
		t.Errorf("checks = %q", cfg.Checks)
	}
	contains(t, text, "# - npx --no-install eslint .  # exit status 1")
}

func TestInitJavaScriptProtects(t *testing.T) {
	f := jsRepo(t, `{}`)
	writeFile(t, filepath.Join(f.owner, "eslint.config.mjs"), "")
	writeFile(t, filepath.Join(f.owner, "vitest.config.js"), "")
	f.tools()
	f.want(0, "init")
	_, cfg := f.read()
	for _, name := range []string{"eslint.config.mjs", "vitest.config.js", ".npmrc"} {
		if len(cfg.ProtectedMatches([]string{name})) == 0 {
			t.Errorf("%s is not protected: %q", name, cfg.Protected)
		}
	}
	for _, name := range []string{"package.json", "package-lock.json", "yarn.lock", "pnpm-lock.yaml"} {
		if len(cfg.ProtectedMatches([]string{name})) != 0 {
			t.Errorf("%s is protected: %q", name, cfg.Protected)
		}
	}
}

func TestInitWarnsConfigInPackageJSON(t *testing.T) {
	for key, file := range map[string]string{"jest": "jest.config.js", "mocha": ".mocharc.json", "eslintConfig": "eslint.config.js"} {
		t.Run(key, func(t *testing.T) {
			f := jsRepo(t, `{"`+key+`": {}}`)
			f.tools()
			r := f.want(0, "init")
			if !slices.ContainsFunc(strings.Split(r.stdout, "\n"), func(l string) bool {
				return strings.Contains(l, key) && strings.Contains(l, file)
			}) {
				t.Errorf("no line names %s and %s:\n%s", key, file, r.stdout)
			}
		})
	}
}

func TestInitLanguageFlag(t *testing.T) {
	f := newRepo(t)
	r := f.want(2, "init", "--language", "rust")
	contains(t, r.stderr, "rust")
	f.tried("go", "")
	f.want(0, "init", "--local", "--language", "go")
	cfg, err := config.Parse([]byte(readFile(t, filepath.Join(f.localDir(), config.LocalFile))))
	if err != nil || cfg.Language != config.Go {
		t.Errorf("local config: %+v, %v", cfg, err)
	}
}
