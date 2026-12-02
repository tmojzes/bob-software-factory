package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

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
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(text), &doc); err != nil || doc.Content[0].Content[0].Value != "language" {
			t.Errorf("language is not the first key, %v:\n%s", err, text)
		}
		if lines := strings.SplitN(text, "\n", 3); !strings.HasPrefix(lines[0], "#") || lines[1] != "language: go" {
			t.Errorf("language is not right after the header:\n%s", text)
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
		// The install, then the linter, then the tests: code that the tests
		// run cannot change what the linter reads before it runs.
		{"npm, vitest, eslint", `{"devDependencies": {"vitest": "1", "eslint": "9"}}`, []string{"package-lock.json"},
			[]string{npmCI, "npx --no-install eslint .", "npx --no-install vitest run --allowOnly=false"}, ""},
		{"pnpm, jest", `{"devDependencies": {"jest": "29"}}`, []string{"pnpm-lock.yaml"},
			[]string{"pnpm install --frozen-lockfile --ignore-scripts", "npx --no-install jest --ci"}, ""},
		{"yarn 2+, mocha, eslint", `{"devDependencies": {"mocha": "10", "eslint": "8"}}`, []string{"yarn.lock", ".yarnrc.yml"},
			[]string{immut, "npx --no-install eslint .", "npx --no-install mocha --forbid-only"}, ""},
		{"yarn 2+ by packageManager", `{"packageManager": "yarn@4.1.0"}`, []string{"yarn.lock"},
			[]string{immut, "node --test"}, ""},
		{"yarn 1", `{"dependencies": {"mocha": "10"}}`, []string{"yarn.lock"},
			[]string{frozen, "npx --no-install mocha --forbid-only"}, ""},
		{"no lockfile, no runner", `{}`, nil,
			[]string{npmInstall, "node --test"}, "lockfile"},
		{"several lockfiles", `{}`, []string{"package-lock.json", "yarn.lock", "pnpm-lock.yaml"},
			[]string{"pnpm install --frozen-lockfile --ignore-scripts", "node --test"}, "pnpm-lock.yaml"},
		{"npm-shrinkwrap.json", `{}`, []string{"npm-shrinkwrap.json"},
			[]string{npmCI, "node --test"}, ""},
		{"npm-shrinkwrap.json comes last", `{}`, []string{"npm-shrinkwrap.json", "package-lock.json"},
			[]string{npmCI, "node --test"}, "package-lock.json, npm-shrinkwrap.json"},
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
			// No install runs a script, and init says what that means.
			if !strings.Contains(cfg.Checks[0], "--ignore-scripts") && !strings.Contains(cfg.Checks[0], "--mode=skip-build") {
				t.Errorf("install %q runs scripts", cfg.Checks[0])
			}
			contains(t, r.stdout, "npm rebuild <package>")
		})
	}
}

// A failed install leaves the node_modules there was, so the checks that need
// it would pass today and fail in every fresh checkout.
func TestInitJavaScriptFailingInstall(t *testing.T) {
	f := jsRepo(t, `{"devDependencies": {"vitest": "1", "eslint": "9"}}`)
	writeFile(t, filepath.Join(f.owner, "package-lock.json"), "")
	calls := f.tools()
	f.tool("npm", "exit 1")
	r := f.want(1, "init")
	if got := calls(); got != nil {
		t.Errorf("tried %q after the install failed", got)
	}
	text := readFile(t, filepath.Join(f.owner, initFile))
	for _, c := range []string{npmCI + "  # exit status 1", "npx --no-install eslint .  # not tried: needs the install",
		"npx --no-install vitest run --allowOnly=false  # not tried: needs the install"} {
		contains(t, text, "  # - "+c)
	}
	contains(t, r.stdout, "the install failed")
	if _, err := config.Parse([]byte(strings.Replace(text, "checks: []", "checks: [x]", 1))); err != nil {
		t.Errorf("%v\n%s", err, text)
	}

	// Without a runner, node --test needs the install too.
	f = jsRepo(t, `{}`)
	writeFile(t, filepath.Join(f.owner, "package-lock.json"), "")
	calls = f.tools()
	f.tool("npm", "exit 1")
	f.want(1, "init")
	if got := calls(); got != nil {
		t.Errorf("tried %q after the install failed", got)
	}
	contains(t, readFile(t, filepath.Join(f.owner, initFile)), "  # - node --test  # not tried: needs the install")
}

