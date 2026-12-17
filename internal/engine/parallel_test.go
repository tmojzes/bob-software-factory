package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// patience is how long a test waits for what must happen.
const patience = 30 * time.Second

// tasks makes the config of the base branch have limits.tasks n, with these
// gates.
func (f *fixture) tasks(n int, gates string) {
	f.t.Helper()
	f.checks(gates, "tasks: 1", fmt.Sprintf("tasks: %d", n))
}

// jobOf is the job that a step is of.
func (f *fixture) jobOf(r runtime.Request) int {
	rel, err := filepath.Rel(filepath.Dir(f.store.Dir(1)), r.TranscriptPath)
	id, atoiErr := strconv.Atoi(strings.Split(rel, string(filepath.Separator))[0])
	if err != nil || atoiErr != nil {
		f.t.Errorf("no job in the transcript path %q", r.TranscriptPath)
	}
	return id
}

// of is the text that only the steps of one agent of one job have in their
// prompts, once onStep is called. A rule of the fake gateway that matches it
// is for that step alone: the answers of any other rule go to the steps of all
// jobs, in the order in which they ask.
func of(id int, agent runtime.Agent) string { return fmt.Sprintf("[job %d, %s]", id, agent) }

// onStep runs do before each step of an agent, in the step's goroutine. do
// may be nil.
func (f *fixture) onStep(do func(ctx context.Context, id int, r runtime.Request)) {
	real := f.engine.Runner
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		id := f.jobOf(r)
		r.Prompt += "\n" + of(id, r.Agent)
		if do != nil {
			do(ctx, id, r)
		}
		return real.Run(ctx, r)
	})
}

// meeting is where the steps of several jobs wait for each other.
type meeting struct {
	t    *testing.T
	want int
	mu   sync.Mutex
	here map[int]bool
	all  chan struct{}
}

func newMeeting(t *testing.T, want int) *meeting {
	return &meeting{t: t, want: want, here: map[int]bool{}, all: make(chan struct{})}
}

// wait waits until steps of as many jobs as the meeting wants have come. It
// fails the test if they don't.
func (m *meeting) wait(ctx context.Context, id int) {
	m.mu.Lock()
	if !m.here[id] {
		m.here[id] = true
		if len(m.here) == m.want {
			close(m.all)
		}
	}
	m.mu.Unlock()
	select {
	case <-m.all:
	case <-ctx.Done():
	case <-time.After(patience):
		m.mu.Lock()
		defer m.mu.Unlock()
		m.t.Errorf("job %d waited for %d jobs, and only %v came", id, m.want, m.here)
	}
}

// waitFor waits until what is so, and fails the test if it never is.
func (f *fixture) waitFor(ctx context.Context, what string, so func() bool) {
	for end := time.Now().Add(patience); !so(); time.Sleep(5 * time.Millisecond) {
		if ctx.Err() != nil {
			return
		}
		if time.Now().After(end) {
			f.t.Errorf("waited in vain: %s", what)
			return
		}
	}
}

// ownWork is a worker for each job that commits a file of the job's own. The
// manager, and the reviewers, are as in bobs.
func (f *fixture) ownWork(jobs int, more ...rule) {
	f.t.Helper()
	rules := slices.Clone(more)
	for id := 1; id <= jobs; id++ {
		rules = append(rules, worker(of(id, runtime.Worker(1)), answer{Sh: commits(fmt.Sprintf("job-%d.txt", id), strconv.Itoa(id))}))
	}
	f.rules(append(rules, manager(onePiece), rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}})...)
}

func TestJobsRunAtOnce(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.tasks(3, `"true"`)
	for range 3 {
		f.approved()
	}
	f.ownWork(3)
	before := git(t, f.owner, "status", "--porcelain=v2", "--branch") + "\n" + git(t, f.owner, "worktree", "list")
	// At the reviewers too, so that they push at about the same time.
	working, reviewing := newMeeting(t, 3), newMeeting(t, 3)
	f.onStep(func(ctx context.Context, id int, r runtime.Request) {
		switch r.Agent {
		case runtime.Worker(1):
			working.wait(ctx, id)
		case runtime.Reviewer("spec"):
			reviewing.wait(ctx, id)
		}
	})
	f.run()
	for id := 1; id <= 3; id++ {
		f.published(id)
		want := fmt.Sprintf(".factory.yml\njob-%d.txt", id)
		if got := git(t, f.origin, "ls-tree", "--name-only", f.job(id).Branch); got != want {
			t.Errorf("the branch of job %d has %q, want %q", id, got, want)
		}
	}
	if after := git(t, f.owner, "status", "--porcelain=v2", "--branch") + "\n" + git(t, f.owner, "worktree", "list"); after != before {
		t.Errorf("the owner's repository was\n%s\nand is\n%s", before, after)
	}
	if strings.Contains(f.out.String(), "in use") {
		t.Errorf("the run's own jobs are in use by another:\n%s", f.out)
	}
}

