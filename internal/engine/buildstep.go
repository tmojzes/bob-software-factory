package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// The files of a round, in its directory.
const (
	buildLog        = "build.jsonl"
	buildMessage    = "build.md"
	checksDir       = "checks"
	findingsFile    = "findings.md"
	testerLog       = "tester.jsonl"
	checkDigestFile = "check-digest.md"
)

// stuckMark starts the final message of a builder that cannot go on, and
// maxStuckReason is how many characters of what follows are kept.
const (
	stuckMark      = "STUCK:"
	maxStuckReason = 2000
)

// errPlanChanged means plan.md is not the approved one. The caller asks
// planCurrent before each step, so it was edited just now.
var errPlanChanged = errors.New("the plan has changed since it was approved")

// buildStep has the builder implement the plan, or fix what the last round
// found, and moves the job on to its gates. It may be repeated at any point:
// what an interrupted attempt committed is still on the branch, and the
// findings and notes are kept until the builder has finished.
func (e *Engine) buildStep(ctx context.Context, h *job.Handle, cfg config.Config) error {
	clone, err := e.openClone(h.Job.ID)
	if err != nil {
		return e.giveUp(ctx, h, err)
	}
	planMD, approved, err := e.approvedPlan(h.Job)
	if err != nil {
		return halt(ctx, h, err)
	}
	findings, resumed, err := e.startRound(h)
	if err != nil {
		return halt(ctx, h, err)
	}
	e.say("job %d: building, round %d", h.Job.ID, h.Job.Round)

	var failed error
	for {
		// A failed attempt may be what the resume failed at, so a retry starts
		// the conversation afresh.
		resume := resumed && failed == nil
		// begun is the job's own record that the builder may have worked
		// before; resume is strictly whether this attempt replays a transcript.
		text, err := builderPrompt(h.Job, protectedOf(cfg, approved), clone, planMD, findings, h.Job.BuilderBegun, resume)
		if err != nil {
			return e.giveUp(ctx, h, err)
		}
		res, err := e.callBuilder(ctx, h, cfg, clone, text, approved, resume)
		if err == nil {
			return e.built(h, res.Final)
		}
		err = afterFailure(err, failed)
		if failed != nil || ctx.Err() != nil || !errors.Is(err, runtime.ErrFailed) {
			return e.giveUp(ctx, h, err)
		}
		// The attempt ran, so there may be work of it for the retry to find.
		h.Job.BuilderBegun = true
		failed = err
		if clone, err = e.openClone(h.Job.ID); err != nil {
			return e.giveUp(ctx, h, err)
		}
	}
}

