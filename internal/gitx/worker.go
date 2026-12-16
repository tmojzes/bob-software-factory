package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// lending is the environment of git while it makes a clone for a worker. The
// owner's configuration does not matter to what the clone becomes: its
// identity comes from the checkout, which the program set up.
var lending = []string{
	"GIT_DEFAULT_REF_FORMAT=files", // Branch reads HEAD
	"GIT_CONFIG_GLOBAL=" + os.DevNull,
	"GIT_CONFIG_NOSYSTEM=1",
}

// LendClone makes dst a repository for a worker, on a new branch that starts
// at commit, which the checkout must have. The clone shares the checkout's
// objects, so it is made at once and is small. It has no remote, so the worker
// cannot push to the checkout. Nothing is left at dst if it fails.
//
// The worker controls the clone from the moment it is there, so the program
// runs no git in it afterwards. FetchJob takes the worker's work from it.
func (v *Checkout) LendClone(ctx context.Context, dst, branch, commit string) (c *Clone, err error) {
	if err := checkBranch(ctx, branch); err != nil {
		return nil, err
	}
	if err := checkCommit(commit); err != nil {
		return nil, err
	}
	dst, err = filepath.Abs(dst)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(dst); err == nil {
		return nil, fmt.Errorf("clone: %s already exists", dst)
	}
	if has, err := v.Has(ctx, commit); err != nil {
		return nil, err
	} else if !has {
		return nil, fmt.Errorf("clone: the checkout has no commit %s", commit)
	}
	src, err := filepath.Abs(v.Dir)
	if err != nil {
		return nil, err
	}
	// An interrupted attempt must not be mistaken for a clone.
	partial := dst + partialSuffix
	if err := os.RemoveAll(partial); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(partial))
		}
	}()
	if err := os.MkdirAll(partial, 0o700); err != nil {
		return nil, err
	}
	// Nobody but the program has been in it yet. It is empty, so git clones
	// into it.
	fresh := repo{dir: partial, isRoot: true, env: lending}
	// Without a template, which may have hooks, and without a checkout of
	// files, which the one below does.
	if _, err := fresh.output(ctx, "clone", "--quiet", "--shared", "--no-checkout", "--no-hardlinks",
		"--template=", "--", filepath.Join(src, ".git"), "."); err != nil {
		return nil, err
	}
	// The worker would push to it. The clone's branches and the checkout's
	// would also be mistaken for one another.
	if _, err := fresh.output(ctx, "remote", "remove", "origin"); err != nil {
		return nil, err
	}
	if err := fresh.copyIdentityFrom(ctx, v.repo(), "--local"); err != nil {
		return nil, err
	}
	for _, setting := range [][2]string{
		// The owner's setting would have the worker's git start a daemon that
		// runs on after the worker.
		{"core.fsmonitor", "false"},
		// A commit of the worker would start maintenance, which runs on in
		// the background after the worker, when stale locks are removed.
		{"gc.auto", "0"},
		{"maintenance.auto", "false"},
	} {
		if _, err := fresh.output(ctx, "config", "--local", setting[0], setting[1]); err != nil {
			return nil, err
		}
	}
	if _, err := fresh.output(ctx, "checkout", "--quiet", "--no-track", "-B", branch, commit, "--"); err != nil {
		return nil, err
	}
	if err := os.Rename(partial, dst); err != nil {
		return nil, err
	}
	return &Clone{Dir: dst}, nil
}

// Advance moves branch to commit, which the checkout must have and which must
// descend from the branch's tip. It never forces, and makes no branch. If
// branch is the one that is checked out, the files move with it.
func (v *Checkout) Advance(ctx context.Context, branch, commit string) error {
	if err := checkBranch(ctx, branch); err != nil {
		return err
	}
	if err := checkCommit(commit); err != nil {
		return err
	}
	r := v.repo()
	ref := "refs/heads/" + branch
	out, err := r.output(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return fmt.Errorf("advance: no branch %s: %w", branch, err)
	}
	tip := strings.TrimSpace(out)
	if has, err := r.has(ctx, commit); err != nil {
		return err
	} else if !has {
		return fmt.Errorf("advance: the checkout has no commit %s", commit)
	}
	if descends, err := v.ask(ctx, commit, "merge-base", "--is-ancestor", tip, commit); err != nil {
		return err
	} else if !descends {
		return fmt.Errorf("advance: %s does not descend from the tip of %s, %s", commit, branch, tip)
	}
	if current, err := r.branch(ctx); err != nil {
		return err
	} else if current == branch {
		_, err := r.output(ctx, "merge", "--quiet", "--ff-only", "--no-autostash", commit)
		return err
	}
	// The old value makes it fail if something else moved the branch.
	_, err = r.output(ctx, "update-ref", ref, commit, tip)
	return err
}
