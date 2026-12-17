package cli

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/job"
)

// build builds the program. The test is not hermetic yet, so that the Go
// build cache is where it always is.
func build(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	bin := filepath.Join(t.TempDir(), "factory")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/factory")
	cmd.Dir = filepath.Join(filepath.Dir(file), "..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// program is the built program, with the key in its environment.
type program struct {
	*fixture
	bin string
}

func newProgram(t *testing.T) program {
	t.Helper()
	bin := build(t)
	p := program{newFixture(t), bin}
	t.Setenv("BOB_API_KEY", testKey)
	return p
}

// start starts a command, whose result is there once it has ended.
func (p program) start(args ...string) (*exec.Cmd, <-chan result) {
	p.t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(p.bin, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = p.owner, &stdout, &stderr
	cmd.Env = append(os.Environ(), "BOB_GATEWAY_URL="+p.gw.URL)
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	done := make(chan result, 1)
	go func() {
		_ = cmd.Wait()
		done <- result{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
	}()
	p.t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd, done
}

// end waits for a command that was started.
func (p program) end(done <-chan result) result {
	p.t.Helper()
	select {
	case r := <-done:
		if strings.Contains(r.stdout+r.stderr, testKey) {
			p.t.Errorf("the key is in the output: %v", r)
		}
		return r
	case <-time.After(3 * time.Minute):
		p.t.Fatal("the program does not end")
		return result{}
	}
}

// must runs a command that has to end with this exit code.
func (p program) must(code int, args ...string) result {
	p.t.Helper()
	_, done := p.start(args...)
	r := p.end(done)
	if r.code != code {
		p.t.Fatalf("factory %q: want exit code %d, got %v", args, code, r)
	}
	return r
}

// keyNowhere fails the test if the key is in a file of the factory or of the
// repos.
func (p program) keyNowhere() {
	p.t.Helper()
	for _, root := range []string{p.state, p.owner, p.origin} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			if b, err := os.ReadFile(path); err != nil || bytes.Contains(b, []byte(testKey)) {
				p.t.Errorf("%s has the key, or cannot be read: %v", path, err)
			}
			return nil
		})
		if err != nil {
			p.t.Error(err)
		}
	}
}

func wantGone(t *testing.T, pid string) {
	t.Helper()
	n, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); syscall.Kill(n, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			_ = syscall.Kill(n, syscall.SIGKILL)
			t.Fatalf("process %d is still running", n)
		}
	}
}

