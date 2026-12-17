package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/fakegw"
)

// newRepo is a fixture without a .factory.yml, with the key set.
func newRepo(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	for _, name := range []string{".factory.yml", "Taskfile.yml"} {
		git(t, f.owner, "rm", "--quiet", "--", name)
	}
	git(t, f.owner, "commit", "--quiet", "-m", "start over")
	t.Setenv("BOB_API_KEY", testKey)
	return f
}

const initFile = ".factory.yml"

// taskGates is a reply that proposes two gates from the Taskfile, and
// protects it.
const taskGates = "I read the Taskfile.\n\n```json\n" +
	`{"gates":[{"command":"task lint","source":"Taskfile.yml"},{"command":"task test","source":"Taskfile.yml"}],"protected":[{"path":"Taskfile.yml","why":"defines the gates"}]}` +
	"\n```\n"

// finder makes the fake gateway answer the gate finder with these replies, in
// order.
func (f *fixture) finder(replies ...string) {
	f.t.Helper()
	answers := make([]answer, len(replies))
	for i, r := range replies {
		answers[i] = answer{Final: r}
	}
	f.rules(rule{Match: "ROLE: gate-finder", Responses: answers})
}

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

func TestInitWritesProposedGates(t *testing.T) {
	f := newRepo(t)
	f.finder(taskGates)
	r := f.want(0, "init", "--profile", "litellm")
	contains(t, r.stdout, "wrote "+filepath.Join(f.owner, initFile), "not run")
	text, cfg := f.read()
	contains(t, text, "gates:\n  # from Taskfile.yml\n  - task lint\n  # from Taskfile.yml\n  - task test\n",
		"protected: [Taskfile.yml]\n", "models: { manager: premium-shell, worker: premium-shell }\n",
		"gateway: { profile: litellm }\n", "limits: { tasks: 3, workers: 4, ", "step-timeout: 45m,")
	if !slices.Equal(cfg.Gates, []string{"task lint", "task test"}) || !slices.Equal(cfg.Protected, []string{"Taskfile.yml"}) || cfg.Base != "main" {
		t.Errorf("config = %+v", cfg)
	}
	if cfg.Models.Manager != defaultModel || cfg.Models.Worker != defaultModel || cfg.Models.Reviewer != defaultModel || cfg.Gateway.Profile != "litellm" {
		t.Errorf("config = %+v", cfg)
	}
	defaults, err := initDefaults("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limits != defaults.Limits || !slices.Equal(cfg.Reviewers, defaults.Reviewers) {
		t.Errorf("config = %+v", cfg)
	}
	var keys map[string]any
	if err := yaml.Unmarshal([]byte(text), &keys); err != nil || len(keys) != 7 {
		t.Errorf("keys = %v, %v", keys, err)
	}
	for _, gone := range []string{"language", "checks", "tokens", "cost"} {
		if strings.Contains(text, gone) {
			t.Errorf("%s is in the file:\n%s", gone, text)
		}
	}
	calls := f.gw.Calls()
	if len(calls) != 1 || calls[0].Model != defaultModel || !strings.HasPrefix(calls[0].User, "ROLE: gate-finder\n") {
		t.Errorf("calls = %+v", calls)
	}
}

// The gates are proposed, and never run; and the model cannot run them.
func TestInitRunsNoGate(t *testing.T) {
	f := newRepo(t)
	reply := `{"gates":[{"command":"touch ran-it","source":"README.md"}]}`
	f.rules(rule{Match: "ROLE: gate-finder", Responses: []answer{{Sh: "touch ran-it", Final: reply}}})
	f.want(0, "init", "--profile", "litellm")
	if _, cfg := f.read(); !slices.Equal(cfg.Gates, []string{"touch ran-it"}) {
		t.Errorf("gates = %q", cfg.Gates)
	}
	if exists(filepath.Join(f.owner, "ran-it")) {
		t.Error("a gate was run")
	}
	if status := git(t, f.owner, "status", "--porcelain"); status != "?? .factory.yml" {
		t.Errorf("status = %q", status)
	}
}

