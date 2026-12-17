package engine

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// working is a job in the work phase of pass 1, with its task repository and
// a pending piece for each instruction. It returns the approved plan too.
func (f *fixture) working(instructions ...string) (*job.Handle, plan.Plan, string) {
	f.t.Helper()
	h := f.started(planText("T"))
	head := git(f.t, f.path(h.Job.ID, "task"), "rev-parse", "HEAD")
	f.set(h, func(j *job.Job) {
		j.Stage, j.Phase, j.Pass, j.TaskHead = job.Working, job.PhaseWork, 1, head
		j.Pieces = nil
		for i, text := range instructions {
			j.Pieces = append(j.Pieces, job.Piece{K: i + 1, Instruction: text, Area: "x", State: pieceTodo})
		}
	})
	planMD, approved, err := f.engine.approvedPlan(h.Job)
	if err != nil {
		f.t.Fatal(err)
	}
	return h, approved, planMD
}

// commits is a worker's script that commits one file with the text.
func commits(file, text string) string {
	return fmt.Sprintf("echo %s > %s && git add %s && git commit --quiet -m %s", text, file, file, file)
}

// worker answers the worker steps whose instruction is match.
func worker(match string, responses ...answer) rule {
	return rule{Match: match, Responses: responses}
}

// states are the states of the job's pieces, in order.
func states(j job.Job) []string {
	var out []string
	for _, p := range j.Pieces {
		out = append(out, p.State)
	}
	return out
}

// work runs the work phase of the job and fails the test on an error.
func (f *fixture) work(h *job.Handle, approved plan.Plan, planMD string) job.Job {
	f.t.Helper()
	if err := f.engine.workPhase(f.t.Context(), h, f.config(), approved, planMD); err != nil {
		f.t.Fatal(err)
	}
	return f.job(h.Job.ID)
}

// merge runs the merge phase of the job and fails the test on an error.
func (f *fixture) merge(h *job.Handle) job.Job {
	f.t.Helper()
	h.Job = f.job(h.Job.ID)
	if err := f.engine.mergePhase(f.t.Context(), h, f.config()); err != nil {
		f.t.Fatal(err)
	}
	return f.job(h.Job.ID)
}

func TestWorkersRunAtOnce(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write a.txt", "Write b.txt")
	const nap = 2 * time.Second
	f.rules(
		worker("Write a.txt", answer{Sh: "sleep 2 && " + commits("a.txt", "a"), Final: "wrote a", Cost: 0.5}),
		worker("Write b.txt", answer{Sh: "sleep 2 && " + commits("b.txt", "b"), Final: "wrote b", Cost: 0.25}),
	)
	start := time.Now()
	j := f.work(h, approved, planMD)
	if took := time.Since(start); took >= 2*nap {
		t.Errorf("the workers took %s, one after the other", took)
	}
	if !slices.Equal(states(j), []string{pieceDone, pieceDone}) || j.Cost != tokens(0.75) {
		t.Fatalf("job = %+v", j)
	}
	for _, p := range j.Pieces {
		dir := f.path(1, fmt.Sprintf("workers/%d", p.K))
		if head := git(t, dir, "rev-parse", "HEAD"); p.Head != head || p.Why != "" {
			t.Errorf("piece %d = %+v, the worker's head is %s", p.K, p, head)
		}
		if got := readFile(t, f.path(1, fmt.Sprintf("passes/1/worker-%d.md", p.K))); !strings.HasPrefix(got, "wrote ") {
			t.Errorf("piece %d: final message %q", p.K, got)
		}
	}

	byAgent := map[runtime.Agent]runtime.Request{}
	for _, c := range calls(t) {
		byAgent[c.Agent] = c
	}
	for k, text := range map[int]string{1: "Write a.txt", 2: "Write b.txt"} {
		c, ok := byAgent[runtime.Worker(k)]
		if !ok {
			t.Fatalf("no call of worker %d: %+v", k, calls(t))
		}
		want := prompt.Worker(planMD, decide.Piece{Instruction: text, Area: "x"}, nil, []string{"Taskfile.yml"})
		if c.Prompt != want {
			t.Errorf("worker %d prompt = %q", k, c.Prompt)
		}
		if c.Model != "builder-model" || c.ReadOnly || c.Dir != f.path(1, fmt.Sprintf("workers/%d", k)) ||
			c.TranscriptPath != f.path(1, fmt.Sprintf("passes/1/worker-%d.jsonl", k)) ||
			c.PIDFile != f.path(1, fmt.Sprintf("worker-%d.pid", k)) || arg(c, "--max-turns") != "2" {
			t.Errorf("worker %d request = %+v", k, c)
		}
		if !slices.Contains(c.Protected, "Taskfile.yml") || !slices.Contains(c.Protected, ".factory.yml") {
			t.Errorf("worker %d protected = %q", k, c.Protected)
		}
	}
	// Every worker shares one memory.
	contains(t, readFile(t, f.path(1, "agents/worker/log.md")), "worker-1 finished", "worker-2 finished")

	// The task repository is where the engine left it.
	if got := git(t, f.path(1, "task"), "rev-parse", "HEAD"); got != j.TaskHead {
		t.Errorf("the task repository moved to %s", got)
	}
}