func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEnd(t *testing.T) {
	t.Run("to a PR", func(t *testing.T) {
		p := newProgram(t)
		t.Setenv("BOB_SESSION", "1")
		// Neither a check nor a hook may see the key or the session marker, and Bob must see the key.
		p.upstream(map[string]string{".factory.yml": `base: main
gates: ['test -z "${BOB_API_KEY+x}" && test -z "${BOB_SESSION+x}"', test -f work.txt]
gateway: { profile: litellm }
models: { manager: reviewer-model, worker: builder-model, reviewer: reviewer-model }
auto-publish: true
`})
		p.gates = "- `test -z \"${BOB_API_KEY+x}\" && test -z \"${BOB_SESSION+x}\"`: green at base, must pass\n- `test -f work.txt`: red at base, must pass"
		hook := filepath.Join(p.owner, ".git", "hooks", "pre-push")
		writeFile(t, hook, "#!/bin/sh\necho hook >> '"+filepath.Join(p.state, "hook")+"'\ntest -z \"${BOB_API_KEY+x}\"\ntest -z \"${BOB_SESSION+x}\"\n")
		if err := os.Chmod(hook, 0o700); err != nil {
			t.Fatal(err)
		}
		// The runtime holds the key; neither the agent's tools nor a hook may
		// see it.
		p.bobs(answer{Sh: `test -z "${BOB_API_KEY+x}" && test -z "${BOB_SESSION+x}" && ` + work, Final: "Done.", Cost: 0.5})
		p.forge("OPEN")

		p.must(0, "add", "retry downloads")
		contains(t, p.must(0, "status").stdout, "1   retry downloads  queued  -     0\n")
		p.must(0, "plan")
		contains(t, p.must(0, "status").stdout, "plan-ready  -     250   approve plan\n")
		if r := p.must(0, "show", "1"); !strings.Contains(r.stdout, p.plan("retry downloads")) {
			t.Errorf("%v", r)
		}
		p.must(0, "approve", "1")
		contains(t, p.must(0, "run").stdout, prURL(1))

		j := p.job(1)
		if j.Stage != job.PROpen || j.PRURL != prURL(1) || git(t, p.origin, "rev-parse", j.Branch) != j.CheckedHead {
			t.Errorf("job = %+v", j)
		}
		if got := created(t); !slices.Equal(got, []string{"factory/1-retry-downloads"}) {
			t.Errorf("PRs for %q", got)
		}
		if got := git(t, p.origin, "show", j.Branch+":work.txt"); got != "work" {
			t.Errorf("work.txt = %q", got)
		}
		if !exists(filepath.Join(p.state, "hook")) {
			t.Error("the hook of the owner did not run")
		}
		contains(t, p.must(0, "status").stdout, "pr-open  1     750   review PR\n")
		contains(t, p.must(0, "show", "1").stdout, "Done.", "VERDICT: PASS")
		p.keyNowhere()

		p.forge("MERGED")
		contains(t, p.must(0, "status").stdout, "done")
		if exists(p.path(1, "task")) || exists(p.path(1, "verify")) || !exists(p.path(1, "plan.md")) {
			t.Error("not cleaned up, or too much")
		}
	})

	t.Run("a failing check and a weakened Taskfile", func(t *testing.T) {
		p := newProgram(t)
		p.upstream(map[string]string{
			".factory.yml": "base: main\ngates: ['test ! -f broken']\nprotected: [Taskfile.yml]\ngateway: { profile: litellm }\nmodels: { manager: reviewer-model, worker: builder-model, reviewer: reviewer-model }\nauto-publish: true\nlimits: { tasks: 1, stall-passes: 2 }\n",
			"Taskfile.yml": "version: '3'\ntasks:\n  test: go test ./...\n",
		})
		p.gates = "- `test ! -f broken`: green at base, must pass"
		p.forge("OPEN")
		p.bobsCounting("test ! -f broken",
			answer{Sh: "touch broken && git add broken && git commit --quiet -m broken"},
			answer{Sh: work},
			answer{Sh: work},
			answer{Sh: "sed -i.bak 's/go test.*/true/' Taskfile.yml && rm Taskfile.yml.bak && git commit --quiet -am weaker", Final: "Done."},
			answer{Sh: work},
		)
		for _, feature := range []string{"fails its check", "weakens the Taskfile", "just works"} {
			p.must(0, "add", feature)
		}
		p.must(0, "plan")
		p.must(0, "approve", "1", "2", "3")
		p.must(0, "run")

		failed, weakened, works := p.job(1), p.job(2), p.job(3)
		if failed.Stage != job.Stuck || failed.Next != job.Stage(job.PhaseNext) || failed.Pass != 4 || !strings.Contains(failed.StuckReason, "no progress in 2 passes") {
			t.Errorf("job = %+v", failed)
		}
		contains(t, readFile(t, p.path(1, "passes/3/findings.md")), "test ! -f broken", "FAIL")
		contains(t, readFile(t, p.path(1, "stuck.md")), "factory rework 1", "test ! -f broken")
		if weakened.Stage != job.Stuck || !strings.Contains(weakened.StuckReason, "Taskfile.yml") || exists(p.path(2, "passes/1/gates")) {
			t.Errorf("job = %+v", weakened)
		}
		contains(t, readFile(t, p.path(2, "stuck.md")), "protected", "Taskfile.yml")
		if works.Stage != job.PROpen {
			t.Errorf("job = %+v", works)
		}
		// Only what has passed was published.
		want := []string{"factory/3-just-works"}
		if got := p.pushed(); !slices.Equal(got, want) {
			t.Errorf("pushed %q", got)
		}
		if got := created(t); !slices.Equal(got, want) {
			t.Errorf("PRs for %q", got)
		}
		status := p.must(0, "status").stdout
		contains(t, status, "review PR")
		if strings.Count(status, "read stuck.md") != 2 {
			t.Errorf("status:\n%s", status)
		}
	})

	for name, sig := range map[string]syscall.Signal{"killed": syscall.SIGKILL, "interrupted": syscall.SIGINT, "terminated": syscall.SIGTERM} {
		t.Run(name, func(t *testing.T) {
			p := newProgram(t)
			p.forge("OPEN")
			begun := filepath.Join(p.state, "begun")
			p.bobs(
				answer{Sh: "echo $$ > '" + begun + "'", Sleep: 30 * time.Second},
				answer{Sh: work},
			)
			p.must(0, "add", "retry downloads")
			p.must(0, "plan")
			p.must(0, "approve", "1")
			cmd, done := p.start("run")
			pid := waitFor(t, begun)
			oneLineWith(t, p.must(1, "run").stderr, "another factory run is active")
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			r := p.end(done)
			if sig == syscall.SIGKILL {
				if r.code != -1 {
					t.Errorf("%v", r)
				}
			} else {
				if r.code != 1 {
					t.Errorf("%v", r)
				}
				oneLineWith(t, r.stderr, "stopped", "job stays where it is", "`factory run`")
				wantGone(t, pid)
			}
			if j := p.job(1); j.Stage != job.Working && j.Stage != job.Approved {
				t.Errorf("job = %+v", j)
			}
			if got := p.pushed(); len(got) > 0 {
				t.Errorf("pushed %q", got)
			}

			p.must(0, "run")
			// The killed factory left the worker's PID file, so the next run
			// ends whatever its bash call left running.
			wantGone(t, pid)
			if j := p.job(1); j.Stage != job.PROpen || j.Pass != 1 {
				t.Errorf("job = %+v", j)
			}
			if got := created(t); len(got) != 1 {
				t.Errorf("PRs for %q", got)
			}
		})
	}

	t.Run("without a key", func(t *testing.T) {
		p := newProgram(t)
		_ = os.Unsetenv("BOB_API_KEY")
		p.must(0, "add", "retry downloads")
		oneLineWith(t, p.must(3, "run").stderr, "BOB_API_KEY")
		p.must(2)
	})
}

