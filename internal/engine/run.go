package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// ErrHalted means the run has ended before its time, for a reason that would
// hit other jobs, too.
var ErrHalted = errors.New("the run has halted")

// maxBobFailures is how many jobs in a row may get stuck because Bob failed.
const maxBobFailures = 2

// busyWait is how long a run waits for jobs in use, when there is nothing else
// left, before it ends without them. It looks again after busyPause, then
// after twice as long each time.
var (
	busyWait  = 5 * time.Second
	busyPause = 100 * time.Millisecond
)

// runnable are the stages that a run works on.
var runnable = []job.Stage{job.Approved, job.Rework, job.Working, job.Publishing}

// run is what a run remembers.
type run struct {
	*Engine
	base string
	// busy are the jobs that were said to be in use.
	busy map[int]bool
	// unproven are the jobs that were sent back to their gates for want of
	// proof.
	unproven map[int]bool
	// failed are the jobs that got stuck last, if that is because Bob failed.
	failed []int
}

// Run works on all jobs that are approved or begun, the oldest first, until
// there is none left that it can work on. A job that gets stuck does not stop
// it, nor does one that cannot be proven after its gates once more. The
// error is ErrHalted if something else does, ctx's own if ctx is done, and
// job.ErrRunLocked if there is another run.
//
// While it runs, Steer takes the owner's notes for its working jobs. When it
// ends, however it ends, the notes that no decision took are kept in their
// jobs, and an error in that is joined to its own.
func (e *Engine) Run(ctx context.Context) (err error) {
	release, err := e.Store.LockRun()
	if err != nil {
		return err
	}
	defer release() // keeps the lock from being garbage collected, too
	e.openSteer()
	// After the last job's handle is released, and before the run lock is.
	defer func() {
		if kept := e.closeSteer(); kept != nil {
			err = errors.Join(err, kept)
		}
	}()

	r := run{Engine: e, busy: map[int]bool{}, unproven: map[int]bool{}}
	cfg, err := e.loadConfig(ctx)
	if err != nil {
		return halted(ctx, err)
	}
	r.base = cfg.Base
	waited, pause := time.Duration(0), busyPause
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, busy, err := r.next()
		if err != nil {
			return halted(ctx, err)
		}
		if h == nil {
			// A job may be in use only for a moment, as by `factory status`.
			if !busy || waited >= busyWait {
				return nil
			}
			pause = min(pause, busyWait-waited)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pause):
			}
			waited, pause = waited+pause, pause*2
			continue
		}
		waited, pause = 0, busyPause
		err = r.work(ctx, h)
		h.Release()
		if err != nil {
			return halted(ctx, err)
		}
	}
}

// halted is what Run returns for an error that no job is to blame for.
func halted(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	todo := "fix that"
	if errors.Is(err, runtime.ErrUnavailable) {
		todo = "check BOB_API_KEY, the credit for the gateway and the network"
	}
	return fmt.Errorf("%w: %w\n%s, then use `factory run` again", ErrHalted, err, todo)
}

// next returns the oldest job that there is something to do for, or nil, and
// whether one was left out because it is in use. Such jobs are tried again
// after the next step of another.
func (r *run) next() (h *job.Handle, busy bool, err error) {
	jobs, err := r.Store.List()
	if err != nil {
		return nil, false, err
	}
	for _, j := range jobs {
		if !slices.Contains(runnable, j.Stage) {
			continue
		}
		h, err := r.acquire(j.ID)
		if errors.Is(err, job.ErrBusy) {
			if !r.busy[j.ID] {
				r.say("job %d: skipped for now, it is in use by another factory process", j.ID)
			}
			r.busy[j.ID], busy = true, true
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if slices.Contains(runnable, h.Job.Stage) {
			return h, busy, nil
		}
		h.Release() // changed since it was listed
	}
	return nil, busy, nil
}

// work does one step of a job. An error is one to halt for.
func (r *run) work(ctx context.Context, h *job.Handle) error {
	j := &h.Job
	was := j.Stage
	err := r.advance(ctx, h)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return err
	case errors.Is(err, errPlanChanged):
		// It was edited just now.
		err = r.toPlanReady(h, errPlanChanged.Error())
	case errors.Is(err, errUnproven) && !r.unproven[j.ID]:
		// Once, so that a proof that cannot be had does not cost any more.
		r.unproven[j.ID] = true
		err = r.recheck(h, err.Error())
	case errors.Is(err, errUnproven):
		// It is the job's alone, so the others go on.
		what := strings.TrimPrefix(err.Error(), fmt.Sprintf("job %d: ", j.ID))
		err = r.stick(h, "it went back to its gates in this run already, and still: "+what, at(job.PhaseVerify))
	}
	if j.Stage != job.Working {
		// A note that came too late for a decision is kept, not dropped.
		err = errors.Join(err, r.keepSteer(h))
	}
	if err != nil {
		return err
	}
	if j.Stage != was {
		r.announce(*j)
	}
	return r.breaker(*j)
}