// Each piece counts what its own worker used, also when the worker failed.
func TestPieceCountsItsTokens(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write a.txt", "Give up")
	f.rules(
		worker("Write a.txt", answer{Sh: commits("a.txt", "a"), Final: "done", Cost: 0.5}),
		worker("Give up", answer{Final: "STUCK: the piece makes no sense", Cost: 0.25}),
	)
	j := f.work(h, approved, planMD)
	if want := []string{pieceDone, pieceFailed}; !slices.Equal(states(j), want) {
		t.Fatalf("states = %q, job = %+v", states(j), j)
	}
	if j.Pieces[0].Tokens != 500 || j.Pieces[1].Tokens != 250 || j.Cost != 750 {
		t.Errorf("tokens %d and %d, cost %d", j.Pieces[0].Tokens, j.Pieces[1].Tokens, j.Cost)
	}
	// What is saved is what the job has.
	saved, err := f.store.Get(1)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Pieces[0].Tokens != 500 || saved.Pieces[1].Tokens != 250 || saved.Cost != 750 {
		t.Errorf("saved: tokens %d and %d, cost %d", saved.Pieces[0].Tokens, saved.Pieces[1].Tokens, saved.Cost)
	}
}

func TestWorkerThatCommitsNothing(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write a.txt", "Look around", "Leave it uncommitted", "Give up")
	f.rules(
		worker("Write a.txt", answer{Sh: commits("a.txt", "a"), Final: "done"}),
		worker("Look around", answer{Sh: "ls", Final: "nothing to do"}),
		worker("Leave it uncommitted", answer{Sh: commits("c.txt", "c") + " && echo more > d.txt", Final: "done"}),
		worker("Give up", answer{Final: "STUCK: the piece makes no sense"}),
	)
	j := f.work(h, approved, planMD)
	if want := []string{pieceDone, pieceFailed, pieceFailed, pieceFailed}; !slices.Equal(states(j), want) {
		t.Fatalf("states = %q, job = %+v", states(j), j)
	}
	contains(t, j.Pieces[1].Why, "nothing was committed")
	contains(t, j.Pieces[2].Why, "uncommitted", "d.txt")
	contains(t, j.Pieces[3].Why, "the piece makes no sense")
	for _, p := range j.Pieces[1:] {
		if p.Head != "" {
			t.Errorf("piece %d = %+v", p.K, p)
		}
	}
	// A failed piece's clone is removed; a done one's waits for its merge.
	f.clones(t, j)

	j = f.merge(h)
	f.clones(t, j)
	if want := []string{pieceMerged, pieceFailed, pieceFailed, pieceFailed}; !slices.Equal(states(j), want) {
		t.Fatalf("states = %q, job = %+v", states(j), j)
	}
	task := f.path(1, "task")
	if got := git(t, task, "ls-files"); got != ".factory.yml\na.txt" {
		t.Errorf("files:\n%s", got)
	}
	if head := git(t, task, "rev-parse", "HEAD"); head != j.TaskHead || head != j.Pieces[0].Head {
		t.Errorf("HEAD %s, job = %+v", head, j)
	}
	if branch := git(t, task, "branch", "--show-current"); branch != j.Branch {
		t.Errorf("branch %s", branch)
	}
	if status := git(t, task, "status", "--porcelain"); status != "" {
		t.Errorf("status %q", status)
	}
}

