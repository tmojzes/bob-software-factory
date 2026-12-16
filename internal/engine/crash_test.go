package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/forge"
	"github.com/tmojzes/bob-software-factory/internal/gateway"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// With these, the test program is a factory that gets killed. envCrash says
// where, and envRoot where the fixture is. envPID is for whatever it runs.
const (
	envCrash = "FACTORY_TEST_CRASH"
	envRoot  = "FACTORY_TEST_ROOT"
	envPID   = "FACTORY_TEST_PID"
)

// killFactory is how a script kills the factory that it runs in, once. The
// factory of the test itself has no PID there.
const killFactory = `test -z "$` + envPID + `" || kill -9 $` + envPID

// runUntilCrash is the factory that gets killed.
func runUntilCrash() int {
	root := os.Getenv(envRoot)
	os.Setenv(envPID, strconv.Itoa(os.Getpid()))
	store, err := job.Open(filepath.Join(root, "state"), "repo")
	if err != nil {
		fmt.Println(err)
		return 1
	}
	profile, ok := gateway.ProfileByName("litellm")
	if !ok {
		fmt.Println("no litellm profile")
		return 1
	}
	profile.Base = os.Getenv("BOB_GATEWAY_URL")
	e := &Engine{Store: store, Owner: gitx.Owner{Dir: filepath.Join(root, "owner")},
		Runner: crashing{Runner: runtime.NewRunner(profile, "test-key")}, Forge: crashing{GH: forge.GH{}}, Out: os.Stdout}
	fmt.Println("not killed:", e.Run(context.Background()))
	return 0
}

// crashing is the real thing, but kills its factory at one point.
type crashing struct {
	Runner
	forge.GH
}

// at kills the factory, if that is the point.
func (crashing) at(point string) {
	if os.Getenv(envCrash) == point {
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
}

func (c crashing) Run(ctx context.Context, r runtime.Request) (runtime.Result, error) {
	first, _, _ := strings.Cut(r.Prompt, "\n")
	role := strings.TrimPrefix(first, "ROLE: ")
	c.at("before " + role)
	res, err := c.Runner.Run(ctx, r)
	c.at("after " + role)
	return res, err
}

func (c crashing) Upsert(ctx context.Context, p forge.PR) (string, error) {
	c.at("before PR")
	url, err := c.GH.Upsert(ctx, p)
	c.at("after PR")
	return url, err
}

// crash runs a factory that gets killed.
func (f *fixture) crash(point string) {
	f.t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), envCrash+"="+point, envRoot+"="+filepath.Dir(f.owner), "BOB_GATEWAY_URL="+f.gw.URL)
	log, err := os.Create(filepath.Join(f.t.TempDir(), "log"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	err = cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		f.t.Fatalf("the factory was not killed: %v\n%s", err, readFile(f.t, log.Name()))
	}
}

// hangs is a step that kills the factory and goes on by itself.
const hangs = "echo $$ > ../orphan.pid-seen; " + killFactory + "; sleep 60"

// orphanGone records whether what hangs left is still running.
const orphanGone = "if kill -0 $(cat ../orphan.pid-seen) 2>/dev/null; then echo alive > ../orphan; else echo dead > ../orphan; fi"

