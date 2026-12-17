package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/proc"
	"github.com/tmojzes/bob-software-factory/internal/progress"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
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
	if len(callsTo(t, "worker")) != 1 || len(asked(t, askedNext)) != 1 || len(asked(t, askedIntegrity)) != 1 || len(callsTo(t, "reviewer")) != 3 {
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
	nexts := asked(t, askedNext)
	if len(nexts) != 2 {
		t.Fatalf("manager calls = %+v", nexts)
	}
	contains(t, nexts[1].Prompt, "This is pass 2.", "second.txt is missing", gate, "Write first.txt")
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
	if len(workers) != 1 || workers[0].Agent != runtime.Worker(2) || len(asked(t, askedNext)) != 0 {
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
	// With the manager's account of the last gate output: what it counted,
	// and what it would have done.
	contains(t, readFile(t, f.path(1, "stuck.md")), "no progress in 2 passes in a row", "it fails the same way",
		"What the manager made of it, in its decision of pass 4", "- `"+gate+"`: 1 failure", "- Fix it")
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

// askedIntegrity is in the prompt of the manager's integrity check, and in no
// other.
const askedIntegrity = "What you decide: the problems in the change that the gates do not show"

// clean is the integrity check's verdict that finds nothing.
var clean = answer{Final: `{"findings": []}`}

// integrity answers the manager's integrity checks in order. A test that
// scripts none gets clean every time: see rules.
func integrity(responses ...answer) rule {
	return rule{Match: askedIntegrity, Responses: responses}
}

// flagged is the integrity check's verdict with one finding.
func flagged(file, problem string) answer {
	data, err := json.Marshal(decide.Integrity{Findings: []decide.Finding{{File: file, Problem: problem}}})
	if err != nil {
		panic(err)
	}
	return answer{Final: string(data)}
}

// asked are the manager's steps whose prompt has marker.
func asked(t *testing.T, marker string) []runtime.Request {
	t.Helper()
	return slices.DeleteFunc(callsTo(t, "manager"), func(c runtime.Request) bool { return !strings.Contains(c.Prompt, marker) })
}

// replanning is the manager's next decision that replans, with the plan md.
func replanning(reason, md string) answer {
	data, err := json.Marshal(decide.Next{Failures: map[string]int{}, Replan: &decide.Replan{Reason: reason, Plan: md}})
	if err != nil {
		panic(err)
	}
	return answer{Final: string(data)}
}

func TestIntegrityFindingsGoBackToTheWorkers(t *testing.T) {
	f := newFixture(t)
	f.upstream("retry_test.sh", "exit 0\n")
	gate := "test ! -e retry_test.sh || sh retry_test.sh"
	f.stallAfter("1", `"`+gate+`"`)
	const problem = "retry_test.sh is deleted, so nothing tests the retries"
	f.rules(
		manager(onePiece),
		integrity(flagged("retry_test.sh", problem)),
		rule{Match: "ROLE: worker", Responses: []answer{{Sh: "git rm --quiet --ignore-unmatch retry_test.sh && " + work}}},
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Stuck || !strings.Contains(j.StuckReason, "no progress") || j.Pass != 3 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	if n := len(callsTo(t, "reviewer")); n != 0 {
		t.Errorf("the reviewers were asked %d times", n)
	}
	// The gate was green, and the finding is the open work.
	if len(j.Progress) != 2 || len(j.Progress[0].Red) != 0 || j.Progress[0].Findings != 1 {
		t.Errorf("progress = %+v", j.Progress)
	}
	checks := asked(t, askedIntegrity)
	if len(checks) != 2 {
		t.Fatalf("%d integrity checks", len(checks))
	}
	for _, c := range checks {
		if c.Dir != f.path(1, "verify") || !c.ReadOnly {
			t.Errorf("the integrity check ran in %s, read-only %v", c.Dir, c.ReadOnly)
		}
	}
	contains(t, checks[0].Prompt, "deleted file mode", "retry_test.sh", "PASS `"+gate+"`")
	contains(t, readFile(t, f.path(1, "passes/1/integrity.md")), "retry_test.sh", problem)
	nexts := asked(t, askedNext)
	if len(nexts) != 3 {
		t.Fatalf("%d next decisions", len(nexts))
	}
	contains(t, nexts[1].Prompt, "Integrity findings", "retry_test.sh: "+problem)
}

func TestIntegrityCheckSeesGatesLeftRed(t *testing.T) {
	f := newFixture(t)
	h := f.notThisTaskJob()
	f.steps(h, job.PhaseReview)
	checks := asked(t, askedIntegrity)
	if len(checks) != 1 {
		t.Fatalf("%d integrity checks", len(checks))
	}
	p := checks[0].Prompt
	contains(t, p, "Files the job changed", "- a.go", "The files the change touches:\n```\na.go\n")
	section := leftRedSection(t, p)
	// The command is in the heading, before both outputs.
	_, outputs, _ := strings.Cut(section, "At the base:")
	base, now, ok := strings.Cut(outputs, "Now:")
	if !ok || !strings.Contains(base, "base-failure") || strings.Contains(base, "new-failure") || !strings.Contains(now, "new-failure in a.go") {
		t.Errorf("the section does not tell the base from the job:\n%s", section)
	}
	// The gate's own line says that it is not this task, with no output.
	contains(t, p, ", not this task")
	if strings.Contains(p, "### Failed:") {
		t.Errorf("a gate that is not this task is shown as a failure:\n%s", p)
	}
}

// The base's outputs are those of the gates that the job was checked with,
// not of a config that the base branch has had since.
func TestIntegrityCheckSeesTheBaseWithTheCheckedGates(t *testing.T) {
	f := newFixture(t)
	ran := countFile(t)
	h := f.notThisTaskJob()
	f.checks(`"true", "` + worseOnTheJob + `", "echo ran >> $COUNT_FILE"`)
	f.base()
	f.steps(h, job.PhaseReview)
	if n := ran(); n != 0 {
		t.Errorf("a gate of the newer config ran %d times", n)
	}
	checks := asked(t, askedIntegrity)
	if len(checks) != 1 {
		t.Fatalf("%d integrity checks", len(checks))
	}
	section := leftRedSection(t, checks[0].Prompt)
	contains(t, section, "base-failure", "new-failure in a.go")
	if strings.Contains(section, "did not run there") || strings.Contains(section, "not available") {
		t.Errorf("the section does not have the base's output:\n%s", section)
	}
}

// A red must-pass gate goes to the next pass, whatever the integrity check
// says, and so does what the verify found besides the gates.
func TestOnlyACleanGreenPassIsReviewed(t *testing.T) {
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
	// The integrity check ran on both passes, the reviewers on the second.
	if n, m := len(asked(t, askedIntegrity)), len(callsTo(t, "reviewer")); n != 2 || m != 3 {
		t.Errorf("%d integrity checks, %d reviews", n, m)
	}
	if exists(f.path(1, "passes/1/reviews.json")) || exists(f.path(1, "passes/1/integrity.md")) {
		t.Error("pass 1 has findings of the reviewers or of the integrity check")
	}
}

// The pieces are of the pass that the manager decided them in. A job that has
// gone on to the next pass keeps them for the manager's prompt, and says whose
// they are until the manager has decided again.
func TestJobKnowsWhichPassItsPiecesAreOf(t *testing.T) {
	f := newFixture(t)
	f.checks(`"exit 1"`)
	f.rules(
		manager(onePiece, counting("exit 1")),
		rule{Match: "ROLE: worker", Responses: []answer{{Sh: work}}},
	)
	h := f.started(planText("T"))
	j := f.steps(h, job.PhaseWork)
	if j.Pass != 1 || j.PiecesPass != 1 || len(j.Pieces) == 0 {
		t.Fatalf("job = %+v", j)
	}
	j = f.steps(h, job.PhaseVerify, job.PhaseNext)
	if j.Pass != 2 || j.PiecesPass != 1 || len(j.Pieces) == 0 {
		t.Fatalf("before the decision of pass 2: job = %+v", j)
	}
	j = f.steps(h, job.PhaseWork)
	if j.Pass != 2 || j.PiecesPass != 2 {
		t.Errorf("after the decision of pass 2: job = %+v", j)
	}
}

// A pass whose gates did not run does not reach the integrity check.
func TestNoIntegrityCheckWithoutGates(t *testing.T) {
	f := newFixture(t)
	// Commits that change nothing, which the verify finds before the gates.
	f.workers(answer{Sh: "echo x > t.txt && git add t.txt && git commit --quiet -m add && git rm --quiet t.txt && git commit --quiet -m remove"})
	h := f.started(planText("T"))
	f.steps(h, job.PhaseIntegrity)
	contains(t, readFile(t, f.path(1, "passes/1/findings.md")), "has no changes")
	j := f.steps(h, job.PhaseNext)
	if j.Pass != 2 || len(asked(t, askedIntegrity)) != 0 || exists(f.path(1, "passes/1/gates/checks.json")) {
		t.Errorf("job = %+v, calls = %+v", j, calls(t))
	}
}

func TestReplanThatNeedsTheOwner(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	f.approved()
	old := readFile(t, f.path(1, "plan.md"))
	changed := strings.Replace(old, "1. A failed download is retried.", "1. A failed download is retried three times.", 1)
	f.rules(
		manager(replanning("one retry is not enough", changed)),
		rule{Match: "ROLE: worker", Responses: works},
	)
	f.run()
	j := f.job(1)
	if j.Stage != job.PlanReady || j.PlanHash != hashOf(old) {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	if got := readFile(t, f.path(1, "plan.md")); got != changed {
		t.Errorf("plan.md = %q", got)
	}
	if got := readFile(t, f.path(1, "plan.previous.md")); got != old {
		t.Errorf("plan.previous.md = %q", got)
	}
	contains(t, f.out.String(), "the manager changed the plan: one retry is not enough")
	if n := len(callsTo(t, "worker")); n != 0 {
		t.Errorf("%d workers", n)
	}
	// The owner approves it, and the job goes on with it.
	if err := f.engine.Approve(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if j := f.job(1); j.Stage != job.Approved || j.PlanHash != hashOf(readFile(t, f.path(1, "plan.md"))) {
		t.Errorf("job = %+v", j)
	}
}

func TestReplanOfStepsOnly(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	f.approved()
	old := readFile(t, f.path(1, "plan.md"))
	// Other than in the steps, it differs only where the meaning is the same.
	steps := strings.Replace(old, "## Steps\n1. Retry a failed download.\n", "## steps\n- Retry three times.\n- Log each retry.\n\n\n", 1)
	f.rules(
		manager(replanning("the steps were too coarse", steps), onePiece),
		rule{Match: "ROLE: worker", Responses: works},
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.run()
	j := f.job(1)
	if j.Stage != job.Ready || j.Pass != 2 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	md := readFile(t, f.path(1, "plan.md"))
	want, err := plan.ReplaceSteps(old, []string{"Retry three times.", "Log each retry."})
	if err != nil {
		t.Fatal(err)
	}
	if md != want || hashOf(md) != j.PlanHash {
		t.Errorf("plan.md = %q, hash %s, job = %+v", md, hashOf(md), j)
	}
	if exists(f.path(1, "plan.previous.md")) || exists(f.path(1, "plan.md.next")) {
		t.Error("a plan is left beside plan.md")
	}
	nexts := asked(t, askedNext)
	if len(nexts) != 2 {
		t.Fatalf("%d next decisions", len(nexts))
	}
	contains(t, nexts[1].Prompt, "This is pass 2.", "Log each retry.")
	contains(t, callsTo(t, "worker")[0].Prompt, "Log each retry.")
}

// A replan whose plan cannot be read is a reply that cannot be used.
func TestReplanThatDoesNotParse(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	broken := replanning("the plan is wrong", "There is no title.\n")
	f.rules(
		manager(broken, onePiece),
		rule{Match: "ROLE: worker", Responses: works},
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.run()
	if j := f.job(1); j.Stage != job.Ready || j.Pass != 1 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	nexts := asked(t, askedNext)
	if len(nexts) != 2 {
		t.Fatalf("%d next decisions", len(nexts))
	}
	contains(t, nexts[1].Prompt, "could not be used", "replan.plan", "title")

	// Twice, and the job is stuck with the reason.
	f.rules(manager(broken), rule{Match: "ROLE: worker", Responses: works})
	f.approved()
	f.run()
	if j := f.job(2); j.Stage != job.Stuck || j.Next != at(job.PhaseNext) || !strings.Contains(j.StuckReason, "replan.plan") {
		t.Errorf("job = %+v", j)
	}
	if n := len(f.nexts(2)); n != 0 {
		t.Errorf("%d decisions saved", n)
	}
}

// New steps are in place after a run that was stopped while they were being
// put there: before the job was saved with them, and after.
func TestStepsSurviveACrash(t *testing.T) {
	steps := decision(nil, doTheWork)
	steps.Final = strings.Replace(steps.Final, `"pieces"`, `"steps":["Retry twice.","Log each retry."],"pieces"`, 1)
	for name, saved := range map[string]bool{"before the save": false, "after the save": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
			f.rules(manager(steps))
			h := f.started(planText("T"))
			before, old := f.job(1), readFile(t, f.path(1, "plan.md"))
			j := f.steps(h, job.PhaseWork)
			md := readFile(t, f.path(1, "plan.md"))
			contains(t, md, "2. Log each retry.")
			// What the run left when it was stopped.
			writeFile(t, f.path(1, "plan.md.next"), md)
			writeFile(t, f.path(1, "plan.md"), old)
			if !saved {
				f.set(h, func(j *job.Job) { *j = before })
			}
			h.Release()

			f.rules(manager(onePiece), rule{Match: "ROLE: worker", Responses: works}, rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}})
			f.run()
			j = f.job(1)
			if j.Stage != job.Ready || j.Pass != 1 {
				t.Fatalf("job = %+v\n%s", j, f.out)
			}
			if got := readFile(t, f.path(1, "plan.md")); got != md || hashOf(got) != j.PlanHash || exists(f.path(1, "plan.md.next")) {
				t.Errorf("plan.md = %q, job = %+v", got, j)
			}
			if n := len(asked(t, askedNext)); n != 0 {
				t.Errorf("the manager decided again %d times", n)
			}
		})
	}
}

// A run stopped after the manager's plan was written, and before the job was
// sent to the owner, sends it there with the manager's reason.
func TestReplanSurvivesACrash(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
	h := f.started(planText("T"))
	before, old := f.job(1), readFile(t, f.path(1, "plan.md"))
	changed := strings.Replace(old, "1. A failed download is retried.", "1. A failed download is retried three times.", 1)
	f.rules(manager(replanning("one retry is not enough", changed)))
	if err := f.step(h); err != nil {
		t.Fatal(err)
	}
	if j := f.job(1); j.Stage != job.PlanReady {
		t.Fatalf("job = %+v", j)
	}
	f.set(h, func(j *job.Job) { *j = before })
	h.Release()
	f.run()
	if j := f.job(1); j.Stage != job.PlanReady || j.PlanHash != hashOf(old) {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	contains(t, f.out.String(), "the manager changed the plan: one retry is not enough")
	if got := readFile(t, f.path(1, "plan.previous.md")); got != old {
		t.Errorf("plan.previous.md = %q", got)
	}
}

// A pass whose gates did not run tells nothing new about them: its open work
// is that of the pass before, so a job that alternates such passes with red
// ones does not progress.
func TestGatesThatDidNotRunCarryTheOpenWork(t *testing.T) {
	f := newFixture(t)
	red := job.OpenWork{Red: []string{"go test"}, Hashes: map[string]string{"go test": "h"}, Failures: map[string]int{"go test": 3}, Findings: 1}
	conflict := verified{findings: "The base branch cannot be merged.", verifyDir: f.path(1, "verify")}
	got := f.engine.openWork(1, conflict, map[string]int{}, &red)
	if !reflect.DeepEqual(got, red) {
		t.Errorf("open work = %+v, want %+v", got, red)
	}
	if !progress.Stalled([]job.OpenWork{red, got, red, got}, 3) {
		t.Error("alternating passes progress")
	}
}

// A first pass whose gates did not run tells nothing to hold a later pass to:
// a job whose only gate then fails less and less makes progress.
func TestImprovingAfterAPassWithoutGatesDoesNotStall(t *testing.T) {
	f := newFixture(t)
	gate := "cat count.txt; grep -q ^0 count.txt"
	f.stallAfter("3", `"`+gate+`"`)
	f.rules(
		manager(
			decision(nil, "Look around"),
			decision(nil, "Leave 5"),
			decision(map[string]int{gate: 5}, "Leave 4"),
			decision(map[string]int{gate: 4}, "Leave 3"),
			decision(map[string]int{gate: 3}, "Leave 0"),
		),
		worker("Look around", answer{Sh: "ls"}),
		worker("Leave 5", answer{Sh: commits("count.txt", "5")}),
		worker("Leave 4", answer{Sh: commits("count.txt", "4")}),
		worker("Leave 3", answer{Sh: commits("count.txt", "3")}),
		worker("Leave 0", answer{Sh: commits("count.txt", "0")}),
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Ready || j.Pass != 5 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	// The pass without a gate result has no entry.
	if len(j.Progress) != 3 || j.Progress[0].Failures[gate] != 5 {
		t.Errorf("progress = %+v", j.Progress)
	}
}

// A job whose gates never run, as no pass merges anything, is stuck too.
func TestPassesThatMergeNothingStall(t *testing.T) {
	f := newFixture(t)
	f.stallAfter("2", `"true"`)
	f.rules(
		manager(decision(nil, "Look around")),
		worker("Look around", answer{Sh: "ls"}),
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Stuck || !strings.Contains(j.StuckReason, "no progress in 2 passes in a row") || j.Pass != 4 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	if n := len(callsTo(t, "worker")); n != 3 {
		t.Errorf("%d workers ran", n)
	}
	// A rework starts the count again.
	if err := f.engine.Rework(t.Context(), 1, ""); err != nil {
		t.Fatal(err)
	}
	f.run()
	if again := f.job(1); again.Stage != job.Stuck || again.Pass <= j.Pass+1 {
		t.Errorf("job = %+v", again)
	}
}

// The manager is told what each piece came to in the words its prompt
// explains.
func TestOutcomesUseTheWordsOfThePrompt(t *testing.T) {
	want := map[string]string{
		pieceTodo: "not done", pieceDone: "done", pieceMerged: "done",
		pieceFailed: "failed", pieceConflict: "conflict", pieceDropped: "dropped",
	}
	text := prompt.ManagerNext(prompt.NextInput{Plan: "plan", Pass: 2, MaxPieces: 4,
		Outcomes: []prompt.Outcome{{Piece: decide.Piece{Instruction: "x"}, Status: "done"}}})
	_, vocabulary, _ := strings.Cut(text, "What each piece came to")
	vocabulary, _, _ = strings.Cut(vocabulary, "\n")
	for state, status := range want {
		got := outcomes([]job.Piece{{State: state, Instruction: "x"}})
		if got[0].Status != status {
			t.Errorf("%s is told as %q, want %q", state, got[0].Status, status)
		}
		if !strings.Contains(vocabulary, status) {
			t.Errorf("the prompt does not explain %q: %s", status, vocabulary)
		}
	}
}

// integrities are the integrity decisions in the decision log of job 1.
func (f *fixture) integrities() []decide.Record {
	f.t.Helper()
	records, err := decide.Read(f.path(1, "decisions.jsonl"))
	if err != nil {
		f.t.Fatal(err)
	}
	return slices.DeleteFunc(records, func(r decide.Record) bool { return r.Kind != kindIntegrity })
}

// A clean verdict is of one commit. If the job is verified again in the same
// pass and gets another, the manager is asked about that one.
func TestIntegrityIsAskedAgainForANewHead(t *testing.T) {
	for name, c := range map[string]struct {
		move func(f *fixture, branch string)
		// want is in the diff of the new commit, and not in that of the first.
		want string
	}{
		"the base moved": {func(f *fixture, _ string) { f.upstream("list.txt", "ONE\ntwo\nthree\nfour\n") }, " ONE\n"},
		"someone pushed": {func(f *fixture, branch string) {
			git(t, f.other, "checkout", "--quiet", "-b", branch)
			writeFile(t, filepath.Join(f.other, "theirs.txt"), "x")
			git(t, f.other, "add", "theirs.txt")
			git(t, f.other, "commit", "--quiet", "-m", "theirs")
			git(t, f.other, "push", "--quiet", "origin", branch)
		}, "+++ b/theirs.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"true"`, "auto-publish: true", "auto-publish: false")
			f.upstream("list.txt", "one\ntwo\nthree\nfour\n")
			const problem = "four is not tested any more"
			f.rules(
				manager(onePiece),
				integrity(clean, flagged("list.txt", problem)),
				rule{Match: "ROLE: worker", Responses: []answer{{Sh: "printf 'one\\ntwo\\nthree\\nFOUR\\n' > list.txt && git commit --quiet -am four"}}},
				rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
			)
			h := f.started(planText("T"))
			first := f.steps(h, job.PhaseReview)
			c.move(f, first.Branch)
			// Without its checkout, the job goes back to its gates.
			if err := gitx.RemoveTree(f.path(1, "verify")); err != nil {
				t.Fatal(err)
			}
			j := f.steps(h, job.PhaseVerify, job.PhaseNext)
			if j.Pass != 2 || j.Head == first.Head {
				t.Fatalf("job = %+v\n%s", j, f.out)
			}
			records := f.integrities()
			if len(records) != 2 || records[0].Pass != 1 || records[1].Pass != 1 || records[0].Head != first.Head || records[1].Head != j.Head {
				t.Errorf("the commits are %s and %s, the decisions %+v", first.Head, j.Head, records)
			}
			checks := asked(t, askedIntegrity)
			if len(checks) != 2 {
				t.Fatalf("%d integrity checks", len(checks))
			}
			// Each check has its own transcript, named for its head.
			for k, head := range []string{first.Head, j.Head} {
				if want := f.path(1, "passes/1/manager-integrity-"+head[:12]+".jsonl"); checks[k].TranscriptPath != want || !exists(want) {
					t.Errorf("check %d wrote %s, want %s", k, checks[k].TranscriptPath, want)
				}
			}
			contains(t, checks[1].Prompt, "+FOUR", c.want)
			if strings.Contains(checks[0].Prompt, c.want) {
				t.Errorf("the first check has %q too, so this test proves nothing", c.want)
			}
			if n := len(callsTo(t, "reviewer")); n != 0 {
				t.Errorf("the reviewers were asked %d times", n)
			}
			// The next pass is told what was found last.
			f.steps(h, job.PhaseWork)
			contains(t, asked(t, askedNext)[1].Prompt, "list.txt: "+problem)
		})
	}
}

// A run that was stopped right after the verdict was saved does not have it
// asked again: not for a commit that passed, and not for one with a red gate.
func TestIntegrityIsNotAskedTwiceForOneHead(t *testing.T) {
	for gate, want := range map[string]job.Phase{"exit 0": job.PhaseReview, "exit 1": job.PhaseNext} {
		t.Run(gate, func(t *testing.T) {
			f := newFixture(t)
			f.checks(`"` + gate + `"`)
			f.workers(answer{Sh: work})
			h := f.started(planText("T"))
			before := f.steps(h, job.PhaseIntegrity)
			f.steps(h, want)
			f.set(h, func(j *job.Job) { *j = before })

			f.rules(integrity(flagged("work.txt", "asked again")))
			f.steps(h, want)
			if n := len(calls(t)); n != 0 {
				t.Errorf("%d calls", n)
			}
			if records := f.integrities(); len(records) != 1 || records[0].Head != before.Head || before.Head == "" {
				t.Errorf("the commit is %q, the decisions %+v", before.Head, records)
			}
		})
	}
}

// A gate that turns green on the base in the middle of a job is one more that
// the job must pass. It gets all its passes for it: what it had left before is
// no best to hold it to.
func TestNewMustPassGateStartsTheCountAfresh(t *testing.T) {
	const red, promoted = "echo it always fails; exit 1", "test -f ok && test ! -f broke"
	f := newFixture(t)
	f.stallAfter("2", `"`+red+`", "`+promoted+`"`)
	f.rules(
		manager(onePiece, counting(red), counting(red), counting(red, promoted)),
		rule{Match: "ROLE: worker", Responses: []answer{{Sh: "touch broke && git add broke && " + work}}},
	)
	h := f.started(withGates("- `"+red+"`: red at base, must pass", "- `"+promoted+"`: red at base, not this task: ok is not there yet"))
	j := f.until(h, func(j job.Job) bool { return j.Pass == 3 && j.Phase == job.PhaseVerify })
	if len(j.Progress) != 2 {
		t.Fatalf("progress = %+v", j.Progress)
	}
	f.upstream("ok", "x\n")
	j = f.steps(h, job.PhaseIntegrity)
	if j.Progress != nil || j.Unknown != 0 {
		t.Errorf("after the gate was promoted: progress = %+v, unknown %d", j.Progress, j.Unknown)
	}
	j = f.until(h, func(j job.Job) bool { return j.Stage != job.Working })
	if j.Stage != job.Stuck || !strings.Contains(j.StuckReason, "no progress in 2 passes in a row") || j.Pass != 6 {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	// Pass 3 is the first best, and 4 and 5 are no better.
	if len(j.Progress) != 3 {
		t.Errorf("progress = %+v", j.Progress)
	}
	for _, open := range j.Progress {
		if !slices.Equal(open.Red, []string{red, promoted}) {
			t.Errorf("progress from before the gate was promoted: %+v", open)
		}
	}
}

// TestManagerCanSayTheWorkIsDone: when nothing is left to change, as after
// reviewers that could not be used, the manager says so. The work is verified,
// checked and reviewed as it is, and no worker runs again.
func TestManagerCanSayTheWorkIsDone(t *testing.T) {
	f := newFixture(t)
	f.checks(`"test -f done.txt"`, "auto-publish: true", "auto-publish: false")
	f.rules(
		manager(decision(nil, "Write done.txt"), answer{Final: `{"failures":{},"done":"done.txt is there, as the plan asks"}`}),
		worker("Write done.txt", answer{Sh: commits("done.txt", "done")}),
		rule{Match: "ROLE: reviewer spec", Responses: []answer{{Final: changes}, {Final: pass}}},
		rule{Match: "ROLE: reviewer", Responses: []answer{{Final: pass}}},
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Ready || j.Pass != 2 || j.CheckedHead == "" || j.ReviewedHead != j.CheckedHead {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	nexts := f.nexts(1)
	if len(nexts) != 2 || nexts[1].Summary() != "done: done.txt is there, as the plan asks" {
		t.Errorf("next decisions = %+v", nexts)
	}
	if n := len(callsTo(t, "worker")); n != 1 {
		t.Errorf("%d worker calls, want 1: the work was done", n)
	}
	// Verified, checked and reviewed again in pass 2.
	if len(asked(t, askedIntegrity)) != 2 || !exists(filepath.Join(f.store.PassDir(1, 2), "gates", "checks.json")) {
		t.Errorf("pass 2 was not verified and checked:\n%s", f.out)
	}
	if j.TaskHead != j.CheckedHead {
		t.Errorf("task head %s, checked %s", j.TaskHead, j.CheckedHead)
	}
}

// TestDoneThatIsNotDoneStalls: a manager that keeps saying the work is done
// while a gate that must pass stays red gets the job stuck for no progress.
// It does not go round for ever.
func TestDoneThatIsNotDoneStalls(t *testing.T) {
	f := newFixture(t)
	gate := "echo it fails the same way; exit 1"
	f.stallAfter("2", `"`+gate+`"`)
	done := answer{Final: `{"failures":{"` + gate + `":1},"done":"it is fine"}`}
	f.rules(
		manager(decision(nil, "Fix it"), done),
		worker("Fix it", answer{Sh: work}),
	)
	f.approved()
	f.run()
	j := f.job(1)
	if j.Stage != job.Stuck || !strings.Contains(j.StuckReason, "no progress in 2 passes in a row") {
		t.Fatalf("job = %+v\n%s", j, f.out)
	}
	if len(callsTo(t, "worker")) != 1 || len(callsTo(t, "reviewer")) != 0 {
		t.Errorf("calls = %+v", calls(t))
	}
	contains(t, readFile(t, f.path(1, "stuck.md")), "It said the work is done: it is fine")
}
