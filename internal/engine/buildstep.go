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

	"github.com/tmojzes/bob-software-factory/internal/bob"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

// The files of a round, in its directory.
const (
	buildLog     = "build.jsonl"
	buildMessage = "build.md"
	checksDir    = "checks"
	findingsFile = "findings.md"
)

// stuckMark starts the final message of a builder that cannot go on, and
// maxStuckReason is how many characters of what follows are kept.
const (
	stuckMark      = "STUCK:"
	maxStuckReason = 2000
)

// errSpecChanged means spec.md is not the approved one. The caller asks
// specCurrent before each step, so it was edited just now.
var errSpecChanged = errors.New("the spec has changed since it was approved")

// buildStep has Bob implement the spec, or fix what the last round found, and
// moves the job on to its checks. It may be repeated at any point: what an
// interrupted attempt committed is still on the branch, and the findings and
// notes are kept until Bob has finished.
func (e *Engine) buildStep(ctx context.Context, h *job.Handle, cfg config.Config) error {
	clone, err := e.openClone(h.Job.ID)
	if err != nil {
		return e.giveUp(ctx, h, err)
	}
	specMD, _, err := e.approvedSpec(h.Job)
	if err != nil {
		return halt(ctx, h, err)
	}
	findings, begun, err := e.startRound(h)
	if err != nil {
		return halt(ctx, h, err)
	}
	e.say("job %d: building, round %d", h.Job.ID, h.Job.Round)

	var failed error
	for {
		resume := h.Job.BuilderTask
		if failed != nil || !bob.CurrentFacts().ResumeWorks {
			resume = "" // also when it may be the resuming that failed
		}
		text, err := builderPrompt(h.Job, cfg, clone, specMD, findings, begun || failed != nil, resume != "")
		if err != nil {
			return e.giveUp(ctx, h, err)
		}
		res, err := e.callBuilder(ctx, h, cfg, clone, text, resume)
		if err == nil {
			return e.built(h, res.Final)
		}
		err = afterFailure(err, failed)
		if failed != nil || ctx.Err() != nil || !errors.Is(err, bob.ErrFailed) {
			return e.giveUp(ctx, h, err)
		}
		failed = err
		if clone, err = e.openClone(h.Job.ID); err != nil {
			return e.giveUp(ctx, h, err)
		}
	}
}

// openClone returns the job's clone, with nothing of an interrupted step
// running in it.
func (e *Engine) openClone(id int) (*gitx.Clone, error) {
	if err := e.killLeftovers(id); err != nil {
		return nil, err
	}
	dir, err := e.clonePath(id)
	if err != nil {
		return nil, err
	}
	clone := &gitx.Clone{Dir: dir}
	return clone, clone.RemoveStaleLocks()
}

// approvedSpec returns the spec that was approved, or errSpecChanged.
func (e *Engine) approvedSpec(j job.Job) (string, spec.Spec, error) {
	data, err := os.ReadFile(e.path(j.ID, specFile))
	if err != nil {
		return "", spec.Spec{}, err
	}
	if spec.Hash(data) != j.SpecHash {
		return "", spec.Spec{}, errSpecChanged
	}
	parsed, err := spec.Parse(string(data))
	return string(data), parsed, err
}

// startRound saves which round is being built and returns the findings of
// the one before it, and whether the builder may have worked on the job before.
// What an interrupted build left of this round is removed.
func (e *Engine) startRound(h *job.Handle) (findings string, begun bool, err error) {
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
	// Every run of the builder starts by making its log. What that tells is
	// saved before the log is removed.
	_, err = os.Lstat(filepath.Join(dir, buildLog))
	begun = err == nil || j.Round > 1 || j.BuilderBegun
	j.Stage, j.BuilderBegun = job.Building, begun
	forgetResults(j)
	if err := h.Save(); err != nil {
		return "", false, err
	}
	for _, name := range []string{buildLog, buildLog + ".stderr", buildMessage} {
		if err := removeFile(filepath.Join(dir, name)); err != nil {
			return "", false, err
		}
	}
	data, err := os.ReadFile(filepath.Join(e.Store.RoundDir(j.ID, j.Round-1), findingsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", begun, nil
	}
	return string(data), begun, err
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

// builderPrompt is what the builder is told. begun says whether there may be
// earlier work, and resumed whether it continues its earlier task.
func builderPrompt(j job.Job, cfg config.Config, clone *gitx.Clone, specMD, findings string, begun, resumed bool) (string, error) {
	branch, err := clone.Branch()
	if err != nil {
		return "", err
	}
	notes := slices.Clone(j.Notes)
	if branch != j.Branch {
		notes = append(notes, wrongBranch(branch, j.Branch))
	}
	if findings == "" && len(notes) == 0 && !begun {
		return prompt.Build(specMD, cfg.Protected), nil
	}
	return prompt.Rebuild(specMD, findings, notes, resumed, cfg.Protected), nil
}

// callBuilder runs Bob in the clone, in a new task if resume is empty, and
// records the task, its cost and its final message, also if it failed. After
// a run that ended without a result, what the task has spent is not known, so
// it is not resumed again: the next run starts a new one.
func (e *Engine) callBuilder(ctx context.Context, h *job.Handle, cfg config.Config, clone *gitx.Clone, text, resume string) (bob.Result, error) {
	j := &h.Job
	prior := 0.0
	if resume != "" {
		prior = j.BuilderCost
	}
	j.BuilderTask, j.BuilderCost = "", 0
	if err := h.Save(); err != nil {
		return bob.Result{}, err
	}
	dir := e.Store.RoundDir(j.ID, j.Round)
	res, err := e.runBob(ctx, h, bob.Request{
		Dir:       clone.Dir,
		Prompt:    text,
		Resume:    resume,
		PriorCost: prior,
		LogPath:   filepath.Join(dir, buildLog),
		PIDFile:   e.path(j.ID, "build"+pidSuffix),
	}, cfg, 1)
	if res.TaskID != "" {
		j.BuilderTask = res.TaskID
		j.BuilderCost = prior + res.Cost
		err = withSaveError(err, h.Save())
	}
	if res.TaskID != "" || err == nil {
		err = withSaveError(err, writeAtomic(filepath.Join(dir, buildMessage), res.Final))
	}
	return res, err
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

// forgetResults makes earlier checks and reviews of the job stop counting.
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