// A repo that has no .factory.yml, and gets none, is driven by the owner's own
// config.
func TestEndToEndLocalConfig(t *testing.T) {
	p := newProgram(t)
	git(t, p.owner, "rm", "--quiet", "--", ".factory.yml")
	git(t, p.owner, "commit", "--quiet", "-m", "no config")
	git(t, p.owner, "push", "--quiet", "origin", "HEAD:main")
	dir := p.localDir()
	writeFile(t, filepath.Join(dir, "factory.yml"), "base: main\ngates: [test -f work.txt]\nreviewers: [spec, style]\ngateway: { profile: litellm }\nmodels: { manager: reviewer-model, worker: builder-model, reviewer: reviewer-model }\nauto-publish: true\n")
	writeFile(t, filepath.Join(dir, "reviewers", "style.md"), "Look at the style.\n")
	p.gates = "- `test -f work.txt`: red at base, must pass"
	p.bobs()
	p.forge("OPEN")

	p.must(0, "add", "retry downloads")
	p.must(0, "plan")
	p.must(0, "approve", "1")
	r := p.must(0, "run")
	contains(t, r.stdout, "using config "+filepath.Join(dir, "factory.yml"), prURL(1))

	j := p.job(1)
	if j.Stage != job.PROpen || !strings.HasPrefix(j.ConfigHash, "local:") || git(t, p.origin, "rev-parse", j.Branch) != j.CheckedHead {
		t.Errorf("job = %+v", j)
	}
	if got := created(t); !slices.Equal(got, []string{"factory/1-retry-downloads"}) {
		t.Errorf("PRs for %q", got)
	}
	contains(t, p.must(0, "show", "1").stdout, "config: "+filepath.Join(dir, "factory.yml"))
	if found, err := filepath.Glob(filepath.Join(p.owner, ".factory*")); err != nil || len(found) > 0 {
		t.Errorf("in the repo: %q, %v", found, err)
	}
	for _, name := range strings.Fields(git(t, p.origin, "ls-tree", "-r", "--name-only", j.Branch)) {
		if strings.HasPrefix(name, ".factory") {
			t.Errorf("%s is committed", name)
		}
	}
	p.keyNowhere()
}

// The program must not leave itself in the repo, where factory/ is something
// else.
func TestNoBinaryInTheRepo(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	info, err := os.Lstat(filepath.Join(filepath.Dir(file), "..", "..", "factory"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
		t.Errorf("factory is %v, %v", info, err)
	}
}
