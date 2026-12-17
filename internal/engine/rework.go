package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// The states of a PR.
const (
	prOpen   = "OPEN"
	prMerged = "MERGED"
	prClosed = "CLOSED"
)

// Rework queues a job that is stuck, ready, or has an open PR, for more work,
// and renews its limits. A run does the work. A stuck job goes on from the
// phase or stage that failed. A ready job, and one with an open PR, start a
// new pass, whose manager is told what the owner said about it. If nothing was
// queued, nothing has changed.
func (e *Engine) Rework(ctx context.Context, id int, note string) error {
	h, err := e.acquire(id)
	if err != nil {
		return err
	}
	defer h.Release()

	j := &h.Job
	// A note that no decision took, from before the job left working.
	if err := e.keepSteer(h); err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	note = strings.TrimSpace(note)
	next, notes := at(job.PhaseNext), []string{note}
	switch j.Stage {
	case job.Stuck:
		next, err = e.reentry(ctx, *j, note)
	case job.PROpen:
		notes, err = e.prNotes(ctx, h, note)
		// The PR is for the current plan, or there is an error.
		j.PROutdated, j.OutdatedComment = false, false
	case job.Ready:
		// The owner sends it back to the manager, with anything they said.
	default:
		return fmt.Errorf("job %d is in stage %s: only a job that is stuck, ready or has an open PR can be reworked", id, j.Stage)
	}
	if err != nil {
		return fmt.Errorf("job %d: %w", id, err)
	}
	// A run goes on with the config there is, so there has to be one.
	if _, err := e.loadConfig(ctx); err != nil {
		return err
	}

	proceed := "factory run"
	if next == job.Queued {
		// There is no approved plan yet that a run could work from.
		proceed = "factory plan"
		j.Stage, j.Next = job.Queued, ""
		if note != "" {
			// With a reason that no plan has answered yet.
			j.RejectReason = strings.TrimSpace(j.RejectReason + "\n\n" + note)
		}
	} else {
		j.Stage, j.Next = job.Rework, next
		j.Notes = append(j.Notes, slices.DeleteFunc(notes, func(note string) bool { return note == "" })...)
		if next == at(job.PhaseNext) {
			// The decision of the pass it got to is made, if it is stuck there.
			j.Pass++
		}
	}
	j.StuckReason = ""
	if !slices.Contains([]job.Stage{at(job.PhaseIntegrity), at(job.PhaseReview), job.Publishing}, next) {
		forgetResults(j)
	}
	renew(j)
	if err := h.Save(); err != nil {
		return err
	}
	if note != "" {
		if err := e.learn(id, "rework", note); err != nil {
			return fmt.Errorf("job %d is queued for rework, but: %w", id, err)
		}
	}
	if err := e.removeStuckFile(id); err != nil {
		return fmt.Errorf("job %d is queued for rework, but: %w", id, err)
	}
	e.say("job %d: queued for rework from %s, `%s` does it", id, where(next), proceed)
	return nil
}

// reentry is where a stuck job goes on from.
func (e *Engine) reentry(ctx context.Context, j job.Job, note string) (job.Stage, error) {
	phase, isPhase := phaseOf(j.Next)
	switch {
	case note != "" && (j.Next == job.Publishing || isPhase && phase != job.PhaseNext && phase != job.PhaseWork):
		return at(job.PhaseNext), nil // the manager reads notes when it decides a pass
	case j.Next != job.Publishing:
		return j.Next, nil
	}
	// What is published is the commit that was checked. If the task branch
	// has another by now, that one is verified first.
	dir, err := e.taskPath(j.ID)
	if err != nil {
		return "", err
	}
	tip, err := (&gitx.Clone{Dir: dir}).Tip(ctx, j.Branch)
	if err != nil {
		return "", err
	}
	if j.CheckedHead == "" || tip != j.CheckedHead {
		return at(job.PhaseVerify), nil
	}
	return job.Publishing, nil
}

// prNotes are what the manager is told about a PR that is to be reworked.
func (e *Engine) prNotes(ctx context.Context, h *job.Handle, note string) ([]string, error) {
	url := h.Job.PRURL
	state, err := e.Forge.State(ctx, e.Owner.Dir, url)
	if err != nil {
		return nil, err
	}
	if state != prOpen {
		return nil, fmt.Errorf("its PR is %s: use `factory status`", strings.ToLower(state))
	}
	current, err := e.planCurrent(ctx, h)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, fmt.Errorf("its plan has changed since it was approved: approve it first, with `factory approve %d`", h.Job.ID)
	}
	feedback, err := e.Forge.Feedback(ctx, e.Owner.Dir, url)
	if err != nil {
		return nil, err
	}
	feedback = strings.TrimSpace(feedback)
	if feedback == "" && note == "" {
		return nil, fmt.Errorf("nothing is said on its PR that is to be fixed: give a note that says what to do, `factory rework %d \"<note>\"`", h.Job.ID)
	}
	return []string{feedback, note}, nil
}
