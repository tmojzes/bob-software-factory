package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
	"github.com/tmojzes/bob-software-factory/internal/job"
	"github.com/tmojzes/bob-software-factory/internal/plan"
	"github.com/tmojzes/bob-software-factory/internal/proc"
)

const (
	// baseGatesDir holds the runs of the gates on the base, beside the job
	// directories: one directory per base commit and gate list, with the
	// outputs of check.Run.
	baseGatesDir = "base-gates"
	// checkoutSuffix names the checkout of a run while its gates run.
	checkoutSuffix = ".checkout"
	// baseBranch is the branch of the program's own that a run checks out.
	baseBranch = "factory/base-gates"
	// resultsFile is what check.Run writes the outcomes to.
	resultsFile = "checks.json"
)

// baseRun is how the gates of the config did on a commit of the base branch.
type baseRun struct {
	Commit string
	// Outcomes has one outcome per gate of the config, in order.
	Outcomes []check.Outcome
}

// States are the gates and whether each is green.
func (r baseRun) States() []plan.GateState {
	states := make([]plan.GateState, len(r.Outcomes))
	for i, o := range r.Outcomes {
		states[i] = plan.GateState{Command: o.Command, Green: o.Passed()}
	}
	return states
}

// red is what the gates that are red printed, or "" if none is.
func (r baseRun) red() string {
	var red []check.Outcome
	for _, o := range r.Outcomes {
		if !o.Passed() {
			red = append(red, o)
		}
	}
	if len(red) == 0 {
		return ""
	}
	return check.Report(red)
}

// baseKey names the run of gates on commit.
func baseKey(commit string, gates []string) string {
	sum := sha256.Sum256([]byte(commit + "\x00" + strings.Join(gates, "\x00")))
	return hex.EncodeToString(sum[:])[:16]
}

// baseGates runs the gates of cfg on a commit of the base branch, in a fresh
// checkout of the program's own, once per commit and gate list: jobs, and
// factory processes, share the run. A gate that fails, times out or cannot
// start is red. Only the outputs are kept.
func (e *Engine) baseGates(ctx context.Context, cfg config.Config, commit string) (run baseRun, err error) {
	key := baseKey(commit, cfg.Gates)
	release, err := e.Store.LockContext(ctx, "base-gates-"+key)
	if err != nil {
		return baseRun{}, err
	}
	defer release()

	root := filepath.Join(e.FactoryRoot(), baseGatesDir)
	dir := filepath.Join(root, key)
	if outcomes, ok, err := cachedRun(dir, cfg.Gates); err != nil || ok {
		return baseRun{Commit: commit, Outcomes: outcomes}, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return baseRun{}, err
	}
	// Whoever ran these gates before was killed: the lock is ours.
	pidFile := filepath.Join(root, key+pidSuffix)
	if err := proc.KillStale(pidFile); err != nil {
		return baseRun{}, err
	}
	checkout := filepath.Join(root, key+checkoutSuffix)
	if err := gitx.RemoveTree(checkout); err != nil {
		return baseRun{}, err
	}
	defer func() { err = errors.Join(err, gitx.RemoveTree(checkout)) }()
	repo, err := e.Owner.NewCheckout(ctx, checkout)
	if err != nil {
		return baseRun{}, err
	}
	if _, err := repo.FetchBase(ctx, e.Owner, cfg.Base); err != nil {
		return baseRun{}, err
	}
	if err := repo.Start(ctx, baseBranch, commit); err != nil {
		return baseRun{}, fmt.Errorf("the base %s cannot be checked out: %w", commit, err)
	}
	e.say("running the gates on the base branch %s at %s", cfg.Base, commit)
	outcomes, err := check.Run(ctx, repo.Dir, cfg.Gates, dir, pidFile, cfg.Limits.StepTimeout)
	if err != nil {
		return baseRun{}, fmt.Errorf("the gates on the base %s: %w", commit, err)
	}
	if err := allRan(outcomes, cfg.Gates); err != nil {
		return baseRun{}, err
	}
	return baseRun{Commit: commit, Outcomes: outcomes}, nil
}

// cachedBaseGates is the run of the gates of cfg on commit, if there is one
// already. It runs nothing.
func (e *Engine) cachedBaseGates(ctx context.Context, cfg config.Config, commit string) (run baseRun, ok bool, err error) {
	key := baseKey(commit, cfg.Gates)
	release, err := e.Store.LockContext(ctx, "base-gates-"+key)
	if err != nil {
		return baseRun{}, false, err
	}
	defer release()
	outcomes, ok, err := cachedRun(filepath.Join(e.FactoryRoot(), baseGatesDir, key), cfg.Gates)
	return baseRun{Commit: commit, Outcomes: outcomes}, ok, err
}

// cachedRun reads a run of gates from dir. It is there only if it is
// complete: one outcome per gate, in order. What an interrupted run left is
// not, and the next run replaces it.
func cachedRun(dir string, gates []string) (outcomes []check.Outcome, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, resultsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if json.Unmarshal(data, &outcomes) != nil || allRan(outcomes, gates) != nil {
		return nil, false, nil
	}
	// Where the logs are now, if the state directory has moved.
	for i := range outcomes {
		outcomes[i].OutputPath = filepath.Join(dir, fmt.Sprintf("%d.log", i+1))
	}
	return outcomes, true, nil
}

