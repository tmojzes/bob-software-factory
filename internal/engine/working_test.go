package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/proc"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// askedNext is in the prompt of the manager's next decision, and in no other.
const askedNext = "What you decide: the work of this pass"

// decision is the manager's next decision with one piece for each
// instruction, and the failures it counts.
func decision(failures map[string]int, instructions ...string) answer {
	n := decide.Next{Failures: failures}
	if n.Failures == nil {
		n.Failures = map[string]int{}
	}
	for _, text := range instructions {
		n.Pieces = append(n.Pieces, decide.Piece{Instruction: text, Area: "."})
	}
	data, err := json.Marshal(n)
	if err != nil {
		panic(err)
	}
	return answer{Final: string(data)}
}

// manager answers the manager's next decisions in order.
func manager(responses ...answer) rule {
	return rule{Match: askedNext, Responses: responses}
}

// nexts are the next decisions in the job's decision log.
func (f *fixture) nexts(id int) []decide.Record {
	f.t.Helper()
	records, err := decide.Read(f.path(id, "decisions.jsonl"))
	if err != nil {
		f.t.Fatal(err)
	}
	var out []decide.Record
	for _, r := range records {
		if r.Kind == "next" {
			out = append(out, r)
		}
	}
	return out
}

// stallAfter makes the base branch's config stall a job after n passes.
func (f *fixture) stallAfter(n string, gates string) {
	f.t.Helper()
	f.checks(gates, "auto-publish: true", "auto-publish: false",
		"step-turns: 2 }", "step-turns: 2, stall-passes: "+n+" }")
}

