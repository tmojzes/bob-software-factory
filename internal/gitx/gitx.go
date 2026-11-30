// Package gitx does git operations on the owner's repo and on job clones.
// It never changes the owner's working tree, index or branches: in the
// owner's repo it only writes refs/remotes/origin and refs/factory.
package gitx

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// ErrNoFile means the file does not exist on the base branch.
var ErrNoFile = errors.New("no such file")

// gitTimeout bounds each git command, so that one waiting for a passphrase
// or a credential fails.
var gitTimeout = 2 * time.Minute

const (
	// baseRef is where a clone keeps the base branch it was last synced to.
	baseRef = "refs/factory/base"
	// jobRefs is where the owner's repo keeps the branches it pushes.
	jobRefs = "refs/factory/jobs/"

	partialSuffix = ".partial"
)

// Owner is the owner's checkout.
type Owner struct{ Dir string }

// Clone is a job's own repository. It has no remote.
type Clone struct{ Dir string }

// RepoID names the repo in the state directory. It depends only on the
// origin URL as configured, without any user name or password in it.
func (o Owner) RepoID(ctx context.Context) (string, error) {
	url, _, err := o.origin(ctx)
	if err != nil {
		return "", err
	}
	name := strings.TrimRight(url, "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	} else {
		name = name[strings.Index(name, ":")+1:]
	}
	name = unsafeInName.ReplaceAllString(strings.TrimSuffix(name, ".git"), "-")
	hash := sha256.Sum256([]byte(url))
	return fmt.Sprintf("%s-%x", name, hash[:4]), nil
}

var unsafeInName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// OriginHost is the host name in the origin URL as configured.
func (o Owner) OriginHost(ctx context.Context) (string, error) {
	_, host, err := o.origin(ctx)
	if err != nil {
		return "", err
	}
	if host == "" {
		return "", errors.New("the URL of remote origin has no host")
	}
	return host, nil
}

func (o Owner) origin(ctx context.Context) (url, host string, err error) {
	res, err := o.repo().run(ctx, "config", "--get", "remote.origin.url")
	if err != nil {
		return "", "", err
	}
	raw := strings.TrimSuffix(res.Stdout, "\n")
	if res.ExitCode == 1 || (res.ExitCode == 0 && raw == "") {
		return "", "", errors.New("the repo has no remote named origin")
	}
	if res.ExitCode != 0 {
		return "", "", failure(res, "config")
	}
	url, host = splitOrigin(raw)
	return url, host, nil
}

// splitOrigin returns the URL without user name and password, and its host.
// Parsing by hand keeps the URL out of error messages.
func splitOrigin(raw string) (url, host string) {
	if scheme, rest, ok := strings.Cut(raw, "://"); ok {
		authority, path := rest, ""
		if i := strings.Index(rest, "/"); i >= 0 {
			authority, path = rest[:i], rest[i:]
		}
		authority = withoutUser(authority)
		host, _, _ = strings.Cut(authority, ":")
		if v6, _, ok := strings.Cut(authority, "]"); ok {
			host = strings.TrimPrefix(v6, "[")
		}
		return scheme + "://" + authority + path, host
	}
	// [user@]host:path, unless a slash comes first: then it is a local path.
	host, path, ok := strings.Cut(raw, ":")
	if !ok || strings.Contains(host, "/") {
		return raw, ""
	}
	host = withoutUser(host)
	return host + ":" + path, host
}

func withoutUser(authority string) string {
	return authority[strings.LastIndex(authority, "@")+1:]
}

// Reachable checks that origin answers.
func (o Owner) Reachable(ctx context.Context) error {
	_, err := o.repo().output(ctx, "ls-remote", "--quiet", "origin", "HEAD")
	return err
}

// Fetch updates origin/<base>.
func (o Owner) Fetch(ctx context.Context, base string) error {
	if err := checkBranch(ctx, base); err != nil {
		return err
	}
	return o.repo().fetch(ctx, "origin", "refs/heads/"+base, remoteRef(base))
}

// Show returns a file from origin/<base>, or ErrNoFile if it has none. path
// is relative to the root of the repo.
func (o Owner) Show(ctx context.Context, base, path string) ([]byte, error) {
	if err := checkBranch(ctx, base); err != nil {
		return nil, err
	}
	out, err := o.repo().output(ctx, "ls-tree", "-z", "--full-tree", remoteRef(base), "--", path)
	if err != nil {
		return nil, err
	}
	// <mode> SP <type> SP <object> TAB <path> NUL
	info, name, _ := strings.Cut(strings.TrimSuffix(out, "\x00"), "\t")
	if name != path {
		return nil, fmt.Errorf("%s on origin/%s: %w", path, base, ErrNoFile)
	}
	fields := strings.Fields(info)
	if len(fields) != 3 || !strings.HasPrefix(fields[0], "100") {
		return nil, fmt.Errorf("%s on origin/%s is not a regular file", path, base)
	}
	content, err := o.repo().output(ctx, "cat-file", "blob", fields[2])
	if err != nil {
		return nil, err
	}
	return []byte(content), nil
}