func TestPiecesThatConflict(t *testing.T) {
	for _, redo := range []bool{true, false} {
		t.Run(fmt.Sprintf("redo %v", redo), func(t *testing.T) {
			f := newFixture(t)
			h, approved, planMD := f.working("Write one", "Write two", "Write other")
			f.rules(
				worker("Write one", answer{Sh: commits("same.txt", "one"), Final: "done"}),
				worker("Write two", answer{Sh: commits("same.txt", "two"), Final: "done"}),
				worker("Write other", answer{Sh: commits("other.txt", "other"), Final: "done"}),
			)
			j := f.work(h, approved, planMD)
			if !slices.Equal(states(j), []string{pieceDone, pieceDone, pieceDone}) {
				t.Fatalf("job = %+v", j)
			}
			decision := `{"redo": false}`
			if redo {
				decision = "Here it is:\n```json\n{\"redo\": true, \"instruction\": \"Append two to same.txt\"}\n```"
			}
			f.rules(rule{Match: "ROLE: manager", Responses: []answer{{Final: decision, Cost: 0.25}}})
			before := j.Cost
			j = f.merge(h)

			want := []string{pieceMerged, pieceConflict, pieceMerged, pieceTodo}
			if !redo {
				want = []string{pieceMerged, pieceDropped, pieceMerged}
			}
			if !slices.Equal(states(j), want) {
				t.Fatalf("states = %q, job = %+v", states(j), j)
			}
			f.clones(t, j)
			contains(t, j.Pieces[1].Why, "conflict", "same.txt")
			if redo {
				p := j.Pieces[3]
				if p.K != 4 || p.Instruction != "Append two to same.txt" || p.Area != "x" || p.Head != "" {
					t.Errorf("new piece = %+v", p)
				}
			}
			if j.Cost != before+tokens(0.25) {
				t.Errorf("cost %d, was %d", j.Cost, before)
			}

			c := callsTo(t, "manager")
			if len(c) != 1 {
				t.Fatalf("%d manager calls", len(c))
			}
			if c[0].Agent != runtime.Manager || c[0].Model != "reviewer-model" || !c[0].ReadOnly || c[0].Dir != f.path(1, "task") {
				t.Errorf("manager request = %+v", c[0])
			}
			contains(t, c[0].Prompt, "Write two", "same.txt")
			records, err := decide.Read(f.path(1, "decisions.jsonl"))
			if err != nil || len(records) != 1 || records[0].Pass != 1 || records[0].Kind != "conflict-2" {
				t.Fatalf("records = %+v, %v", records, err)
			}

			task := f.path(1, "task")
			if got := git(t, task, "show", "HEAD:same.txt"); got != "one" {
				t.Errorf("same.txt = %q", got)
			}
			if got := git(t, task, "show", "HEAD:other.txt"); got != "other" {
				t.Errorf("other.txt = %q", got)
			}
			if head := git(t, task, "rev-parse", "HEAD"); head != j.TaskHead {
				t.Errorf("HEAD %s, TaskHead %s", head, j.TaskHead)
			}
			if status := git(t, task, "status", "--porcelain"); status != "" || exists(filepath.Join(task, ".git", "MERGE_HEAD")) {
				t.Errorf("the merge was not aborted: %q", status)
			}

			// Again, as after a crash: nothing is merged twice, and nothing
			// asked again.
			f.rules()
			again := f.merge(h)
			if !slices.Equal(states(again), want) || again.TaskHead != j.TaskHead || len(again.Pieces) != len(j.Pieces) {
				t.Errorf("again: job = %+v", again)
			}
			if len(calls(t)) != 0 {
				t.Errorf("calls: %+v", calls(t))
			}
		})
	}
}