func TestNoMoreJobsAtOnceThanTheLimit(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.tasks(2, `"true"`)
	for range 4 {
		f.approved()
	}
	f.ownWork(4)
	var mu sync.Mutex
	most, steps := 0, map[int]int{}
	two := newMeeting(t, 2)
	f.onStep(func(ctx context.Context, id int, r runtime.Request) {
		if r.Agent == runtime.Worker(1) && id <= 2 {
			two.wait(ctx, id)
		}
	})
	real := f.engine.Runner
	f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
		id := f.jobOf(r)
		mu.Lock()
		steps[id]++
		most = max(most, len(steps))
		mu.Unlock()
		defer func() {
			mu.Lock()
			defer mu.Unlock()
			if steps[id]--; steps[id] == 0 {
				delete(steps, id)
			}
		}()
		return real.Run(ctx, r)
	})
	f.run()
	if most != 2 {
		t.Errorf("%d jobs at once, want 2", most)
	}
	for id := 1; id <= 4; id++ {
		f.published(id)
	}
}

func TestStuckJobFreesItsSlot(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.approved()
	f.approved()
	f.ownWork(2, rule{Match: of(1, runtime.Manager), Responses: []answer{{Final: `{"failures": {}, "stuck": "no"}`}}})
	f.onStep(nil)
	if n := f.config().Limits.Tasks; n != 1 {
		t.Fatalf("limits.tasks = %d, so there is a slot for job 2 anyway", n)
	}
	f.run()
	if j := f.job(1); j.Stage != job.Stuck {
		t.Errorf("job = %+v", j)
	}
	f.published(2)
}

func TestNewWorkStartsInAFreeSlot(t *testing.T) {
	f := newFixture(t)
	f.forge()
	f.tasks(3, `"true"`)
	f.approved()
	f.approved()
	f.change(2, func(j *job.Job) { j.Stage = job.PlanReady })
	f.ownWork(2)
	f.onStep(func(ctx context.Context, id int, r runtime.Request) {
		if id != 1 || r.Agent != runtime.Worker(1) {
			return
		}
		if err := f.elsewhere().Approve(ctx, 2); err != nil {
			t.Error(err)
		}
		f.waitFor(ctx, "job 2 is done while the worker of job 1 runs", func() bool {
			j, err := f.store.Get(2)
			return err == nil && (j.Stage == job.Ready || j.Stage == job.PROpen)
		})
	})
	f.run()
	f.published(1)
	f.published(2)
}

