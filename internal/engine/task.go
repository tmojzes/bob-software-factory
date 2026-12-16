package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
)

// The states of a piece. A pending piece waits for its worker, and a done one
// for its merge. The others are final: merged, failed (the worker's work is
// not taken), conflict (a new piece does it again) and dropped.
const (
	pieceTodo     = "pending"
	pieceDone     = "done"
	pieceFailed   = "failed"
	pieceMerged   = "merged"
	pieceConflict = "conflict"
	pieceDropped  = "dropped"
)

// What gitx makes beside the task repository: the task repository while it is
// being made, and an index for a worker's files.
const (
	taskPartial = ".partial"
	taskIndex   = ".index"
)

// taskRepo returns the job's task repository. If there is none, it is made,
// on the job's branch at the base branch as the owner's repository last
// fetched it. It is made once and never made again: the workers' clones share
// its objects.
func (e *Engine) taskRepo(ctx context.Context, j job.Job, cfg config.Config) (*gitx.Checkout, error) {
	dir, err := e.taskPath(j.ID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(dir); err == nil {
		return &gitx.Checkout{Dir: dir}, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// It is made beside, so that an interrupted attempt is not taken for it.
	partial := dir + taskPartial
	if err := gitx.RemoveTree(partial); err != nil {
		return nil, err
	}
	if err := e.makeTask(ctx, j, cfg, partial); err != nil {
		return nil, errors.Join(err, gitx.RemoveTree(partial))
	}
	if err := os.Rename(partial, dir); err != nil {
		return nil, err
	}
	return &gitx.Checkout{Dir: dir}, nil
}

// makeTask makes a task repository at dir.
func (e *Engine) makeTask(ctx context.Context, j job.Job, cfg config.Config, dir string) error {
	task, err := e.Owner.NewCheckout(ctx, dir)
	if err != nil {
		return err
	}
	base, err := task.FetchBase(ctx, e.Owner, cfg.Base)
	if err != nil {
		return err
	}
	return task.Start(ctx, j.Branch, base)
}

// openTask returns the task repository for the work and merge phases, with no
// lock left in it by a git that was killed.
func (e *Engine) openTask(ctx context.Context, h *job.Handle, cfg config.Config) (*gitx.Checkout, error) {
	task, err := e.taskRepo(ctx, h.Job, cfg)
	if err != nil {
		return nil, err
	}
	if err := (&gitx.Clone{Dir: task.Dir}).RemoveStaleLocks(); err != nil {
		return nil, err
	}
	if h.Job.TaskHead == "" {
		head, err := task.Head(ctx)
		if err != nil {
			return nil, err
		}
		h.Job.TaskHead = head
		if err := h.Save(); err != nil {
			return nil, err
		}
	}
	return task, nil
}

// workerPath is the clone of the worker of piece k.
func (e *Engine) workerPath(id, k int) string {
	return filepath.Join(e.path(id, workersDir), strconv.Itoa(k))
}

// pieceBranch is the branch that the worker of piece k works on, in its
// clone.
func pieceBranch(j job.Job, k int) string {
	return fmt.Sprintf("%s-piece-%d", j.Branch, k)
}

// workerPID is the PID file of the worker of piece k. It lies directly in
// the job's directory, where killLeftovers looks.
func (e *Engine) workerPID(id, k int) string {
	return e.path(id, fmt.Sprintf("worker-%d%s", k, pidSuffix))
}