func TestInitRetriesBadReply(t *testing.T) {
	f := newRepo(t)
	f.finder("sorry", taskGates)
	f.want(0, "init", "--profile", "litellm")
	if _, cfg := f.read(); !slices.Equal(cfg.Gates, []string{"task lint", "task test"}) {
		t.Errorf("gates = %q", cfg.Gates)
	}
	calls := f.gw.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls", len(calls))
	}
	contains(t, calls[1].User, "ROLE: gate-finder", "no JSON object")
	if strings.Contains(calls[0].User, "no JSON object") {
		t.Errorf("the first prompt has a parse error:\n%s", calls[0].User)
	}
}

// Two replies that are not proposals give the template, as no gates do.
func TestInitTwoBadReplies(t *testing.T) {
	f := newRepo(t)
	f.finder("sorry")
	r := f.want(1, "init", "--profile", "litellm")
	if n := len(f.gw.Calls()); n != 2 {
		t.Errorf("%d calls", n)
	}
	text := readFile(t, initFile)
	contains(t, text, "gates: []\n", "# No gates were found.")
	oneLineWith(t, r.stderr, "the model's reply could not be read: the reply has no JSON object", ". No gates were found. The list in "+filepath.Join(f.owner, initFile)+" is empty, and `factory run` would refuse it: add at least one")
	if strings.Count(r.stderr, " so ") != 0 {
		t.Errorf("stderr = %q", r.stderr)
	}
}

func TestInitNoGatesFound(t *testing.T) {
	f := newRepo(t)
	f.finder(`{"gates":[]}`)
	r := f.want(1, "init", "--profile", "litellm")
	if n := len(f.gw.Calls()); n != 1 {
		t.Errorf("%d calls: an empty list is an answer", n)
	}
	text := readFile(t, initFile)
	contains(t, text, "gates: []\n", "# No gates were found. Add at least one: a command that exits 0 when the repo is healthy.\n")
	if _, err := config.Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "at least one gate") {
		t.Errorf("err = %v", err)
	}
	contains(t, r.stdout, "wrote "+filepath.Join(f.owner, initFile))
	oneLineWith(t, r.stderr, "no gates were found. The list in "+filepath.Join(f.owner, initFile)+" is empty, and `factory run` would refuse it: add at least one")
}