// Clone makes dst a repository without remotes, on a new branch that starts
// at origin/<base>. Nothing is left at dst if it fails.
func (o Owner) Clone(ctx context.Context, dst, base, branch string) (c *Clone, err error) {
	for _, name := range []string{base, branch} {
		if err := checkBranch(ctx, name); err != nil {
			return nil, err
		}
	}
	dst, err = filepath.Abs(dst)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(dst); err == nil {
		return nil, fmt.Errorf("clone: %s already exists", dst)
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
	c = &Clone{Dir: partial}
	if _, err := c.repo().output(ctx, "init", "--quiet"); err != nil {
		return nil, err
	}
	if err := c.fetchBase(ctx, o, base); err != nil {
		return nil, err
	}
	if _, err := c.repo().output(ctx, "checkout", "--quiet", "--no-track", "-b", branch, baseRef, "--"); err != nil {
		return nil, err
	}
	if err := os.Rename(partial, dst); err != nil {
		return nil, err
	}
	return &Clone{Dir: dst}, nil
}

// Push pushes the clone's branch to origin. It never forces: a remote
// branch that is not an ancestor makes it fail.
func (o Owner) Push(ctx context.Context, c *Clone, branch string) error {
	if err := checkBranch(ctx, branch); err != nil {
		return err
	}
	from, err := filepath.Abs(c.Dir)
	if err != nil {
		return err
	}
	ref := jobRefs + branch
	if err := o.repo().fetch(ctx, from, "refs/heads/"+branch, ref); err != nil {
		return err
	}
	_, err = o.repo().output(ctx, "push", "--quiet", "--no-follow-tags", "--recurse-submodules=no",
		"origin", ref+":refs/heads/"+branch)
	return err
}

// SyncBase merges the owner's origin/<base> into the current branch. A
// conflict is not an error; like a failed merge, it is undone. With
// uncommitted changes to tracked files it fails and changes nothing.
func (c *Clone) SyncBase(ctx context.Context, o Owner, base string) (conflict bool, err error) {
	if err := checkBranch(ctx, base); err != nil {
		return false, err
	}
	changes, err := c.TrackedChanges(ctx)
	if err != nil {
		return false, err
	}
	if changes != "" {
		return false, fmt.Errorf("cannot merge %s: uncommitted changes:\n%s", base, changes)
	}
	if err := c.fetchBase(ctx, o, base); err != nil {
		return false, err
	}
	// The flags undo configuration that would refuse a diverged base, or
	// hide a conflict behind a recorded resolution.
	res, err := c.repo().run(ctx, "merge", "--quiet", "--no-edit", "--ff", "--no-rerere-autoupdate",
		"-m", "Merge branch '"+base+"'", baseRef)
	if err == nil && res.ExitCode == 0 {
		return false, nil
	}
	if err == nil {
		err = failure(res, "merge")
		var unmerged string
		var lsErr error
		if unmerged, lsErr = c.repo().output(ctx, "ls-files", "--unmerged"); lsErr != nil {
			err = errors.Join(err, lsErr)
		} else if unmerged != "" {
			conflict, err = true, nil
		}
	}
	// merge --abort would do only for a merge that got as far as being
	// recorded. Nothing was uncommitted, so a reset loses nothing. It has to
	// happen even when ctx is cancelled.
	if _, resetErr := c.repo().output(context.WithoutCancel(ctx), "reset", "--quiet", "--hard"); resetErr != nil {
		return false, errors.Join(err, resetErr)
	}
	return conflict, err
}

// Head is the current commit.
func (c *Clone) Head(ctx context.Context) (string, error) {
	out, err := c.repo().output(ctx, "rev-parse", "--verify", "HEAD")
	return strings.TrimSpace(out), err
}

// Branch is the current branch, or "" when HEAD is detached.
func (c *Clone) Branch(ctx context.Context) (string, error) {
	res, err := c.repo().run(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", err
	}
	if res.ExitCode == 1 {
		return "", nil
	}
	if res.ExitCode != 0 {
		return "", failure(res, "symbolic-ref")
	}
	return strings.TrimPrefix(strings.TrimSpace(res.Stdout), "refs/heads/"), nil
}

// Dirty lists uncommitted changes and untracked files, one per line as in
// git status --porcelain. It is "" for a clean tree.
func (c *Clone) Dirty(ctx context.Context) (string, error) {
	return c.status(ctx, "normal")
}

// TrackedChanges is Dirty without untracked files.
func (c *Clone) TrackedChanges(ctx context.Context) (string, error) {
	return c.status(ctx, "no")
}

func (c *Clone) status(ctx context.Context, untracked string) (string, error) {
	out, err := c.repo().output(ctx, "status", "--porcelain", "--ignore-submodules=none", "--untracked-files="+untracked)
	return strings.TrimSuffix(out, "\n"), err
}

// CleanUntracked removes untracked files, except ignored ones.
func (c *Clone) CleanUntracked(ctx context.Context) error {
	// The second f is for untracked directories that are repositories.
	_, err := c.repo().output(ctx, "clean", "--quiet", "-d", "-ff")
	return err
}

// ChangedPaths lists the files the branch changes relative to base. A
// renamed file is listed under both names.
func (c *Clone) ChangedPaths(ctx context.Context) ([]string, error) {
	out, err := c.repo().output(ctx, diffArgs("--name-only", "-z")...)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), nil
}