// keepClones keeps the workers' clones whose pieces are final, for a test
// that looks into them afterwards.
func (f *fixture) keepClones() {
	f.engine.removeClone = func(string) error { return nil }
}

// clones fails the test for a worker's clone that is there for a piece in a
// final state, or is not there for a piece that is done.
func (f *fixture) clones(t *testing.T, j job.Job) {
	t.Helper()
	for _, p := range j.Pieces {
		there := exists(f.path(j.ID, fmt.Sprintf("workers/%d", p.K)))
		switch p.State {
		case pieceDone:
			if !there {
				t.Errorf("piece %d is done, and its clone is gone", p.K)
			}
		case pieceMerged, pieceFailed, pieceConflict, pieceDropped:
			if there {
				t.Errorf("piece %d is %s, and its clone is still there", p.K, p.State)
			}
		}
	}
}

// A conflict decision that is saved is used, and not asked for again.
func TestConflictDecisionIsNotAskedTwice(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write one", "Write two")
	f.rules(
		worker("Write one", answer{Sh: commits("same.txt", "one"), Final: "done"}),
		worker("Write two", answer{Sh: commits("same.txt", "two"), Final: "done"}),
	)
	f.work(h, approved, planMD)
	if err := decide.Append(f.path(1, "decisions.jsonl"), decide.Record{Pass: 1, Kind: "conflict-2", Decision: []byte(`{"redo":false,"instruction":""}`)}); err != nil {
		t.Fatal(err)
	}
	f.rules()
	j := f.merge(h)
	if !slices.Equal(states(j), []string{pieceMerged, pieceDropped}) || len(calls(t)) != 0 {
		t.Errorf("job = %+v, calls %d", j, len(calls(t)))
	}
}

func TestWorkersNeverTouchTheTaskRepository(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write a.txt", "Write b.txt")
	marker := filepath.Join(t.TempDir(), "ran")
	var hooks []string
	for _, name := range []string{"pre-merge-commit", "post-merge", "post-checkout", "reference-transaction", "pre-commit", "post-commit", "pre-auto-gc"} {
		hooks = append(hooks, fmt.Sprintf("printf '#!/bin/sh\\necho %s >> %s\\n' > .git/hooks/%s && chmod +x .git/hooks/%s", name, marker, name, name))
	}
	// After its commit, so that only a git of the engine could run them.
	evil := strings.Join(hooks, " && ") + " && git config core.hooksPath .git/hooks && git config core.fsmonitor 'touch " + marker + "'"
	f.rules(
		worker("Write a.txt", answer{Sh: commits("a.txt", "a") + " && " + evil, Final: "done"}),
		worker("Write b.txt", answer{Sh: commits("b.txt", "b") + " && " + evil, Final: "done"}),
	)
	j := f.work(h, approved, planMD)
	if !slices.Equal(states(j), []string{pieceDone, pieceDone}) {
		t.Fatalf("job = %+v", j)
	}
	j = f.merge(h)
	if !slices.Equal(states(j), []string{pieceMerged, pieceMerged}) {
		t.Fatalf("job = %+v", j)
	}
	// The second one is a real merge.
	if got := git(t, f.path(1, "task"), "rev-list", "--parents", "-1", "HEAD"); len(strings.Fields(got)) != 3 {
		t.Errorf("not a merge: %s", got)
	}
	if exists(marker) {
		t.Errorf("a hook of a worker ran: %s", readFile(t, marker))
	}
}

