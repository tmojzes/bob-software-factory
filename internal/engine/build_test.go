package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/proc"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

func TestBuildPassesToChecks(t *testing.T) {
	f := newFixture(t)
	f.builder(answer{Sh: work + ` && grep -e '"Stage"' -e '"Round"' ../job.json > ../seen; ls .. >> ../seen`, Final: "done it", Cost: 0.5})
	h := f.building(specText("T"))
	j := f.steps(h, job.Checking)
	if j.Round != 1 || j.Cost != tokens(0.5) {
		t.Errorf("job = %+v", j)
	}
	contains(t, readFile(t, f.path(1, "seen")), `"Stage": "building"`, `"Round": 1`)
	if got := readFile(t, f.path(1, "rounds/1/build.md")); got != "done it" {
		t.Errorf("build.md = %q", got)
	}
	contains(t, readFile(t, f.path(1, "rounds/1/build.jsonl")), `"kind":"final"`)

	c := calls(t)[0]
	if want := prompt.Build(specText("T"), []string{"Taskfile.yml"}); c.Prompt != want {
		t.Errorf("prompt = %q", c.Prompt)
	}
	if c.Agent != runtime.Builder || c.Model != "builder-model" || c.Dir == "" || c.ReadOnly ||
		c.TranscriptPath != f.path(1, "rounds/1/build.jsonl") || c.PIDFile != f.path(1, "build.pid") {
		t.Errorf("request = %+v", c)
	}
	if arg(c, "--resume") != "" || arg(c, "--disable-tool-groups") != "" || arg(c, "--max-cost") != "5" || arg(c, "--max-turns") != "2" {
		t.Errorf("request = %+v", c)
	}
	// The tool step gets the always-protected paths too, not only the ones the
	// config lists, so write_file and edit_file refuse .factory.yml and
	// .factory/ before the round-end check sees them.
	if want := []string{".factory.yml", ".factory/", "Taskfile.yml"}; !slicesEqual(c.Protected, want) || len(c.AllowedProtected) != 0 {
		t.Errorf("protected = %v, allowed = %v, want %v", c.Protected, c.AllowedProtected, want)
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSecondRoundResumes(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test -f second.txt"`)
	f.builder(answer{Sh: work, Cost: 0.5}, answer{Sh: "touch second.txt && git add . && git commit --quiet -m second", Cost: 0.25})
	h := f.building(specText("T"))
	j := f.steps(h, job.Checking, job.Building)
	if j.Round != 2 || j.RoundsLeft != 2 || j.CheckedHead != "" {
		t.Errorf("job = %+v", j)
	}
	j = f.steps(h, job.Checking, job.Reviewing)
	builders := callsTo(t, "builder")
	c := builders[1]
	// The next round is a new transcript in its own round directory, so it
	// starts afresh and is told that earlier work may exist.
	if c.Resume || arg(c, "--max-cost") != "5" {
		t.Errorf("request = %+v", c)
	}
	findings := readFile(t, f.path(1, "rounds/1/findings.md"))
	contains(t, findings, "test -f second.txt")
	if want := prompt.Rebuild(specText("T"), findings, nil, false, []string{"Taskfile.yml"}); c.Prompt != want {
		t.Errorf("prompt = %q", c.Prompt)
	}
	if j.Cost != tokens(0.75) || j.Round != 2 {
		t.Errorf("job = %+v", j)
	}
}

// A round with no transcript to resume starts the conversation afresh.
func TestSecondRoundWithoutResume(t *testing.T) {
	f := newFixture(t)
	f.builder(answer{Sh: work, Cost: 0.25})
	h := f.building(specText("T"))
	h.Job.Round, h.Job.Cost = 2, tokens(0.5)
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.path(1, "rounds/1/findings.md"), "what was wrong")
	j := f.steps(h, job.Checking)
	call := calls(t)[0]
	if call.Resume || arg(call, "--max-cost") != "5" {
		t.Errorf("request = %+v", call)
	}
	contains(t, call.Prompt, specText("T"), "what was wrong", "Earlier work may exist on this branch")
	if j.Cost != tokens(0.75) || j.Round != 2 {
		t.Errorf("job = %+v", j)
	}
}

func TestBuilderStuck(t *testing.T) {
	f := newFixture(t)
	const final = "\nSTUCK: spec contradicts itself\n\nCriterion 1.\n"
	f.builder(answer{Sh: work, Final: final, Cost: 0.5})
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
	if j.Cost != tokens(0.5) || j.RoundsLeft != 3 {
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
	f.builder(answer{Final: "STUCK: no", Status: "failed"}, answer{Sh: work})
	f.steps(f.building(specText("T")), job.Checking)
}

func TestStepLimits(t *testing.T) {
	for name, c := range map[string]struct {
		response answer
		timeout  string
		reason   string
	}{
		"cost":    {answer{ErrorEvent: "limit", Cost: 5}, "30s", "token limit"},
		"turns":   {answer{ErrorEvent: "limit", Cost: 1}, "30s", "turn limit"},
		"timeout": {answer{Sleep: time.Minute}, "1s", "timed out"},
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
			if j.Cost != tokens(c.response.Cost) || len(j.Notes) != 1 {
				t.Errorf("job = %+v", j)
			}
			if n := len(calls(t)); n != 1 {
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
		if j.Next != job.Building || !strings.Contains(j.StuckReason, "budget") || len(calls(t)) != 0 {
			t.Errorf("job = %+v", j)
		}
	})
}

// An interrupted attempt's transcript is resumed by the next build.
func TestInterruptedAttemptIsResumed(t *testing.T) {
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
			f.builder(answer{Sh: work, Cost: 0.5}, answer{Sh: "touch ../started", Sleep: time.Minute, Cost: 4.9}, answer{Sh: work, Cost: 0.25})
			f.checks(`"false"`)
			h := f.building(specText("T"))
			f.steps(h, job.Checking, job.Building)
			h.Job = f.job(1)
			j := stop(f, h)
			// The interrupted attempt spent nothing it could report.
			if !j.BuilderBegun || j.Cost != tokens(0.5) {
				t.Errorf("job = %+v", j)
			}
			f.set(h, func(j *job.Job) { j.Stage = job.Building })
			j = f.steps(h, job.Checking)
			builders := callsTo(t, "builder")
			c := builders[2]
			if !c.Resume || arg(c, "--max-cost") != "5" {
				t.Errorf("request = %+v", c)
			}
			contains(t, c.Prompt, "continuing the work you did earlier")
			if j.Cost != tokens(0.75) {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

func TestBuildFailedRetriedOnce(t *testing.T) {
	failure := answer{NoResult: true, Exit: 1}
	failedWithResult := answer{Status: "failed", Cost: 0.5}
	good := answer{Sh: work, Cost: 0.25}
	for _, c := range []struct {
		name      string
		responses []answer
		want      job.Stage
		cost      float64
	}{
		{"then good", []answer{failure, good}, job.Checking, 0.25},
		{"with a result, then good", []answer{failedWithResult, good}, job.Checking, 0.75},
		{"twice", []answer{failure, failure, good}, job.Stuck, 0},
		{"then limit", []answer{failure, {ErrorEvent: "limit", Cost: 0.5}, good}, job.Stuck, 0.5},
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
			steps := calls(t)
			if len(steps) != 2 || j.Cost != tokens(c.cost) {
				t.Fatalf("%d calls, job = %+v", len(steps), j)
			}
			for _, call := range steps {
				if call.Resume {
					t.Errorf("request = %+v", call)
				}
				contains(t, call.Prompt, "the owner's note")
			}
			if c.want == job.Stuck && (j.Next != job.Building || !strings.Contains(j.StuckReason, "step failed") || len(j.Notes) != 1) {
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
	f.builder(answer{NoResult: true, Exit: 1}, answer{Sh: work})
	f.steps(f.building(specText("T")), job.Checking)
	contains(t, calls(t)[0].Prompt, "You implement the spec below")
	contains(t, calls(t)[1].Prompt, "Earlier work may exist")
}

// A resume that fails is the job's own fault, so the next attempt starts
// afresh.
func TestFailedResumeIsRetriedFresh(t *testing.T) {
	f := newFixture(t)
	f.builder(answer{NoResult: true, Exit: 1}, answer{Sh: work, Cost: 0.25})
	h := f.building(specText("T"))
	// What an interrupted attempt left for the next one to resume.
	writeFile(t, f.path(1, "rounds/1/build.jsonl"),
		`{"type":"message","message":{"role":"user","content":"ROLE: builder\nearlier"}}`+"\n")
	h.Job.Cost = tokens(3)
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	j := f.steps(h, job.Checking)
	steps := calls(t)
	if len(steps) != 2 || !steps[0].Resume || steps[1].Resume ||
		arg(steps[0], "--max-cost") != "5" || arg(steps[1], "--max-cost") != "5" {
		t.Errorf("requests = %+v", steps)
	}
	if j.Cost != tokens(3.25) {
		t.Errorf("job = %+v", j)
	}
}

func TestBuildHaltsOnWhatIsNotTheJobsFault(t *testing.T) {
	for name, c := range map[string]struct {
		responses []answer
		want      string
	}{
		"unavailable":          {[]answer{{Stderr: noKey, NoResult: true, Exit: 1}}, noKey},
		"unavailable on retry": {[]answer{{NoResult: true, Exit: 1}, {Stderr: noKey, NoResult: true, Exit: 1}}, noKey},
		"cannot be saved":      {[]answer{{Sh: breakSaving, NoResult: true, Exit: 1}}, "job.json"},
		"saved only in part":   {[]answer{{Sh: breakSaving, Status: "failed", Cost: 0.5}}, "job.json"},
		"no build.md":          {[]answer{{Sh: "mkdir ../rounds/1/build.md", Final: "done"}}, "build.md"},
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
			if n := len(calls(t)); n != len(c.responses) {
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
	f.builder(answer{Sh: work + " && touch ../started", Sleep: time.Minute}, answer{Sh: work})
	h := f.building(specText("T"))
	if err := f.engine.buildStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	f.steps(h, job.Checking)
	p := calls(t)[1].Prompt
	contains(t, p, "continuing the work you did earlier", "may be unfinished")
	if strings.Contains(p, "to fix what is listed below") {
		t.Errorf("nothing is listed to fix:\n%s", p)
	}
}

func TestInterruptedBuildIsRepeated(t *testing.T) {
	f := newFixture(t)
	f.builder(
		answer{Sh: work + " && touch ../started .git/index.lock", Sleep: time.Minute},
		answer{Sh: "cp ../rounds/1/build.jsonl ../seen.jsonl; ls ../rounds/1 > ../seen; " + work, Final: "done"})
	h := f.building(specText("T"))
	h.Job.Notes = []string{"the owner's note"}
	if err := f.engine.buildStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	j := f.job(1)
	if j.Stage != job.Building || j.Round != 1 || j.Cost != 0 || len(j.Notes) != 1 || exists(f.path(1, "stuck.md")) {
		t.Errorf("job = %+v", j)
	}
	// What a factory that was killed leaves behind.
	writeFile(t, f.path(1, "rounds/1/build.md"), "stale")
	ended := f.running(1, "build.pid")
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
	// The first attempt committed, and the next one continues it.
	contains(t, calls(t)[1].Prompt, "continuing the work you did earlier", "the owner's note", specText("T"))
}

// runnerFunc is a Runner that only the test knows.
type runnerFunc func(context.Context, runtime.Request) (runtime.Result, error)

func (f runnerFunc) Run(ctx context.Context, r runtime.Request) (runtime.Result, error) { return f(ctx, r) }

// A factory may be killed more than once, before the agents' transcript is
// made.
func TestInterruptedBeforeTheAgentStarts(t *testing.T) {
	f := newFixture(t)
	f.builder(answer{Sh: work + " && touch ../started", Sleep: time.Minute}, answer{Sh: work})
	h := f.building(specText("T"))
	if err := f.engine.buildStep(cancelWhen(t, f.path(1, "started")), h, f.config()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	real := f.engine.Runner
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		f.engine.Runner = runnerFunc(func(ctx context.Context, r runtime.Request) (runtime.Result, error) {
			cancel()
			return runtime.Result{}, ctx.Err()
		})
		h.Job = f.job(1)
		if err := f.engine.buildStep(ctx, h, f.config()); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if j := f.job(1); j.Stage != job.Building || exists(f.path(1, "stuck.md")) {
			t.Fatalf("job = %+v", j)
		}
	}
	f.engine.Runner = real
	f.steps(h, job.Checking)
	contains(t, calls(t)[1].Prompt, "continuing the work you did earlier")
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
		runtime.ErrCostLimit, runtime.ErrTurnLimit, runtime.ErrFailed, errBudget, errNoSpec,
	} {
		if !isOwnFault(err) {
			t.Errorf("%v is the job's own fault", err)
		}
	}
	for _, err := range []error{
		fmt.Errorf("git fetch: %w", proc.ErrTimeout), runtime.ErrUnavailable, errSpecChanged, os.ErrPermission, nil,
		fmt.Errorf("%w: %w", runtime.ErrUnavailable, runtime.ErrFailed),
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
	if len(calls(t)) != 0 {
		t.Error("Bob was called")
	}
}

func TestBuilderIsToldOfWrongBranch(t *testing.T) {
	f := newFixture(t)
	f.builder(answer{Sh: work})
	h := f.building(specText("T"))
	f.clone("checkout", "--quiet", "-b", "elsewhere")
	j := f.steps(h, job.Checking)
	contains(t, calls(t)[0].Prompt, "branch elsewhere", "Check out "+j.Branch)
	if len(j.Notes) != 0 {
		t.Errorf("job = %+v", j)
	}
}
