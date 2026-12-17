package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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
//
// lookPause is how often a run that has room for another job looks for one
// while the steps of others are running.
var (
	busyWait  = 5 * time.Second
	busyPause = 100 * time.Millisecond
	lookPause = time.Second
)

// runnable are the stages that a run works on.
var runnable = []job.Stage{job.Approved, job.Rework, job.Working, job.Publishing}

// run is what a run remembers. Only schedule's goroutine uses it, apart from
// base, which does not change, and unproven.
type run struct {
	*Engine
	base string
	// busy are the jobs that were said to be in use.
	busy map[int]bool
	// failed are the jobs that got stuck last, if that is because Bob failed.
	failed []int

	// mu guards unproven, which the steps of several jobs use at once.
	mu sync.Mutex
	// unproven are the jobs that were sent back to their gates for want of
	// proof.
	unproven map[int]bool
}

// Run works on all jobs that are approved or begun, the oldest first and
// limits.tasks at once, until there is none left that it can work on. The
// limit is the one there is when the run starts. A job that gets stuck does
// not stop the run, nor does one that cannot be proven after its gates once
// more. The error is ErrHalted if something else does, ctx's own if ctx is
// done, and job.ErrRunLocked if there is another run. Whatever it is, no step
// is running any more when Run returns, and the jobs whose steps were stopped
// are where they were.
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return halted(err)
	}
	r.base = cfg.Base
	return r.schedule(ctx, cfg.Limits.Tasks)
}

// stepEnd is how a step of a job ended.
type stepEnd struct {
	// job is the job as the step left it.
	job job.Job
	// err is one to halt for.
	err error
}

// schedule does the run's work in slots steps at once, each of another job and
// in a goroutine of its own. A slot is for one step: when that ends, the oldest
// free job is next. Everything that is decided about the run is decided here,
// in one goroutine, as the steps end. The first error stops the other steps,
// and schedule returns once all of them have ended.
func (r *run) schedule(ctx context.Context, slots int) error {
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	results := make(chan stepEnd)
	// stepping are the jobs that have a step running.
	stepping := map[int]bool{}
	var failed []error
	fail := func(err error) {
		// A step that only stopped because it was told to has no error.
		if beyond(err, runCtx.Err()) {
			failed = append(failed, err)
		}
		stop()
	}
	waited, pause := time.Duration(0), busyPause
	for {
		busy := false
		for runCtx.Err() == nil && len(stepping) < slots {
			h, inUse, err := r.next(stepping)
			if err != nil {
				fail(err)
				break
			}
			if h == nil {
				busy = inUse
				break
			}
			waited, pause = 0, busyPause
			stepping[h.Job.ID] = true
			go func() {
				err := r.work(runCtx, h)
				h.Release()
				results <- stepEnd{h.Job, err}
			}()
		}

		var stopped <-chan struct{}
		var again <-chan time.Time
		switch {
		case runCtx.Err() != nil:
			if len(stepping) == 0 {
				return r.over(ctx, failed)
			}
		case len(stepping) > 0:
			stopped = runCtx.Done()
			if len(stepping) < slots {
				// A job may be approved, or no longer in use, by then.
				again = time.After(lookPause)
			}
		case !busy || waited >= busyWait:
			return nil
		default:
			// A job may be in use only for a moment, as by `factory status`.
			stopped = runCtx.Done()
			pause = min(pause, busyWait-waited)
			again = time.After(pause)
			waited, pause = waited+pause, pause*2
		}
		select {
		case e := <-results:
			delete(stepping, e.job.ID)
			if e.err == nil {
				e.err = r.breaker(e.job)
			}
			if e.err != nil {
				fail(e.err)
			}
		case <-again:
		case <-stopped:
		}
	}
}

// over is what schedule returns for a run that was stopped, by ctx or by the
// first of the errors. The errors that it does not return are said on Out, so
// that none is lost.
func (r *run) over(ctx context.Context, failed []error) error {
	// Asked once: ctx may be done at any moment.
	err := ctx.Err()
	if err == nil {
		err, failed = halted(failed[0]), failed[1:]
	}
	for _, other := range failed {
		r.say("this went wrong, too: %v", other)
	}
	return err
}

// beyond tells whether err says anything but that the run was stopped, for
// which cause is the context's error, or nil if it was not stopped.
func beyond(err, cause error) bool {
	if err == nil || err == cause {
		return false
	}
	var within []error
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		within = []error{e.Unwrap()}
	case interface{ Unwrap() []error }:
		within = e.Unwrap()
	}
	within = slices.DeleteFunc(slices.Clone(within), func(err error) bool { return err == nil })
	return len(within) == 0 || slices.ContainsFunc(within, func(err error) bool { return beyond(err, cause) })
}

// halted is what Run returns for an error that no job is to blame for.
func halted(err error) error {
	todo := "fix that"
	if errors.Is(err, runtime.ErrUnavailable) {
		todo = "check BOB_API_KEY, the credit for the gateway and the network"
	}
	return fmt.Errorf("%w: %w\n%s, then use `factory run` again", ErrHalted, err, todo)
}

// next returns the oldest job that there is something to do for, or nil, and
// whether one was left out because it is in use. Such jobs are tried again
// after the next step of another. The jobs in stepping, which have a step of
// this run running, are left out, and are not in use by another.
func (r *run) next(stepping map[int]bool) (h *job.Handle, busy bool, err error) {
	jobs, err := r.Store.List()
	if err != nil {
		return nil, false, err
	}
	for _, j := range jobs {
		if stepping[j.ID] || !slices.Contains(runnable, j.Stage) {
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

// work does one step of a job. An error is one to halt for. The steps of
// several jobs run at once.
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
	case errors.Is(err, errUnproven) && r.firstUnproven(j.ID):
		// Once, so that a proof that cannot be had does not cost any more.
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
	return nil
}

// firstUnproven tells whether a job is without proof for the first time in
// the run, and remembers that it was.
func (r *run) firstUnproven(id int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	first := !r.unproven[id]
	r.unproven[id] = true
	return first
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
// failed: then it may not be the jobs. It is told of each step that ended, in
// the order in which they did, so that is what in a row means.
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
