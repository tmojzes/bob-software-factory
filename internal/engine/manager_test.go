package engine

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// conflictDecision is decide's parse for a conflict.
func conflictDecision(final string) (any, error) { return decide.ParseConflict(final) }

// ask has the manager decide a conflict for job 1, in its task repository.
func (f *fixture) ask(h *job.Handle) (json.RawMessage, error) {
	f.t.Helper()
	h.Job = f.job(h.Job.ID)
	return f.engine.decide(f.t.Context(), h, f.config(), "conflict-2", "", f.path(h.Job.ID, "task"), func() string { return "ROLE: manager\nDecide." }, conflictDecision)
}

func TestDecisionIsSavedBeforeItIsUsed(t *testing.T) {
	f := newFixture(t)
	h, _, _ := f.working("Write a.txt")
	f.rules(rule{Match: "ROLE: manager", Responses: []answer{{Final: `{"redo": true, "instruction": "again"}`, Cost: 0.25}}})
	got, err := f.ask(h)
	if err != nil {
		t.Fatal(err)
	}
	var c decide.Conflict
	if err := json.Unmarshal(got, &c); err != nil || !c.Redo || c.Instruction != "again" {
		t.Fatalf("decision %s: %v", got, err)
	}
	saved, ok, err := decide.Last(f.path(1, "decisions.jsonl"), 1, "conflict-2")
	if err != nil || !ok || string(saved) != string(got) {
		t.Fatalf("saved %s, %v, %v", saved, ok, err)
	}
	if j := f.job(1); j.Cost != tokens(0.25) {
		t.Errorf("job = %+v", j)
	}
	c0 := calls(t)
	if len(c0) != 1 || c0[0].Agent != runtime.Manager || c0[0].Model != "reviewer-model" || !c0[0].ReadOnly ||
		c0[0].Dir != f.path(1, "task") || c0[0].TranscriptPath != f.path(1, "passes/1/manager-conflict-2.jsonl") ||
		arg(c0[0], "--max-turns") != "2" {
		t.Errorf("calls = %+v", c0)
	}

	// Asked again for the same pass and kind, it is what was saved.
	f.rules(rule{Match: "ROLE: manager", Responses: []answer{{Final: `{"redo": false}`}}})
	again, err := f.ask(h)
	if err != nil || string(again) != string(got) || len(calls(t)) != 0 || len(f.gw.Calls()) != 0 {
		t.Errorf("again: %s, %v, %d calls", again, err, len(f.gw.Calls()))
	}

	// Another pass is another decision.
	f.set(h, func(j *job.Job) { j.Pass = 2 })
	other, err := f.ask(h)
	if err != nil || string(other) == string(got) || len(calls(t)) != 1 {
		t.Errorf("pass 2: %s, %v, %d calls", other, err, len(calls(t)))
	}
	records, err := decide.Read(f.path(1, "decisions.jsonl"))
	if err != nil || len(records) != 2 || records[1].Pass != 2 || records[1].Kind != "conflict-2" || records[1].Time.IsZero() {
		t.Errorf("records = %+v, %v", records, err)
	}
}

func TestManagerAskedAgainOnABadReply(t *testing.T) {
	f := newFixture(t)
	h, _, _ := f.working("Write a.txt")
	f.rules(rule{Match: "ROLE: manager", Responses: []answer{{Final: "I would redo it."}, {Final: `{"redo": false}`}}})
	got, err := f.ask(h)
	if err != nil || string(got) != `{"redo":false,"instruction":""}` {
		t.Fatalf("decision %s, %v", got, err)
	}
	_, parseErr := decide.ParseConflict("I would redo it.")
	sent := f.gw.Calls()
	if len(sent) != 2 {
		t.Fatalf("%d calls", len(sent))
	}
	contains(t, sent[1].User, "Decide.", parseErr.Error())
	if c := calls(t); len(c) != 2 || !c[1].ReadOnly || c[1].Agent != runtime.Manager {
		t.Errorf("calls = %+v", c)
	}

	// Two bad replies are no decision, and nothing is saved.
	f.set(h, func(j *job.Job) { j.Pass = 2 })
	f.rules(rule{Match: "ROLE: manager", Responses: []answer{{Final: "no"}, {Final: `{"redo": true}`}}})
	_, err = f.ask(h)
	if !errors.Is(err, errNoDecision) || !isOwnFault(err) {
		t.Fatalf("err = %v", err)
	}
	contains(t, err.Error(), "instruction")
	if _, ok, _ := decide.Last(f.path(1, "decisions.jsonl"), 2, "conflict-2"); ok || len(f.gw.Calls()) != 2 {
		t.Errorf("saved: %v, %d calls", ok, len(f.gw.Calls()))
	}
}
