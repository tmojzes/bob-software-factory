package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// planAttempts is how many replies Bob may give: the first and one retry.
const planAttempts = 2

// WritePlans has Bob write the plan of every job that waits for one, oldest
// first. A job whose plan cannot be written gets stuck and the next one is
// tried. A job that waits for another to be merged is left queued. An error
// that is not the job's fault stops it, and leaves that job in the stage it
// had.
func (e *Engine) WritePlans(ctx context.Context) error {
	jobs, err := e.Store.List()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if !needsPlan(j) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if wait, err := e.waitsToPlan(ctx, j); err != nil {
			return err
		} else if wait {
			continue
		}
		if err := e.planStep(ctx, j.ID); err != nil {
			return err
		}
	}
	return nil
}

// needsPlan is also true for a job whose plan step was interrupted.
func needsPlan(j job.Job) bool { return j.Stage == job.Queued || j.Stage == job.Planning }

// waitsToPlan tells whether a queued job still waits for its After job to be
// merged, and says so. That job is brought up to date with its PR first, as
// Settle does, so that a PR merged on the forge counts at once.
func (e *Engine) waitsToPlan(ctx context.Context, j job.Job) (bool, error) {
	if j.Stage != job.Queued || j.After == 0 {
		return false, nil
	}
	other, err := e.Store.Get(j.After)
	if err == nil && other.PRURL != "" && !ended(other) {
		if err := e.settle(ctx, other.ID); err != nil {
			return false, err
		}
		other, err = e.Store.Get(j.After)
	}
	var after *job.Job
	switch {
	case err == nil:
		after = &other
	case !errors.Is(err, job.ErrNotFound):
		return false, err
	}
	wait, never := waits(j, after)
	switch {
	case never != "":
		e.say("job %d: waits for job %d, but %s, so it can never be planned: drop it with `factory drop %d`, or add it again without `--after`", j.ID, j.After, never, j.ID)
	case wait:
		e.say("job %d: waits for job %d to be merged", j.ID, j.After)
	}
	return wait, nil
}

// waits tells whether job j is queued and waits for its After job, which is
// after, or nil if there is none. Only planning waits. never is why j can
// never go on, or "".
func waits(j job.Job, after *job.Job) (wait bool, never string) {
	if j.Stage != job.Queued || j.After == 0 {
		return false, ""
	}
	switch {
	case after == nil:
		return true, fmt.Sprintf("job %d is gone", j.After)
	case after.Stage == job.Done:
		return false, ""
	case after.Stage == job.Dropped || after.Stage == job.Closed:
		return true, fmt.Sprintf("job %d was %s", j.After, after.Stage)
	}
	return true, ""
}

// Waits is the job that j waits for to be merged before it is planned, or 0,
// as jobs say. needs is what the owner has to do, if that job can never be
// merged, or "".
func Waits(j job.Job, jobs []job.Job) (after int, needs string) {
	var other *job.Job
	for i := range jobs {
		if jobs[i].ID == j.After {
			other = &jobs[i]
		}
	}
	wait, never := waits(j, other)
	if !wait {
		return 0, ""
	}
	if never != "" {
		needs = never + ": drop this one, or add it again"
	}
	return j.After, needs
}

func (e *Engine) planStep(ctx context.Context, id int) error {
	h, err := e.acquire(id)
	if errors.Is(err, job.ErrBusy) {
		e.say("job %d: skipped, it is in use by another factory process", id)
		return nil
	}
	if err != nil {
		return err
	}
	defer h.Release()
	if !needsPlan(h.Job) {
		return nil // changed since it was listed
	}
	cfg, err := e.loadConfig(ctx)
	if err != nil {
		return err
	}

	before := h.Job.Stage
	h.Job.Stage = job.Planning
	if err := h.Save(); err != nil {
		return err
	}
	giveBack := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err() // the next WritePlans repeats the step
		}
		h.Job.Stage = before
		return fmt.Errorf("job %d: %w", id, errors.Join(err, h.Save()))
	}
	// What loadConfig fetched, which a new task repository starts from too.
	commit, err := e.Owner.BaseCommit(ctx, cfg.Base)
	if err != nil {
		return giveBack(err)
	}
	dir, err := e.planDir(ctx, h.Job, cfg)
	if err != nil {
		return giveBack(err)
	}
	run, err := e.baseGates(ctx, cfg, commit)
	if err != nil {
		return giveBack(err)
	}
	e.say("job %d: writing the plan", id)
	md, parsed, err := e.draftPlan(ctx, h, cfg, dir, run)
	if err != nil {
		if ctx.Err() == nil && isOwnFault(err) {
			return e.stick(h, err.Error(), job.Queued)
		}
		return giveBack(err)
	}
	h.Job.GatesBase = run.Commit
	return e.savePlan(h, md, len(parsed.Unanswered))
}

// planDir is where the planner reads the repository: the job's task
// repository, which is made if there is none yet. A job that is planned again
// keeps it as it is.
func (e *Engine) planDir(ctx context.Context, j job.Job, cfg config.Config) (string, error) {
	if err := e.killLeftovers(j.ID); err != nil {
		return "", err
	}
	task, err := e.taskRepo(ctx, j, cfg)
	if err != nil {
		return "", err
	}
	return task.Dir, nil
}

// draftPlan asks Bob for the plan, and once more if Bob fails or replies with
// something else. The plan starts from the gates as they are in run, and must
// say so.
func (e *Engine) draftPlan(ctx context.Context, h *job.Handle, cfg config.Config, dir string, run baseRun) (string, plan.Plan, error) {
	gates, tmpl, err := gatesNow(run)
	if err != nil {
		return "", plan.Plan{}, err
	}
	var failed error
	parseError := ""
	for range planAttempts {
		res, err := e.runStep(ctx, h, e.primed(h.Job, runtime.Request{
			Agent:          runtime.Planner,
			Model:          cfg.Models.Manager,
			Dir:            dir,
			Prompt:         prompt.Plan(h.Job.Feature, tmpl, gates, run.red(), h.Job.RejectReason, parseError, cfg.Protected),
			TranscriptPath: e.path(h.Job.ID, "plan-events.jsonl"),
			ReadOnly:       true,
		}), cfg)
		if errors.Is(err, runtime.ErrFailed) {
			failed = err
			continue
		}
		if err != nil {
			return "", plan.Plan{}, afterFailure(err, failed)
		}
		md := plan.Extract(res.Final)
		parsed, err := plan.Parse(md)
		if err == nil {
			err = parsed.CheckGates(run.States())
		}
		if err == nil {
			return md, parsed, nil
		}
		parseError = err.Error()
		failed = fmt.Errorf("%w: %w", errNoPlan, err)
	}
	return "", plan.Plan{}, failed
}

func (e *Engine) savePlan(h *job.Handle, md string, questions int) error {
	if err := e.keepRejected(h.Job.ID); err != nil {
		return err
	}
	path := e.path(h.Job.ID, planFile)
	if err := writeAtomic(path, md); err != nil {
		return err
	}
	h.Job.Stage, h.Job.RejectReason = job.PlanReady, ""
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.removeStuckFile(h.Job.ID); err != nil {
		return err
	}
	e.say("job %d: the plan is ready (open questions: %d): %s", h.Job.ID, questions, path)
	return nil
}

// keepRejected moves an earlier plan.md out of the way.
func (e *Engine) keepRejected(id int) error {
	for n := 1; ; n++ {
		kept := e.path(id, fmt.Sprintf("plan.rejected-%d.md", n))
		if _, err := os.Lstat(kept); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		err := os.Rename(e.path(id, planFile), kept)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
}
