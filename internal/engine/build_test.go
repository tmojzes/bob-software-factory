package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/bob"
	"github.com/tmojzes/bob-software-factory/internal/fakebin"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/proc"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
)

func TestBuildPassesToChecks(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work + ` && grep -e '"Stage"' -e '"Round"' ../job.json > ../seen; ls .. >> ../seen`, Final: "done it", Cost: 0.5})
	h := f.building(specText("T"))
	j := f.steps(h, job.Checking)
	if j.BuilderTask != "fake-task-0001" {
		t.Errorf("job = %+v", j)
	}
	if j.Round != 1 || !near(j.Cost, 0.5) || !near(j.BuilderCost, 0.5) {
		t.Errorf("job = %+v", j)
	}
	contains(t, readFile(t, f.path(1, "seen")), `"Stage": "building"`, `"Round": 1`, "build.pid")
	if got := readFile(t, f.path(1, "rounds/1/build.md")); got != "done it" {
		t.Errorf("build.md = %q", got)
	}
	contains(t, readFile(t, f.path(1, "rounds/1/build.jsonl")), `"type":"result"`)

	c := fakebin.Calls(t)[0]
	if want := prompt.Build(specText("T"), []string{"Taskfile.yml"}); c.Prompt != want {
		t.Errorf("prompt = %q", c.Prompt)
	}
	if arg(c, "--resume") != "" || arg(c, "--disable-tool-groups") != "" || arg(c, "--max-cost") != "5" || arg(c, "--max-turns") != "77" {
		t.Errorf("args = %v", c.Args)
	}
}

func TestSecondRoundResumes(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test -f second.txt"`)
	f.builder(fakebin.Response{Sh: work, Cost: 0.5}, fakebin.Response{Sh: "touch second.txt && git add . && git commit --quiet -m second", Cost: 0.25})
	h := f.building(specText("T"))
	j := f.steps(h, job.Checking, job.Building)
	if j.Round != 2 || j.RoundsLeft != 2 || j.CheckedHead != "" {
		t.Errorf("job = %+v", j)
	}
	j = f.steps(h, job.Checking, job.Reviewing)
	c := fakebin.Calls(t)[1]
	if arg(c, "--resume") != "fake-task-0001" || arg(c, "--max-cost") != "5.5" {
		t.Errorf("args = %v", c.Args)
	}
	findings := readFile(t, f.path(1, "rounds/1/findings.md"))
	contains(t, findings, "test -f second.txt")
	if want := prompt.Rebuild(specText("T"), findings, nil, true, []string{"Taskfile.yml"}); c.Prompt != want {
		t.Errorf("prompt = %q", c.Prompt)
	}
	if !near(j.Cost, 0.75) || !near(j.BuilderCost, 0.75) || j.BuilderTask != "fake-task-0001" || j.Round != 2 {
		t.Errorf("job = %+v", j)
	}
}