func TestInitJavaScriptFailingCheck(t *testing.T) {
	f := jsRepo(t, `{"devDependencies": {"eslint": "9"}}`)
	writeFile(t, filepath.Join(f.owner, "package-lock.json"), "")
	f.tools()
	f.tool("npx", `case "$*" in *eslint*) exit 1;; esac`)
	f.want(0, "init")
	text, cfg := f.read()
	if !slices.Equal(cfg.Checks, []string{npmCI, "node --test"}) {
		t.Errorf("checks = %q", cfg.Checks)
	}
	contains(t, text, "# - npx --no-install eslint .  # exit status 1")
}

func TestInitJavaScriptProtects(t *testing.T) {
	f := jsRepo(t, `{}`)
	existing := []string{"eslint.config.mjs", "vitest.config.js", "vitest.config.ts", "vite.config.ts", "eslint.config.ts", "src/.eslintrc.json"}
	for _, name := range existing {
		writeFile(t, filepath.Join(f.owner, name), "")
	}
	// Go's files are nothing to a JavaScript repo.
	writeFile(t, filepath.Join(f.owner, "Taskfile.yml"), "version: '3'\ntasks:\n  test: x\n")
	writeFile(t, filepath.Join(f.owner, ".golangci.yml"), "")
	calls := f.tools()
	f.want(0, "init")
	_, cfg := f.read()
	if !slices.Equal(cfg.Protected, config.DefaultProtected(config.JavaScript)) {
		t.Errorf("protected = %q", cfg.Protected)
	}
	for _, name := range append(existing, ".npmrc", ".yarnrc", ".eslintignore", ".pnpmfile.cjs", "pnpm-workspace.yaml", ".yarn/releases/yarn.cjs") {
		if len(cfg.ProtectedMatches([]string{name})) == 0 {
			t.Errorf("%s is not protected: %q", name, cfg.Protected)
		}
	}
	for _, name := range []string{"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml"} {
		if len(cfg.ProtectedMatches([]string{name})) != 0 {
			t.Errorf("%s is protected: %q", name, cfg.Protected)
		}
	}
	if got := calls(); slices.ContainsFunc(got, func(c string) bool { return strings.Contains(c, "task") }) {
		t.Errorf("tried %q", got)
	}
}

