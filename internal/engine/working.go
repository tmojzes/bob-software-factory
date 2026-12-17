package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/progress"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
)

// The files of a pass, in its directory.
const (
	// gatesDir holds the output of the gates of the pass's verify, and
	// gatesFile their outcomes.
	gatesDir  = "gates"
	gatesFile = "checks.json"
	// findingsFile is what the verify of the pass found.
	findingsFile = "findings.md"
	// reviewsFile is what the reviewers of the pass want changed.
	reviewsFile = "reviews.json"
	// integrityFile is what the integrity check of the pass found.
	integrityFile = "integrity.md"
)

// The kinds of the manager's decisions in a pass: the one that starts it, and
// the check of its work for ways around the gates.
const (
	kindNext      = "next"
	kindIntegrity = "integrity"
)

// stuckMark starts the final message of a worker that cannot go on, and
// maxStuckReason is how many characters of what follows are kept.
const (
	stuckMark      = "STUCK:"
	maxStuckReason = 2000
)

// errPlanChanged means plan.md is not the approved one. The caller asks
// planCurrent before each step, so it was edited just now.
var errPlanChanged = errors.New("the plan has changed since it was approved")

// phases are the phases of a pass, in order.
var phases = []job.Phase{job.PhaseNext, job.PhaseWork, job.PhaseMerge, job.PhaseVerify, job.PhaseIntegrity, job.PhaseReview}

// at is where a stuck or reworked job goes on: the phase p of the working
// stage.
func at(p job.Phase) job.Stage { return job.Stage(p) }

// phaseOf is the phase that next names, if it names one.
func phaseOf(next job.Stage) (job.Phase, bool) {
	p := job.Phase(next)
	return p, slices.Contains(phases, p)
}

// workingStep does the job's current phase and saves the next one. Each phase
// may be repeated at any point: it starts from what the job has saved.
func (e *Engine) workingStep(ctx context.Context, h *job.Handle, cfg config.Config) error {
	j := &h.Job
	if j.Pass == 0 {
		j.Pass = 1
	}
	switch j.Phase {
	case job.PhaseNext, "":
		return e.nextPhase(ctx, h, cfg)
	case job.PhaseWork:
		return e.workStep(ctx, h, cfg)
	case job.PhaseMerge:
		return e.mergeStep(ctx, h, cfg)
	case job.PhaseVerify:
		return e.verifyPhase(ctx, h, cfg)
	case job.PhaseIntegrity:
		return e.integrityPhase(ctx, h, cfg)
	case job.PhaseReview:
		return e.reviewPhase(ctx, h, cfg)
	}
	return fmt.Errorf("job %d: phase %q has no step", j.ID, j.Phase)
}

// toPhase saves that the job goes on with phase p of its pass.
func (e *Engine) toPhase(ctx context.Context, h *job.Handle, p job.Phase) error {
	h.Job.Phase = p
	if err := h.Save(); err != nil {
		return halt(ctx, h, err)
	}
	return nil
}

// toNextPass saves that the job starts its next pass, with the manager's
// decision. What was checked and reviewed is of the pass before.
func (e *Engine) toNextPass(ctx context.Context, h *job.Handle) error {
	forgetResults(&h.Job)
	h.Job.Pass++
	if err := e.toPhase(ctx, h, job.PhaseNext); err != nil {
		return err
	}
	e.say("job %d: pass %d", h.Job.ID, h.Job.Pass)
	return nil
}

