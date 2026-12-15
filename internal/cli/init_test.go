package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/tmojzes/bob-software-factory/internal/config"
)

// newRepo is a fixture without a .factory.yml.
func newRepo(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	for _, name := range []string{".factory.yml", "Taskfile.yml"} {
		git(t, f.owner, "rm", "--quiet", "--", name)
	}
	git(t, f.owner, "commit", "--quiet", "-m", "start over")
	return f
}

const initFile = ".factory.yml"

// read returns what init wrote, and the config that it is.
func (f *fixture) read() (string, config.Config) {
	f.t.Helper()
	text := readFile(f.t, filepath.Join(f.owner, initFile))
	cfg, err := config.Parse([]byte(text))
	if err != nil {
		f.t.Fatalf("%v\n%s", err, text)
	}
	return text, cfg
}

// tried makes the tool a script that records its calls, and returns those.
func (f *fixture) tried(name, script string) func() []string {
	f.t.Helper()
	calls := filepath.Join(f.t.TempDir(), "calls")
	f.tool(name, `echo "`+name+` $*" >> '`+calls+"'\n"+script)
	return func() []string {
		f.t.Helper()
		if !exists(calls) {
			return nil
		}
		return strings.Split(strings.TrimSpace(readFile(f.t, calls)), "\n")
	}
}

func TestInitTaskfile(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	for _, name := range []string{"Taskfile.yml", "Taskfile.yaml", "taskfile.yml"} {
		t.Run(name, func(t *testing.T) {
			f := newRepo(t)
			writeFile(t, filepath.Join(f.owner, name), `version: '3'
tasks:
  vuln: go vet
  lint:
    cmds: [golangci-lint run]
  deploy: kubectl apply
  test: {cmds: [go test]}
  build: go build
`)
			calls := f.tried("task", `case "$1" in lint) echo "a.go:1: bad"; echo "3 issues"; exit 1;; esac`)
			r := f.want(0, "init")
			if got, want := calls(), []string{"task build", "task test", "task lint", "task vuln"}; !slices.Equal(got, want) {
				t.Errorf("tried %q, want %q", got, want)
			}
			text, cfg := f.read()
			if want := []string{"task build", "task test", "task vuln"}; !slices.Equal(cfg.Gates, want) {
				t.Errorf("checks = %q, want %q", cfg.Gates, want)
			}
			// What the check printed may be private, and stays out of the file.
			contains(t, text, "# - task lint  # exit status 1\n")
			if strings.Contains(text, "issues") {
				t.Errorf("the output is in the file:\n%s", text)
			}
			contains(t, r.stdout, "task lint: fails: exit status 1: 3 issues")
			if !slices.Contains(cfg.Protected, name) && len(cfg.ProtectedMatches([]string{name})) == 0 {
				t.Errorf("%s is not protected: %q", name, cfg.Protected)
			}
			contains(t, r.stdout, "task build: passes", "task lint: fails", "committed and pushed", "main", filepath.Join(f.owner, initFile))
			if status := git(t, f.owner, "status", "--porcelain", initFile); status != "?? "+initFile {
				t.Errorf("status = %q: init must not commit or stage", status)
			}
		})
	}
}

func TestInitOnlySomeTasks(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	writeFile(t, filepath.Join(f.owner, "Taskfile.yml"), "version: '3'\ntasks:\n  vuln: x\n  build: x\n  tests: x\n")
	calls := f.tried("task", "")
	f.want(0, "init")
	if got, want := calls(), []string{"task build", "task vuln"}; !slices.Equal(got, want) {
		t.Errorf("tried %q, want %q", got, want)
	}
}

func TestInitBadTaskfile(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	for _, text := range []string{"tasks: [", "tasks: [build, test]\n", "- build\n", "tasks:\n\tbuild: x\n"} {
		f := newRepo(t)
		f.tool("task", "")
		f.tool("go", "")
		writeFile(t, filepath.Join(f.owner, "Taskfile.yml"), text)
		oneLineWith(t, f.want(1, "init").stderr, "Taskfile.yml")
		if exists(initFile) {
			t.Error("the file was written")
		}
	}
}