func TestInitWarnsConfigInPackageJSON(t *testing.T) {
	for key, file := range map[string]string{"jest": "jest.config.js", "mocha": ".mocharc.json", "eslintConfig": "eslint.config.js", "eslintIgnore": ".eslintignore"} {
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
	calls := f.tried("go", "")
	r := f.want(2, "init", "--language", "rust")
	contains(t, r.stderr, "rust", "usage: factory init [--local] [--language L]")
	for _, args := range [][]string{{"init", "--language", ""}, {"init", "--language="}, {"init", "--local", "--language="}} {
		r := f.want(2, args...)
		contains(t, r.stderr, "--language", "usage: factory init")
	}
	// Only init takes it.
	for _, args := range [][]string{{"status", "--language", "go"}, {"add", "--language", "go", "x"}, {"spec", "--language=go"}} {
		contains(t, f.want(2, args...).stderr, "usage: factory "+args[0])
	}
	if calls() != nil || exists(initFile) {
		t.Error("init ran")
	}
	f.want(0, "init", "--local", "--language", "go")
	cfg, err := config.Parse([]byte(readFile(t, filepath.Join(f.localDir(), config.LocalFile))))
	if err != nil || cfg.Language != config.Go {
		t.Errorf("local config: %+v, %v", cfg, err)
	}
}

// suggested is what init would try in a repo with these files.
func suggested(t *testing.T, files map[string]string) (commands, notes []string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	commands, notes, err := suggestJavaScript(dir)
	if err != nil {
		t.Fatal(err)
	}
	return commands, notes
}

const (
	yarn1Lock     = "# THIS IS AN AUTOGENERATED FILE. DO NOT EDIT THIS FILE DIRECTLY.\n# yarn lockfile v1\n\n\n"
	modernLock    = "# This file is generated by running \"yarn install\" inside your project.\n# Manual changes might be lost - proceed with caution!\n\n__metadata:\n  version: 8\n"
	frozen, immut = "yarn install --frozen-lockfile --ignore-scripts", "yarn install --immutable --mode=skip-build"
	npmCI         = "npm ci --ignore-scripts"
	npmInstall    = "npm install --ignore-scripts"
)

// packageManager decides, then the header of yarn.lock, then .yarnrc.yml.
func TestYarnVersion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"yarn@1 with a stray .yarnrc.yml", map[string]string{"package.json": `{"packageManager": "yarn@1.22.19"}`, "yarn.lock": modernLock, ".yarnrc.yml": ""}, frozen},
		{"yarn@4 with an old lockfile", map[string]string{"package.json": `{"packageManager": "yarn@4.1.0+sha512.abc"}`, "yarn.lock": yarn1Lock}, immut},
		{"modern lockfile", map[string]string{"package.json": `{}`, "yarn.lock": modernLock}, immut},
		{"v1 lockfile with .yarnrc.yml", map[string]string{"package.json": `{}`, "yarn.lock": yarn1Lock, ".yarnrc.yml": ""}, frozen},
		{"pnpm named, .yarnrc.yml", map[string]string{"package.json": `{"packageManager": "pnpm@9.0.0"}`, "yarn.lock": "", ".yarnrc.yml": ""}, immut},
		{".yarnrc.yml only", map[string]string{"package.json": `{}`, "yarn.lock": "", ".yarnrc.yml": ""}, immut},
		{"nothing", map[string]string{"package.json": `{}`, "yarn.lock": ""}, frozen},
		{"large lockfile", map[string]string{"package.json": `{}`, "yarn.lock": modernLock + strings.Repeat("\n", config.MaxFile)}, immut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if commands, _ := suggested(t, tc.files); commands[0] != tc.want {
				t.Errorf("install = %q, want %q", commands[0], tc.want)
			}
		})
	}
}

// Plug'n'Play makes no node_modules, which the checks expect.
func TestYarnPlugNPlay(t *testing.T) {
	const linker = "nodeLinker: node-modules"
	for _, tc := range []struct {
		name  string
		files map[string]string
		note  bool
	}{
		{"modern, no linker", map[string]string{"yarn.lock": modernLock, ".yarnrc.yml": "enableTelemetry: false\n"}, true},
		{"by packageManager, no .yarnrc.yml", map[string]string{"package.json": `{"packageManager": "yarn@4.1.0"}`, "yarn.lock": ""}, true},
		{"pnp linker", map[string]string{"yarn.lock": modernLock, ".yarnrc.yml": "nodeLinker: pnp\n"}, true},
		{"node-modules, but .pnp.cjs", map[string]string{"yarn.lock": modernLock, ".yarnrc.yml": linker + "\n", ".pnp.cjs": ""}, true},
		{"node-modules", map[string]string{"yarn.lock": modernLock, ".yarnrc.yml": linker + "\n"}, false},
		{"node-modules, quoted", map[string]string{"yarn.lock": modernLock, ".yarnrc.yml": `nodeLinker: "node-modules"` + "\n"}, false},
		{"yarn 1", map[string]string{"yarn.lock": yarn1Lock}, false},
		{"npm", map[string]string{"package-lock.json": "{}"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := tc.files["package.json"]; !ok {
				tc.files["package.json"] = `{}`
			}
			_, notes := suggested(t, tc.files)
			if got := slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, linker) && strings.Contains(n, ".yarnrc.yml") }); got != tc.note {
				t.Errorf("a note on the linker: %v, want %v: %q", got, tc.note, notes)
			}
		})
	}
	t.Run("init says it", func(t *testing.T) {
		f := jsRepo(t, `{}`)
		writeFile(t, filepath.Join(f.owner, "yarn.lock"), modernLock)
		f.tools()
		contains(t, f.want(0, "init").stdout, linker)
		if err := os.Remove(initFile); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(f.owner, ".yarnrc.yml"), linker+"\n")
		if r := f.want(0, "init"); strings.Contains(r.stdout, "nodeLinker") {
			t.Errorf("a note on the linker:\n%s", r.stdout)
		}
	})
}

