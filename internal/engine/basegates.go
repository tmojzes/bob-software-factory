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
	"strings"

	"github.com/tmojzes/bob-software-factory/internal/check"
	"github.com/tmojzes/bob-software-factory/internal/config"
	"github.com/tmojzes/bob-software-factory/internal/gitx"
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
	release, err := e.Store.Lock("base-gates-" + key)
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
