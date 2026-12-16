package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// IsRemoteBranch tells whether origin has a branch of that name, as far as
// the repo knows. Origin is not asked. A name that git would not take for a
// branch is none, and so is HEAD, which says which branch is origin's default.
func (o Owner) IsRemoteBranch(ctx context.Context, name string) (bool, error) {
	if err := checkBranch(ctx, name); name == "HEAD" || errors.Is(err, errInvalidBranch) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	res, err := o.repo().run(ctx, "rev-parse", "--verify", "--quiet", remoteRef(name)+"^{commit}")
	switch {
	case err != nil:
		return false, err
	case res.ExitCode == 1:
		return false, nil
	case res.ExitCode != 0:
		return false, o.repo().failure(res, "rev-parse")
	}
	return true, nil
}

// headRef is where Snapshot keeps the commit it writes out.
const headRef = "refs/factory/head"

// ownSettings keeps the user's and the system's git settings out of a command
// of the snapshot. It needs none, and one of them, such as a required filter
// of git-lfs, can fail a checkout. The owner's repo, which it fetches from,
// keeps its own.
var ownSettings = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}

// Snapshot writes the files of the commit at HEAD to dst/files, and returns
// that directory. Their repository is dst/git, so there is no .git among
// them. dst must not exist. Nothing is written to the owner's repository, and
// neither the owner's template, its hooks nor the user's git settings are used.
func (o Owner) Snapshot(ctx context.Context, dst string) (string, error) {
	dst, err := filepath.Abs(dst)
	if err != nil {
		return "", err
	}
	res, err := o.repo().run(ctx, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", errors.New("HEAD has no commit yet: commit the repo's files first")
	}
	head := strings.TrimSpace(res.Stdout)
	from, err := o.commonDir(ctx)
	if err != nil {
		return "", err
	}
	gitDir, files := filepath.Join(dst, "git"), filepath.Join(dst, "files")
	for _, dir := range []string{dst, files} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return "", err
		}
	}
	if _, err := (repo{dir: dst, isRoot: true, env: ownSettings}).output(ctx, "init", "--quiet", "--bare", "--template=", gitDir); err != nil {
		return "", err
	}
	r := repo{dir: files, gitDir: gitDir, env: ownSettings,
		// No hooks: the repository has none, and the owner's are not looked for.
		hooks: filepath.Join(gitDir, "hooks"),
		settings: slices.Concat(trusted, anyCommit,
			[]string{"core.fsmonitor=false", "submodule.recurse=false"}),
	}
	if err := r.fetch(ctx, from, head, headRef); err != nil {
		return "", err
	}
	if _, err := r.output(ctx, "checkout", "--quiet", "--detach", head, "--"); err != nil {
		return "", err
	}
	return files, nil
}