// advance does the next step of a job, if its plan is still the approved one.
func (r *run) advance(ctx context.Context, h *job.Handle) error {
	j := &h.Job
	if err := r.killLeftovers(j.ID); err != nil {
		return halt(ctx, h, err)
	}
	if j.Stage == job.Rework && j.Next == job.Queued {
		// Its plan was never approved.
		return r.reenter(h)
	}
	if err := r.finishPlan(*j); err != nil {
		return halt(ctx, h, err)
	}
	current, err := r.planCurrent(ctx, h)
	if err != nil {
		return halt(ctx, h, err)
	}
	if !current {
		return r.toPlanReady(h, r.planChangedWhy(*j))
	}
	cfg, err := r.fetchedConfig(ctx, r.base)
	if err != nil {
		return halt(ctx, h, err)
	}
	stage, next, reason := j.Stage, j.Next, j.StuckReason
	if stage == job.Approved || stage == job.Rework {
		if err := r.reenter(h); err != nil || j.Stage == job.Stuck {
			return err
		}
		r.announce(*j)
	}
	err = r.step(ctx, h, cfg)
	if err == nil || ctx.Err() != nil || errors.Is(err, errPlanChanged) || errors.Is(err, errUnproven) ||
		stage != job.Approved && stage != job.Rework {
		return err
	}
	// Nothing has become of it, so it is left as it was.
	j.Stage, j.Next, j.StuckReason = stage, next, reason
	return errors.Join(err, h.Save())
}

// reenter starts the work on a job that is approved or to be reworked: an
// approved job with the manager's decision of its pass, and a reworked one
// where it is to continue.
func (r *run) reenter(h *job.Handle) error {
	j := &h.Job
	next := at(job.PhaseNext)
	if j.Stage == job.Rework {
		next = j.Next
		if _, ok := phaseOf(next); !ok && next != job.Queued && next != job.Publishing {
			return r.stick(h, fmt.Sprintf("it is to continue from %q, which is not possible", next), at(job.PhaseNext))
		}
	}
	if phase, ok := phaseOf(next); ok {
		j.Stage, j.Phase = job.Working, phase
	} else {
		j.Stage = next
	}
	j.Pass = max(j.Pass, 1)
	j.Next, j.StuckReason = "", ""
	if err := h.Save(); err != nil {
		return halt(context.Background(), h, err)
	}
	if err := r.removeStuckFile(j.ID); err != nil {
		return halt(context.Background(), h, err)
	}
	return nil
}

// step does the step of the job's stage.
func (r *run) step(ctx context.Context, h *job.Handle, cfg config.Config) error {
	switch h.Job.Stage {
	case job.Working:
		return r.workingStep(ctx, h, cfg)
	case job.Publishing:
		return r.publishStep(ctx, h, cfg)
	}
	return fmt.Errorf("job %d: stage %s has no step", h.Job.ID, h.Job.Stage)
}

// toPlanReady sends a job back to the owner, whose plan has to be approved
// again for why. What has been checked and reviewed no longer counts, and an
// open PR is outdated.
func (e *Engine) toPlanReady(h *job.Handle, why string) error {
	j := &h.Job
	forgetResults(j)
	j.Stage, j.Next, j.StuckReason = job.PlanReady, "", ""
	j.PROutdated = j.PROutdated || j.PRURL != ""
	if err := h.Save(); err != nil {
		return fmt.Errorf("job %d: %w", j.ID, err)
	}
	if err := e.removeStuckFile(j.ID); err != nil {
		return fmt.Errorf("job %d: %w", j.ID, err)
	}
	e.say("job %d: %s, so it needs `factory approve %d`", j.ID, why, j.ID)
	return nil
}

// announce tells the owner where a job is now.
func (e *Engine) announce(j job.Job) {
	stage := string(j.Stage)
	if j.Stage == job.Working {
		stage += ", " + string(j.Phase)
	}
	e.say("job %d (%s): %s, pass %d, cost %d", j.ID, job.Title(j.Feature), stage, j.Pass, j.Cost)
}

// breaker halts the run if too many jobs in a row got stuck because Bob
// failed: then it may not be the jobs.
func (r *run) breaker(j job.Job) error {
	switch {
	case j.Stage == job.Stuck && j.BobFailed:
		if !slices.Contains(r.failed, j.ID) {
			r.failed = append(r.failed, j.ID)
		}
	case j.Stage == job.Stuck || j.Stage == job.PROpen || j.Stage == job.Ready:
		r.failed = nil
	}
	if len(r.failed) < maxBobFailures {
		return nil
	}
	return fmt.Errorf("Bob failed for jobs %v one after the other, so it may not be because of them. They are stuck, see their stuck.md and use `factory rework` on them. The last reason was: %s", //nolint:staticcheck // Bob is a name
		r.failed, j.StuckReason)
}