func TestInitNeverOverwrites(t *testing.T) {
	f := newRepo(t)
	f.finder(taskGates)
	target := filepath.Join(t.TempDir(), "target")
	for name, make := range map[string]func() error{
		"file": func() error { return os.WriteFile(initFile, []byte("mine"), 0o600) },
		"link": func() error { return os.Symlink(target, initFile) },
		"dir":  func() error { return os.Mkdir(initFile, 0o700) },
	} {
		if err := make(); err != nil {
			t.Fatal(err)
		}
		oneLineWith(t, f.want(1, "init", "--profile", "litellm").stderr, filepath.Join(f.owner, initFile), "exists")
		if name == "file" && readFile(t, initFile) != "mine" || exists(target) {
			t.Errorf("%s: it was overwritten", name)
		}
		if err := os.Remove(initFile); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.gw.Calls()); n != 0 {
		t.Errorf("%d gateway calls for nothing", n)
	}
	// One that appears while the model reads the repo.
	f.rules(rule{Match: "ROLE: gate-finder", Responses: []answer{{Final: taskGates, Delay: time.Second}}})
	done := make(chan result, 1)
	go func() { done <- runMain(t.Context(), "init", "--profile", "litellm") }()
	for len(f.gw.Calls()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	writeFile(t, filepath.Join(f.owner, initFile), "mine\n")
	r := <-done
	if r.code != 1 {
		t.Fatalf("%v", r)
	}
	oneLineWith(t, r.stderr, "exists")
	if readFile(t, initFile) != "mine\n" {
		t.Error("it was overwritten")
	}
}

func TestInitNeedsKey(t *testing.T) {
	f := newRepo(t)
	f.finder(taskGates)
	_ = os.Unsetenv("BOB_API_KEY")
	r := f.want(3, "init", "--profile", "litellm")
	oneLineWith(t, r.stderr, "BOB_API_KEY", "`factory init`")
	if n := len(f.gw.Calls()); n != 0 || exists(initFile) {
		t.Errorf("%d gateway calls, or a file written", n)
	}
}

// init --model puts that model on every agent role, and asks it.
func TestInitModel(t *testing.T) {
	f := newRepo(t)
	f.finder(taskGates)
	f.want(0, "init", "--profile", "litellm", "--model", "premium-ide")
	_, cfg := f.read()
	if cfg.Models.Manager != "premium-ide" || cfg.Models.Reviewer != "premium-ide" || cfg.Models.Worker != "premium-ide" {
		t.Errorf("models = %+v", cfg.Models)
	}
	if calls := f.gw.Calls(); len(calls) != 1 || calls[0].Model != "premium-ide" {
		t.Errorf("calls = %+v", calls)
	}
}

func TestInitBase(t *testing.T) {
	f := newRepo(t)
	f.finder(taskGates)
	git(t, f.owner, "checkout", "--quiet", "-b", "feature")
	git(t, f.owner, "update-ref", "refs/remotes/origin/1.0", "HEAD")
	git(t, f.owner, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/1.0")
	f.want(0, "init", "--profile", "litellm")
	if _, cfg := f.read(); cfg.Base != "1.0" {
		t.Errorf("base = %s", cfg.Base)
	}
	if err := os.Remove(initFile); err != nil {
		t.Fatal(err)
	}
	git(t, f.owner, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	git(t, f.owner, "remote", "remove", "origin")
	f.want(0, "init", "--profile", "litellm")
	if _, cfg := f.read(); cfg.Base != "feature" {
		t.Errorf("base = %s", cfg.Base)
	}
}

// The base the model names is used if origin has that branch, as far as the
// repo knows, and otherwise is not, which init says.
func TestInitProposedBase(t *testing.T) {
	f := newRepo(t)
	for _, name := range []string{"develop", "a..b", "-x"} {
		f.finder(`{"base":` + strconv.Quote(name) + `,"gates":[{"command":"make test","source":"CONTRIBUTING.md"}]}`)
		r := f.want(0, "init", "--profile", "litellm")
		contains(t, r.stdout, "\nThe model proposed the base "+strconv.Quote(name)+", which is not used: origin has no branch of that name", "pushed to main")
		if _, cfg := f.read(); cfg.Base != "main" {
			t.Errorf("%s: base = %s", name, cfg.Base)
		}
		if err := os.Remove(initFile); err != nil {
			t.Fatal(err)
		}
	}
	git(t, f.owner, "update-ref", "refs/remotes/origin/develop", "HEAD")
	f.finder(`{"base":"develop","gates":[{"command":"make test","source":"CONTRIBUTING.md"}]}`)
	r := f.want(0, "init", "--profile", "litellm")
	contains(t, r.stdout, "pushed to develop", "origin/develop")
	if strings.Contains(r.stdout, "not used") {
		t.Errorf("stdout:\n%s", r.stdout)
	}
	if _, cfg := f.read(); cfg.Base != "develop" {
		t.Errorf("base = %s", cfg.Base)
	}
}

// The model reads the files committed at HEAD, in a copy of them: not the
// owner's working tree, nor its .git, nor files that are not committed. The
// copy changes nothing of the owner's repo.
func TestInitReadsTheCommittedFiles(t *testing.T) {
	f := newRepo(t)
	const marker = "SECRET-7f3a9c"
	f.upstream(map[string]string{".gitignore": "ignored.log\n"})
	writeFile(t, filepath.Join(f.owner, ".env"), "TOKEN="+marker+"\n")
	writeFile(t, filepath.Join(f.owner, "ignored.log"), marker+"\n")
	writeFile(t, filepath.Join(f.owner, "go.mod"), "module example.com/"+marker+"\n")
	git(t, f.owner, "config", "remote.origin.pushurl", "https://user:"+marker+"@git.example.com/team/repo.git")
	git(t, f.owner, "worktree", "add", "--quiet", "--detach", filepath.Join(filepath.Dir(f.owner), "other"))
	reads := []fakegw.ToolCall{}
	for i, path := range []string{".env", "ignored.log", ".git/config", ".git", "go.mod"} {
		reads = append(reads, fakegw.ToolCall{ID: fmt.Sprintf("call_%d", i), Name: "read_file", Arguments: `{"path":"` + path + `"}`})
	}
	reads = append(reads,
		fakegw.ToolCall{ID: "call_grep", Name: "grep", Arguments: `{"pattern":"` + marker + `","path":""}`},
		fakegw.ToolCall{ID: "call_glob", Name: "glob", Arguments: `{"pattern":"**/*"}`})
	f.gw.Script(fakegw.Rule{Match: "ROLE: gate-finder", Responses: []fakegw.Response{{ToolCalls: reads}, {Final: taskGates}}})
	state := func() string {
		return git(t, f.owner, "status", "--porcelain", "--ignored") + "\n" + git(t, f.owner, "worktree", "list", "--porcelain") +
			"\n" + git(t, f.owner, "for-each-ref") + "\n" + git(t, f.owner, "config", "--list", "--local")
	}
	before := state()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	f.want(0, "init", "--profile", "litellm")
	f.read()
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("left in the temporary directory: %v, %v", left, err)
	}
	calls := f.gw.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls", len(calls))
	}
	var results []string
	for _, m := range calls[1].Messages {
		if m.Role == "tool" {
			results = append(results, m.Content)
			if strings.Contains(m.Content, marker) {
				t.Errorf("the model read %s: %s", marker, m.Content)
			}
		}
	}
	if len(results) != len(reads) || !strings.Contains(strings.Join(results, "\n"), "module example.com/repo") {
		t.Errorf("the model did not read the committed go.mod: %q", results)
	}
	if after := state(); after != strings.Replace(before, "!! ignored.log", "?? .factory.yml\n!! ignored.log", 1) {
		t.Errorf("the owner's repo changed:\n%s\nwas\n%s", after, before)
	}
}

// init writes at the top of the repo, and the model reads from there.
func TestInitWritesAtTheTop(t *testing.T) {
	f := newRepo(t)
	f.gw.Script(fakegw.Rule{Match: "ROLE: gate-finder", Responses: []fakegw.Response{
		{ToolCalls: []fakegw.ToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":"go.mod"}`}}},
		{Final: taskGates},
	}})
	writeFile(t, filepath.Join(f.owner, "a", "file"), "")
	t.Chdir(filepath.Join(f.owner, "a"))
	f.want(0, "init", "--profile", "litellm")
	f.read()
	if exists(filepath.Join(f.owner, "a", initFile)) {
		t.Error("it was written in the directory")
	}
	calls := f.gw.Calls()
	if len(calls) != 2 || !slices.ContainsFunc(calls[1].Messages, func(m fakegw.Message) bool {
		return m.Role == "tool" && strings.Contains(m.Content, "module example.com/repo")
	}) {
		t.Errorf("the model did not read the top of the repo: %+v", calls)
	}
}

// init --local writes the owner's own config, outside the repo.
func TestInitLocal(t *testing.T) {
	f := newRepo(t)
	f.finder(taskGates)
	dir := f.localDir()
	path := filepath.Join(dir, "factory.yml")
	r := f.want(0, "init", "--local", "--profile", "litellm")
	contains(t, r.stdout, "wrote "+path, "nothing needs committing")
	text := readFile(t, path)
	cfg, err := config.Parse([]byte(text))
	if err != nil || !slices.Equal(cfg.Gates, []string{"task lint", "task test"}) || cfg.Base != "main" {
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

	f.finder(taskGates)
	oneLineWith(t, f.want(1, "init", "--local", "--profile", "litellm").stderr, path, "exists")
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
		oneLineWith(t, f.want(1, "init", "--local", "--profile", "litellm").stderr, path, "exists")
		if exists(target) {
			t.Errorf("%s: it was written through", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.gw.Calls()); n != 0 {
		t.Errorf("%d gateway calls for nothing", n)
	}
}

// Plain init says that a local config, if there is one, is used instead.
func TestInitSaysWhenALocalConfigWins(t *testing.T) {
	f := newRepo(t)
	f.finder(taskGates)
	path := filepath.Join(f.localDir(), "factory.yml")
	if r := f.want(0, "init", "--profile", "litellm"); strings.Contains(r.stdout, path) || strings.Contains(r.stdout, "instead") {
		t.Errorf("it mentions a local config that is not there:\n%s", r.stdout)
	}
	if err := os.Remove(initFile); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, testConfig)
	r := f.want(0, "init", "--profile", "litellm")
	contains(t, r.stdout, "wrote "+filepath.Join(f.owner, initFile), path+" is used instead", "while it exists")
	if got := readFile(t, path); got != testConfig {
		t.Errorf("the local config was changed:\n%s", got)
	}
}

func TestInitLocalCancelled(t *testing.T) {
	for name, local := range map[string]bool{"repo": false, "local": true} {
		t.Run(name, func(t *testing.T) {
			f := newRepo(t)
			path, args := filepath.Join(f.owner, initFile), []string{"init", "--profile", "litellm"}
			if local {
				path, args = filepath.Join(f.localDir(), "factory.yml"), append(args, "--local")
			}
			f.rules(rule{Match: "ROLE: gate-finder", Responses: []answer{{Final: taskGates, Delay: 5 * time.Minute}}})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan result, 1)
			go func() { done <- runMain(ctx, args...) }()
			for len(f.gw.Calls()) == 0 {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			select {
			case r := <-done:
				if r.code != 1 || exists(path) {
					t.Errorf("%v", r)
				}
				if local {
					oneLineWith(t, r.stderr, "stopped: no local config was written to "+path)
					if strings.Contains(r.stderr, initFile) {
						t.Errorf("it says %s: %s", initFile, r.stderr)
					}
				} else {
					oneLineWith(t, r.stderr, "stopped: no "+initFile+" was written")
					if strings.Contains(r.stderr, path) {
						t.Errorf("it names the path: %s", r.stderr)
					}
				}
			case <-time.After(30 * time.Second):
				t.Fatal("init goes on")
			}
		})
	}
}

// A folder of init's that cannot be removed does not undo a good proposal: the
// file is written, and one line says which folder to delete.
func TestInitWritesWhenItsTempFolderStays(t *testing.T) {
	f := newRepo(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	f.rules(rule{Match: "ROLE: gate-finder", Responses: []answer{{Final: taskGates, Delay: time.Second}}})
	done := make(chan result, 1)
	go func() { done <- runMain(t.Context(), "init", "--profile", "litellm") }()
	for len(f.gw.Calls()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	// A file that cannot be removed keeps the folder it is in.
	stays, err := filepath.Glob(filepath.Join(tmp, "factory-init-*", "repo", "files", "go.mod"))
	if err != nil || len(stays) != 1 {
		t.Fatalf("snapshot files = %v, %v", stays, err)
	}
	// An immutable file is removed by no one, root included. Without the
	// capability to set that flag, a non-root owner makes the folder's parent
	// read-only instead: what is inside goes, but the folder stays. Root
	// writes a read-only directory, so root without the capability skips.
	if makeImmutable(t, stays[0]) {
		t.Cleanup(func() { clearImmutable(t, stays[0]) })
	} else if os.Geteuid() != 0 {
		if err := os.Chmod(tmp, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(tmp, 0o700) })
	} else {
		t.Skip("a file cannot be made immutable here, and root writes a read-only directory")
	}
	folder := strings.TrimSuffix(stays[0], "/repo/files/go.mod")
	r := <-done
	if r.code != 0 {
		t.Fatalf("%v", r)
	}
	oneLineWith(t, r.stderr, "warning", folder, "by hand", "files")
	text, cfg := f.read()
	if !slices.Equal(cfg.Gates, []string{"task lint", "task test"}) || !strings.Contains(r.stdout, "wrote "+filepath.Join(f.owner, initFile)) {
		t.Errorf("config = %+v\n%s\n%s", cfg, text, r.stdout)
	}
	if !exists(folder) {
		t.Errorf("%s was removed", folder)
	}
}

// What the gateway says is wrong is told, and nothing is written.
func TestInitGatewayFails(t *testing.T) {
	f := newRepo(t)
	f.rules(rule{Match: "ROLE: gate-finder", Responses: []answer{{Stderr: "key rejected", Exit: 1, NoResult: true}}})
	r := f.want(1, "init", "--profile", "litellm")
	oneLineWith(t, r.stderr, "BOB_API_KEY", "`factory init`")
	if exists(initFile) {
		t.Error("a file was written")
	}
}

// The litellm profile has no base of its own, so init needs one before it
// asks anything.
func TestInitLitellmNeedsAURL(t *testing.T) {
	f := newRepo(t)
	f.finder(taskGates)
	t.Setenv("BOB_GATEWAY_URL", "")
	r := f.want(1, "init", "--profile", "litellm")
	oneLineWith(t, r.stderr, "--profile litellm needs the gateway's URL: set BOB_GATEWAY_URL")
	if strings.Contains(r.stderr, "gateway.base") {
		t.Errorf("it names a key that has no config yet:\n%s", r.stderr)
	}
	if n := len(f.gw.Calls()); n != 0 || exists(initFile) {
		t.Errorf("%d gateway calls, or a file written", n)
	}
}