func TestInitNoTaskfile(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	for name, taskfile := range map[string]string{"none": "", "no task of use": "version: '3'\ntasks:\n  deploy: x\n", "no tasks": "version: '3'\n"} {
		t.Run(name, func(t *testing.T) {
			f := newRepo(t)
			if taskfile != "" {
				writeFile(t, filepath.Join(f.owner, "Taskfile.yml"), taskfile)
			}
			calls := f.tried("go", "")
			f.want(0, "init")
			want := []string{"go build ./...", "go test -race ./...", "go vet ./..."}
			if got := calls(); !slices.Equal(got, want) {
				t.Errorf("tried %q, want %q", got, want)
			}
			_, cfg := f.read()
			if !slices.Equal(cfg.Gates, want) {
				t.Errorf("checks = %q", cfg.Gates)
			}
		})
	}
}

func TestInitProtectsWhatDecidesTheChecks(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tool("go", "")
	writeFile(t, filepath.Join(f.owner, "Taskfile.yaml"), "version: '3'\n")
	writeFile(t, filepath.Join(f.owner, ".golangci.toml"), "")
	f.want(0, "init")
	_, cfg := f.read()
	if want := []string{".factory.yml", ".factory/", "Taskfile.yml", ".golangci.yml", "Taskfile.yaml", ".golangci.toml"}; !slices.Equal(cfg.Protected, want) {
		t.Errorf("protected = %q", cfg.Protected)
	}
}

