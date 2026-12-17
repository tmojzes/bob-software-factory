package engine

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
)

// outdatedText is the comment on a PR that is not for the current plan.
const outdatedText = "This pull request is outdated: its plan has been changed, and the change is not in here yet. " +
	"Please do not merge it. It will be updated once the changed plan has been approved, built, checked and reviewed."

// Settle brings the jobs that have a PR up to date with it. If it was merged
// or closed, so the job is done or closed, and what it no longer needs is
// removed. A PR that is outdated gets a comment that says so. Jobs in use are
// left alone, and what fails for one job alone, as the forge may, is a warning.
// An error is one of the job store, or ctx's own.
func (e *Engine) Settle(ctx context.Context) error {
	jobs, err := e.Store.List()
	if err != nil {
		return err
	}
	var failed []error
	for _, j := range jobs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failed, err)...)
		}
		switch {
		case j.Stage == job.Done || j.Stage == job.Closed:
			failed = append(failed, e.finishCleanup(ctx, j.ID))
		case j.PRURL != "" && !ended(j):
			failed = append(failed, e.settle(ctx, j.ID))
		}
	}
	return errors.Join(failed...)
}

// ended tells whether the job is in a stage that it goes nowhere from.
func ended(j job.Job) bool {
	return j.Stage == job.Done || j.Stage == job.Closed || j.Stage == job.Dropped
}

func (e *Engine) settle(ctx context.Context, id int) error {
	url := ""
	err := e.ifFree(id, func(h *job.Handle) error {
		if ended(h.Job) {
			return nil
		}
		url = h.Job.PRURL
		return e.noteOutdated(h)
	})
	if err != nil || url == "" {
		return err
	}
	// The job is free while the forge is asked or told something: a run would
	// end if all that is left to do is in use.
	state, err := e.Forge.State(ctx, e.Owner.Dir, url)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		e.warn(id, err)
		return nil
	}
	unsaid := false
	err = e.ifFree(id, func(h *job.Handle) error {
		if ended(h.Job) || h.Job.PRURL != url {
			return nil
		}
		switch state {
		case prMerged:
			return e.end(ctx, h, job.Done, "merged")
		case prClosed:
			return e.end(ctx, h, job.Closed, "closed")
		}
		unsaid = h.Job.PROutdated && !h.Job.OutdatedComment
		return nil
	})
	if err != nil || !unsaid {
		return err
	}
	return e.commentOutdated(ctx, id, url)
}

// ifFree calls do with the job, unless it is in use.
func (e *Engine) ifFree(id int, do func(h *job.Handle) error) error {
	h, err := e.acquire(id)
	if errors.Is(err, job.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer h.Release()
	return do(h)
}

func (e *Engine) warn(id int, err error) {
	e.say("warning: job %d: %v", id, err)
}

// end gives a job its last stage because of what became of its PR, and removes
// what it no longer needs.
func (e *Engine) end(ctx context.Context, h *job.Handle, stage job.Stage, why string) error {
	id := h.Job.ID
	if err := e.prepareCleanup(id); err != nil {
		e.warn(id, fmt.Errorf("its PR was %s, but: %w", why, err))
		return nil
	}
	h.Job.Stage, h.Job.Next, h.Job.StuckReason = stage, "", ""
	if err := h.Save(); err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	e.say("job %d: %s, its PR was %s", id, stage, why)
	e.tidy(ctx, h.Job)
	return nil
}

// tidy is cleanUp after which, if it fails, the next Settle tries again.
func (e *Engine) tidy(ctx context.Context, j job.Job) {
	if err := e.cleanUp(ctx, j); err != nil {
		e.warn(j.ID, fmt.Errorf("not all that it no longer needs is removed: %w", err))
	}
}

// finishCleanup does what is left of a cleanup that was interrupted.
func (e *Engine) finishCleanup(ctx context.Context, id int) error {
	left, err := e.unneeded(id)
	if err != nil {
		e.warn(id, err)
	}
	if len(left) == 0 {
		return nil
	}
	return e.ifFree(id, func(h *job.Handle) error {
		if err := e.prepareCleanup(id); err != nil {
			e.warn(id, err)
			return nil
		}
		e.tidy(ctx, h.Job)
		return nil
	})
}

// outdated tells whether a job has a PR that is not for its current plan. No
// step looks at the plan while the PR is open, so that is done here.
func (e *Engine) outdated(j job.Job) bool {
	if j.Stage != job.PROpen {
		return j.PROutdated
	}
	current, err := e.planApproved(j)
	if err != nil {
		e.warn(j.ID, err)
		return j.PROutdated
	}
	return !current
}

// noteOutdated saves whether the job's PR is outdated.
func (e *Engine) noteOutdated(h *job.Handle) error {
	outdated := e.outdated(h.Job)
	if outdated == h.Job.PROutdated {
		return nil
	}
	h.Job.PROutdated, h.Job.OutdatedComment = outdated, false
	if err := h.Save(); err != nil {
		return fmt.Errorf("job %d: %w", h.Job.ID, err)
	}
	return nil
}

// commentOutdated says on a job's open PR that it is outdated, and saves that
// it did. If the job is in use by then, the next Settle says it again.
func (e *Engine) commentOutdated(ctx context.Context, id int, url string) error {
	if err := e.Forge.Comment(ctx, e.Owner.Dir, url, outdatedText); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.warn(id, err)
		return nil
	}
	return e.ifFree(id, func(h *job.Handle) error {
		if h.Job.PRURL != url || !h.Job.PROutdated {
			return nil
		}
		h.Job.OutdatedComment = true
		if err := h.Save(); err != nil {
			return fmt.Errorf("job %d: %w", id, err)
		}
		return nil
	})
}