// Diff is the branch's patch relative to base, limited to paths if any are
// given. Paths are literal, not patterns.
func (c *Clone) Diff(ctx context.Context, paths ...string) (string, error) {
	return c.repo().output(ctx, append(diffArgs("--patch", "--no-color", "--no-ext-diff", "--no-textconv"), paths...)...)
}

func diffArgs(format ...string) []string {
	args := append([]string{"diff", "--no-renames", "--no-relative", "--ignore-submodules=none"}, format...)
	return append(args, baseRef+"...HEAD", "--")
}

// CommitsAhead counts the branch's commits that are not in base.
func (c *Clone) CommitsAhead(ctx context.Context) (int, error) {
	out, err := c.repo().output(ctx, "rev-list", "--count", baseRef+"..HEAD", "--")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

func remoteRef(base string) string { return "refs/remotes/origin/" + base }

// fetchBase updates baseRef in the clone from the owner's origin/<base>.
func (c *Clone) fetchBase(ctx context.Context, o Owner, base string) error {
	// The common directory, because the owner may work in a linked worktree.
	out, err := o.repo().output(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	return c.repo().fetch(ctx, strings.TrimSuffix(out, "\n"), remoteRef(base), baseRef)
}

// fetch copies one ref and nothing else, such as tags or FETCH_HEAD. The
// plus replaces a local ref that has diverged; nothing remote is changed.
func (r repo) fetch(ctx context.Context, from, src, dst string) error {
	_, err := r.output(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--", from, "+"+src+":"+dst)
	return err
}

// checkBranch refuses names that git could take for an option or for
// something other than one branch.
func checkBranch(ctx context.Context, name string) error {
	invalid := fmt.Errorf("invalid branch name %q", name)
	if strings.HasPrefix(name, "-") {
		return invalid
	}
	res, err := repo{}.run(ctx, "check-ref-format", "refs/heads/"+name)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return invalid
	}
	return nil
}

// repo is where git runs.
type repo struct {
	dir string
	// isRoot keeps git from using a repository around dir when dir is not
	// one itself. Some commands on clones discard files.
	isRoot bool
}

func (o Owner) repo() repo  { return repo{dir: o.Dir} }
func (c *Clone) repo() repo { return repo{dir: c.Dir, isRoot: true} }

// output runs git and returns what it prints. A non-zero exit is an error.
func (r repo) output(ctx context.Context, args ...string) (string, error) {
	res, err := r.run(ctx, args...)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", failure(res, args[0])
	}
	return res.Stdout, nil
}

// redirecting are variables that make git work on another repository than
// the one it is run in. Git sets some of them for its hooks.
var redirecting = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY"}

func (r repo) run(ctx context.Context, args ...string) (proc.Result, error) {
	for _, name := range redirecting {
		if _, set := os.LookupEnv(name); set {
			return proc.Result{}, fmt.Errorf("git %s: %s is set; unset it first", args[0], name)
		}
	}
	dir, err := filepath.Abs(r.dir)
	if err != nil {
		return proc.Result{}, err
	}
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1"}
	if r.isRoot {
		env = append(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	}
	res, err := proc.Run(ctx, proc.Cmd{
		Dir: dir,
		// Automatic maintenance would run on in the background.
		Args:    append([]string{"git", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...),
		Env:     env,
		Timeout: gitTimeout,
	})
	if err != nil {
		err = fmt.Errorf("git %s: %w", args[0], err)
		if detail := message(res); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
	}
	return res, err
}

func failure(res proc.Result, subcommand string) error {
	return fmt.Errorf("git %s: exit status %d: %s", subcommand, res.ExitCode, message(res))
}

func message(res proc.Result) string { return redact(strings.TrimSpace(res.Stderr)) }

var userinfo = regexp.MustCompile(`(://)[^/\s]*@`)

// redact removes user names and passwords from URLs.
func redact(s string) string { return userinfo.ReplaceAllString(s, "$1") }