// nextPhase has the manager decide the pass: its pieces, a change of the
// plan, or that the job is stuck. From the second pass on, it records the open
// work of the pass before, and a job that has made no progress in
// limits.stall-passes passes in a row is stuck.
func (e *Engine) nextPhase(ctx context.Context, h *job.Handle, cfg config.Config) error {
	j := &h.Job
	planMD, approved, err := e.approvedPlan(*j)
	if err != nil {
		return halt(ctx, h, err)
	}
	task, err := e.taskRepo(ctx, *j, cfg)
	if err != nil {
		return e.giveUpAt(ctx, h, err, at(job.PhaseNext))
	}
	last, err := e.lastVerified(*j, approved)
	if err != nil {
		return halt(ctx, h, err)
	}
	e.say("job %d: pass %d, the manager decides", j.ID, j.Pass)
	red := last.red()
	// Built when the decision is asked for: the owner's notes are in the job
	// by then.
	text := func() string {
		return prompt.ManagerNext(prompt.NextInput{
			Plan:       planMD,
			Pass:       j.Pass,
			GateReport: last.report(),
			GatesRan:   last.outcomes != nil,
			Red:        red,
			Integrity:  last.integrity,
			Reviews:    last.reviews,
			Outcomes:   outcomes(j.Pieces),
			Notes:      j.Notes,
			Protected:  protectedOf(cfg, approved),
			MaxPieces:  cfg.Limits.Workers,
		})
	}
	raw, err := e.decide(ctx, h, cfg, kindNext, "", task.Dir, text, func(final string) (any, error) {
		return parseNext(final, red, cfg.Limits.Workers)
	})
	if err != nil {
		return e.giveUpAt(ctx, h, err, at(job.PhaseNext))
	}
	var next decide.Next
	if err := json.Unmarshal(raw, &next); err != nil {
		return halt(ctx, h, fmt.Errorf("the decision log has a next decision of pass %d that cannot be read: %w", j.Pass, err))
	}
	if j.Pass > 1 {
		// Saved with what the decision leads to, so that it is recorded once.
		if why := e.recordOpenWork(j, last, next.Failures, cfg.Limits.StallPasses); why != "" {
			return e.stickWith(h, fmt.Sprintf("no progress in %d passes in a row: %s", cfg.Limits.StallPasses, why),
				"What the last verify found:\n\n"+last.report()+"\n"+account(j.Pass, next), at(job.PhaseNext))
		}
	}
	switch {
	case next.Stuck != "":
		return e.stick(h, "the manager is stuck: "+cut(next.Stuck, maxStuckReason), at(job.PhaseNext))
	case next.Replan != nil:
		return e.replan(ctx, h, planMD, *next.Replan)
	case next.Done != "":
		// No worker: the task branch is verified, checked and reviewed as it
		// is. If it is not done, the next pass says so, and a job that makes
		// no progress stalls as any other.
		forgetResults(j)
		j.Phase = job.PhaseVerify
		if err := h.Save(); err != nil {
			return halt(ctx, h, err)
		}
		e.say("job %d: pass %d, the manager says the work is done: %s", j.ID, j.Pass, oneLine(cut(next.Done, maxStuckReason)))
		return nil
	}
	md := ""
	if len(next.Steps) > 0 {
		if md, err = plan.ReplaceSteps(planMD, next.Steps); err != nil {
			return e.stick(h, "the manager's new steps cannot be written into the plan: "+err.Error(), at(job.PhaseNext))
		}
	}
	j.Pieces, j.PiecesPass = make([]job.Piece, len(next.Pieces)), j.Pass
	for i, p := range next.Pieces {
		j.Pieces[i] = job.Piece{K: i + 1, Instruction: p.Instruction, Area: p.Area, State: pieceTodo}
	}
	// What is checked and reviewed is of the last pass.
	forgetResults(j)
	j.Phase = job.PhaseWork
	// In the same save as the pieces, which are for this plan.
	if err := e.saveWithPlan(h, md); err != nil {
		return halt(ctx, h, err)
	}
	return nil
}

