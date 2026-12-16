package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// planAttempts is how many replies Bob may give: the first and one retry.
const planAttempts = 2

// WritePlans has Bob write the plan of every job that waits for one, oldest
// first. A job whose plan cannot be written gets stuck and the next one is
// tried. An error that is not the job's fault stops it, and leaves that job
// in the stage it had.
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
		if err := e.planStep(ctx, j.ID); err != nil {
			return err
		}
	}
	return nil
}

// needsPlan is also true for a job whose plan step was interrupted.
func needsPlan(j job.Job) bool { return j.Stage == job.Queued || j.Stage == job.Planning }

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
	// What loadConfig fetched, which the clone starts from too.
	commit, err := e.Owner.BaseCommit(ctx, cfg.Base)
	if err != nil {
		return giveBack(err)
	}
	dir, err := e.freshClone(ctx, h.Job, cfg)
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

// freshClone replaces the job's clone. Nothing has been built in it yet.
func (e *Engine) freshClone(ctx context.Context, j job.Job, cfg config.Config) (dir string, err error) {
	if err := e.killLeftovers(j.ID); err != nil {
		return "", err
	}
	dir, err = e.clonePath(j.ID)
	if err != nil {
		return "", err
	}
	if err := gitx.RemoveTree(dir); err != nil {
		return "", err
	}
	_, err = e.Owner.Clone(ctx, dir, cfg.Base, j.Branch)
	return dir, err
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
