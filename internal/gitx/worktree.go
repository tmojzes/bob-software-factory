package gitx

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Find returns the checkout that a directory is in.
func Find(ctx context.Context, dir string) (Owner, error) {
	r := repo{dir: dir}
	// The messages looked for are the English ones.
	r.env = []string{"LC_ALL=C"}
	res, err := r.run(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return Owner{}, err
	}
	if res.ExitCode != 0 {
		for _, outside := range []string{"not a git repository", "must be run in a work tree"} {
			if strings.Contains(res.Stderr, outside) {
				return Owner{}, fmt.Errorf("%s is not in the working tree of a git repository", dir)
			}
		}
		return Owner{}, r.failure(res, "rev-parse")
	}
	return Owner{Dir: strings.TrimSuffix(res.Stdout, "\n")}, nil
}

// LikelyBase is the default branch of origin, if the repo knows it, else the
// branch that is checked out. Origin is not asked.
func (o Owner) LikelyBase(ctx context.Context) (string, error) {
	res, err := o.repo().run(ctx, "symbolic-ref", "--quiet", remoteRef("HEAD"))
	if err != nil {
		return "", err
	}
	if branch, ok := strings.CutPrefix(strings.TrimSpace(res.Stdout), remoteRef("")); ok && res.ExitCode == 0 {
		return branch, nil
	}
	branch, err := o.repo().branch(ctx)
	if err == nil && branch == "" {
		err = errors.New("no branch is checked out, and the default branch of origin is not known: check out the base branch first")
	}
	return branch, err
}

// Status lists what differs from HEAD in the working tree, as `git status
// --porcelain` does. It does not refresh the owner's index.
func (o Owner) Status(ctx context.Context) (string, error) {
	r := o.repo()
	r.env = []string{"GIT_OPTIONAL_LOCKS=0"}
	return r.status(ctx, "normal")
}