// account is the manager's account of the last gate output, in its next
// decision of pass: the failures it counted, and what it would have done.
func account(pass int, next decide.Next) string {
	var b strings.Builder
	fmt.Fprintf(&b, "What the manager made of it, in its decision of pass %d:\n\n", pass)
	if len(next.Failures) > 0 {
		b.WriteString("Failures it counted:\n")
		for _, gate := range slices.Sorted(maps.Keys(next.Failures)) {
			n := next.Failures[gate]
			fmt.Fprintf(&b, "- %s: %d %s\n", codeSpan(oneLine(gate)), n, plural(n, "failure"))
		}
		b.WriteString("\n")
	}
	switch {
	case next.Stuck != "":
		fmt.Fprintf(&b, "It said it is stuck: %s\n", oneLine(cut(next.Stuck, maxStuckReason)))
	case next.Replan != nil:
		fmt.Fprintf(&b, "It asked to change the plan: %s\n", oneLine(cut(next.Replan.Reason, maxStuckReason)))
	case next.Done != "":
		fmt.Fprintf(&b, "It said the work is done: %s\n", oneLine(cut(next.Done, maxStuckReason)))
	default:
		b.WriteString("The pieces it gave:\n")
		for _, p := range next.Pieces {
			first, _, _ := strings.Cut(strings.TrimSpace(p.Instruction), "\n")
			fmt.Fprintf(&b, "- %s\n", oneLine(first))
		}
	}
	return b.String()
}

// parseNext reads the manager's next decision, as decide.ParseNext does. The
// plan of a replan has to be one that can be read.
func parseNext(final string, red []string, maxPieces int) (decide.Next, error) {
	next, err := decide.ParseNext(final, red, maxPieces)
	if err != nil {
		return decide.Next{}, err
	}
	if next.Replan != nil {
		if _, err := plan.Parse(next.Replan.Plan); err != nil {
			return decide.Next{}, fmt.Errorf("replan.plan: it is not a plan that can be read: %w", err)
		}
	}
	return next, nil
}

// recordOpenWork records what was left to do after the last verify, and
// returns why the job has stalled, or "". Until the gates have run since the
// owner last sent the job on, there is no open work to hold a pass to: such a
// pass is only counted. As with the open work, the first one is where the
// count starts, and n more without a gate result are a stall.
func (e *Engine) recordOpenWork(j *job.Job, last verified, failures map[string]int, n int) string {
	prev := lastOpen(j.Progress)
	if last.outcomes == nil && prev == nil {
		j.Unknown++
		if j.Unknown > n {
			return "no gate has run on the work after any of them"
		}
		return ""
	}
	j.Progress = append(j.Progress, e.openWork(j.ID, last, failures, prev))
	if progress.Stalled(j.Progress, n) {
		return "the open work after each is no less than the best before it"
	}
	return ""
}

// lastOpen is the open work after the last pass that has it, or nil.
func lastOpen(history []job.OpenWork) *job.OpenWork {
	if len(history) == 0 {
		return nil
	}
	return &history[len(history)-1]
}

// outcomes tells the manager what the pieces of the last pass came to.
func outcomes(pieces []job.Piece) []prompt.Outcome {
	// In the words that the manager's prompt explains.
	status := map[string]string{
		pieceTodo: "not done", pieceDone: "done", pieceMerged: "done",
		pieceFailed: "failed", pieceConflict: "conflict", pieceDropped: "dropped",
	}
	out := make([]prompt.Outcome, len(pieces))
	for i, p := range pieces {
		out[i] = prompt.Outcome{Piece: decide.Piece{Instruction: p.Instruction, Area: p.Area}, Status: status[p.State], Why: p.Why}
	}
	return out
}

// workStep has the workers do the pieces of the pass, then goes on to merge
// their work. The job's notes are done with once a worker has read them. If
// no piece was left to do, as when a run was stopped after the last one, they
// stay for the manager's next decision.
func (e *Engine) workStep(ctx context.Context, h *job.Handle, cfg config.Config) error {
	planMD, approved, err := e.approvedPlan(h.Job)
	if err != nil {
		return halt(ctx, h, err)
	}
	read := slices.ContainsFunc(h.Job.Pieces, func(p job.Piece) bool { return p.State == pieceTodo })
	if err := e.workPhase(ctx, h, cfg, approved, planMD); err != nil {
		return e.giveUpAt(ctx, h, err, at(job.PhaseWork))
	}
	if read {
		h.Job.Notes = nil
	}
	return e.toPhase(ctx, h, job.PhaseMerge)
}

