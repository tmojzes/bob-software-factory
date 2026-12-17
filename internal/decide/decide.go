// Package decide holds the decisions the manager makes, their parsing and
// checking, and the log they are saved in before the engine acts on them.
package decide

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/jsonobj"
)

// Piece is one part of a pass's work, which one worker does in its own clone.
type Piece struct {
	Instruction string `json:"instruction"`
	Area        string `json:"area"`
}

// Replan is a change to the plan that needs the owner.
type Replan struct {
	Reason string `json:"reason"`
	Plan   string `json:"plan"`
}

// Next is the manager's decision at the start of a pass. Exactly one of
// Pieces, Stuck and Replan is set.
type Next struct {
	// Failures is the failure count for each red must-pass gate, and has
	// every one of them.
	Failures map[string]int `json:"failures"`
	Pieces   []Piece        `json:"pieces"`
	// Steps are the plan's new Steps, if they change.
	Steps []string `json:"steps,omitempty"`
	// Replan is a change that needs the owner.
	Replan *Replan `json:"replan,omitempty"`
	Stuck  string  `json:"stuck,omitempty"`
	// Done says why the work already meets the plan, so that no piece is
	// needed: it is verified, checked and reviewed as it is.
	Done string `json:"done,omitempty"`
}

// Conflict is the manager's decision about a piece that conflicts with the
// work already merged: do it again on the merged head, or drop it.
type Conflict struct {
	Redo        bool   `json:"redo"`
	Instruction string `json:"instruction"`
}

// Finding is one problem the manager found in a change.
type Finding struct {
	File    string `json:"file"`
	Problem string `json:"problem"`
}

// Integrity is the manager's verdict on whether the change cheats its gates.
// No findings means it does not.
type Integrity struct {
	Findings []Finding `json:"findings"`
}

// object reads the first JSON object in final into v.
func object(final string, v any) error {
	raw, err := jsonobj.Last(final)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("the JSON object is not in the shape asked for: %w", err)
	}
	return nil
}

// ParseNext reads a Next from the final message, which may have prose or a
// code fence around the object. red names the red must-pass gates: failures
// has a count of at least 1 for each of them, and no other key. maxPieces is
// the most pieces a pass may have. An error names the field.
func ParseNext(final string, red []string, maxPieces int) (Next, error) {
	var n Next
	if err := object(final, &n); err != nil {
		return Next{}, err
	}
	// A blank stuck or done, and an empty replan, are not set.
	n.Stuck, n.Done = strings.TrimSpace(n.Stuck), strings.TrimSpace(n.Done)
	if n.Replan != nil && strings.TrimSpace(n.Replan.Reason) == "" && strings.TrimSpace(n.Replan.Plan) == "" {
		n.Replan = nil
	}
	set := 0
	for _, is := range []bool{len(n.Pieces) > 0, n.Stuck != "", n.Replan != nil, n.Done != ""} {
		if is {
			set++
		}
	}
	if set != 1 {
		return Next{}, errors.New("exactly one of pieces, stuck, replan or done must be set")
	}
	for gate, count := range n.Failures {
		if !contains(red, gate) {
			return Next{}, fmt.Errorf("failures[%q]: not a red gate", gate)
		}
		if count < 1 {
			return Next{}, fmt.Errorf("failures[%q]: %d is below 1: a red gate has at least one failure", gate, count)
		}
	}
	if len(n.Pieces) > maxPieces {
		return Next{}, fmt.Errorf("pieces: %d pieces, at most %d", len(n.Pieces), maxPieces)
	}
	for i, p := range n.Pieces {
		if strings.TrimSpace(p.Instruction) == "" {
			return Next{}, fmt.Errorf("pieces[%d].instruction: is empty", i)
		}
	}
	if n.Replan != nil {
		if strings.TrimSpace(n.Replan.Reason) == "" {
			return Next{}, errors.New("replan.reason: is empty")
		}
		if strings.TrimSpace(n.Replan.Plan) == "" {
			return Next{}, errors.New("replan.plan: is empty")
		}
	}
	if len(n.Steps) > 0 && len(n.Pieces) == 0 {
		return Next{}, errors.New("steps: only with pieces")
	}
	for i, s := range n.Steps {
		if strings.TrimSpace(s) == "" {
			return Next{}, fmt.Errorf("steps[%d]: is empty", i)
		}
	}
	// A count that is left out would read as no failures, which is progress.
	for _, gate := range red {
		if _, ok := n.Failures[gate]; !ok {
			return Next{}, fmt.Errorf("failures[%q]: missing: give a count of at least 1 for each red gate", gate)
		}
	}
	return n, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ParseConflict reads a Conflict from the final message. A redo needs an
// instruction.
func ParseConflict(final string) (Conflict, error) {
	var raw struct {
		Redo        *bool  `json:"redo"`
		Instruction string `json:"instruction"`
	}
	if err := object(final, &raw); err != nil {
		return Conflict{}, err
	}
	if raw.Redo == nil {
		return Conflict{}, errors.New("redo: missing")
	}
	if *raw.Redo && strings.TrimSpace(raw.Instruction) == "" {
		return Conflict{}, errors.New("instruction: is empty, and redo is true")
	}
	return Conflict{Redo: *raw.Redo, Instruction: raw.Instruction}, nil
}

// ParseIntegrity reads an Integrity from the final message. An empty
// findings list is a clean verdict; a missing one is an error.
func ParseIntegrity(final string) (Integrity, error) {
	var raw struct {
		Findings *[]Finding `json:"findings"`
	}
	if err := object(final, &raw); err != nil {
		return Integrity{}, err
	}
	if raw.Findings == nil {
		return Integrity{}, errors.New("findings: missing: give an empty list if there is none")
	}
	for i, f := range *raw.Findings {
		if strings.TrimSpace(f.Problem) == "" {
			return Integrity{}, fmt.Errorf("findings[%d].problem: is empty", i)
		}
	}
	return Integrity{Findings: *raw.Findings}, nil
}