// gatesNow is the Gates section of a plan, and the plan template with it,
// for the gates as they are in run.
func gatesNow(run baseRun) (section, tmpl string, err error) {
	section = plan.GatesSection(run.States(), nil)
	tmpl, err = plan.ReplaceGates(plan.Template(), section)
	return section, tmpl, err
}

// reconcileBase brings the Gates section of the job's plan.md up to the gates
// on base, a commit of the base branch. It does so when base is not the commit
// that the section came from (j.GatesBase), or when the gates of cfg are not
// the section's. Then the gates run on base, once per commit and gate list.
// It does so too when the gates have run on base again since, as after
// base-gates/ was deleted, and their states are not the section's. A choice
// is kept for a gate that was red and still is. A gate that is green must
// pass, and a new red gate has no choice yet.
//
// from is the plan that the caller holds the job to. plan.md must be that
// text when it is read, and still be when it is written, since the owner can
// edit it at any time, also while the gates run: else the error is
// errPlanChanged, and plan.md is left as the owner has it.
//
// It writes plan.md when it changed, sets GatesBase, and says on Out what
// changed, one line per gate. It returns the plan as it is on disk, whether
// it wrote it, and the red gates that have no choice: the job may not go on
// while there is one. It neither changes PlanHash nor saves the job: the
// caller saves both at once.
func (e *Engine) reconcileBase(ctx context.Context, h *job.Handle, cfg config.Config, base, from string) (md string, changed bool, unassigned []string, err error) {
	path := e.path(h.Job.ID, planFile)
	if err := samePlan(path, from); err != nil {
		return "", false, nil, err
	}
	md = from
	p, err := plan.Parse(md)
	if err != nil {
		return "", false, nil, err
	}
	var run baseRun
	if h.Job.GatesBase == base && slices.Equal(planGates(p), cfg.Gates) {
		cached, ok, err := e.cachedBaseGates(ctx, cfg, base)
		if err != nil {
			return "", false, nil, err
		}
		if !ok || slices.Equal(planStates(p), cached.States()) {
			return md, false, p.Unassigned, nil
		}
		run = cached
	} else if run, err = e.baseGates(ctx, cfg, base); err != nil {
		return "", false, nil, err
	}
	section, unassigned := plan.Reconcile(p, run.States())
	rewritten, err := plan.ReplaceGates(md, section)
	if err != nil {
		return "", false, nil, err
	}
	if rewritten != md {
		// The run may have taken minutes.
		if err := samePlan(path, from); err != nil {
			return "", false, nil, err
		}
		if err := writeAtomic(path, rewritten); err != nil {
			return "", false, nil, err
		}
		md, changed = rewritten, true
	}
	changes, err := plan.Parse(md)
	if err != nil {
		return "", false, nil, err
	}
	for _, line := range gateChanges(p.Gates, changes.Gates) {
		e.say("job %d: %s", h.Job.ID, line)
	}
	h.Job.GatesBase = base
	return md, changed, unassigned, nil
}

// samePlan is errPlanChanged if the file at path is not the plan md.
func samePlan(path, md string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(data) != md {
		return errPlanChanged
	}
	return nil
}

// planGates are the commands of the plan's gates, in order.
func planGates(p plan.Plan) []string {
	cmds := make([]string, len(p.Gates))
	for i, g := range p.Gates {
		cmds[i] = g.Command
	}
	return cmds
}

// planStates are the plan's gates and whether each is green at the base, as
// the plan says.
func planStates(p plan.Plan) []plan.GateState {
	states := make([]plan.GateState, len(p.Gates))
	for i, g := range p.Gates {
		states[i] = plan.GateState{Command: g.Command, Green: !g.RedAtBase}
	}
	return states
}

// gateChanges say, one line per gate, what is different in the Gates section
// from before to after.
func gateChanges(before, after []plan.Gate) (lines []string) {
	was := map[string]plan.Gate{}
	for _, g := range before {
		was[g.Command] = g
	}
	now := map[string]bool{}
	for _, g := range after {
		now[g.Command] = true
		old, ok := was[g.Command]
		switch {
		case !ok && g.RedAtBase && !g.MustPass && g.Reason == "":
			lines = append(lines, fmt.Sprintf("gate `%s` is new and red on the base: choose %q or %q in plan.md", g.Command, "must pass", "not this task"))
		case !ok && g.RedAtBase:
			lines = append(lines, fmt.Sprintf("gate `%s` is new and red on the base", g.Command))
		case !ok:
			lines = append(lines, fmt.Sprintf("gate `%s` is new and green on the base, so it must pass", g.Command))
		case old.RedAtBase && !g.RedAtBase:
			lines = append(lines, fmt.Sprintf("gate `%s` is green on the base now, so it must pass", g.Command))
		case !old.RedAtBase && g.RedAtBase:
			lines = append(lines, fmt.Sprintf("gate `%s` is red on the base now: choose %q or %q in plan.md", g.Command, "must pass", "not this task"))
		case !g.RedAtBase && !old.MustPass:
			lines = append(lines, fmt.Sprintf("gate `%s` is green on the base, so it must pass", g.Command))
		}
	}
	for _, g := range before {
		if !now[g.Command] {
			lines = append(lines, fmt.Sprintf("gate `%s` is not a gate of the config any more", g.Command))
		}
	}
	return lines
}