// openClone returns the job's task repository as the builder's clone, with
// nothing of an interrupted step running in it. The builder works there until
// the working stage replaces it.
func (e *Engine) openClone(id int) (*gitx.Clone, error) {
	if err := e.killLeftovers(id); err != nil {
		return nil, err
	}
	dir, err := e.taskPath(id)
	if err != nil {
		return nil, err
	}
	clone := &gitx.Clone{Dir: dir}
	return clone, clone.RemoveStaleLocks()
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

// startRound saves which round is being built and returns the findings of
// the one before it, and whether an interrupted attempt left a transcript of
// this round to resume. What else an interrupted build left is removed.
func (e *Engine) startRound(h *job.Handle) (findings string, resumed bool, err error) {
	j := &h.Job
	if j.Round == 0 {
		j.Round = 1
	} else if over, err := e.roundOver(*j); err != nil {
		return "", false, err
	} else if over {
		j.Round++
	}
	dir := e.Store.RoundDir(j.ID, j.Round)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, err
	}
	// Every run of the builder starts by making its transcript. What that
	// tells is saved before the transcript is removed.
	_, err = os.Lstat(filepath.Join(dir, buildLog))
	resumed = err == nil
	begun := resumed || j.Round > 1 || j.BuilderBegun
	j.Stage, j.BuilderBegun = job.Building, begun
	forgetResults(j)
	if err := h.Save(); err != nil {
		return "", false, err
	}
	for _, name := range []string{buildLog + ".stderr", buildMessage} {
		if err := removeFile(filepath.Join(dir, name)); err != nil {
			return "", false, err
		}
	}
	if !resumed {
		// A run that does not resume discards it too, but it must not look
		// like an interrupted attempt if the run never starts.
		if err := removeFile(filepath.Join(dir, buildLog)); err != nil {
			return "", false, err
		}
	}
	data, err := os.ReadFile(filepath.Join(e.Store.RoundDir(j.ID, j.Round-1), findingsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", resumed, nil
	}
	return string(data), resumed, err
}

// roundOver tells whether the job's round got beyond its build. A job that
// is reworked or approved again is still in that round, and what the round
// found must not be overwritten: the next build starts from it.
func (e *Engine) roundOver(j job.Job) (bool, error) {
	for _, name := range []string{findingsFile, checksDir} {
		_, err := os.Lstat(filepath.Join(e.Store.RoundDir(j.ID, j.Round), name))
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// builderPrompt is what the builder is told. protected is what protectedOf
// gives. begun says whether there may be earlier work, and resumed whether it
// continues its earlier task.
func builderPrompt(j job.Job, protected []string, clone *gitx.Clone, planMD, findings string, begun, resumed bool) (string, error) {
	branch, err := clone.Branch()
	if err != nil {
		return "", err
	}
	notes := slices.Clone(j.Notes)
	if branch != j.Branch {
		notes = append(notes, wrongBranch(branch, j.Branch))
	}
	if findings == "" && len(notes) == 0 && !begun {
		return prompt.Build(planMD, protected), nil
	}
	return prompt.Rebuild(planMD, findings, notes, resumed, protected), nil
}

// callBuilder runs the builder in the clone, resuming the transcript of an
// interrupted attempt if resume is set, and records its final message.
func (e *Engine) callBuilder(ctx context.Context, h *job.Handle, cfg config.Config, clone *gitx.Clone, text string, approved plan.Plan, resume bool) (runtime.Result, error) {
	j := &h.Job
	dir := e.Store.RoundDir(j.ID, j.Round)
	res, err := e.runStep(ctx, h, e.primed(h.Job, runtime.Request{
		Agent:            runtime.Builder,
		Model:            cfg.Models.Worker,
		Dir:              clone.Dir,
		Prompt:           text,
		Protected:        config.WithAlwaysProtected(protectedOf(cfg, approved)),
		AllowedProtected: namedPaths(approved),
		TranscriptPath:   filepath.Join(dir, buildLog),
		Resume:           resume,
		PIDFile:          e.path(j.ID, "build"+pidSuffix),
	}), cfg)
	if err == nil {
		err = withSaveError(err, writeAtomic(filepath.Join(dir, buildMessage), res.Final))
	}
	return res, err
}

// protectedOf is what the job may change only where its plan names it: the
// protected paths of the config, and the plan's gate files. Naming a gate
// file does not unlock it. What is always protected is added where it is used.
func protectedOf(cfg config.Config, approved plan.Plan) []string {
	return slices.Concat(cfg.Protected, approved.GateFiles)
}

// namedPaths are the protected paths that the approved plan says the job may
// change, as checkstep reads them.
func namedPaths(s plan.Plan) []string {
	paths := make([]string, len(s.Protected))
	for i, p := range s.Protected {
		paths[i] = p.Path
	}
	return paths
}

// built ends a build that succeeded with the final message.
func (e *Engine) built(h *job.Handle, final string) error {
	if reason, ok := stuckReason(final); ok {
		return e.stick(h, reason, job.Building)
	}
	// Not before the builder has done what they ask for.
	h.Job.Notes = nil
	h.Job.Stage = job.Checking
	return h.Save()
}

// stuckReason returns why the builder cannot go on, if that is what its final
// message says.
func stuckReason(final string) (string, bool) {
	reason, ok := strings.CutPrefix(strings.TrimSpace(final), stuckMark)
	if !ok {
		return "", false
	}
	reason = cut(strings.TrimSpace(reason), maxStuckReason)
	if reason == "" {
		reason = "the builder says it is stuck, but not why"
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

// giveUp ends a step that failed: the job is stuck if that is its own fault,
// and can continue with the builder.
func (e *Engine) giveUp(ctx context.Context, h *job.Handle, err error) error {
	return e.giveUpAt(ctx, h, err, job.Building)
}

// giveUpAt is giveUp for a job that can continue at stage next.
func (e *Engine) giveUpAt(ctx context.Context, h *job.Handle, err error, next job.Stage) error {
	if ctx.Err() == nil && isOwnFault(err) {
		return e.stickFor(h, err.Error(), next, bobFailed(err))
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
