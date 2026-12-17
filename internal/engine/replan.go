package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

// replan acts on the manager's change of the plan, planMD. A change of the
// Steps alone is made as new steps are, and the job goes on with a new pass,
// whose manager decides with them. Any other change goes to the owner:
// plan.md becomes the manager's plan, and the one before is kept as
// plan.previous.md.
func (e *Engine) replan(ctx context.Context, h *job.Handle, planMD string, r decide.Replan) error {
	j := &h.Job
	reason := cut(strings.TrimSpace(r.Reason), maxStuckReason)
	same, err := plan.SameExceptSteps(planMD, r.Plan)
	if err != nil {
		return e.stick(h, "the manager's plan cannot be compared with the approved one: "+err.Error(), at(job.PhaseNext))
	}
	if !same {
		// A run stopped before the job is saved finds plan.md changed, and
		// sends it to the owner as well: see planChangedWhy.
		if err := writeAtomic(e.path(j.ID, previousPlanFile), planMD); err != nil {
			return halt(ctx, h, err)
		}
		if err := writeAtomic(e.path(j.ID, planFile), r.Plan); err != nil {
			return halt(ctx, h, err)
		}
		return e.toPlanReady(h, ManagerChanged(reason))
	}
	parsed, err := plan.Parse(r.Plan)
	if err != nil {
		return e.stick(h, "the manager's plan cannot be read: "+err.Error(), at(job.PhaseNext))
	}
	md, err := plan.ReplaceSteps(planMD, parsed.Steps)
	if err != nil {
		return e.stick(h, "the manager's new steps cannot be written into the plan: "+err.Error(), at(job.PhaseNext))
	}
	e.say("job %d: the manager changed the plan's steps: %s", j.ID, reason)
	// The decision of this pass is made: the manager decides the work of the
	// next one with the new steps.
	forgetResults(j)
	j.Pass++
	j.Phase = job.PhaseNext
	if err := e.saveWithPlan(ctx, h, md); err != nil {
		return err
	}
	e.say("job %d: pass %d", j.ID, j.Pass)
	return nil
}

// ManagerChanged is why a job whose plan the manager changed goes to the
// owner.
func ManagerChanged(reason string) string {
	return "the manager changed the plan: " + reason
}

// saveWithPlan saves the job, with md as its plan if it is not "". The plan is
// written as plan.md.next, the job is saved with its hash, and then it
// becomes plan.md. A run stopped before the save acts on the decision again,
// and one stopped after it finishes the rename: see finishPlan.
func (e *Engine) saveWithPlan(ctx context.Context, h *job.Handle, md string) error {
	next := e.path(h.Job.ID, planNextFile)
	if md != "" {
		if err := writeAtomic(next, md); err != nil {
			return halt(ctx, h, err)
		}
		h.Job.PlanHash = plan.Hash([]byte(md))
	}
	if err := h.Save(); err != nil {
		return halt(ctx, h, err)
	}
	if md == "" {
		return nil
	}
	if err := os.Rename(next, e.path(h.Job.ID, planFile)); err != nil {
		return halt(ctx, h, err)
	}
	return nil
}

// finishPlan puts in place a plan that a stopped run left as plan.md.next: see
// saveWithPlan. It is the job's if the job was saved with its hash. Otherwise
// the run was stopped before that, and the decision that made it is acted on
// again, so it goes.
func (e *Engine) finishPlan(j job.Job) error {
	next := e.path(j.ID, planNextFile)
	data, err := os.ReadFile(next)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if plan.Hash(data) != j.PlanHash {
		return os.Remove(next)
	}
	return os.Rename(next, e.path(j.ID, planFile))
}

// planChangedWhy is why plan.md is not the plan that was approved. If it is
// the plan of the manager's replan in the job's pass, the run that wrote it
// was stopped before it sent the job to the owner, and the manager's reason
// is why.
func (e *Engine) planChangedWhy(j job.Job) string {
	data, err := os.ReadFile(e.path(j.ID, planFile))
	if err != nil {
		return errPlanChanged.Error()
	}
	raw, ok, err := decide.Last(e.path(j.ID, decisionsFile), j.Pass, kindNext)
	if err != nil || !ok {
		return errPlanChanged.Error()
	}
	var next decide.Next
	if json.Unmarshal(raw, &next) != nil || next.Replan == nil || next.Replan.Plan != string(data) {
		return errPlanChanged.Error()
	}
	return ManagerChanged(cut(strings.TrimSpace(next.Replan.Reason), maxStuckReason))
}