func TestOnePassToReady(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test -f done.txt"`, "auto-publish: true", "auto-publish: false")
	f.rules(
		manager(decision(nil, "Write done.txt")),
		worker("Write done.txt", answer{Sh: commits("done.txt", "done")}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Ready || j.Pass != 1 || j.CheckedHead == "" || j.ReviewedHead != j.CheckedHead {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	if n := len(f.nexts(1)); n != 1 {
		t.Errorf("%d next decisions", n)
	}
	if len(callsTo(t, "worker")) != 1 || len(callsTo(t, "manager")) != 1 || len(callsTo(t, "reviewer")) != 3 {
		t.Errorf("calls = %+v", calls(t))
	}
	// The task branch is the commit that was checked.
	if head := git(t, f.path(1, "task"), "rev-parse", "HEAD"); head != j.CheckedHead || j.TaskHead != head {
		t.Errorf("task head %s, job = %+v", head, j)
	}
}

func TestRedGateTakesAnotherPass(t *testing.T) {
	f := newFixture(t)
	gate := "test -f second.txt || { echo second.txt is missing; exit 1; }"
	f.checks(`"`+gate+`"`, "auto-publish: true", "auto-publish: false")
	f.rules(
		manager(decision(nil, "Write first.txt"), decision(map[string]int{gate: 1}, "Write second.txt")),
		worker("Write first.txt", answer{Sh: commits("first.txt", "first")}),
		worker("Write second.txt", answer{Sh: commits("second.txt", "second")}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Ready || j.Pass != 2 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	asked := callsTo(t, "manager")
	if len(asked) != 2 {
		t.Fatalf("manager calls = %+v", asked)
	}
	contains(t, asked[1].Prompt, "This is pass 2.", "second.txt is missing", gate, "Write first.txt")
	if len(callsTo(t, "reviewer")) != 3 {
		t.Errorf("reviewers = %d", len(callsTo(t, "reviewer")))
	}
	if j.Progress == nil || len(j.Progress) != 1 || len(j.Progress[0].Red) != 1 || j.Progress[0].Failures[gate] != 1 {
		t.Errorf("progress = %+v", j.Progress)
	}
}

func TestPassSurvivesACrash(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	// The second worker waits until the first one's piece is saved as done.
	slow := `until grep -q '"State": "done"' ../../job.json; do sleep 0.05; done; touch ../../started`
	f.rules(
		manager(decision(nil, "Write a.txt", "Write b.txt")),
		worker("Write a.txt", answer{Sh: commits("a.txt", "a")}),
		worker("Write b.txt", answer{Sh: slow, Sleep: time.Minute}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	if err := f.engine.Run(cancelWhen(t, f.path(1, "started"))); err == nil {
		t.Fatal("the run was not stopped")
	}
	j := f.job(1)
	if j.Stage != job.Working || j.Phase != job.PhaseWork || !slicesEqual(states(j), []string{pieceDone, pieceTodo}) {
		t.Fatalf("job = %+v", j)
	}

	f.rules(
		manager(decision(nil, "Asked again")),
		worker("Write a.txt", answer{Sh: commits("a.txt", "again")}),
		worker("Write b.txt", answer{Sh: commits("b.txt", "b")}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.run()
	j = f.job(1)
	if j.Stage != job.Ready || j.Pass != 1 || !slicesEqual(states(j), []string{pieceMerged, pieceMerged}) {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	workers := callsTo(t, "worker")
	if len(workers) != 1 || workers[0].Agent != runtime.Worker(2) || len(callsTo(t, "manager")) != 0 {
		t.Errorf("calls = %+v", calls(t))
	}
	if n := len(f.nexts(1)); n != 1 {
		t.Errorf("%d next decisions", n)
	}
	// Each worker's commit is in the task branch once.
	subjects := strings.Fields(git(t, f.path(1, "task"), "log", "--format=%s"))
	if n, m := strings.Count(strings.Join(subjects, " "), "a.txt"), strings.Count(strings.Join(subjects, " "), "b.txt"); n != 1 || m != 1 {
		t.Errorf("history: %q", subjects)
	}
	if got := git(t, f.path(1, "task"), "show", "HEAD:a.txt"); got != "a" {
		t.Errorf("a.txt = %q", got)
	}
}

func TestRedGateThatDoesNotMoveStalls(t *testing.T) {
	f := newFixture(t)
	gate := "echo it fails the same way; exit 1"
	f.stallAfter("2", `"`+gate+`"`)
	f.rules(
		manager(
			decision(nil, "Fix it"),
			decision(map[string]int{gate: 3}, "Fix it"),
			decision(map[string]int{gate: 2}, "Fix it"),
			decision(map[string]int{gate: 1}, "Fix it"),
		),
		worker("Fix it", answer{Sh: work}),
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Stuck || !strings.Contains(j.StuckReason, "no progress in 2 passes in a row") || j.Pass != 4 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	if j.Next != job.Stage(job.PhaseNext) || len(callsTo(t, "worker")) != 3 || len(callsTo(t, "reviewer")) != 0 {
		t.Errorf("job = %+v, calls = %+v", j, calls(t))
	}
	contains(t, readFile(t, f.path(1, "stuck.md")), "no progress in 2 passes in a row", "it fails the same way")
}

func TestReviewFindingsThatDoNotShrinkStall(t *testing.T) {
	f := newFixture(t)
	f.stallAfter("2", `"true"`)
	twice := "VERDICT: CHANGES\n\nwork.txt:1: it does not work\nwork.txt:2: nor does this\n"
	f.rules(
		manager(decision(nil, "Do the work")),
		worker("Do the work", answer{Sh: work}),
		rule{Match: "ROLE: reviewer security", Responses: []answer{{Final: twice}}},
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Stuck || !strings.Contains(j.StuckReason, "no progress in 2 passes in a row") || j.Pass != 4 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	if len(j.Progress) != 3 {
		t.Fatalf("progress = %+v", j.Progress)
	}
	for _, open := range j.Progress {
		if open.Findings != 2 || len(open.Red) != 0 {
			t.Errorf("progress = %+v", j.Progress)
		}
	}
	// The manager was told what the reviewer found.
	asked := callsTo(t, "manager")
	contains(t, asked[len(asked)-1].Prompt, "nor does this")
}

func TestManagerWithoutAUsableDecision(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	f.rules(
		manager(answer{Final: "I would rather not."}, answer{Final: "Still no."}, decision(nil, "Do the work")),
		worker("Do the work", answer{Sh: work}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.approved()
	f.run()
	one, two := f.job(1), f.job(2)
	if one.Stage != job.Stuck || one.Next != job.Stage(job.PhaseNext) || one.BobFailed ||
		!strings.Contains(one.StuckReason, "no usable decision") {
		t.Errorf("job 1 = %+v", one)
	}
	if two.Stage != job.Ready {
		t.Errorf("job 2 = %+v\n%s", two, f.out)
	}
	if n := len(f.nexts(1)); n != 0 {
		t.Errorf("%d decisions saved for job 1", n)
	}
}

func TestStepsChangeWithoutTheOwner(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	steps := decision(nil, "Do the work")
	steps.Final = strings.Replace(steps.Final, `"pieces"`, `"steps":["Retry twice.","Log each retry."],"pieces"`, 1)
	f.rules(
		manager(steps),
		worker("Do the work", answer{Sh: work}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Ready {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	md := readFile(t, f.path(1, "plan.md"))
	contains(t, md, "## Steps\n1. Retry twice.\n2. Log each retry.\n")
	if plan.Hash([]byte(md)) != j.PlanHash {
		t.Error("PlanHash does not match plan.md")
	}
	// The workers and the reviewers read the new plan.
	contains(t, callsTo(t, "worker")[0].Prompt, "Log each retry.")
	contains(t, callsTo(t, "reviewer")[0].Prompt, "Log each retry.")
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

type runnerFunc func(context.Context, runtime.Request) (runtime.Result, error)

func (f runnerFunc) Run(ctx context.Context, r runtime.Request) (runtime.Result, error) {
	return f(ctx, r)
}

func TestStuckReason(t *testing.T) {
	for final, want := range map[string]string{
		"STUCK: plan contradicts itself":      "plan contradicts itself",
		"\n \nSTUCK: why\n\nand more\n":       "why\n\nand more",
		"STUCK:\nwhy":                         "why",
		"STUCK: ":                             "it says it is stuck, but not why",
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

func TestOwnFaults(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("%w: %w", gitx.ErrClone, proc.ErrTimeout),
		fmt.Errorf("x: %w", errBobTimeout),
		runtime.ErrTurnLimit, runtime.ErrFailed, errNoPlan, errNoDecision,
	} {
		if !isOwnFault(err) {
			t.Errorf("%v is the job's own fault", err)
		}
	}
	for _, err := range []error{
		fmt.Errorf("git fetch: %w", proc.ErrTimeout), runtime.ErrUnavailable, errPlanChanged, os.ErrPermission, nil,
		fmt.Errorf("%w: %w", runtime.ErrUnavailable, runtime.ErrFailed),
	} {
		if isOwnFault(err) {
			t.Errorf("%v is not the job's fault", err)
		}
	}
}

// Every phase works for the plan that was approved, and changes nothing for
// another.
func TestStepsNeedTheApprovedPlan(t *testing.T) {
	f := newFixture(t)
	f.workers()
	h := f.started(planText("T"))
	writeFile(t, f.path(1, "plan.md"), naming("Taskfile.yml"))
	for _, phase := range []job.Phase{job.PhaseNext, job.PhaseWork, job.PhaseVerify, job.PhaseReview} {
		f.set(h, func(j *job.Job) { j.Phase = phase })
		if err := f.step(h); !errors.Is(err, errPlanChanged) || isOwnFault(err) {
			t.Errorf("%s: err = %v", phase, err)
		}
		if j := f.job(1); j.Stage != job.Working || j.Phase != phase {
			t.Errorf("job = %+v", j)
		}
	}
	if len(calls(t)) != 0 {
		t.Error("Bob was called")
	}
}

// The manager's step has the limits of every step. A step that hits them
// makes the job stuck, at the decision.
func TestStepLimits(t *testing.T) {
	for name, c := range map[string]struct {
		response answer
		timeout  string
		reason   string
	}{
		"turns":   {answer{ErrorEvent: "limit", Cost: 1}, "30s", "turn limit"},
		"timeout": {answer{Delay: time.Minute}, "1s", "timed out"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"exit 0"`, "30s", c.timeout)
			f.rules(manager(c.response))
			h := f.started(planText("T"))
			h.Job.Notes = []string{"a note"}
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			j := f.steps(h, job.Stuck)
			if j.Next != at(job.PhaseNext) || !strings.Contains(j.StuckReason, c.reason) {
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
}

// A step that fails for what is not the job's fault changes nothing of it.
func TestStepHaltsOnWhatIsNotTheJobsFault(t *testing.T) {
	unavailable := answer{Stderr: noKey, NoResult: true, Exit: 1}
	for name, c := range map[string]struct {
		rules []rule
		phase job.Phase
		calls int
		want  string
	}{
		"manager unavailable":          {[]rule{manager(unavailable)}, job.PhaseNext, 1, noKey},
		"manager unavailable on retry": {[]rule{manager(failure, unavailable)}, job.PhaseNext, 2, noKey},
		"worker unavailable":           {[]rule{manager(onePiece), {Match: "ROLE: worker", Responses: []answer{unavailable}}}, job.PhaseWork, 1, noKey},
		"worker's job cannot be saved": {[]rule{manager(onePiece), {Match: "ROLE: worker", Responses: []answer{{Sh: "mv ../../job.json ../../job.saved && mkdir ../../job.json", Final: "done"}}}}, job.PhaseWork, 1, "job.json"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.rules(c.rules...)
			h := f.started(planText("T"))
			h.Job.Notes = []string{"a note"}
			if err := h.Save(); err != nil {
				t.Fatal(err)
			}
			if c.phase == job.PhaseWork {
				f.steps(h, job.PhaseWork)
				f.rules(c.rules...)
			}
			err := f.step(h)
			if err == nil || isOwnFault(err) {
				t.Fatalf("err = %v", err)
			}
			contains(t, err.Error(), "job 1", c.want)
			if n := len(calls(t)); n != c.calls {
				t.Errorf("%d calls, want %d", n, c.calls)
			}
			if exists(f.path(1, "stuck.md")) {
				t.Error("there is a stuck.md")
			}
			if c.want == "job.json" {
				return
			}
			if j := f.job(1); j.Stage != job.Working || j.Phase != c.phase || len(j.Notes) != 1 {
				t.Errorf("job = %+v", j)
			}
		})
	}
}
