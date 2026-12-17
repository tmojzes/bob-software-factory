package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

// Approve approves the plan as it is on disk, and renews the job's limits. A
// stuck job, or one with an open PR, needs a plan that has changed since it was
// approved. What such a job has done so far is kept. Every approval starts a
// new pass, so that no decision made for the plan before is used.
func (e *Engine) Approve(ctx context.Context, id int) error {
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	waits := h.Job.Stage == job.Approved
	mustChange := waits || h.Job.Stage == job.Stuck || h.Job.Stage == job.PROpen
	if h.Job.Stage != job.PlanReady && !mustChange {
		return fmt.Errorf("job %d is in stage %s, which has no plan to approve", id, h.Job.Stage)
	}
	if mustChange && !waits && h.Job.PlanHash == "" {
		return fmt.Errorf("job %d has a plan that was never approved, so there is nothing to continue: use `factory rework %d`", id, id)
	}
	path := e.path(id, planFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	hash := plan.Hash(data)
	switch {
	case waits && hash == h.Job.PlanHash:
		return fmt.Errorf("job %d is already approved, in stage %s, and its plan has not changed since: `factory run` takes it", id, h.Job.Stage)
	case mustChange && hash == h.Job.PlanHash:
		return fmt.Errorf("job %d is in stage %s and its plan has not changed: edit %s first, or use `factory rework %d`", id, h.Job.Stage, path, id)
	}
	cfg, err := e.loadConfig(ctx)
	if err != nil {
		return err
	}
	// The gates are as they are on the base now, which may not be as they were.
	base, err := e.Owner.BaseCommit(ctx, cfg.Base)
	if err != nil {
		return err
	}
	// The plan is held to this run of the gates on the base. Run them again if
	// base-gates/ has lost it: reconcileBase then holds plan.md to it too.
	if _, err := e.baseGates(ctx, cfg, base); err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	// The hash below is of the plan as reconciled, changed or not.
	md, changed, unassigned, err := e.reconcileBase(ctx, h, cfg, base, string(data))
	if errors.Is(err, errPlanChanged) {
		return fmt.Errorf("job %d: %s changed while it was being approved: run `factory approve %d` again", id, path, id)
	}
	if err == nil && changed {
		err = writeAtomic(path, md)
	}
	if err != nil {
		return fmt.Errorf("job %d: %s: %w", id, path, err)
	}
	if err := e.approvable(ctx, cfg, base, md, unassigned); err != nil {
		// plan.md is for the gates on base now, and so is the job.
		return errors.Join(fmt.Errorf("job %d: %s: %w", id, path, err), h.Save())
	}
	hash = plan.Hash([]byte(md))

	// A pass whose decision may have been made for another plan is over. That
	// holds for an approved job too: a run that halted may have saved one.
	h.Job.Pass++
	h.Job.Stage, h.Job.Phase, h.Job.PlanHash = job.Approved, job.PhaseNext, hash
	h.Job.StuckReason, h.Job.Next = "", ""
	forgetResults(&h.Job)
	h.Job.PROutdated = h.Job.PROutdated || h.Job.PRURL != ""
	renew(&h.Job)
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.removeStuckFile(id); err != nil {
		return fmt.Errorf("job %d is approved, but: %w", id, err)
	}
	e.say("job %d: approved", id)
	return nil
}

// approvable reports why the plan md, which Approve has just brought up to the
// base, is not ready to approve. A gate that has no choice comes first, as
// plan.md now has it for the owner to fill in.
func (e *Engine) approvable(ctx context.Context, cfg config.Config, base, md string, unassigned []string) error {
	parsed, err := plan.Parse(md)
	if err != nil {
		return err
	}
	if len(unassigned) > 0 {
		return fmt.Errorf("%w: write %q or %q for each", parsed.Approvable(), "must pass", "not this task: reason")
	}
	// Cached by now: Approve ran the gates there.
	run, err := e.baseGates(ctx, cfg, base)
	if err != nil {
		return err
	}
	if err := parsed.CheckGates(run.States()); err != nil {
		return err
	}
	return parsed.Approvable()
}

// renew lets a job that the owner sends on use up its limits anew: passes
// without progress count from now on.
func renew(j *job.Job) {
	j.Progress, j.Unknown, j.BaseReturns = nil, 0, 0
}

// Publish opens the PR of a job that is ready. It runs the same step that
// publishing does in a run, which reads the job as one in Publishing: the job
// takes that stage for the step and is ready again if the step got nowhere.
func (e *Engine) Publish(ctx context.Context, id int) error {
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	j := &h.Job
	if j.Stage != job.Ready {
		return fmt.Errorf("job %d is in stage %s: only a job that is ready can be published", id, j.Stage)
	}
	cfg, err := e.loadConfig(ctx)
	if err != nil {
		return err
	}
	j.Stage = job.Publishing
	err = e.publishStep(ctx, h, cfg)
	switch {
	case errors.Is(err, errPlanChanged):
		// The plan is not the approved one any more: it goes back to the
		// owner, as it does in a run, so that `factory approve` is next.
		return e.toPlanReady(h, errPlanChanged.Error())
	case err != nil && j.Stage == job.Publishing:
		// The step changed nothing, so try again from where it was.
		j.Stage = job.Ready
		return errors.Join(err, h.Save())
	}
	return err
}

// Reject sends a plan back to be written again, with the reason why.
func (e *Engine) Reject(ctx context.Context, id int, why string) error {
	if strings.TrimSpace(why) == "" {
		return errors.New("say why the plan is rejected: the next one is written from that")
	}
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	if h.Job.Stage != job.PlanReady {
		return fmt.Errorf("job %d is in stage %s, which has no plan to reject", id, h.Job.Stage)
	}
	// The work done so far is for the plan that was approved.
	if h.Job.TaskHead != "" || h.Job.Head != "" || h.Job.PRURL != "" {
		return fmt.Errorf("job %d has been worked on already: edit %s and use `factory approve %d`, or use `factory drop %d`",
			id, e.path(id, planFile), id, id)
	}
	h.Job.Stage, h.Job.RejectReason, h.Job.PlanHash = job.Queued, why, ""
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.learn(id, "reject", strings.TrimSpace(why)); err != nil {
		return fmt.Errorf("job %d is rejected, but: %w", id, err)
	}
	e.say("job %d: rejected, `factory plan` writes a new plan", id)
	return nil
}

// Drop abandons a job. Its clone is removed, its records are kept.
func (e *Engine) Drop(ctx context.Context, id int) error {
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	if h.Job.Stage == job.Done {
		return fmt.Errorf("job %d is done", id)
	}
	if err := e.prepareCleanup(id); err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	// In this order no step can find half a clone. Dropping again finishes
	// what was interrupted.
	h.Job.Stage = job.Dropped
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.cleanUp(ctx, h.Job); err != nil {
		return fmt.Errorf("job %d is dropped, but not all that it no longer needs is removed: %w", id, err)
	}
	e.say("job %d: dropped", id)
	return nil
}

// prepareCleanup comes before a job gets its last stage, so that nothing of it
// is left running then, and it is known that cleanUp removes only what is the
// job's.
func (e *Engine) prepareCleanup(id int) error {
	if _, err := e.taskPath(id); err != nil {
		return err
	}
	return e.killLeftovers(id)
}

// cleanUp removes what a job in its last stage no longer needs, also what the
// owner's repo keeps of its branch. It may be repeated: if that cannot be
// removed, the rest is kept, so that it is tried again.
func (e *Engine) cleanUp(ctx context.Context, j job.Job) error {
	id := j.ID
	names, err := e.unneeded(id)
	if err != nil {
		return err
	}
	if j.Branch != "" {
		if err := e.Owner.Forget(ctx, j.Branch, e.path(id, verifyDir)); err != nil {
			return err
		}
	}
	var failed []error
	for _, name := range names {
		failed = append(failed, gitx.RemoveTree(e.path(id, name)))
	}
	return errors.Join(failed...)
}

// unneeded is what is there that a job in its last stage no longer needs: its
// task repository, the workers' clones, its verify directory, what is made
// beside those, and stuck.md. All else in the job's directory is kept.
func (e *Engine) unneeded(id int) ([]string, error) {
	entries, err := os.ReadDir(e.Store.Dir(id))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		switch name := entry.Name(); {
		case name == taskDir, name == taskDir+taskPartial, name == taskDir+taskIndex, name == workersDir,
			name == verifyDir, name == stuckFile, strings.HasPrefix(name, verifyDir+"."):
			names = append(names, name)
		}
	}
	return names, nil
}