// mergeStep merges the work of the pieces. A piece that is to be done again
// goes back to a worker. Work that was merged is verified, and a pass that
// merged nothing is over.
func (e *Engine) mergeStep(ctx context.Context, h *job.Handle, cfg config.Config) error {
	if err := e.mergePhase(ctx, h, cfg); err != nil {
		return e.giveUpAt(ctx, h, err, at(job.PhaseMerge))
	}
	pending, merged := false, false
	for _, p := range h.Job.Pieces {
		pending = pending || p.State == pieceTodo
		merged = merged || p.State == pieceMerged
	}
	switch {
	case pending:
		return e.toPhase(ctx, h, job.PhaseWork)
	case merged:
		return e.toPhase(ctx, h, job.PhaseVerify)
	}
	e.say("job %d: pass %d merged nothing", h.Job.ID, h.Job.Pass)
	return e.toNextPass(ctx, h)
}

// plural is word, with an s for any number but one.
func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// verified is what the last verify before a pass found, and what the
// reviewers of that pass wanted changed.
type verified struct {
	// pass is the pass of the verify, or 0 if none has run.
	pass int
	// outcomes are those of the gates, or nil if they did not run.
	outcomes []check.Outcome
	// findings is what the verify found, or "".
	findings string
	// integrity is what the integrity check of the pass found.
	integrity []decide.Finding
	// reviews are the reviews that want changes.
	reviews []string
	// aside are the gates that need not pass.
	aside map[string]bool
	// verifyDir is where the gates ran.
	verifyDir string
}

// lastVerified is what the last verify of the job's passes before this one
// found, with what the integrity check and the reviewers of that pass found.
func (e *Engine) lastVerified(j job.Job, approved plan.Plan) (verified, error) {
	v := verified{aside: NotThisTask(approved), verifyDir: e.path(j.ID, verifyDir)}
	for p := j.Pass - 1; p >= 1; p-- {
		dir := e.Store.PassDir(j.ID, p)
		findings, err := os.ReadFile(filepath.Join(dir, findingsFile))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return verified{}, err
		}
		gates := filepath.Join(dir, gatesDir, gatesFile)
		outcomes, err := readOutcomes(gates)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return verified{}, err
		}
		if findings == nil && outcomes == nil {
			continue
		}
		v.pass, v.outcomes, v.findings = p, outcomes, string(findings)
		raw, ok, err := decide.Last(e.path(j.ID, decisionsFile), p, kindIntegrity)
		if err != nil {
			return verified{}, err
		}
		if ok {
			var checked decide.Integrity
			if err := json.Unmarshal(raw, &checked); err != nil {
				return verified{}, fmt.Errorf("the decision log has an integrity decision of pass %d that cannot be read: %w", p, err)
			}
			v.integrity = checked.Findings
		}
		data, err := os.ReadFile(filepath.Join(dir, reviewsFile))
		if errors.Is(err, fs.ErrNotExist) {
			return v, nil
		}
		if err != nil {
			return verified{}, err
		}
		if err := json.Unmarshal(data, &v.reviews); err != nil {
			return verified{}, fmt.Errorf("%s: %w", filepath.Join(dir, reviewsFile), err)
		}
		return v, nil
	}
	return v, nil
}

// red are the gates that must pass and failed. It is nil if the gates did not
// run.
func (v verified) red() []string {
	var red []string
	for _, o := range required(v.outcomes, v.aside) {
		if !o.Passed() {
			red = append(red, o.Command)
		}
	}
	return red
}

// report is what the manager is told of the last verify.
func (v verified) report() string {
	switch {
	case v.findings != "":
		return v.findings
	case v.outcomes != nil:
		return check.ReportAside(v.outcomes, v.aside)
	}
	return "No gate has run on the work yet.\n"
}