// The key is rejected for job 1 while job 2 is in the middle of something.
func TestHaltStopsEveryJob(t *testing.T) {
	// Where job 2 is. What it does there takes longer than the test waits.
	const script = "touch ../../started; sleep 60"
	for name, c := range map[string]struct {
		agent  runtime.Agent
		answer answer
		// want is the stage, or the phase, that job 2 is left in.
		want any
	}{
		"in a worker step":  {runtime.Worker(1), answer{Sh: script}, job.PhaseWork},
		"deciding its pass": {runtime.Manager, answer{Final: onePiece.Final, Delay: time.Minute}, job.PhaseNext},
		"in its gates":      {want: job.PhaseVerify},
		"in its review":     {runtime.Reviewer("spec"), answer{Final: pass, Delay: time.Minute}, job.PhaseReview},
		// While it waits for the owner's lock, to fetch its commit into the
		// owner's repository.
		"preparing its push": {want: job.Publishing},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.forge()
			f.tasks(3, `"test ! -e ../hold || { rm ../hold; touch ../started; sleep 60; }"`)
			f.approved()
			f.approved()
			started := f.path(2, "started")
			rules := []rule{{Match: of(1, runtime.Worker(1)), Responses: []answer{{Stderr: noKey, NoResult: true, Exit: 1}}}}
			switch {
			case c.want == job.Publishing:
				f.onOwnerLock(func(ctx context.Context) error {
					// Once the job has saved that it is pushing.
					if j, err := f.engine.Store.Get(2); err != nil || j.PushingHead == "" || exists(started) {
						return nil
					}
					writeFile(t, started, "")
					<-ctx.Done()
					return ctx.Err()
				})
			case c.agent == "":
				writeFile(t, f.path(2, "hold"), "")
			default:
				rules = append(rules, rule{Match: of(2, c.agent), Responses: []answer{c.answer}})
			}
			f.ownWork(2, rules...)
			real := f.engine.Runner
			f.onStep(func(ctx context.Context, id int, r runtime.Request) {
				switch {
				case id == 2 && r.Agent == c.agent && r.ReadOnly:
					writeFile(t, started, "")
				case id == 1 && r.Agent == runtime.Worker(1):
					f.waitFor(ctx, "job 2 is "+name, func() bool { return exists(started) })
				}
			})
			err := f.engine.Run(t.Context())
			if !errors.Is(err, ErrHalted) || !errors.Is(err, runtime.ErrUnavailable) {
				t.Fatalf("err = %v\n%s", err, f.out)
			}
			contains(t, err.Error(), "job 1", "BOB_API_KEY")
			for id, want := range map[int]any{1: job.PhaseWork, 2: c.want} {
				if j := f.job(id); !reached(j, want) || exists(f.path(id, "stuck.md")) {
					t.Errorf("job = %+v", j)
				}
			}
			if out := f.out.String(); strings.Contains(out, "stuck") || strings.Contains(out, context.Canceled.Error()) {
				t.Errorf("out:\n%s", out)
			}

			f.engine.Runner = real
			f.ownWork(2)
			f.onStep(nil)
			f.run()
			f.published(1)
			f.published(2)
		})
	}
}

// What goes wrong in another job at the same time is said, and not lost.
func TestHaltSaysEveryError(t *testing.T) {
	for _, agent := range []runtime.Agent{runtime.Manager, runtime.Worker(1), runtime.Reviewer("security")} {
		t.Run(string(agent), func(t *testing.T) {
			f := newFixture(t)
			f.tasks(3, `"true"`)
			f.approved()
			f.approved()
			f.ownWork(2)
			both := newMeeting(t, 2)
			f.onStep(nil)
			real := f.engine.Runner
			f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
				id := f.jobOf(r)
				stopped := func() {
					select {
					case <-ctx.Done(): // job 1 has halted the run
					case <-time.After(patience):
						t.Error("the run goes on")
					}
				}
				if id == 2 && agent == runtime.Reviewer("security") && r.Agent == runtime.Reviewer("spec") {
					// This one only stops, and its answer is looked at first.
					stopped()
					return runtime.Result{}, ctx.Err()
				}
				if r.Agent != agent {
					return real.Run(ctx, r)
				}
				both.wait(ctx, id)
				if id == 1 {
					return runtime.Result{}, errors.New("the first disk is full")
				}
				stopped()
				return runtime.Result{}, errors.New("the second disk is full")
			})
			err := f.engine.Run(t.Context())
			if !errors.Is(err, ErrHalted) || strings.Contains(err.Error(), "second disk") {
				t.Fatalf("err = %v\n%s", err, f.out)
			}
			contains(t, err.Error(), "job 1", "the first disk is full")
			contains(t, f.out.String(), "job 2", "the second disk is full")
			for id := 1; id <= 2; id++ {
				if j := f.job(id); j.Stage == job.Stuck {
					t.Errorf("job = %+v", j)
				}
			}
		})
	}
}