// A run that was killed leaves workers running; the next work phase ends
// them before it starts any.
func TestWorkPhaseEndsLeftoverWorkers(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write a.txt")
	ended := f.running(1, "worker-1.pid")
	// What the killed worker had begun is not kept.
	writeFile(t, f.path(1, "workers/1/half-made.txt"), "x")
	f.rules(worker("Write a.txt", answer{Sh: commits("a.txt", "a"), Final: "done"}))
	j := f.work(h, approved, planMD)
	if !ended() {
		t.Error("the leftover worker is still running")
	}
	if !slices.Equal(states(j), []string{pieceDone}) || exists(f.path(1, "workers/1/half-made.txt")) {
		t.Errorf("job = %+v", j)
	}
}

// Only pending pieces get a worker: the work of a piece that is done is kept.
func TestWorkPhaseRunsOnlyPendingPieces(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write a.txt", "Write b.txt")
	f.rules(
		worker("Write a.txt", answer{Sh: commits("a.txt", "a"), Final: "done"}),
		worker("Write b.txt", answer{Sh: commits("b.txt", "b"), Final: "done"}),
	)
	first := f.work(h, approved, planMD)
	f.set(h, func(j *job.Job) { j.Pieces[1].State, j.Pieces[1].Head = pieceTodo, "" })
	f.rules(worker("Write b.txt", answer{Sh: commits("b.txt", "bb"), Final: "done"}))
	j := f.work(h, approved, planMD)
	if c := calls(t); len(c) != 1 || c[0].Agent != runtime.Worker(2) {
		t.Errorf("calls = %+v", c)
	}
	if j.Pieces[0] != first.Pieces[0] || j.Pieces[1].State != pieceDone || j.Pieces[1].Head == first.Pieces[1].Head {
		t.Errorf("job = %+v", j)
	}
}

// At most limits.workers workers run at once.
func TestWorkersAreLimited(t *testing.T) {
	f := newFixture(t)
	f.checks(`"true"`, "step-turns: 2 }", "step-turns: 2, workers: 1 }")
	h, approved, planMD := f.working("Write a.txt", "Write b.txt")
	f.rules(
		worker("Write a.txt", answer{Sh: "sleep 1 && " + commits("a.txt", "a"), Final: "done"}),
		worker("Write b.txt", answer{Sh: "sleep 1 && " + commits("b.txt", "b"), Final: "done"}),
	)
	start := time.Now()
	j := f.work(h, approved, planMD)
	if took := time.Since(start); took < 2*time.Second {
		t.Errorf("the workers took %s, at once", took)
	}
	if !slices.Equal(states(j), []string{pieceDone, pieceDone}) {
		t.Errorf("job = %+v", j)
	}
}

// A run that merged a piece and was stopped before it saved the task head
// leaves the merge in the task branch. If the piece then fails to merge on
// the rerun, that merge must not stay, or the verify would take it.
func TestMergeAfterACrashUndoesTheUnsavedMerge(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write a.txt")
	f.rules(worker("Write a.txt", answer{Sh: commits("a.txt", "a"), Final: "done"}))
	j := f.work(h, approved, planMD)
	task := f.path(1, "task")
	// The merge of the run that was stopped.
	git(t, task, "merge", "--quiet", "--no-ff", "--no-edit", j.Pieces[0].Head)
	// The worker's branch moved after it finished.
	clone := f.path(1, "workers/1")
	writeFile(t, filepath.Join(clone, "b.txt"), "b")
	git(t, clone, "add", "b.txt")
	git(t, clone, "commit", "--quiet", "-m", "b")

	j = f.merge(h)
	if !slices.Equal(states(j), []string{pieceFailed}) {
		t.Fatalf("job = %+v", j)
	}
	contains(t, j.Pieces[0].Why, "its branch moved")
	if head := git(t, task, "rev-parse", "HEAD"); head != j.TaskHead {
		t.Errorf("the task branch is at %s, the job's task head is %s", head, j.TaskHead)
	}
	if got := git(t, task, "ls-files"); strings.Contains(got, "a.txt") {
		t.Errorf("the failed piece's work is in the task branch:\n%s", got)
	}
}

