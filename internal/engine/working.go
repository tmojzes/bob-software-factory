package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
)

// kindNext is the kind of the manager's decision that starts a pass.
const kindNext = "next"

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
		return e.integrityPhase(ctx, h)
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

// nextPhase has the manager decide the pass: its pieces, or that the job is
// stuck. From the second pass on, it records the open work of the pass before,
// and a job that has made no progress in limits.stall-passes passes in a row
// is stuck.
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
	text := prompt.ManagerNext(prompt.NextInput{
		Plan:       planMD,
		Pass:       j.Pass,
		GateReport: last.report(),
		Red:        red,
		Reviews:    last.reviews,
		Outcomes:   outcomes(j.Pieces),
		Notes:      j.Notes,
		Protected:  protectedOf(cfg, approved),
		MaxPieces:  cfg.Limits.Workers,
	})
	raw, err := e.decide(ctx, h, cfg, kindNext, task.Dir, text, func(final string) (any, error) {
		return decide.ParseNext(final, red, cfg.Limits.Workers)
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
		j.Progress = append(j.Progress, e.openWork(j.ID, last, next.Failures))
		if progress.Stalled(j.Progress, cfg.Limits.StallPasses) {
			return e.stickWith(h, fmt.Sprintf("no progress in %d passes in a row: the open work after the last pass is no less than before", cfg.Limits.StallPasses),
				"What the last verify found:\n\n"+last.report(), at(job.PhaseNext))
		}
	}
	switch {
	case next.Stuck != "":
		return e.stick(h, "the manager is stuck: "+cut(next.Stuck, maxStuckReason), at(job.PhaseNext))
	case next.Replan != nil:
		return e.stick(h, "the manager wants to change the plan, which needs your approval: "+cut(next.Replan.Reason, maxStuckReason), at(job.PhaseNext))
	}
	if len(next.Steps) > 0 {
		md, err := plan.ReplaceSteps(planMD, next.Steps)
		if err != nil {
			return e.stick(h, "the manager's new steps cannot be written into the plan: "+err.Error(), at(job.PhaseNext))
		}
		if err := writeAtomic(e.path(j.ID, planFile), md); err != nil {
			return halt(ctx, h, err)
		}
		// In the same save as the pieces, which are for this plan.
		j.PlanHash = plan.Hash([]byte(md))
	}
	j.Pieces = make([]job.Piece, len(next.Pieces))
	for i, p := range next.Pieces {
		j.Pieces[i] = job.Piece{K: i + 1, Instruction: p.Instruction, Area: p.Area, State: pieceTodo}
	}
	// What is checked and reviewed is of the last pass.
	forgetResults(j)
	return e.toPhase(ctx, h, job.PhaseWork)
}

// outcomes tells the manager what the pieces of the last pass came to.
func outcomes(pieces []job.Piece) []prompt.Outcome {
	status := map[string]string{
		pieceTodo: "pending", pieceDone: "done", pieceMerged: "done",
		pieceFailed: "failed", pieceConflict: "conflict", pieceDropped: "conflict",
	}
	out := make([]prompt.Outcome, len(pieces))
	for i, p := range pieces {
		out[i] = prompt.Outcome{Piece: decide.Piece{Instruction: p.Instruction, Area: p.Area}, Status: status[p.State], Why: p.Why}
	}
	return out
}

// workStep has the workers do the pieces of the pass, then goes on to merge
// their work.
func (e *Engine) workStep(ctx context.Context, h *job.Handle, cfg config.Config) error {
	planMD, approved, err := e.approvedPlan(h.Job)
	if err != nil {
		return halt(ctx, h, err)
	}
	if err := e.workPhase(ctx, h, cfg, approved, planMD); err != nil {
		return e.giveUpAt(ctx, h, err, at(job.PhaseWork))
	}
	// The workers have read them, and the manager before them.
	h.Job.Notes = nil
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

// integrityPhase goes on to the reviewers if the verify found nothing, and
// to the next pass otherwise.
func (e *Engine) integrityPhase(ctx context.Context, h *job.Handle) error {
	if h.Job.CheckedHead == "" {
		return e.toNextPass(ctx, h)
	}
	return e.toPhase(ctx, h, job.PhaseReview)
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
	// reviews are the reviews that want changes.
	reviews []string
	// must are the gates that must pass, in the plan's order, and aside the
	// others.
	must  []string
	aside map[string]bool
	// verifyDir is where the gates ran.
	verifyDir string
}

// lastVerified is what the last verify of the job's passes before this one
// found.
func (e *Engine) lastVerified(j job.Job, approved plan.Plan) (verified, error) {
	v := verified{aside: NotThisTask(approved), verifyDir: e.path(j.ID, verifyDir)}
	for _, g := range approved.Gates {
		if !v.aside[g.Command] {
			v.must = append(v.must, g.Command)
		}
	}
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
// the manager counted in its output.
func (e *Engine) openWork(id int, v verified, failures map[string]int) job.OpenWork {
	open := job.OpenWork{Hashes: map[string]string{}, Failures: failures}
	if v.outcomes != nil {
		open.Red = v.red()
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
	} else {
		// The gates did not run: none of those that must pass is known to.
		open.Red = slices.Clone(v.must)
		for _, command := range open.Red {
			open.Hashes[command] = e.outputHash(id, v.verifyDir, v.findings)
		}
	}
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

// stuckReason returns why a worker cannot go on, if that is what its final
// message says.
func stuckReason(final string) (string, bool) {
	reason, ok := strings.CutPrefix(strings.TrimSpace(final), stuckMark)
	if !ok {
		return "", false
	}
	reason = cut(strings.TrimSpace(reason), maxStuckReason)
	if reason == "" {
		reason = "it says it is stuck, but not why"
	}
	return reason, true
}

// cut returns the first n characters of s.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// forgetResults makes earlier gate runs and reviews of the job stop counting.
func forgetResults(j *job.Job) {
	j.CheckedHead, j.CheckedBase, j.ConfigHash, j.ReviewedHead = "", "", "", ""
}

// giveUpAt ends a step that failed: the job is stuck if that is its own
// fault, and can continue at next.
func (e *Engine) giveUpAt(ctx context.Context, h *job.Handle, err error, next job.Stage) error {
	if ctx.Err() == nil && isOwnFault(err) {
		return e.stickFor(h, err.Error(), "", next, bobFailed(err))
	}
	return halt(ctx, h, err)
}

// halt is what a step returns for what is not the job's fault, or for being
// cancelled. It changes nothing, so the step is repeated by the next run.
func halt(ctx context.Context, h *job.Handle, err error) error {
	if cause := ctx.Err(); cause != nil && !errors.Is(err, cause) {
		err = errors.Join(cause, err)
	}
	return fmt.Errorf("job %d: %w", h.Job.ID, err)
}

// afterFailure adds to the error of a second attempt, if there is one, what
// went wrong in the first: as text, if the job is not to blame for the second.
func afterFailure(err, first error) error {
	switch {
	case err == nil || first == nil:
		return err
	case isOwnFault(err):
		return errors.Join(first, err)
	default:
		return fmt.Errorf("%w (after %v)", err, first)
	}
}

// withSaveError adds to the error of a step that its outcome could not be
// saved, which is not the job's fault even if the rest is.
func withSaveError(err, saveErr error) error {
	if saveErr != nil && isOwnFault(err) {
		return fmt.Errorf("%w (after %v)", saveErr, err)
	}
	return errors.Join(err, saveErr)
}

// removeFile removes a file that may not exist.
func removeFile(path string) error {
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
