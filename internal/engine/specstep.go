package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/tmojzes/bob-software-factory/internal/bob"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/prompt"
	"github.com/tmojzes/bob-software-factory/internal/spec"
)

// specAttempts is how many replies Bob may give: the first and one retry.
const specAttempts = 2

// WriteSpecs has Bob write the spec of every job that waits for one, oldest
// first. A job whose spec cannot be written gets stuck and the next one is
// tried. An error that is not the job's fault stops it, and leaves that job
// in the stage it had.
func (e *Engine) WriteSpecs(ctx context.Context) error {
	jobs, err := e.Store.List()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if !needsSpec(j) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.specStep(ctx, j.ID); err != nil {
			return err
		}
	}
	return nil
}

// needsSpec is also true for a job whose spec step was interrupted.
func needsSpec(j job.Job) bool { return j.Stage == job.Queued || j.Stage == job.Specing }

func (e *Engine) specStep(ctx context.Context, id int) error {
	h, err := e.acquire(id)
	if errors.Is(err, job.ErrBusy) {
		e.say("job %d: skipped, it is in use by another factory process", id)
		return nil
	}
	if err != nil {
		return err
	}
	defer h.Release()
	if !needsSpec(h.Job) {
		return nil // changed since it was listed
	}
	cfg, err := e.loadConfig(ctx)
	if err != nil {
		return err
	}

	before := h.Job.Stage
	h.Job.Stage = job.Specing
	if err := h.Save(); err != nil {
		return err
	}
	giveBack := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err() // the next WriteSpecs repeats the step
		}
		h.Job.Stage = before
		return fmt.Errorf("job %d: %w", id, errors.Join(err, h.Save()))
	}
	dir, err := e.freshClone(ctx, h.Job, cfg)
	if err != nil {
		return giveBack(err)
	}
	e.say("job %d: writing the spec", id)
	md, parsed, err := e.draftSpec(ctx, h, cfg, dir)
	if err != nil {
		if ctx.Err() == nil && isOwnFault(err) {
			return e.stick(h, err.Error(), job.Queued)
		}
		return giveBack(err)
	}
	return e.saveSpec(h, md, len(parsed.Unanswered))
}

// freshClone replaces the job's clone. Nothing has been built in it yet.
func (e *Engine) freshClone(ctx context.Context, j job.Job, cfg config.Config) (dir string, err error) {
	if err := e.killLeftovers(j.ID); err != nil {
		return "", err
	}
	dir, err = e.clonePath(j.ID)
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	_, err = e.Owner.Clone(ctx, dir, cfg.Base, j.Branch)
	return dir, err
}

// draftSpec asks Bob for the spec, and once more if Bob fails or replies with
// something else.
func (e *Engine) draftSpec(ctx context.Context, h *job.Handle, cfg config.Config, dir string) (string, spec.Spec, error) {
	var failed error
	parseError := ""
	for range specAttempts {
		res, err := e.runBob(ctx, h, bob.Request{
			Dir:      dir,
			Prompt:   prompt.Spec(h.Job.Feature, spec.Template(), h.Job.RejectReason, parseError, cfg.Protected),
			LogPath:  e.path(h.Job.ID, "spec-events.jsonl"),
			PIDFile:  e.path(h.Job.ID, "spec"+pidSuffix),
			ReadOnly: true,
		}, cfg, 1)
		if errors.Is(err, bob.ErrFailed) {
			failed = err
			continue
		}
		if err != nil {
			if failed != nil && isOwnFault(err) {
				err = errors.Join(failed, err)
			} else if failed != nil {
				// As text, so that the job is not blamed for err.
				err = fmt.Errorf("%w (after %v)", err, failed)
			}
			return "", spec.Spec{}, err
		}
		md := spec.Extract(res.Final)
		parsed, err := spec.Parse(md)
		if err == nil {
			return md, parsed, nil
		}
		parseError = err.Error()
		failed = fmt.Errorf("%w: %w", errNoSpec, err)
	}
	return "", spec.Spec{}, failed
}

func (e *Engine) saveSpec(h *job.Handle, md string, questions int) error {
	if err := e.keepRejected(h.Job.ID); err != nil {
		return err
	}
	path := e.path(h.Job.ID, specFile)
	if err := writeAtomic(path, md); err != nil {
		return err
	}
	h.Job.Stage, h.Job.RejectReason = job.SpecReady, ""
	if err := h.Save(); err != nil {
		return err
	}
	if err := e.removeStuckFile(h.Job.ID); err != nil {
		return err
	}
	e.say("job %d: the spec is ready (open questions: %d): %s", h.Job.ID, questions, path)
	return nil
}

// keepRejected moves an earlier spec.md out of the way.
func (e *Engine) keepRejected(id int) error {
	for n := 1; ; n++ {
		kept := e.path(id, fmt.Sprintf("spec.rejected-%d.md", n))
		if _, err := os.Lstat(kept); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		err := os.Rename(e.path(id, specFile), kept)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
}
