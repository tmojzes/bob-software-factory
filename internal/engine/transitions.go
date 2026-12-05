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
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

// Approve approves the spec as it is on disk, and renews the job's rounds and
// cost budget. A stuck job, or one with an open PR, needs a spec that has
// changed since it was approved. What such a job has built so far is kept. So
// does an approved job that no run has started yet.
func (e *Engine) Approve(ctx context.Context, id int) error {
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	waits := h.Job.Stage == job.Approved
	mustChange := waits || h.Job.Stage == job.Stuck || h.Job.Stage == job.PROpen
	if h.Job.Stage != job.SpecReady && !mustChange {
		return fmt.Errorf("job %d is in stage %s, which has no spec to approve", id, h.Job.Stage)
	}
	if mustChange && !waits && h.Job.SpecHash == "" {
		return fmt.Errorf("job %d has a spec that was never approved, so there is nothing to continue: use `factory rework %d`", id, id)
	}
	path := e.path(id, specFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	hash := spec.Hash(data)
	switch {
	case waits && hash == h.Job.SpecHash:
		return fmt.Errorf("job %d is already approved, in stage %s, and its spec has not changed since: `factory run` takes it", id, h.Job.Stage)
	case mustChange && hash == h.Job.SpecHash:
		return fmt.Errorf("job %d is in stage %s and its spec has not changed: edit %s first, or use `factory rework %d`", id, h.Job.Stage, path, id)
	}
	parsed, err := spec.Parse(string(data))
	if err == nil {
		err = parsed.Approvable()
	}
	if err != nil {
		return fmt.Errorf("job %d: %s: %w", id, path, err)
	}
	cfg, err := e.loadConfig(ctx)
	if err != nil {
		return err
	}

	h.Job.Stage, h.Job.SpecHash = job.Approved, hash
	h.Job.StuckReason, h.Job.Next = "", ""
	forgetResults(&h.Job)
	h.Job.PROutdated = h.Job.PROutdated || h.Job.PRURL != ""
	renew(&h.Job, cfg.Limits)
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.removeStuckFile(id); err != nil {
		return fmt.Errorf("job %d is approved, but: %w", id, err)
	}
	e.say("job %d: approved", id)
	return nil
}

// renew lets a job that the owner sends on use up its limits anew.
func renew(j *job.Job, limits config.Limits) {
	j.RoundsLeft, j.CostBudget, j.BaseReturns = limits.Rounds, j.Cost+limits.JobTokens, 0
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
	case errors.Is(err, errSpecChanged):
		// The spec is not the approved one any more: it goes back to the
		// owner, as it does in a run, so that `factory approve` is next.
		return e.toSpecReady(h)
	case err != nil && j.Stage == job.Publishing:
		// The step changed nothing, so try again from where it was.
		j.Stage = job.Ready
		return errors.Join(err, h.Save())
	}
	return err
}

// Reject sends a spec back to be written again, with the reason why.
func (e *Engine) Reject(ctx context.Context, id int, why string) error {
	if strings.TrimSpace(why) == "" {
		return errors.New("say why the spec is rejected: the next one is written from that")
	}
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	if h.Job.Stage != job.SpecReady {
		return fmt.Errorf("job %d is in stage %s, which has no spec to reject", id, h.Job.Stage)
	}
	// The spec step replaces the clone, and with it what has been built.
	if h.Job.Round > 0 || h.Job.Head != "" || h.Job.PRURL != "" {
		return fmt.Errorf("job %d has been built already: edit %s and use `factory approve %d`, or use `factory drop %d`",
			id, e.path(id, specFile), id, id)
	}
	h.Job.Stage, h.Job.RejectReason, h.Job.SpecHash = job.Queued, why, ""
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.learn(id, "reject", strings.TrimSpace(why)); err != nil {
		return fmt.Errorf("job %d is rejected, but: %w", id, err)
	}
	e.say("job %d: rejected, `factory spec` writes a new spec", id)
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
	if _, err := e.clonePath(id); err != nil {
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
// clone, its verify directory, what is made beside that, and stuck.md. All
// else in the job's directory is kept.
func (e *Engine) unneeded(id int) ([]string, error) {
	entries, err := os.ReadDir(e.Store.Dir(id))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		switch name := entry.Name(); {
		case name == cloneDir, name == verifyDir, name == stuckFile, strings.HasPrefix(name, verifyDir+"."):
			names = append(names, name)
		}
	}
	return names, nil
}