// Row is a job in the table of jobs.
type Row struct {
	ID             int
	Feature, Stage string
	// Pass is the job's pass, if it has one, and Phase the phase of a job that
	// is working. Red are the gates that must pass and failed in the last
	// verify of a working job.
	Pass  int
	Phase string
	Red   []string
	Cost  int64
	// NeedsYou is what the owner has to do for it, or "".
	NeedsYou string
	// Replan is why the manager changed the plan, for a job that waits in
	// plan-ready because of it, or "".
	Replan string
	// After is the job that a queued job waits for to be merged, or 0.
	After int
}

// StageText is the row's stage, with the pass and phase of a job that is
// working: "working (pass 2, verify)", and the job that a queued job waits
// for: "queued (after job 3)".
func (r Row) StageText() string {
	if r.After != 0 {
		return fmt.Sprintf("%s (after job %d)", r.Stage, r.After)
	}
	if r.Phase == "" {
		return r.Stage
	}
	return fmt.Sprintf("%s (pass %d, %s)", r.Stage, r.Pass, r.Phase)
}

// Rows returns all jobs by ID, those in use as they were saved last. If what
// it finds out cannot be saved, that is an error, but the rows are there.
func (e *Engine) Rows(ctx context.Context) ([]Row, error) {
	jobs, err := e.Store.List()
	if err != nil {
		return nil, err
	}
	var rows []Row
	var failed []error
	for _, j := range jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if outdated := e.outdated(j); outdated != j.PROutdated {
			j.PROutdated = outdated
			failed = append(failed, e.ifFree(j.ID, func(h *job.Handle) error {
				err := e.noteOutdated(h)
				j = h.Job
				return err
			}))
		}
		row := Row{ID: j.ID, Feature: job.Title(j.Feature), Stage: string(j.Stage), Pass: j.Pass, Cost: j.Cost, NeedsYou: needsYou(j)}
		var needs string
		if row.After, needs = Waits(j, jobs); needs != "" {
			row.NeedsYou = needs
		}
		switch j.Stage {
		case job.Working:
			row.Phase, row.Red = string(j.Phase), e.red(j)
		case job.PlanReady:
			records, _ := decide.Read(e.path(j.ID, decisionsFile))
			row.Replan = decide.LastReplan(records)
		}
		rows = append(rows, row)
	}
	return rows, errors.Join(failed...)
}

// red are the gates that must pass and failed in the last verify of a job's
// passes, or nil if that cannot be told.
func (e *Engine) red(j job.Job) []string {
	data, err := os.ReadFile(e.path(j.ID, planFile))
	if err != nil {
		return nil
	}
	approved, err := plan.Parse(string(data))
	if err != nil {
		return nil
	}
	// The verify of this pass, if it has run.
	j.Pass++
	last, err := e.lastVerified(j, approved)
	if err != nil {
		return nil
	}
	return last.red()
}

func needsYou(j job.Job) string {
	switch {
	case j.PROutdated && (j.Stage == job.PlanReady || j.Stage == job.PROpen):
		return "approve plan (PR outdated)"
	case j.Stage == job.PlanReady:
		return "approve plan"
	case j.Stage == job.Ready:
		return "open the PR (yours)"
	case j.Stage == job.PROpen:
		return "review PR"
	case j.Stage == job.Stuck:
		return "read " + stuckFile
	}
	return ""
}