func TestPackageJSONDecoding(t *testing.T) {
	for _, tc := range []struct {
		name, packageJSON string
		want              []string
		note              string
	}{
		{"BOM", "\ufeff" + `{"devDependencies": {"vitest": "1"}}`, []string{npmInstall, "npx --no-install vitest run --allowOnly=false"}, ""},
		{"keys are exact", `{"DevDependencies": {"vitest": "1"}, "Jest": {}, "PackageManager": "yarn@4.0.0"}`, []string{frozen, "node --test"}, ""},
		{"dependencies of the wrong type", `{"dependencies": [], "devDependencies": {"mocha": "1"}}`, []string{npmInstall, "npx --no-install mocha --forbid-only"}, "dependencies"},
		{"scripts of the wrong type", `{"scripts": []}`, []string{npmInstall, "node --test"}, "scripts"},
		{"packageManager of the wrong type", `{"packageManager": 4}`, []string{frozen, "node --test"}, "packageManager"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"package.json": tc.packageJSON}
			if tc.want[0] == frozen {
				files["yarn.lock"] = ""
			}
			commands, notes := suggested(t, files)
			if !slices.Equal(commands, tc.want) {
				t.Errorf("commands = %q, want %q", commands, tc.want)
			}
			for _, n := range notes {
				if tc.note == "" && !strings.Contains(n, "lockfile") && !strings.Contains(n, "scripts") {
					t.Errorf("note %q", n)
				}
			}
			if tc.note != "" && !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, tc.note) && strings.Contains(n, "ignored") }) {
				t.Errorf("no note that %s is ignored: %q", tc.note, notes)
			}
		})
	}
	for _, text := range []string{"{", "[]", `"x"`, ""} {
		dir := t.TempDir()
		path := filepath.Join(dir, "package.json")
		writeFile(t, path, text)
		if _, _, err := suggestJavaScript(dir); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("%q: err = %v, want one naming %s", text, err, path)
		}
	}
}

func TestInitInvalidPackageJSON(t *testing.T) {
	f := jsRepo(t, `{"devDependencies": `)
	calls := f.tools()
	oneLineWith(t, f.want(1, "init").stderr, filepath.Join(f.owner, "package.json"))
	if calls() != nil || exists(initFile) {
		t.Error("init went on")
	}
}

// node --test passes when it finds no tests, so init tells of the runner that
// package.json names for its tests. That script is read, never run.
func TestNodeTestFallback(t *testing.T) {
	for _, tc := range []struct {
		name, packageJSON, want string
	}{
		{"other runner", `{"scripts": {"test": "ava --verbose"}}`, "ava --verbose"},
		{"control characters", `{"scripts": {"test": "tap\u001b[31m test/"}}`, "tap[31m test/"},
		{"node --test", `{"scripts": {"test": " node --test "}}`, ""},
		{"no test script", `{"scripts": {"lint": "eslint ."}}`, ""},
		{"test of the wrong type", `{"scripts": {"test": 1}}`, ""},
		{"not a fallback", `{"devDependencies": {"vitest": "1"}, "scripts": {"test": "vitest"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, notes := suggested(t, map[string]string{"package.json": tc.packageJSON, "package-lock.json": ""})
			var said []string
			for _, n := range notes {
				if strings.Contains(n, "scripts.test") {
					said = append(said, n)
				}
			}
			if tc.want == "" {
				if said != nil {
					t.Errorf("notes %q", said)
				}
				return
			}
			if len(said) != 1 || !strings.Contains(said[0], tc.want) || !strings.Contains(said[0], "node --test") || strings.Contains(said[0], "\x1b") {
				t.Errorf("notes %q, want one naming %q and node --test", said, tc.want)
			}
		})
	}
	f := jsRepo(t, `{"scripts": {"test": "ava"}}`)
	calls := f.tools()
	contains(t, f.want(0, "init").stdout, "scripts.test", "ava")
	if got := calls(); slices.Contains(got, "npx ava") || slices.ContainsFunc(got, func(c string) bool { return strings.Contains(c, " test") && !strings.Contains(c, "--test") }) {
		t.Errorf("tried %q", got)
	}
}
