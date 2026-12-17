package prompt

import (
	"encoding/json"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/decide"
)

// The JSON the manager's prompts ask for, one shape for each decision.
const (
	conflictShape  = `{"redo": true, "instruction": "<what the worker does on the merged head>"}`
	integrityShape = `{"findings": [{"file": "<path>", "problem": "<the concrete problem>"}]}`
)

// nextShapes are four examples of the next decision, each valid JSON: pieces
// with new steps, stuck, replan and done. They count failures for every red
// gate.
func nextShapes(red []string) (pieces, stuck, replan, done string) {
	// Every red gate has a count, as the manager's decision must.
	counts := make([]string, len(red))
	for i, gate := range red {
		key, err := json.Marshal(gate)
		if err != nil {
			panic("prompt: " + err.Error())
		}
		counts[i] = string(key) + ": 2"
	}
	failures := "{" + strings.Join(counts, ", ") + "}"
	pieces = `{
  "failures": ` + failures + `,
  "pieces": [{"instruction": "<what the worker does>", "area": "<files or directories>"}],
  "steps": ["<a new step of the plan>"]
}`
	stuck = `{
  "failures": ` + failures + `,
  "stuck": "<why the owner must look>"
}`
	replan = `{
  "failures": ` + failures + `,
  "replan": {"reason": "<why the plan must change>", "plan": "<the whole new plan>"}
}`
	done = `{
  "failures": ` + failures + `,
  "done": "<why the work already meets the plan>"
}`
	return pieces, stuck, replan, done
}

// Outcome is what one piece of the last pass came to.
type Outcome struct {
	Piece decide.Piece
	// Status is done, failed, conflict, dropped or not done. The manager's
	// prompt explains each.
	Status string
	// Why says what went wrong, or is empty for a piece that is done.
	Why string
}

// NextInput is what the manager is told before it decides a pass.
type NextInput struct {
	Plan string
	Pass int
	// GateReport is the gates' results, the red ones marked.
	GateReport string
	// GatesRan says whether the gates ran on the work. If they did not, as
	// in a first pass or after a base conflict, nothing is known of them.
	GatesRan bool
	// Red is the command of each red must-pass gate: one that FAILs in the
	// report and is not marked "not this task". They are the only keys the
	// manager may use in failures.
	Red []string
	// Integrity and Reviews are the open findings of the last pass.
	Integrity []decide.Finding
	Reviews   []string
	// Outcomes are what the last pass's pieces came to.
	Outcomes []Outcome
	// Notes are the owner's notes.
	Notes     []string
	Protected []string
	// MaxPieces is the most pieces the pass may have.
	MaxPieces int
	// ParseError is empty on a first attempt; it says why the last reply did
	// not do.
	ParseError string
}

// ManagerNext asks the manager to decide the next pass.
func ManagerNext(in NextInput) string {
	var findings []string
	for _, f := range in.Integrity {
		if f.File != "" {
			findings = append(findings, f.File+": "+f.Problem)
		} else {
			findings = append(findings, f.Problem)
		}
	}
	shapePieces, shapeStuck, shapeReplan, shapeDone := nextShapes(in.Red)
	return render("manager-next", struct {
		NextInput
		IntegrityText, RedText, Protected               string
		ShapePieces, ShapeStuck, ShapeReplan, ShapeDone string
	}{in, strings.Join(findings, "\n"), strings.Join(in.Red, "\n"), protectedLines(in.Protected), shapePieces, shapeStuck, shapeReplan, shapeDone})
}

// ConflictInput is what the manager is told about a piece that conflicts.
type ConflictInput struct {
	Piece decide.Piece
	// Paths are the paths that conflict.
	Paths []string
	// Summary is the diff summary of the merged head.
	Summary    string
	ParseError string
}

// ManagerConflict asks the manager whether to redo a conflicting piece or
// drop it.
func ManagerConflict(in ConflictInput) string {
	return render("manager-conflict", struct {
		ConflictInput
		Paths, Shape string
	}{in, strings.Join(in.Paths, "\n"), conflictShape})
}

// IntegrityInput is what the manager is told to check a change.
type IntegrityInput struct {
	// Diff is the diff from the base.
	Diff       string
	GateReport string
	// NotThisTask is the not-this-task report: what the gates the plan sets
	// aside printed at the base and now, or "" if there are none.
	NotThisTask string
	Plan        string
	// Changed are the paths the change touches.
	Changed    []string
	ParseError string
}

// ManagerIntegrity asks the manager to check a change for what the gates
// do not show. A diff beyond maxDiff bytes is cut at a line, and the prompt
// says so.
func ManagerIntegrity(in IntegrityInput) string {
	kept := cutDiff(in.Diff)
	return render("manager-integrity", struct {
		IntegrityInput
		Diff, Shape, ChangedText string
		Omitted                  int
	}{in, kept, integrityShape, strings.Join(in.Changed, "\n"), len(in.Diff) - len(kept)})
}

// ManagerAgain is a manager's prompt, asked once more after a reply that could
// not be used. problem says what was wrong with it.
func ManagerAgain(asked, problem string) string {
	return asked + "\n\nYou decided before, but your reply could not be used. Decide again and get the shape right this time. What was wrong:\n" + fence(problem) + "\n"
}
