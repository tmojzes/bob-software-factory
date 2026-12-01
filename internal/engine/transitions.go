package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

// Approve approves the spec as it is on disk, and renews the job's rounds and
// cost budget. A stuck job, or one with an open PR, needs a spec that has
// changed since it was approved. What such a job has built so far is kept.
func (e *Engine) Approve(ctx context.Context, id int) error {
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	mustChange := h.Job.Stage == job.Stuck || h.Job.Stage == job.PROpen
	if h.Job.Stage != job.SpecReady && !mustChange {
		return fmt.Errorf("job %d is in stage %s, which has no spec to approve", id, h.Job.Stage)
	}
	if mustChange && h.Job.SpecHash == "" {
		return fmt.Errorf("job %d has a spec that was never approved, so there is nothing to continue: use `factory rework %d`", id, id)
	}
	path := e.path(id, specFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	hash := spec.Hash(data)
	if mustChange && hash == h.Job.SpecHash {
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
	h.Job.RoundsLeft = cfg.Limits.Rounds
	h.Job.CostBudget = h.Job.Cost + cfg.Limits.JobCost
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.removeStuckFile(id); err != nil {
		return fmt.Errorf("job %d is approved, but: %w", id, err)
	}
	e.say("job %d: approved", id)
	return nil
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
	if h.Job.Round > 0 || h.Job.Head != "" || h.Job.BuilderTask != "" || h.Job.PRURL != "" {
		return fmt.Errorf("job %d has been built already: edit %s and use `factory approve %d`, or use `factory drop %d`",
			id, e.path(id, specFile), id, id)
	}
	h.Job.Stage, h.Job.RejectReason, h.Job.SpecHash = job.Queued, why, ""
	if err := h.Save(); err != nil {
		return err
	}
	e.say("job %d: rejected, `factory spec` writes a new spec", id)
	return nil
}

// Drop abandons a job. Its clone is removed, its other files are kept.
func (e *Engine) Drop(ctx context.Context, id int) error {
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	if h.Job.Stage == job.Done {
		return fmt.Errorf("job %d is done", id)
	}
	clone, err := e.clonePath(id)
	if err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	if err := e.killLeftovers(id); err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	// In this order no step can find half a clone. Dropping again finishes
	// what was interrupted.
	h.Job.Stage = job.Dropped
	if err := h.Save(); err != nil {
		return err
	}
	for _, dir := range []string{clone, e.path(id, verifyDir), e.path(id, verifyDir+newSuffix), e.path(id, verifyDir+oldSuffix)} {
		if err := gitx.RemoveTree(dir); err != nil {
			return fmt.Errorf("job %d is dropped, but its clone is not removed: %w", id, err)
		}
	}
	e.say("job %d: dropped", id)
	return nil
}