func TestSecondRoundWithoutResume(t *testing.T) {
	for name, c := range map[string]struct {
		facts bob.Facts
		task  string
	}{
		"resuming does not work": {bob.Facts{CostCumulativeOnResume: true, MaxCostCumulativeOnResume: true, CostReadable: true}, "task"},
		"no saved task":          {bob.CurrentFacts(), ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			bob.SetFactsForTest(t, c.facts)
			f.builder(fakebin.Response{Sh: work, Cost: 0.25})
			h := f.building(specText("T"))
			h.Job.Round, h.Job.BuilderTask, h.Job.BuilderCost, h.Job.Cost = 2, c.task, 0.5, 0.5
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			writeFile(t, f.path(1, "rounds/1/findings.md"), "what was wrong")
			j := f.steps(h, job.Checking)
			call := fakebin.Calls(t)[0]
			if arg(call, "--resume") != "" || arg(call, "--max-cost") != "5" {
				t.Errorf("args = %v", call.Args)
			}
			contains(t, call.Prompt, specText("T"), "what was wrong", "Earlier work may exist on this branch")
			if j.BuilderTask != "fake-task-0001" || !near(j.BuilderCost, 0.25) || !near(j.Cost, 0.75) || j.Round != 2 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

func TestBuilderStuck(t *testing.T) {
	f := newFixture(t)
	const final = "\nSTUCK: spec contradicts itself\n\nCriterion 1.\n"
	f.builder(fakebin.Response{Sh: work, Final: final, Cost: 0.5})
	h := f.building(specText("T"))
	h.Job.Notes = []string{"the owner's note"}
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	j := f.steps(h, job.Stuck)
	if len(j.Notes) != 1 {
		t.Error("the note is lost before the builder did what it asks for")
	}
	if j.Next != job.Building || j.StuckReason != "spec contradicts itself\n\nCriterion 1." {
		t.Errorf("next %s, reason %q", j.Next, j.StuckReason)
	}
	if j.BuilderTask != "fake-task-0001" || !near(j.Cost, 0.5) || j.RoundsLeft != 3 {
		t.Errorf("job = %+v", j)
	}
	if got := readFile(t, f.path(1, "rounds/1/build.md")); got != final {
		t.Errorf("build.md = %q", got)
	}
	contains(t, readFile(t, f.path(1, "stuck.md")), "spec contradicts itself", "Stage: building")
}

func TestStuckReason(t *testing.T) {
	for final, want := range map[string]string{
		"STUCK: spec contradicts itself":      "spec contradicts itself",
		"\n \nSTUCK: why\n\nand more\n":       "why\n\nand more",
		"STUCK:\nwhy":                         "why",
		"STUCK: ":                             "the builder says it is stuck, but not why",
		"STUCK: " + strings.Repeat("ü", 3000): strings.Repeat("ü", 2000),
		"Done.\nSTUCK: not":                   "",
		"The STUCK: protocol":                 "",
		"STUCK without a colon":               "",
		"":                                    "",
	} {
		if got, ok := stuckReason(final); got != want || ok != (want != "") {
			t.Errorf("stuckReason(%.30q) = %.60q, %v", final, got, ok)
		}
	}
}

func TestBuilderStuckOnlyCountsIfTheCallSucceeded(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Final: "STUCK: no", Status: "failed"}, fakebin.Response{Sh: work})
	f.steps(f.building(specText("T")), job.Checking)
}

func TestStepLimits(t *testing.T) {
	for name, c := range map[string]struct {
		response fakebin.Response
		timeout  string
		reason   string
	}{
		"cost":    {fakebin.Response{ErrorEvent: "limit", Cost: 5, Final: "half done"}, "30s", "cost limit"},
		"turns":   {fakebin.Response{ErrorEvent: "limit", Cost: 1, Final: "half done"}, "30s", "turn limit"},
		"timeout": {fakebin.Response{Sleep: time.Minute}, "1s", "timed out"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"exit 0"`, "30s", c.timeout)
			f.builder(c.response)
			h := f.building(specText("T"))
			h.Job.Notes = []string{"a note"}
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			j := f.steps(h, job.Stuck)
			if j.Next != job.Building || !strings.Contains(j.StuckReason, c.reason) {
				t.Errorf("job = %+v", j)
			}
			if !near(j.Cost, c.response.Cost) || !near(j.BuilderCost, c.response.Cost) || len(j.Notes) != 1 {
				t.Errorf("job = %+v", j)
			}
			if name != "timeout" && (j.BuilderTask != "fake-task-0001" || readFile(t, f.path(1, "rounds/1/build.md")) != "half done") {
				t.Errorf("job = %+v", j)
			}
			if n := len(fakebin.Calls(t)); n != 1 {
				t.Errorf("%d calls, want 1", n)
			}
		})
	}
	t.Run("budget", func(t *testing.T) {
		f := newFixture(t)
		f.builder()
		h := f.building(specText("T"))
		h.Job.Cost = h.Job.CostBudget
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
		j := f.steps(h, job.Stuck)
		if j.Next != job.Building || !strings.Contains(j.StuckReason, "budget") || len(fakebin.Calls(t)) != 0 {
			t.Errorf("job = %+v", j)
		}
	})
}

// What a resumed task spent before it was stopped is not known, so the next
// build starts a new task, which that cannot hold back.
func TestInterruptedResumeStartsAfresh(t *testing.T) {
	for name, stop := range map[string]func(f *fixture, h *job.Handle) job.Job{
		"timeout": func(f *fixture, h *job.Handle) job.Job {
			f.checks(`"false"`, "30s", "1s")
			defer f.checks(`"false"`)
			j := f.steps(h, job.Stuck)
			if !strings.Contains(j.StuckReason, "timed out") {
				f.t.Errorf("job = %+v", j)
			}
			return j
		},
		"cancel": func(f *fixture, h *job.Handle) job.Job {
			if err := f.engine.buildStep(cancelWhen(f.t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
				f.t.Fatalf("err = %v", err)
			}
			return f.job(1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.builder(fakebin.Response{Sh: work, Cost: 0.5}, fakebin.Response{Sh: "touch ../started", Sleep: time.Minute, Cost: 4.9}, fakebin.Response{Sh: work, Cost: 0.25})
			f.checks(`"false"`)
			h := f.building(specText("T"))
			f.steps(h, job.Checking, job.Building)
			h.Job = f.job(1)
			j := stop(f, h)
			if j.BuilderTask != "" || j.BuilderCost != 0 || !near(j.Cost, 0.5) {
				t.Errorf("job = %+v", j)
			}
			f.set(h, func(j *job.Job) { j.Stage = job.Building })
			j = f.steps(h, job.Checking)
			c := fakebin.Calls(t)[2]
			if arg(c, "--resume") != "" || arg(c, "--max-cost") != "5" {
				t.Errorf("args = %v", c.Args)
			}
			contains(t, c.Prompt, "Earlier work may exist")
			if arg(fakebin.Calls(t)[1], "--resume") != "fake-task-0001" {
				t.Error("it was not resumed, so this test proves nothing")
			}
			if j.BuilderTask != "fake-task-0002" || !near(j.BuilderCost, 0.25) || !near(j.Cost, 0.75) {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

func TestBuildFailedRetriedOnce(t *testing.T) {
	failure := fakebin.Response{NoResult: true, Exit: 1}
	failedWithResult := fakebin.Response{Status: "failed", Cost: 0.5}
	good := fakebin.Response{Sh: work, Cost: 0.25}
	for _, c := range []struct {
		name      string
		responses []fakebin.Response
		want      job.Stage
		cost      float64
	}{
		{"then good", []fakebin.Response{failure, good}, job.Checking, 0.25},
		{"with a result, then good", []fakebin.Response{failedWithResult, good}, job.Checking, 0.75},
		{"twice", []fakebin.Response{failure, failure, good}, job.Stuck, 0},
		{"then limit", []fakebin.Response{failure, {ErrorEvent: "limit", Cost: 0.5}, good}, job.Stuck, 0.5},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.builder(c.responses...)
			h := f.building(specText("T"))
			h.Job.Notes = []string{"the owner's note"}
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			j := f.steps(h, c.want)
			calls := fakebin.Calls(t)
			if len(calls) != 2 || !near(j.Cost, c.cost) {
				t.Fatalf("%d calls, job = %+v", len(calls), j)
			}
			for _, call := range calls {
				if arg(call, "--resume") != "" {
					t.Errorf("args = %v", call.Args)
				}
				contains(t, call.Prompt, "the owner's note")
			}
			if c.want == job.Stuck && (j.Next != job.Building || !strings.Contains(j.StuckReason, "bob failed") || len(j.Notes) != 1) {
				t.Errorf("job = %+v", j)
			}
			if c.want == job.Checking && len(j.Notes) != 0 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// A failed attempt may have committed something.
func TestRetryIsToldOfEarlierWork(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{NoResult: true, Exit: 1}, fakebin.Response{Sh: work})
	f.steps(f.building(specText("T")), job.Checking)
	contains(t, fakebin.Calls(t)[0].Prompt, "You implement the spec below")
	contains(t, fakebin.Calls(t)[1].Prompt, "Earlier work may exist")
}

func TestUnknownTaskIsRetriedFresh(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work, Cost: 0.25})
	h := f.building(specText("T"))
	h.Job.BuilderTask, h.Job.BuilderCost, h.Job.Cost = "gone", 3, 3
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	j := f.steps(h, job.Checking)
	calls := fakebin.Calls(t)
	if len(calls) != 2 || arg(calls[0], "--resume") != "gone" || arg(calls[0], "--max-cost") != "8" ||
		arg(calls[1], "--resume") != "" || arg(calls[1], "--max-cost") != "5" {
		t.Errorf("calls = %+v", calls)
	}
	if j.BuilderTask != "fake-task-0001" || !near(j.BuilderCost, 0.25) || !near(j.Cost, 3.25) {
		t.Errorf("job = %+v", j)
	}
}

func TestBuildHaltsOnWhatIsNotTheJobsFault(t *testing.T) {
	for name, c := range map[string]struct {
		responses []fakebin.Response
		want      string
	}{
		"unavailable":          {[]fakebin.Response{{Stderr: noKey, NoResult: true, Exit: 1}}, noKey},
		"unavailable on retry": {[]fakebin.Response{{NoResult: true, Exit: 1}, {Stderr: noKey, NoResult: true, Exit: 1}}, noKey},
		"cannot be saved":      {[]fakebin.Response{{Sh: breakSaving, NoResult: true, Exit: 1}}, "job.json"},
		"saved only in part":   {[]fakebin.Response{{Sh: breakSaving, Status: "failed", Cost: 0.5}}, "job.json"},
		"no build.md":          {[]fakebin.Response{{Sh: "mkdir ../rounds/1/build.md", ErrorEvent: "limit", Cost: 0.5}}, "build.md"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.builder(c.responses...)
			h := f.building(specText("T"))
			h.Job.Notes = []string{"a note"}
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			err := f.step(h)
			if err == nil || isOwnFault(err) {
				t.Fatalf("err = %v", err)
			}
			contains(t, err.Error(), "job 1", c.want)
			if n := len(fakebin.Calls(t)); n != len(c.responses) {
				t.Errorf("%d calls, want %d", n, len(c.responses))
			}
			if exists(f.path(1, "stuck.md")) {
				t.Error("there is a stuck.md")
			}
			if strings.HasPrefix(c.want, "job.json") {
				return
			}
			if j := f.job(1); j.Stage != job.Building || len(j.Notes) != 1 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

// cancelWhen cancels the context that it returns once path exists.
func cancelWhen(t *testing.T, path string) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		for !exists(path) && ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	return ctx
}

func TestInterruptedBuildWithoutFindings(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work + " && touch ../started", Sleep: time.Minute}, fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	if err := f.engine.buildStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	f.steps(h, job.Checking)
	p := fakebin.Calls(t)[1].Prompt
	contains(t, p, "Earlier work may exist", "may be unfinished")
	if strings.Contains(p, "to fix what is listed below") {
		t.Errorf("nothing is listed to fix:\n%s", p)
	}
}

func TestInterruptedBuildIsRepeated(t *testing.T) {
	f := newFixture(t)
	f.builder(
		fakebin.Response{Sh: work + " && touch ../started .git/index.lock", Sleep: time.Minute},
		fakebin.Response{Sh: "cp ../rounds/1/build.jsonl ../seen.jsonl; ls ../rounds/1 > ../seen; " + work, Final: "done"})
	h := f.building(specText("T"))
	h.Job.Notes = []string{"the owner's note"}
	if err := f.engine.buildStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	j := f.job(1)
	if j.Stage != job.Building || j.Round != 1 || j.BuilderTask != "" || len(j.Notes) != 1 || exists(f.path(1, "stuck.md")) {
		t.Errorf("job = %+v", j)
	}
	// What a factory that was killed leaves behind.
	writeFile(t, f.path(1, "rounds/1/build.md"), "stale")
	ended := f.orphan(1, "build.pid")
	j = f.steps(h, job.Checking)
	if !ended() {
		t.Error("the interrupted builder is still running")
	}
	if j.Round != 1 || j.RoundsLeft != 3 || len(j.Notes) != 0 {
		t.Errorf("job = %+v", j)
	}
	if strings.Contains(readFile(t, f.path(1, "seen")), "build.md") || strings.Count(readFile(t, f.path(1, "rounds/1/build.jsonl")), "the owner's note") != 1 {
		t.Error("files of the interrupted attempt were kept")
	}
	// The first attempt committed, which a new task has to be told.
	contains(t, fakebin.Calls(t)[1].Prompt, "Earlier work may exist", "the owner's note", specText("T"))
}

// bobFunc is a Bob that only the test knows.
type bobFunc func(context.Context, bob.Request) (bob.Result, error)

func (f bobFunc) Run(ctx context.Context, r bob.Request) (bob.Result, error) { return f(ctx, r) }

// A factory may be killed more than once.
func TestInterruptedBeforeBobStarts(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work + " && touch ../started", Sleep: time.Minute}, fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	if err := f.engine.buildStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	real := f.engine.Bob
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		f.engine.Bob = bobFunc(func(ctx context.Context, r bob.Request) (bob.Result, error) {
			cancel()
			return bob.Result{}, ctx.Err()
		})
		h.Job = f.job(1)
		if err := f.engine.buildStep(ctx, h, f.config()); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if exists(f.path(1, "rounds/1/build.jsonl")) {
			t.Fatal("the log is still there, so this test proves nothing")
		}
	}
	f.engine.Bob = real
	f.steps(h, job.Checking)
	contains(t, fakebin.Calls(t)[1].Prompt, "Earlier work may exist")
}

// The marker is saved before what else tells of an earlier run is removed.
func TestBuilderMarkerIsSavedFirst(t *testing.T) {
	f := newFixture(t)
	f.builder()
	h := f.building(specText("T"))
	h.Job.Round = 1
	writeFile(t, f.path(1, "rounds/1/build.jsonl"), "x")
	// As if it had been killed while it removed files.
	writeFile(t, f.path(1, "rounds/1/build.md/x"), "x")
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	if err := f.step(h); err == nil {
		t.Fatal("no error")
	}
	if j := f.job(1); !j.BuilderBegun {
		t.Errorf("job = %+v", j)
	}
}

func TestOwnFaults(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("%w: %w", gitx.ErrClone, proc.ErrTimeout),
		fmt.Errorf("x: %w", errBobTimeout),
		bob.ErrCostLimit, bob.ErrTurnLimit, bob.ErrFailed, errBudget, errNoSpec,
	} {
		if !isOwnFault(err) {
			t.Errorf("%v is the job's own fault", err)
		}
	}
	for _, err := range []error{
		fmt.Errorf("git fetch: %w", proc.ErrTimeout), bob.ErrUnavailable, errSpecChanged, os.ErrPermission, nil,
		fmt.Errorf("%w: %w", bob.ErrUnavailable, bob.ErrFailed),
	} {
		if isOwnFault(err) {
			t.Errorf("%v is not the job's fault", err)
		}
	}
}

func TestStepsNeedTheApprovedSpec(t *testing.T) {
	f := newFixture(t)
	f.builder()
	h := f.building(specText("T"))
	writeFile(t, f.path(1, "spec.md"), naming("Taskfile.yml"))
	for _, stage := range []job.Stage{job.Building, job.Checking} {
		h.Job.Stage = stage
		if err := h.Save(); err != nil {
			t.Fatal(err)
		}
		if err := f.step(h); !errors.Is(err, errSpecChanged) || isOwnFault(err) {
			t.Errorf("%s: err = %v", stage, err)
		}
		if j := f.job(1); j.Stage != stage {
			t.Errorf("job = %+v", j)
		}
	}
	if len(fakebin.Calls(t)) != 0 {
		t.Error("Bob was called")
	}
}

func TestBuilderIsToldOfWrongBranch(t *testing.T) {
	f := newFixture(t)
	f.builder(fakebin.Response{Sh: work})
	h := f.building(specText("T"))
	f.clone("checkout", "--quiet", "-b", "elsewhere")
	j := f.steps(h, job.Checking)
	contains(t, fakebin.Calls(t)[0].Prompt, "branch elsewhere", "Check out "+j.Branch)
	if len(j.Notes) != 0 {
		t.Errorf("job = %+v", j)
	}
}