// A clone that cannot be removed is in nobody's way: the job goes on, and the
// owner is told.
func TestCloneThatCannotBeRemovedIsAWarning(t *testing.T) {
	f := newFixture(t)
	h, approved, planMD := f.working("Write a.txt", "Look around")
	f.engine.removeClone = func(string) error { return errors.New("the disk does not let go") }
	f.rules(
		worker("Write a.txt", answer{Sh: commits("a.txt", "a")}),
		worker("Look around", answer{Sh: "ls"}),
	)
	j := f.steps(h, job.PhaseMerge, job.PhaseVerify)
	if !slices.Equal(states(j), []string{pieceMerged, pieceFailed}) {
		t.Fatalf("job = %+v", j)
	}
	if n := strings.Count(f.out.String(), "warning: job 1:"); n != 2 {
		t.Errorf("%d warnings, want one for each clone", n)
	}
	contains(t, f.out.String(), "the clone of worker 1 cannot be removed: the disk does not let go", "the clone of worker 2 cannot")

	// What is left of it does not get into the clone of a later piece.
	left := f.path(1, "workers/1/left.txt")
	writeFile(t, left, "x")
	pending := func(j *job.Job) {
		j.Pass, j.Phase, j.Pieces = j.Pass+1, job.PhaseWork, []job.Piece{{K: 1, Instruction: "Write b.txt", Area: "x", State: pieceTodo}}
	}
	f.set(h, pending)
	f.rules(worker("Write b.txt", answer{Sh: commits("b.txt", "b")}))
	if j = f.work(h, approved, planMD); !slices.Equal(states(j), []string{pieceDone}) || exists(left) {
		t.Errorf("job = %+v, left.txt is there: %v", j, exists(left))
	}

	pass := func() {
		f.set(h, pending)
		f.rules(worker("Write b.txt", answer{Sh: commits("b.txt", "b")}))
	}

	// What cannot be removed is moved aside, and the worker gets a fresh
	// clone. The owner is told where it is.
	t.Run("it is moved aside", func(t *testing.T) {
		stuck := f.path(1, "workers/1/stuck.txt")
		writeFile(t, stuck, "x")
		if !makeImmutable(t, stuck) {
			t.Skip("no file can be made one that cannot be removed")
		}
		t.Cleanup(func() {
			for _, m := range glob(t, f.path(1, "workers/1.left-*/1/stuck.txt")) {
				clearImmutable(t, m)
			}
			if exists(stuck) {
				clearImmutable(t, stuck)
			}
		})
		pass()
		before := f.out.Len()
		j := f.work(h, approved, planMD)
		if !slices.Equal(states(j), []string{pieceDone}) || exists(stuck) {
			t.Errorf("job = %+v, stuck.txt is there: %v", j, exists(stuck))
		}
		aside := glob(t, f.path(1, "workers/1.left-*/1"))
		if len(aside) != 1 {
			t.Fatalf("set aside: %v", aside)
		}
		contains(t, f.out.String()[before:], "warning: job 1:", aside[0])
	})

	// If it cannot be moved aside either, no worker starts in it.
	t.Run("it cannot be moved aside", func(t *testing.T) {
		pass()
		clone := f.path(1, "workers/1")
		if !makeImmutable(t, clone) {
			t.Skip("no directory can be made one that cannot be removed")
		}
		defer clearImmutable(t, clone)
		if err := f.step(h); err == nil || isOwnFault(err) || !strings.Contains(err.Error(), clone) {
			t.Errorf("err = %v", err)
		}
		if j := f.job(1); j.Phase != job.PhaseWork || !slices.Equal(states(j), []string{pieceTodo}) || len(calls(t)) != 0 {
			t.Errorf("job = %+v, %d calls", j, len(calls(t)))
		}
	})
}