func TestCrashAtEveryStage(t *testing.T) {
	for name, c := range map[string]struct {
		// point is where the factory is killed, or else something kills it.
		point     string
		workers   []answer
		reviewers map[string][]answer
		check     string
		hook      func(f *fixture)
		// want is the stage, or the phase, it has then.
		want any
		// after is what happens before the next run.
		after  func(f *fixture)
		orphan bool
	}{
		"before the manager":   {point: "before manager", want: job.PhaseNext},
		"after the manager":    {point: "after manager", want: job.PhaseNext},
		"before the worker":    {point: "before worker", want: job.PhaseWork},
		"worker has committed": {workers: []answer{{Sh: work + "; " + killFactory}, {Sh: work}}, want: job.PhaseWork},
		"after the worker":     {point: "after worker", want: job.PhaseWork},
		"check":                {check: orphanGone + "; test -e ../again || { touch ../again; " + hangs + "; }", want: job.PhaseVerify, orphan: true},
		"after the checks":     {check: killFactory, want: job.PhaseVerify},
		"before a reviewer":    {point: "before reviewer security", want: job.PhaseReview},
		"after a reviewer": {point: "after reviewer security", reviewers: map[string][]answer{"security": {{Final: pass, Sleep: time.Second}}},
			want: job.PhaseReview},
		"after a reviewer with findings": {point: "after reviewer security",
			reviewers: map[string][]answer{"security": {{Final: changes, Sleep: time.Second}, {Final: changes}, {Final: pass}}},
			want:      job.PhaseReview},
		"before the push": {hook: func(f *fixture) {
			f.hook(filepath.Join(f.owner, ".git", "hooks", "pre-push"), killFactory+" && test -z \"$"+envPID+"\"\n")
		}, want: job.Publishing},
		"after the push": {hook: func(f *fixture) {
			f.hook(filepath.Join(f.origin, "hooks", "post-receive"), "cat >> pushes; "+killFactory+"\n")
		}, want: job.Publishing},
		"after the push, then the base moves": {hook: func(f *fixture) {
			f.hook(filepath.Join(f.origin, "hooks", "post-receive"), "cat >> pushes; "+killFactory+"\n")
		}, want: job.Publishing, after: func(f *fixture) { f.upstream("theirs.txt", "x") }},
		"before the PR": {point: "before PR", want: job.Publishing},
		"after the PR":  {point: "after PR", want: job.Publishing},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.forge()
			if c.check != "" {
				// YAML takes it as it is.
				f.checks("'" + strings.ReplaceAll(c.check, "'", "''") + "'")
			}
			workers := c.workers
			if workers == nil {
				workers = works
			}
			// Not to repeat what other cases have shown to work.
			switch c.want {
			case job.PhaseReview:
				f.reviewingJob().Release()
			case job.Publishing:
				f.publishingJob().Release()
			default:
				f.approved()
			}
			f.bobs(workers, c.reviewers)
			if c.hook != nil {
				c.hook(f)
			}
			f.crash(cmp.Or(c.point, "a script"))
			if j := f.job(1); !reached(j, c.want) {
				t.Fatalf("job = %+v", j)
			}
			if c.after != nil {
				c.after(f)
			}
			f.run()
			f.published(1)
			if c.orphan {
				if got := readFile(t, f.path(1, "orphan")); got != "dead\n" {
					t.Errorf("when the step was repeated, the interrupted one was %s", got)
				}
			}
			if left, _ := filepath.Glob(f.path(1, "*.pid")); len(left) != 0 {
				t.Errorf("left: %v", left)
			}
			if exists(f.path(1, "stuck.md")) {
				t.Error("there is a stuck.md")
			}
		})
	}
}

// A factory may be killed again and again.
func TestCrashOfTheRerun(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.bobs(works, nil)
	f.approved()
	for _, point := range []string{"before manager", "after manager", "before worker", "after worker", "before reviewer spec", "before PR", "after PR"} {
		f.crash(point)
	}
	f.run()
	f.published(1)
}

// A check runs in a process group of its own, which the next run kills.
func TestOrphanCheckKilledBeforeRerun(t *testing.T) {
	f := newFixture(t)
	f.forge()
	// It hangs after it kills the factory once, and the next run records
	// whether that was ended.
	f.checks(`'test -e ../once && { ` + orphanGone + `; exit 0; }; touch ../once; ` + hangs + `'`)
	f.bobs(works, nil)
	f.approved()
	f.crash("a script")
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, f.path(1, "orphan.pid-seen"))))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatal("the check has ended with its factory, so this test proves nothing")
	}
	f.run()
	f.published(1)
	if got := readFile(t, f.path(1, "orphan")); got != "dead\n" {
		t.Errorf("when the check was repeated, the interrupted one was %s", got)
	}
}

// A worker's bash tool runs in a process group of its own, which the next
// run kills through the step's PID file.
func TestOrphanWorkerKilledBeforeRerun(t *testing.T) {
	f := newFixture(t)
	f.forge()
	// It commits, then hangs after it kills the factory once; the worker that
	// starts again records whether that process was ended.
	f.bobs([]answer{{Sh: work + "; echo $$ > ../../orphan.pid-seen; " + killFactory, Sleep: 5 * time.Minute},
		{Sh: strings.ReplaceAll(orphanGone, "../", "../../") + "; " + work}}, nil)
	f.approved()
	f.crash("a script")
	if !exists(f.path(1, "worker-1.pid")) {
		t.Fatal("the worker's bash call wrote no worker-1.pid, so this test proves nothing")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, f.path(1, "orphan.pid-seen"))))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatal("the worker has ended with its factory, so this test proves nothing")
	}
	f.run()
	f.published(1)
	if got := readFile(t, f.path(1, "orphan")); got != "dead\n" {
		t.Errorf("when the worker was repeated, the interrupted one was %s", got)
	}
	if exists(f.path(1, "worker-1.pid")) {
		t.Error("the step's PID file was left behind")
	}
}

// A changed plan ends the interrupted step, too.
func TestOrphanKilledWhenThePlanHasChanged(t *testing.T) {
	f := newFixture(t)
	f.bobs(works, nil)
	f.approved()
	f.change(1, func(j *job.Job) { j.Stage, j.Phase, j.Pass = job.Working, job.PhaseWork, 1 })
	writeFile(t, f.path(1, "plan.md"), planText("Other"))
	ended := f.running(1, "worker-1.pid")
	f.run()
	if !ended() || f.job(1).Stage != job.PlanReady {
		t.Errorf("job = %+v", f.job(1))
	}
}