func TestCancelStopsEveryJob(t *testing.T) {
	f := newFixture(t)
	f.tasks(3, `"true"`)
	f.approved()
	f.approved()
	// The shell of the step and what it runs, each with its PID on a line.
	const script = "sleep 60 & echo $$ > ../../pids.new; echo $! >> ../../pids.new; mv ../../pids.new ../../pids; wait"
	f.rules(manager(onePiece), rule{Match: "ROLE: worker", Responses: []answer{{Sh: script}}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var cancelled atomic.Int64
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		f.waitFor(t.Context(), "both jobs are in a worker step", func() bool {
			return exists(f.path(1, "pids")) && exists(f.path(2, "pids"))
		})
		cancelled.Store(time.Now().UnixNano())
		cancel()
	}()
	err := f.engine.Run(ctx)
	ended := time.Now()
	<-watched
	if err != context.Canceled {
		t.Fatalf("err = %v\n%s", err, f.out)
	}
	if took := ended.Sub(time.Unix(0, cancelled.Load())); took > 15*time.Second {
		t.Errorf("the run took %s to end", took)
	}
	for id := 1; id <= 2; id++ {
		if j := f.job(id); j.Stage != job.Working || j.Phase != job.PhaseWork || exists(f.path(id, "stuck.md")) {
			t.Errorf("job = %+v", j)
		}
		pids := strings.Fields(readFile(t, f.path(id, "pids")))
		if len(pids) != 2 {
			t.Fatalf("pids = %q", pids)
		}
		for _, text := range pids {
			pid, err := strconv.Atoi(text)
			if err != nil {
				t.Fatal(err)
			}
			f.waitFor(t.Context(), fmt.Sprintf("process %d of job %d has ended", pid, id), func() bool {
				return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
			})
		}
		// Nothing of the run holds the job.
		f.acquire(id).Release()
		if f.engine.Stepping(id) {
			t.Errorf("job %d has a step running", id)
		}
	}
}

func TestBreakerCountsAcrossParallelJobs(t *testing.T) {
	f := newFixture(t)
	f.tasks(2, `"true"`)
	for range 2 {
		f.approved()
	}
	f.team([]answer{failure}, works, nil)
	both := newMeeting(t, 2)
	f.onStep(func(ctx context.Context, id int, _ runtime.Request) { both.wait(ctx, id) })
	err := f.engine.Run(t.Context())
	if !errors.Is(err, ErrHalted) {
		t.Fatalf("err = %v\n%s", err, f.out)
	}
	if !strings.Contains(err.Error(), "jobs [1 2]") && !strings.Contains(err.Error(), "jobs [2 1]") {
		t.Errorf("err = %v", err)
	}
	for id := 1; id <= 2; id++ {
		if j := f.job(id); j.Stage != job.Stuck || !j.BobFailed {
			t.Errorf("job = %+v", j)
		}
	}
}

func TestNoteReachesOnlyItsJob(t *testing.T) {
	f := newFixture(t)
	f.forge()
	const note, gate = "use a timer, not a sleep", "test -f second.txt"
	f.tasks(3, `"`+gate+`"`)
	f.approved()
	f.approved()
	var rules []rule
	for id := 1; id <= 2; id++ {
		rules = append(rules,
			rule{Match: of(id, runtime.Manager), Responses: []answer{onePiece, counting(gate)}},
			worker(of(id, runtime.Worker(1)), answer{Sh: commits("first.txt", strconv.Itoa(id))}, answer{Sh: commits("second.txt", strconv.Itoa(id))}))
	}
	f.rules(append(rules, rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}})...)
	both := newMeeting(t, 2)
	var once sync.Once
	f.onStep(func(ctx context.Context, id int, r runtime.Request) {
		if r.Agent != runtime.Worker(1) {
			return
		}
		both.wait(ctx, id)
		if id == 2 {
			once.Do(func() {
				if err := f.engine.Steer(2, note); err != nil {
					t.Error(err)
				}
			})
		}
	})
	f.run()
	f.published(1)
	f.published(2)
	nexts := map[int][]string{}
	for _, c := range asked(t, askedNext) {
		nexts[f.jobOf(c)] = append(nexts[f.jobOf(c)], c.Prompt)
	}
	if len(nexts[1]) != 2 || len(nexts[2]) != 2 {
		t.Fatalf("%d and %d next decisions, want 2 of each job", len(nexts[1]), len(nexts[2]))
	}
	contains(t, nexts[2][1], note)
	for _, c := range calls(t) {
		if f.jobOf(c) == 1 && strings.Contains(c.Prompt, note) {
			t.Errorf("%s of job 1 was told the note", c.Agent)
		}
	}
	if out, err := os.ReadFile(f.path(1, "job.json")); err != nil || strings.Contains(string(out), note) {
		t.Errorf("job 1 has the note: %s, %v", out, err)
	}
}
