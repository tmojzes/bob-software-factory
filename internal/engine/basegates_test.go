package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

// gatedPlan is planText with another Gates section.
func gatedPlan(title, gates string) string {
	return strings.Replace(planText(title), "- `true`: green at base, must pass", gates, 1)
}

// countFile is a file outside the repo that a gate appends a line to each
// time it runs. Gates see it as $COUNT_FILE.
func countFile(t *testing.T) (lines func() int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "count")
	t.Setenv("COUNT_FILE", path)
	return func() int {
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "\n")
	}
}

// baseGatesDirs are the runs in the cache.
func (f *fixture) baseGatesDirs() []string {
	f.t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.engine.FactoryRoot(), baseGatesDir))
	if err != nil {
		f.t.Fatal(err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	return dirs
}

func TestBaseGatesRunOncePerBase(t *testing.T) {
	f := newFixture(t)
	ran := countFile(t)
	f.checks(`"echo ran >> $COUNT_FILE; true", "false"`)
	reply := gatedPlan("T", "- `echo ran >> $COUNT_FILE; true`: green at base, must pass\n- `false`: red at base, not this task: it fails on main")
	f.script(answer{Final: reply})
	f.add("first")
	f.add("second")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}

	if n := ran(); n != 1 {
		t.Errorf("the gates ran %d times on the base, want once", n)
	}
	base := git(t, f.origin, "rev-parse", "main")
	for id := 1; id <= 2; id++ {
		if j := f.job(id); j.Stage != job.PlanReady || j.GatesBase != base {
			t.Errorf("job %d = %+v, want plan-ready with the gates of %s", id, j, base)
		}
		if got := readFile(t, f.path(id, "plan.md")); got != reply {
			t.Errorf("job %d plan.md = %q", id, got)
		}
	}
	calls := calls(t)
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	for i, c := range calls {
		contains(t, c.Prompt,
			"The gates, as they are on the base now:",
			"- `echo ran >> $COUNT_FILE; true`: green at base, must pass\n",
			"- `false`: red at base, <must pass | not this task: reason>\n",
			"What the red gates printed:",
			"### Failed: `false`",
		)
		if strings.Contains(c.Prompt, "<gate command>") {
			t.Errorf("call %d still has the template's example gate", i)
		}
		if strings.Contains(c.Prompt, "### Failed: `echo") {
			t.Errorf("call %d reports the green gate as printed output", i)
		}
	}

	// Only the outputs are kept: the checkout the gates ran in is gone.
	dirs := f.baseGatesDirs()
	if len(dirs) != 1 {
		t.Fatalf("base-gates has %q, want one run", dirs)
	}
	for _, name := range []string{"checks.json", "1.log", "2.log"} {
		if !exists(filepath.Join(f.engine.FactoryRoot(), baseGatesDir, dirs[0], name)) {
			t.Errorf("the run has no %s", name)
		}
	}
	entries, err := os.ReadDir(filepath.Join(f.engine.FactoryRoot(), baseGatesDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("base-gates has more than the run: %v", entries)
	}
}

// Two factory processes that plan on the same base wait for each other, and
// the gates still run once.
func TestBaseGatesWaitForEachOther(t *testing.T) {
	f := newFixture(t)
	ran := countFile(t)
	f.checks(`"echo ran >> $COUNT_FILE; sleep 0.2"`)
	cfg := f.config()
	base := git(t, f.origin, "rev-parse", "main")
	other := &Engine{Store: f.store, Owner: f.engine.Owner, Out: &strings.Builder{}}
	var wg sync.WaitGroup
	runs := make([]baseRun, 2)
	errs := make([]error, 2)
	for i, e := range []*Engine{f.engine, other} {
		wg.Go(func() { runs[i], errs[i] = e.baseGates(t.Context(), cfg, base) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if n := ran(); n != 1 {
		t.Errorf("the gates ran %d times, want once", n)
	}
	if !slices.Equal(runs[0].States(), runs[1].States()) || len(runs[0].States()) != 1 || !runs[0].States()[0].Green {
		t.Errorf("states = %v and %v", runs[0].States(), runs[1].States())
	}
}

// A run that waits for another's gates stops when the run is cancelled, and
// does not take the lock afterwards.
func TestBaseGatesWaitEndsWithTheRun(t *testing.T) {
	f := newFixture(t)
	cfg := f.config()
	base := git(t, f.origin, "rev-parse", "main")
	release, err := f.store.LockContext(t.Context(), "base-gates-"+baseKey(base, cfg.Gates))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.engine.baseGates(ctx, cfg, base)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("baseGates still waits for the lock")
	}
}

func TestBaseGateThatTimesOutIsRed(t *testing.T) {
	f := newFixture(t)
	f.checks(`"sleep 5", "no-such-command-xyz"`, "step-timeout: 30s", "step-timeout: 1s")
	reply := gatedPlan("T", "- `sleep 5`: red at base, not this task: slow\n- `no-such-command-xyz`: red at base, must pass")
	f.script(answer{Final: reply})
	f.add("feature")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	if j := f.job(1); j.Stage != job.PlanReady {
		t.Fatalf("job = %+v", j)
	}
	contains(t, calls(t)[0].Prompt,
		"- `sleep 5`: red at base, <must pass | not this task: reason>\n",
		"- `no-such-command-xyz`: red at base, <must pass | not this task: reason>\n",
		"timed out",
		"### Failed: `no-such-command-xyz`",
	)

	run, err := f.engine.baseGates(t.Context(), f.config(), git(t, f.origin, "rev-parse", "main"))
	if err != nil {
		t.Fatal(err)
	}
	want := []plan.GateState{{Command: "sleep 5"}, {Command: "no-such-command-xyz"}}
	if got := run.States(); !slices.Equal(got, want) {
		t.Errorf("States() = %v, want %v", got, want)
	}
	if !run.Outcomes[0].TimedOut {
		t.Errorf("outcomes = %+v", run.Outcomes)
	}
}

func TestPlanThatMisstatesAGateIsAskedAgain(t *testing.T) {
	f := newFixture(t)
	bad := gatedPlan("T", "- `true`: green at base, not this task: it is slow")
	good := planText("T")
	parsed, err := plan.Parse(bad)
	if err != nil {
		t.Fatal(err)
	}
	gateErr := parsed.CheckGates([]plan.GateState{{Command: "true", Green: true}})
	if gateErr == nil {
		t.Fatal("the bad plan's gates are right")
	}
	f.script(answer{Final: bad}, answer{Final: good})
	f.add("feature")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := calls(t)
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	if strings.Contains(calls[0].Prompt, gateErr.Error()) || !strings.Contains(calls[1].Prompt, gateErr.Error()) {
		t.Errorf("the second prompt does not have, or the first has, %q", gateErr)
	}
	if j := f.job(1); j.Stage != job.PlanReady {
		t.Errorf("job = %+v", j)
	}
	if got := readFile(t, f.path(1, "plan.md")); got != good {
		t.Errorf("plan.md = %q", got)
	}

	// Twice wrong is stuck, as a reply that does not parse.
	f.script(answer{Final: bad})
	f.add("again")
	if err := f.engine.WritePlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	if j := f.job(2); j.Stage != job.Stuck || j.Next != job.Queued || !strings.Contains(j.StuckReason, gateErr.Error()) {
		t.Errorf("job = %+v", j)
	}
}

func TestBaseGatesAfterTheGatesChange(t *testing.T) {
	f := newFixture(t)
	ran := countFile(t)
	f.checks(`"echo ran >> $COUNT_FILE"`)
	cfg := f.config()
	base := git(t, f.origin, "rev-parse", "main")
	first, err := f.engine.baseGates(t.Context(), cfg, base)
	if err != nil {
		t.Fatal(err)
	}
	changed := cfg
	changed.Gates = []string{"echo ran >> $COUNT_FILE", "false"}
	second, err := f.engine.baseGates(t.Context(), changed, base)
	if err != nil {
		t.Fatal(err)
	}
	if n := ran(); n != 2 {
		t.Errorf("the gates ran %d times, want twice", n)
	}
	if len(first.Outcomes) != 1 || len(second.Outcomes) != 2 || first.Commit != base || second.Commit != base {
		t.Errorf("runs = %+v and %+v", first, second)
	}
	if dirs := f.baseGatesDirs(); len(dirs) != 2 {
		t.Fatalf("base-gates has %q, want two runs", dirs)
	}
	// The first run's outputs stay, and are what the first gates get again.
	again, err := f.engine.baseGates(t.Context(), cfg, base)
	if err != nil {
		t.Fatal(err)
	}
	if n := ran(); n != 2 || !slices.Equal(again.States(), first.States()) {
		t.Errorf("ran %d times, states %v, want 2 and %v", n, again.States(), first.States())
	}
	if !exists(again.Outcomes[0].OutputPath) {
		t.Errorf("no log at %s", again.Outcomes[0].OutputPath)
	}
}
