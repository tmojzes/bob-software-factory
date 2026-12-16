package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/fakegw"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/memory"
)

// TestMemoryPrimingAndLearning runs a job to a built round and checks the
// three tiers of memory: repo.md reaches the agent as priming, the notes tool
// writes the agent's memory.md, the step end lands in its log.md, and an
// owner's rework note is filed in learned.jsonl.
func TestMemoryPrimingAndLearning(t *testing.T) {
	f := newFixture(t)
	// A notes call, the worker's work and its final need three turns.
	f.checks(`"true"`, "step-turns: 2", "step-turns: 4")
	const repoMarker = "REPO-MEMORY-MARKER: the tests need the race detector"
	root := filepath.Dir(f.store.Dir(1))
	writeFile(t, memory.RepoPath(root), repoMarker+"\n")

	const note = "remember: gofumpt before committing"
	f.gw.Script(fakegwRule(manager(onePiece)), fakegw.Rule{Match: "ROLE: worker", Responses: []fakegw.Response{
		{ToolCalls: []fakegw.ToolCall{{ID: "call_notes", Name: "notes", Arguments: `{"note":"` + note + `"}`}}},
		bashCall(work, 0),
		{Final: "built", PromptTokens: 500},
	}})
	f.runner.Reset()

	h := f.started(planText("T"))
	f.steps(h, job.PhaseVerify)

	// The fake gateway records the whole conversation, so the priming is in
	// the messages of the last request even though the rule matched the
	// prompt after it.
	calls := f.gw.Calls()
	if len(calls) == 0 {
		t.Fatal("the fake gateway saw no calls")
	}
	if last := calls[len(calls)-1]; !sent(last, repoMarker) {
		t.Errorf("the priming was not sent to the worker: %+v", last.Messages)
	}

	dir := memory.AgentDir(f.store.Dir(1), "worker")
	if got := readFile(t, filepath.Join(dir, "memory.md")); !strings.Contains(got, note) {
		t.Errorf("the notes tool did not reach memory.md: %q", got)
	}
	if got := readFile(t, filepath.Join(dir, "log.md")); !strings.Contains(got, "pass 1, work: worker-1 finished") {
		t.Errorf("the step end is not in log.md: %q", got)
	}

	// An owner's rework note is a suggestion for the repo's learned memory.
	j := f.stuckJob(at(job.PhaseVerify))
	const rework = "say explicitly which tests to add"
	if err := f.engine.Rework(t.Context(), j.ID, rework); err != nil {
		t.Fatalf("Rework: %v", err)
	}
	items, err := memory.Learned(memory.LearnedPath(root))
	if err != nil {
		t.Fatalf("Learned: %v", err)
	}
	for _, item := range items {
		if item.Source == "rework" && item.Text == rework {
			return
		}
	}
	t.Errorf("the rework note is not in learned.jsonl: %+v", items)
}

// sent tells whether any message the fake gateway received carries text.
func sent(call fakegw.Call, text string) bool {
	for _, m := range call.Messages {
		if strings.Contains(m.Content, text) {
			return true
		}
	}
	return false
}