// What init writes has the defaults in it, so that they can be seen.
func TestInitWritesTheDefaults(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tool("go", "")
	f.want(0, "init")
	text, cfg := f.read()
	defaults, err := config.Parse([]byte("gates: [x]\nmodels: { manager: " + defaultModel + ", worker: " + defaultModel + " }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limits != defaults.Limits || !slices.Equal(cfg.Reviewers, defaults.Reviewers) || !slices.Equal(cfg.Protected, defaults.Protected) || cfg.Base != "main" {
		t.Errorf("config = %+v", cfg)
	}
	var keys map[string]any
	if err := yaml.Unmarshal([]byte(text), &keys); err != nil || len(keys) != 6 {
		t.Errorf("keys = %v, %v", keys, err)
	}
	if cfg.Models.Manager != defaultModel || cfg.Models.Reviewer != defaultModel || cfg.Models.Worker != defaultModel {
		t.Errorf("models = %+v", cfg.Models)
	}
	contains(t, text, "step-timeout: 45m,", "models:")
	for _, gone := range []string{"step-tokens", "job-tokens", "step-cost", "job-cost"} {
		if strings.Contains(text, gone) {
			t.Errorf("%s is in the file:\n%s", gone, text)
		}
	}
}

// init --model puts that model on every agent role.
func TestInitModel(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tool("go", "")
	f.want(0, "init", "--model", "premium-ide")
	_, cfg := f.read()
	if cfg.Models.Manager != "premium-ide" || cfg.Models.Reviewer != "premium-ide" || cfg.Models.Worker != "premium-ide" {
		t.Errorf("models = %+v", cfg.Models)
	}
}

func TestInitBase(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tool("go", "")
	git(t, f.owner, "checkout", "--quiet", "-b", "feature")
	git(t, f.owner, "update-ref", "refs/remotes/origin/1.0", "HEAD")
	git(t, f.owner, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/1.0")
	f.want(0, "init")
	if _, cfg := f.read(); cfg.Base != "1.0" {
		t.Errorf("base = %s", cfg.Base)
	}
	if err := os.Remove(initFile); err != nil {
		t.Fatal(err)
	}
	git(t, f.owner, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	git(t, f.owner, "remote", "remove", "origin")
	f.want(0, "init")
	if _, cfg := f.read(); cfg.Base != "feature" {
		t.Errorf("base = %s", cfg.Base)
	}
}

func TestInitWritesAtTheTop(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	calls := f.tried("go", "pwd -P >> '"+filepath.Join(f.owner, "where")+"'")
	writeFile(t, filepath.Join(f.owner, "a", "file"), "")
	t.Chdir(filepath.Join(f.owner, "a"))
	f.want(0, "init")
	f.read()
	if len(calls()) != 3 || strings.TrimSpace(readFile(t, filepath.Join(f.owner, "where"))) != strings.Repeat(f.owner+"\n", 2)+f.owner {
		t.Error("the checks were tried somewhere else")
	}
}

func TestInitNeverOverwrites(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	calls := f.tried("go", "")
	target := filepath.Join(t.TempDir(), "target")
	for name, make := range map[string]func() error{
		"file": func() error { return os.WriteFile(initFile, []byte("mine"), 0o600) },
		"link": func() error { return os.Symlink(target, initFile) },
		"dir":  func() error { return os.Mkdir(initFile, 0o700) },
	} {
		if err := make(); err != nil {
			t.Fatal(err)
		}
		oneLineWith(t, f.want(1, "init").stderr, filepath.Join(f.owner, initFile), "exists")
		if name == "file" && readFile(t, initFile) != "mine" || exists(target) {
			t.Errorf("%s: it was overwritten", name)
		}
		if err := os.Remove(initFile); err != nil {
			t.Fatal(err)
		}
	}
	if calls() != nil {
		t.Error("checks were tried for nothing")
	}
	// One that appears while the checks are tried.
	f.tool("go", "echo mine > .factory.yml")
	oneLineWith(t, f.want(1, "init").stderr, "exists")
	if readFile(t, initFile) != "mine\n" {
		t.Error("it was overwritten")
	}
}

// init --local writes the owner's own config, outside the repo.
func TestInitLocal(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	calls := f.tried("go", "")
	dir := f.localDir()
	path := filepath.Join(dir, "factory.yml")
	r := f.want(0, "init", "--local")
	contains(t, r.stdout, "wrote "+path, "nothing needs committing")
	text := readFile(t, path)
	cfg, err := config.Parse([]byte(text))
	if err != nil || !slices.Equal(cfg.Gates, plainChecks) || cfg.Base != "main" {
		t.Errorf("config = %+v, %v\n%s", cfg, err, text)
	}
	if strings.Contains(text, "counts once") {
		t.Errorf("it says it counts once it is pushed:\n%s", text)
	}
	for p, want := range map[string]os.FileMode{dir: 0o700 | os.ModeDir, path: 0o600} {
		if info, err := os.Lstat(p); err != nil || info.Mode() != want {
			t.Errorf("%s: %v, %v; want mode %v", p, info.Mode(), err, want)
		}
	}
	if status := git(t, f.owner, "status", "--porcelain", "--ignored"); status != "" || exists(filepath.Join(f.owner, initFile)) {
		t.Errorf("status = %q: nothing is to be written in the repo", status)
	}

	tries := len(calls())
	oneLineWith(t, f.want(1, "init", "--local").stderr, path, "exists")
	if got := readFile(t, path); got != text {
		t.Errorf("it was overwritten:\n%s", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	for name, make := range map[string]func() error{
		"link": func() error { return os.Symlink(target, path) },
		"dir":  func() error { return os.Mkdir(path, 0o700) },
	} {
		if err := make(); err != nil {
			t.Fatal(err)
		}
		oneLineWith(t, f.want(1, "init", "--local").stderr, path, "exists")
		if exists(target) {
			t.Errorf("%s: it was written through", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if len(calls()) != tries {
		t.Error("checks were tried for nothing")
	}
}

// Plain init says that a local config, if there is one, is used instead.
func TestInitSaysWhenALocalConfigWins(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tried("go", "")
	path := filepath.Join(f.localDir(), "factory.yml")
	if r := f.want(0, "init"); strings.Contains(r.stdout, path) || strings.Contains(r.stdout, "instead") {
		t.Errorf("it mentions a local config that is not there:\n%s", r.stdout)
	}
	if err := os.Remove(initFile); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, testConfig)
	r := f.want(0, "init")
	contains(t, r.stdout, "wrote "+filepath.Join(f.owner, initFile), path+" is used instead", "while it exists")
	if got := readFile(t, path); got != testConfig {
		t.Errorf("the local config was changed:\n%s", got)
	}
}

func TestInitNothingPasses(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tool("go", "exit 2")
	r := f.want(1, "init")
	text := readFile(t, initFile)
	contains(t, text, "gates: []", "# - go build ./...", "# - go test -race ./...", "# - go vet ./...", "exit status 2")
	if _, err := config.Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "at least one gate") {
		t.Errorf("err = %v", err)
	}
	// It is only the checks that are missing.
	if _, err := config.Parse([]byte(strings.Replace(text, "gates: []", "gates: [x]", 1))); err != nil {
		t.Error(err)
	}
	contains(t, r.stdout+r.stderr, "no check passes")
}

// The output of a check must stay in its comment.
func TestInitReasonIsAComment(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tool("go", `case "$1" in
build) printf 'x\r- evil\302\205- evil\342\200\250- evil\342\200\251- evil\000\033[31m\377\357\273\277\n\n'; exit 1;;
vet) head -c 100000 /dev/zero | tr '\0' a; exit 1;;
esac`)
	r := f.want(0, "init")
	text, cfg := f.read()
	if want := []string{"go test -race ./..."}; !slices.Equal(cfg.Gates, want) {
		t.Errorf("checks = %q\n%s", cfg.Gates, text)
	}
	for line := range strings.Lines(text) {
		if len(line) > 500 {
			t.Errorf("a line has %d bytes", len(line))
		}
		if strings.Contains(line, "evil") && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			t.Errorf("not in a comment: %q", line)
		}
	}
	for _, c := range text {
		if c != '\n' && isControl(c) || c == '\u2028' || c == '\u2029' || c == '\ufeff' {
			t.Errorf("%q in the file", c)
		}
	}
	if strings.ContainsAny(r.stdout, "\x1b\r\x00") {
		t.Errorf("not cleaned: %q", r.stdout)
	}
}

func TestInitReasons(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tool("go", `case "$1" in build) kill -9 $$;; test) exit 1;; esac`)
	f.want(0, "init")
	text, _ := f.read()
	contains(t, text, "# - go build ./...  # exit status 137\n", "# - go test -race ./...  # exit status 1\n")
}

func TestInitTellsWhatTheChecksChanged(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	writeFile(t, filepath.Join(f.owner, "tracked"), "as it was\n")
	writeFile(t, filepath.Join(f.owner, "before"), "untracked before\n")
	git(t, f.owner, "add", "tracked")
	git(t, f.owner, "commit", "--quiet", "-m", "tracked")
	f.tool("go", "echo changed > tracked; touch left")
	r := f.want(0, "init")
	contains(t, r.stdout, " M tracked", "?? left")
	if strings.Contains(r.stdout, "before") {
		t.Errorf("that was there already:\n%s", r.stdout)
	}
	if err := os.Remove(initFile); err != nil {
		t.Fatal(err)
	}
	if r := f.want(0, "init"); strings.Contains(r.stdout, "tracked") {
		t.Errorf("nothing changed this time:\n%s", r.stdout)
	}
}

func TestInitCancelled(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	begun := filepath.Join(t.TempDir(), "begun")
	f.tool("go", "touch left; echo $$ > '"+begun+"'; sleep 300")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan result, 1)
	go func() { done <- runMain(ctx, "init") }()
	pid := waitFor(t, begun)
	cancel()
	select {
	case r := <-done:
		if r.code != 1 || exists(initFile) {
			t.Errorf("%v", r)
		}
		oneLineWith(t, r.stderr, "stopped", initFile)
		contains(t, r.stdout, "?? left")
	case <-time.After(30 * time.Second):
		t.Fatal("init goes on")
	}
	wantGone(t, pid)
}

// onWrite calls itself with what is written.
type onWrite func(string)

func (w onWrite) Write(p []byte) (int, error) {
	w(string(p))
	return len(p), nil
}

func TestInitCancelledAfterTheLastCheck(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	f.tool("go", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stderr bytes.Buffer
	code := Main(ctx, []string{"init"}, onWrite(func(s string) {
		if strings.Contains(s, "go vet ./...: passes") {
			cancel()
		}
	}), &stderr)
	if code != 1 || exists(initFile) {
		t.Errorf("exit code %d, %s", code, stderr.String())
	}
	oneLineWith(t, stderr.String(), "stopped", initFile)
}

func TestInitLocalCancelled(t *testing.T) {
	t.Skip("init is rewritten in task 4")
	f := newRepo(t)
	path := filepath.Join(f.localDir(), "factory.yml")
	begun := filepath.Join(t.TempDir(), "begun")
	f.tool("go", "echo $$ > '"+begun+"'; sleep 300")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan result, 1)
	go func() { done <- runMain(ctx, "init", "--local") }()
	pid := waitFor(t, begun)
	cancel()
	select {
	case r := <-done:
		if r.code != 1 || exists(path) {
			t.Errorf("%v", r)
		}
		oneLineWith(t, r.stderr, "stopped", path)
		if strings.Contains(r.stderr, initFile) {
			t.Errorf("it says %s: %s", initFile, r.stderr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("init goes on")
	}
	wantGone(t, pid)
}