// openWork is what was left to do after the verify v, with the failures that
// the manager counted in its output. prev is the open work after the pass
// before. If the gates did not run, nothing is known of them that was not
// known then: the open work is the same. There must be a prev in that case.
func (e *Engine) openWork(id int, v verified, failures map[string]int, prev *job.OpenWork) job.OpenWork {
	if v.outcomes == nil {
		return job.OpenWork{Red: slices.Clone(prev.Red), Hashes: maps.Clone(prev.Hashes), Failures: maps.Clone(prev.Failures), Findings: prev.Findings}
	}
	open := job.OpenWork{Red: v.red(), Hashes: map[string]string{}, Failures: failures}
	for _, o := range v.outcomes {
		if slices.Contains(open.Red, o.Command) {
			data, _ := os.ReadFile(o.OutputPath) // what cannot be read hashes as nothing
			open.Hashes[o.Command] = e.outputHash(id, v.verifyDir, string(data))
		}
	}
	if v.findings != "" && len(open.Red) == 0 {
		// Something else was wrong, which counts as one finding.
		open.Findings++
	}
	// Counted as the manager listed them.
	open.Findings += len(v.integrity)
	for _, r := range v.reviews {
		open.Findings += reviewFindings(r)
	}
	return open
}

// outputHash is the hash of a gate's output. Where the job's files are is
// not part of it: the gates run in the verify directory, which another
// machine has elsewhere.
func (e *Engine) outputHash(id int, verify, output string) string {
	for _, place := range []struct{ path, token string }{
		{verify, "<checkout>"}, {e.factoryRoot(id), "<state>"},
	} {
		if real, err := filepath.EvalSymlinks(place.path); err == nil && real != place.path {
			output = strings.ReplaceAll(output, real, place.token)
		}
		output = strings.ReplaceAll(output, place.path, place.token)
	}
	return progress.Hash(output)
}

// findingLine is a line of a review that names one finding: an item of a
// list, or a place in a file.
var findingLine = regexp.MustCompile(`^\s*([-*+]\s|\d+[.)]\s|\S+:\d+)`)

// reviewFindings counts the findings of a review that wants changes: its
// lines after the verdict that name one, and one at least.
func reviewFindings(message string) int {
	n := 0
	for i, line := range strings.Split(strings.TrimSpace(message), "\n") {
		if i > 0 && findingLine.MatchString(line) {
			n++
		}
	}
	return max(n, 1)
}

// readOutcomes reads the outcomes of gates.
func readOutcomes(path string) ([]check.Outcome, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var outcomes []check.Outcome
	if err := json.Unmarshal(data, &outcomes); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if outcomes == nil {
		outcomes = []check.Outcome{}
	}
	return outcomes, nil
}

// approvedPlan returns the plan that was approved, or errPlanChanged.
func (e *Engine) approvedPlan(j job.Job) (string, plan.Plan, error) {
	data, err := os.ReadFile(e.path(j.ID, planFile))
	if err != nil {
		return "", plan.Plan{}, err
	}
	if plan.Hash(data) != j.PlanHash {
		return "", plan.Plan{}, errPlanChanged
	}
	parsed, err := plan.Parse(string(data))
	return string(data), parsed, err
}

// protectedOf is what the job may change only where its plan names it: the
// protected paths of the config, and the plan's gate files. Naming a gate
// file does not unlock it. What is always protected is added where it is used.
func protectedOf(cfg config.Config, approved plan.Plan) []string {
	return slices.Concat(cfg.Protected, approved.GateFiles)
}

// namedPaths are the protected paths that the approved plan says the job may
// change, as the verify reads them.
func namedPaths(s plan.Plan) []string {
	paths := make([]string, len(s.Protected))
	for i, p := range s.Protected {
		paths[i] = p.Path
	}
	return paths
}
