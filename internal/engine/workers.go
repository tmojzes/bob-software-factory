package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/decide"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/runtime"
)

// workPhase has a worker do each pending piece of the pass, all at once but
// at most limits.workers at a time. Each starts afresh, in a clone of the task
// repository at the task head. A piece whose worker finishes is done, with
// the worker's commit as its Head, or failed, with why. Each piece is saved as
// its worker finishes, so the work of a finished worker is kept if the run is
// stopped. A piece whose worker did not finish stays pending.
//
// A step that fails for what is not the job's fault stops the others, and the
// error is returned once they have stopped.
func (e *Engine) workPhase(ctx context.Context, h *job.Handle, cfg config.Config, approved plan.Plan, planMD string) error {
	j := &h.Job
	// Nothing of an interrupted pass may still be running in a clone that is
	// made again.
	if err := e.killLeftovers(j.ID); err != nil {
		return err
	}
	task, err := e.openTask(ctx, h, cfg)
	if err != nil {
		return err
	}
	var todo []int
	for i, p := range j.Pieces {
		if p.State == pieceTodo {
			todo = append(todo, i)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	passDir := e.Store.PassDir(j.ID, j.Pass)
	if err := os.MkdirAll(passDir, 0o700); err != nil {
		return err
	}
	protected := protectedOf(cfg, approved)
	requests := make([]runtime.Request, len(todo))
	clones := make([]*gitx.Clone, len(todo))
	for n, i := range todo {
		p := j.Pieces[i]
		// What a worker that was stopped did is not kept: its piece starts
		// over. A clone that could not be removed may be there, too.
		dir := e.workerPath(j.ID, p.K)
		if err := e.clearClone(j.ID, dir); err != nil {
			return err
		}
		if clones[n], err = task.LendClone(ctx, dir, pieceBranch(*j, p.K), j.TaskHead); err != nil {
			return err
		}
		if err := removeFile(filepath.Join(passDir, workerFile(p.K, ".md"))); err != nil {
			return err
		}
		agent := runtime.Worker(p.K)
		requests[n] = withinLimits(e.primed(*j, runtime.Request{
			Agent:            agent,
			Model:            cfg.Models.Worker,
			Dir:              dir,
			Prompt:           prompt.Worker(planMD, decide.Piece{Instruction: p.Instruction, Area: p.Area}, j.Notes, protected),
			Protected:        config.WithAlwaysProtected(protected),
			AllowedProtected: namedPaths(approved),
			TranscriptPath:   filepath.Join(passDir, workerFile(p.K, ".jsonl")),
			PIDFile:          e.workerPID(j.ID, p.K),
		}), cfg.Limits)
		requests[n].Bus = e.stepBus(j.ID, agent)
	}
	e.say("job %d: pass %d, %d workers", j.ID, j.Pass, len(todo))

	type answer struct {
		n int
		// ran is false for a worker that was stopped before it began.
		ran bool
		res runtime.Result
		err error
	}
	answers := make(chan answer, len(todo))
	stepCtx, stop := context.WithCancel(ctx)
	defer stop()
	// The workers are steps of the job while they run, so a viewer does not
	// read their transcripts, which they are writing.
	defer e.inStep(j.ID)()
	slots := make(chan struct{}, max(1, cfg.Limits.Workers))
	var running sync.WaitGroup
	for n := range todo {
		running.Go(func() {
			select {
			case slots <- struct{}{}:
			case <-stepCtx.Done():
				answers <- answer{n: n}
				return
			}
			res, err := e.callStep(stepCtx, requests[n])
			<-slots
			answers <- answer{n, true, res, err}
		})
	}
	// Each answer is taken in this goroutine, which owns the handle, as it
	// arrives.
	var halted error
	for range todo {
		a := <-answers
		if !a.ran {
			continue
		}
		// A worker that was stopped did not finish, so its piece stays
		// pending.
		stopped := a.err != nil && stepCtx.Err() != nil
		err := e.workDone(ctx, h, task, clones[a.n], &j.Pieces[todo[a.n]], a.res, a.err, stopped)
		// An error that only says that the run was stopped gives way to one
		// that says more.
		if err != nil && (halted == nil || !beyond(halted, ctx.Err())) {
			halted = err
			stop() // the others end, and their pieces stay pending
		}
	}
	running.Wait()
	if halted == nil {
		return ctx.Err()
	}
	return halted
}

// workerFile is a file of the worker of piece k in the pass's directory.
func workerFile(k int, ext string) string {
	return fmt.Sprintf("worker-%d%s", k, ext)
}

// workDone records what the worker of a piece did: its cost, which is the
// piece's tokens too, and whether its piece is done or failed. A piece whose
// worker was stopped stays pending, and so does one for which there is an
// error, which stops the phase.
func (e *Engine) workDone(ctx context.Context, h *job.Handle, task *gitx.Checkout, clone *gitx.Clone, p *job.Piece, res runtime.Result, stepErr error, stopped bool) error {
	j := &h.Job
	agent := runtime.Worker(p.K)
	// The piece and the job count it in one save.
	used := res.Usage.Total()
	p.Tokens += used
	unsaved := errors.Join(addCost(h, used), e.logStep(*j, agent, res, stepErr))
	if stepErr == nil || res.Final != "" {
		unsaved = errors.Join(unsaved, writeAtomic(filepath.Join(e.Store.PassDir(j.ID, j.Pass), workerFile(p.K, ".md")), res.Final))
	}
	if unsaved != nil {
		return unsaved
	}
	if err := ctx.Err(); err != nil {
		if stepErr != nil {
			return stepErr // it may be more than that
		}
		return err
	}
	switch {
	case stopped:
		// Because another step failed, which says why.
		return nil
	case stepErr != nil && !isOwnFault(stepErr):
		return stepErr
	case stepErr != nil:
		return e.pieceOutcome(h, p, pieceFailed, "", "the worker failed: "+stepErr.Error())
	}
	if reason, ok := stuckReason(res.Final); ok {
		return e.pieceOutcome(h, p, pieceFailed, "", "the worker is stuck: "+reason)
	}
	head, why, err := e.takeWork(ctx, task, clone, pieceBranch(*j, p.K), j.TaskHead)
	if err != nil {
		return err
	}
	if why != "" {
		return e.pieceOutcome(h, p, pieceFailed, "", why)
	}
	return e.pieceOutcome(h, p, pieceDone, head, "")
}

// takeWork fetches the branch of a worker's clone into the task repository.
// It returns the commit, or why that is not work to merge. start is where the
// worker began.
func (e *Engine) takeWork(ctx context.Context, task *gitx.Checkout, clone *gitx.Clone, branch, start string) (head, why string, err error) {
	// What the worker left of the clone is its own doing.
	theirs := func(err error) (string, string, error) {
		if ctx.Err() == nil && errors.Is(err, gitx.ErrClone) {
			return "", "its work cannot be taken: " + err.Error(), nil
		}
		return "", "", err
	}
	head, err = task.FetchJob(ctx, clone, branch)
	if err != nil {
		return theirs(err)
	}
	ahead, err := task.Ahead(ctx, start, head)
	if err != nil {
		return "", "", err
	}
	if ahead == 0 {
		return "", "nothing was committed on " + branch, nil
	}
	left, err := task.Uncommitted(ctx, clone, head)
	if err != nil {
		return theirs(err)
	}
	if len(left) > 0 {
		return "", "the worker left files uncommitted, so nothing of it is merged:\n" + lines(left), nil
	}
	return head, "", nil
}

// clearClone removes what is left at a clone's place. What cannot be removed
// is moved aside, and the owner is told where it is. It is never used again.
// An error is returned only if it cannot be moved either.
func (e *Engine) clearClone(id int, dir string) error {
	rmErr := gitx.RemoveTree(dir)
	if rmErr == nil {
		return nil
	}
	to, err := gitx.SetAside(dir)
	if err != nil {
		return rmErr
	}
	e.warn(id, fmt.Errorf("%s cannot be removed, so it is set aside at %s, and can be removed by hand: %w", dir, to, rmErr))
	return nil
}

// pieceOutcome saves what became of a piece. Once that is final, the
// worker's clone is no longer needed, and it is removed after the save: a
// piece that is done is fetched from it again when it is merged, and one that
// is done again gets a new piece with a clone of its own. The engine runs no
// git in the clone; it only removes it. If it cannot, the owner is told, and
// the job goes on: workPhase removes what is left before it makes a clone
// there, or sets it aside.
func (e *Engine) pieceOutcome(h *job.Handle, p *job.Piece, state, head, why string) error {
	p.State, p.Head, p.Why = state, head, why
	if err := h.Save(); err != nil {
		return err
	}
	if state == pieceTodo || state == pieceDone {
		return nil
	}
	remove := e.removeClone
	if remove == nil {
		remove = gitx.RemoveTree
	}
	if err := remove(e.workerPath(h.Job.ID, p.K)); err != nil {
		e.warn(h.Job.ID, fmt.Errorf("the clone of worker %d cannot be removed: %w", p.K, err))
	}
	return nil
}

// mergePhase merges the work of each piece that is done into the task
// branch, in the order of the pieces, and saves the task head after each.
// A piece whose work conflicts with what was merged before it is not merged:
// the manager decides whether a new piece does it again on the merged head,
// or it is dropped. It may be repeated at any point: what is saved as merged
// is not merged again, a merge that was not saved is made again, and a
// decision that is saved is not asked again.
func (e *Engine) mergePhase(ctx context.Context, h *job.Handle, cfg config.Config) error {
	task, err := e.openTask(ctx, h, cfg)
	if err != nil {
		return err
	}
	// What an interrupted merge left: a merge that was not finished, or one
	// that was made and not saved. The task branch goes back to the task
	// head, so a piece that does not merge on this run leaves nothing.
	if err := task.Undo(ctx, h.Job.TaskHead); err != nil {
		return err
	}
	// A conflict may add a piece, which waits for the next work phase.
	for i := 0; i < len(h.Job.Pieces); i++ {
		if h.Job.Pieces[i].State != pieceDone {
			continue
		}
		if err := e.mergePiece(ctx, h, cfg, task, i); err != nil {
			return err
		}
	}
	return nil
}

// mergePiece merges the work of piece i into the task branch.
func (e *Engine) mergePiece(ctx context.Context, h *job.Handle, cfg config.Config, task *gitx.Checkout, i int) error {
	j := &h.Job
	p := &j.Pieces[i]
	clone := &gitx.Clone{Dir: e.workerPath(j.ID, p.K)}
	got, err := task.FetchJob(ctx, clone, pieceBranch(*j, p.K))
	switch {
	case err != nil && ctx.Err() == nil && errors.Is(err, gitx.ErrClone):
		return e.pieceOutcome(h, p, pieceFailed, "", "its work cannot be taken: "+err.Error())
	case err != nil:
		return err
	case got != p.Head:
		// Nothing of the worker runs any more, but what it started may.
		return e.pieceOutcome(h, p, pieceFailed, "", fmt.Sprintf("its branch moved from %s to %s after the worker finished", p.Head, got))
	}

	// Where the task branch was before this merge, as saved: mergePhase has
	// undone any merge that a stopped run made and did not save.
	before := j.TaskHead
	conflict, err := task.MergeWork(ctx, p.Head, fmt.Sprintf("Merge piece %d of pass %d", p.K, j.Pass))
	if err != nil {
		if ctx.Err() != nil || !errors.Is(err, gitx.ErrClone) {
			return err
		}
		if err := task.Undo(ctx, before); err != nil {
			return err
		}
		return e.pieceOutcome(h, p, pieceFailed, "", "it cannot be merged: "+err.Error())
	}
	if conflict != nil {
		// Ends the merge.
		if err := task.Renew(ctx); err != nil {
			return err
		}
		return e.conflicted(ctx, h, cfg, task, i, *conflict)
	}
	// What a worker committed may not check out as it is, as two paths that
	// differ only in case do not on some file systems.
	dirty, err := task.Dirty(ctx)
	if err != nil {
		return err
	}
	if dirty != "" {
		if err := task.Undo(ctx, before); err != nil {
			return err
		}
		return e.pieceOutcome(h, p, pieceFailed, "", "its files do not check out as they were committed:\n"+lines(strings.Split(dirty, "\n")))
	}
	return e.merged(ctx, h, task, p)
}

// merged saves that a piece is merged, and the task head with it.
func (e *Engine) merged(ctx context.Context, h *job.Handle, task *gitx.Checkout, p *job.Piece) error {
	head, err := task.Head(ctx)
	if err != nil {
		return err
	}
	h.Job.TaskHead = head
	return e.pieceOutcome(h, p, pieceMerged, p.Head, "")
}

// conflicted has the manager decide about piece i, whose work conflicts with
// what was merged before it. It is done again as a new piece, or dropped.
func (e *Engine) conflicted(ctx context.Context, h *job.Handle, cfg config.Config, task *gitx.Checkout, i int, conflict gitx.Conflict) error {
	j := &h.Job
	p := j.Pieces[i]
	summary, err := mergedSummary(ctx, task, *j, p)
	if err != nil {
		return err
	}
	text := prompt.ManagerConflict(prompt.ConflictInput{
		Piece:   decide.Piece{Instruction: p.Instruction, Area: p.Area},
		Paths:   conflict.Paths,
		Summary: summary,
	})
	// A pass may have several conflicts, one for each piece.
	raw, err := e.decide(ctx, h, cfg, fmt.Sprintf("conflict-%d", p.K), "", task.Dir, func() string { return text }, func(final string) (any, error) {
		return decide.ParseConflict(final)
	})
	if err != nil {
		return err
	}
	var decision decide.Conflict
	if err := json.Unmarshal(raw, &decision); err != nil {
		return fmt.Errorf("decision log: conflict of piece %d: %w", p.K, err)
	}
	why := "its work conflicts with the work merged before it"
	if len(conflict.Paths) > 0 {
		why += ", in " + strings.Join(conflict.Paths, ", ")
	}
	if !decision.Redo {
		return e.pieceOutcome(h, &j.Pieces[i], pieceDropped, "", why+"; the manager dropped it")
	}
	k := len(j.Pieces) + 1
	j.Pieces = append(j.Pieces, job.Piece{K: k, Instruction: decision.Instruction, Area: p.Area, State: pieceTodo})
	return e.pieceOutcome(h, &j.Pieces[i], pieceConflict, "", fmt.Sprintf("%s; piece %d does it again on the merged work", why, k))
}

// mergedSummary tells the manager what the work merged before piece p is:
// the pieces of the pass that are merged, and the files that changed since
// p's worker began.
func mergedSummary(ctx context.Context, task *gitx.Checkout, j job.Job, p job.Piece) (string, error) {
	var b strings.Builder
	b.WriteString("Pieces merged before it:\n")
	for _, other := range j.Pieces {
		if other.State == pieceMerged {
			first, _, _ := strings.Cut(strings.TrimSpace(other.Instruction), "\n")
			fmt.Fprintf(&b, "- piece %d: %s\n", other.K, first)
		}
	}
	changed, err := task.ChangedSince(ctx, p.Head)
	if err != nil {
		return "", err
	}
	b.WriteString("\nFiles they changed:\n")
	for _, path := range changed[:min(len(changed), maxChanged)] {
		fmt.Fprintf(&b, "- %s\n", oneLine(path))
	}
	if len(changed) > maxChanged {
		fmt.Fprintf(&b, "- and %d more\n", len(changed)-maxChanged)
	}
	return b.String(), nil
}
