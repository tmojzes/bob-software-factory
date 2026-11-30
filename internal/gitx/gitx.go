// Package gitx does git operations on the owner's repo and on job clones.
// It never changes the owner's working tree, index or branches: in the
// owner's repo it only writes refs/remotes/origin and refs/factory.
package gitx

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// pushTimeout is longer, since the owner's pre-push hook may run tests.
var pushTimeout = 10 * time.Minute

const (
	// baseRef is where a clone keeps the base branch it was last synced to.
	baseRef = "refs/factory/base"
	// jobRefs is where the owner's repo keeps the branches it pushes.
	jobRefs = "refs/factory/jobs/"

	// Beside a clone there may be an unfinished one, and the worktree it
	// is pushed from.
	partialSuffix = ".partial"
	pushSuffix    = ".push"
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

var errBadOrigin = errors.New("the URL of remote origin is not valid; if it has a password, percent-encode it")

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
		return "", "", o.repo().failure(res, "config")
	}
	return splitOrigin(raw)
}

// splitOrigin returns the URL without anything that may be a credential,
// and its host. Parsing by hand keeps the URL out of error messages.
func splitOrigin(raw string) (url, host string, err error) {
	if scheme, rest, ok := strings.Cut(raw, "://"); ok {
		authority, path := rest, ""
		if i := strings.Index(rest, "/"); i >= 0 {
			authority, path = rest[:i], rest[i:]
		}
		if strings.HasPrefix(scheme, "http") {
			if i := strings.IndexAny(path, "?#"); i >= 0 {
				path = path[:i]
			}
			// With an unescaped slash in a password, the URL ends up with
			// part of it as its host and the rest in its path.
			if strings.Contains(path, "@") {
				return "", "", errBadOrigin
			}
		}
		authority = withoutUser(authority)
		host, port, _ := strings.Cut(authority, ":")
		if v6, rest, ok := strings.Cut(authority, "]"); ok {
			host, port = strings.TrimPrefix(v6, "["), strings.TrimPrefix(rest, ":")
		}
		if strings.Trim(port, "0123456789") != "" {
			return "", "", errBadOrigin
		}
		return scheme + "://" + authority + path, host, nil
	}
	// [user@]host:path, unless a slash comes first: then it is a local path.
	host, path, ok := strings.Cut(raw, ":")
	if !ok || strings.Contains(host, "/") {
		return raw, "", nil
	}
	host = withoutUser(host)
	return host + ":" + path, host, nil
}

func withoutUser(authority string) string {
	return authority[strings.LastIndex(authority, "@")+1:]
}

// Reachable checks that origin answers.
func (o Owner) Reachable(ctx context.Context) error {
	repo, err := o.network(ctx)
	if err != nil {
		return err
	}
	_, err = repo.output(ctx, "ls-remote", "--quiet", "origin", "HEAD")
	return err
}

// Fetch updates origin/<base>.
func (o Owner) Fetch(ctx context.Context, base string) error {
	if err := checkBranch(ctx, base); err != nil {
		return err
	}
	repo, err := o.network(ctx)
	if err != nil {
		return err
	}
	return repo.fetch(ctx, "origin", "refs/heads/"+base, remoteRef(base))
}

// network is the owner's repo for commands that contact origin: their
// errors do not show what may be credentials in the URLs in use. Patterns
// alone would miss parts of malformed URLs, such as "Could not resolve
// host" followed by half a password.
func (o Owner) network(ctx context.Context) (repo, error) {
	r := o.repo()
	entries, err := r.config(ctx, `^remote\.origin\.(url|pushurl)$|^url\..*\.(insteadof|pushinsteadof)$`)
	if err != nil {
		return repo{}, err
	}
	for key, values := range entries {
		// For insteadOf, the key holds the URL that is used.
		for _, text := range append(values, key) {
			r.secrets = append(r.secrets, credentials(text)...)
		}
	}
	// A longer one may contain a shorter one.
	slices.SortFunc(r.secrets, func(a, b string) int { return len(b) - len(a) })
	return r, nil
}

// credentials returns the parts of a URL that may be credentials: all in
// front of its last @, and its query.
func credentials(url string) []string {
	_, rest, ok := strings.Cut(url, "://")
	if !ok {
		return nil
	}
	suspect := rest[:max(strings.LastIndex(rest, "@"), 0)]
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		suspect += " " + rest[i:]
	}
	var parts []string
	for _, part := range strings.FieldsFunc(suspect, func(c rune) bool { return strings.ContainsRune(":/@?#&= ", c) }) {
		if part == "git" {
			continue // the usual ssh user
		}
		parts = append(parts, part)
		if plain, err := neturl.PathUnescape(part); err == nil && plain != part {
			parts = append(parts, plain)
		}
	}
	return parts
}

// Show returns a file from origin/<base>, or ErrNoFile if it has none. path
// is relative to the root of the repo.
func (o Owner) Show(ctx context.Context, base, path string) ([]byte, error) {
	if err := checkBranch(ctx, base); err != nil {
		return nil, err
	}
	return o.show(ctx, remoteRef(base), "origin/"+base, path)
}

// ShowAt is Show for a commit, given by its full hash.
func (o Owner) ShowAt(ctx context.Context, commit, path string) ([]byte, error) {
	if err := checkCommit(commit); err != nil {
		return nil, err
	}
	return o.show(ctx, commit, commit, path)
}

// show returns a file of a tree. name is what errors call the tree.
func (o Owner) show(ctx context.Context, tree, name, path string) ([]byte, error) {
	if !fs.ValidPath(path) {
		return nil, fmt.Errorf("invalid path %q", path)
	}
	out, err := o.repo().output(ctx, "ls-tree", "-z", "--full-tree", tree, "--", literal+path)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, fmt.Errorf("%s on %s: %w", path, name, ErrNoFile)
	}
	// <mode> SP <type> SP <object> TAB <path> NUL
	info, found, _ := strings.Cut(strings.TrimSuffix(out, "\x00"), "\t")
	if found != path {
		return nil, fmt.Errorf("%q on %s: git has it as %q", path, name, found)
	}
	fields := strings.Fields(info)
	if len(fields) != 3 || !strings.HasPrefix(fields[0], "100") {
		return nil, fmt.Errorf("%s on %s is not a regular file", path, name)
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
	if _, err := c.fetchBase(ctx, o, base); err != nil {
		return nil, err
	}
	if err := c.copyIdentity(ctx, o); err != nil {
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
// branch that is not an ancestor makes it fail. The owner's hooks run, but
// in a temporary worktree: they see the job's files, and cannot see or
// change what the owner is working on.
func (o Owner) Push(ctx context.Context, c *Clone, branch string) (err error) {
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
	push, err := o.network(ctx)
	if err != nil {
		return err
	}
	if push.hooks, err = o.relativeHooks(ctx); err != nil {
		return err
	}
	push.dir = from + pushSuffix
	push.isRoot = true
	push.timeout = pushTimeout

	// A killed push may have left its worktree.
	if err := o.removeWorktree(ctx, push.dir); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, o.removeWorktree(context.WithoutCancel(ctx), push.dir))
	}()
	add := o.repo()
	add.hooks = push.hooks
	if _, err := add.output(ctx, "worktree", "add", "--quiet", "--detach", push.dir, ref); err != nil {
		return err
	}
	_, err = push.output(ctx, "push", "--quiet", "--no-follow-tags", "--recurse-submodules=no",
		"origin", ref+":refs/heads/"+branch)
	return err
}

// relativeHooks is the absolute form of a relative core.hooksPath, or "".
// Git would look for it in the worktree it runs in, where the job could
// have replaced the owner's hooks.
func (o Owner) relativeHooks(ctx context.Context) (string, error) {
	res, err := o.repo().run(ctx, "config", "--type=path", "--get", "core.hooksPath")
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(res.Stdout, "\n")
	if res.ExitCode != 0 && res.ExitCode != 1 {
		return "", o.repo().failure(res, "config")
	}
	if path == "" || filepath.IsAbs(path) {
		return "", nil
	}
	top, err := o.repo().output(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return filepath.Join(strings.TrimSuffix(top, "\n"), path), nil
}

// removeWorktree removes a linked worktree in any state of repair. It is
// not git worktree prune, which would also forget worktrees of the owner
// whose directories are only away.
func (o Owner) removeWorktree(ctx context.Context, path string) error {
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	list, err := o.repo().output(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	entry := "worktree " + filepath.Join(parent, filepath.Base(path)) + "\x00"
	if !strings.Contains("\x00"+list, "\x00"+entry) {
		return nil
	}
	// The second force is for a locked one, as it is while being added.
	_, err = o.repo().output(ctx, "worktree", "remove", "--force", "--force", path)
	return err
}

// SyncBase merges the owner's origin/<base> into the current branch, and
// returns the commit that is. A conflict is not an error: conflicts are the
// files that have one. Like a failed merge, it is undone. With uncommitted
// changes to tracked files SyncBase fails and changes nothing.
func (c *Clone) SyncBase(ctx context.Context, o Owner, base string) (commit string, conflicts []string, err error) {
	if err := checkBranch(ctx, base); err != nil {
		return "", nil, err
	}
	changes, err := c.TrackedChanges(ctx)
	if err != nil {
		return "", nil, err
	}
	if changes != "" {
		return "", nil, fmt.Errorf("cannot merge %s: uncommitted changes:\n%s", base, changes)
	}
	commit, err = c.fetchBase(ctx, o, base)
	if err != nil {
		return "", nil, err
	}
	if err := c.copyIdentity(ctx, o); err != nil {
		return "", nil, err
	}
	// The flags undo configuration that would refuse a diverged base, or
	// hide a conflict behind a recorded resolution.
	res, err := c.repo().run(ctx, "merge", "--quiet", "--no-edit", "--ff", "--no-rerere-autoupdate",
		"-m", "Merge branch '"+base+"'", commit)
	if err == nil && res.ExitCode == 0 {
		return commit, nil, nil
	}
	if err == nil {
		err = c.repo().failure(res, "merge")
		var unmergedErr error
		if conflicts, unmergedErr = c.unmerged(ctx); unmergedErr != nil {
			err = errors.Join(err, unmergedErr)
		} else if conflicts != nil {
			err = nil
		}
	}
	// merge --abort would do only for a merge that got as far as being
	// recorded. Nothing was uncommitted, so a reset loses nothing. It has to
	// happen even when ctx is cancelled.
	if _, resetErr := c.repo().output(context.WithoutCancel(ctx), "reset", "--quiet", "--hard"); resetErr != nil {
		return "", nil, errors.Join(err, resetErr)
	}
	if err != nil {
		return "", nil, err
	}
	return commit, conflicts, nil
}

// unmerged lists the files with a merge conflict.
func (c *Clone) unmerged(ctx context.Context) ([]string, error) {
	out, err := c.repo().output(ctx, "ls-files", "--unmerged", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	// <mode> SP <object> SP <stage> TAB <path> NUL, sorted by path
	for entry := range strings.SplitSeq(out, "\x00") {
		if _, path, ok := strings.Cut(entry, "\t"); ok {
			paths = append(paths, path)
		}
	}
	return slices.Compact(paths), nil
}

// Restore puts the clone on a branch at a commit, given by its full hash, and
// discards all that is neither in that commit nor ignored. Nothing may be
// running in the clone.
func (c *Clone) Restore(ctx context.Context, branch, commit string) error {
	if err := checkBranch(ctx, branch); err != nil {
		return err
	}
	if err := checkCommit(commit); err != nil {
		return err
	}
	if _, err := c.repo().output(ctx, "checkout", "--quiet", "--force", "--no-track", "-B", branch, commit, "--"); err != nil {
		return err
	}
	return c.CleanUntracked(ctx)
}

// RemoveStaleLocks removes lock files that a killed git left in the clone.
// Nothing may be running in the clone.
func (c *Clone) RemoveStaleLocks(ctx context.Context) error {
	dir := filepath.Join(c.Dir, ".git")
	// A link or a file would lead to another repository.
	if info, err := os.Lstat(dir); err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	for _, name := range []string{"index.lock", "HEAD.lock", "config.lock", "packed-refs.lock"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return filepath.WalkDir(filepath.Join(dir, "refs"), func(path string, d fs.DirEntry, err error) error {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".lock") {
			return os.Remove(path)
		}
		return nil
	})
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
		return "", c.repo().failure(res, "symbolic-ref")
	}
	return strings.TrimPrefix(strings.TrimSpace(res.Stdout), "refs/heads/"), nil
}

// Dirty lists uncommitted changes and untracked files, one per line as in
// git status --porcelain, and more lines for what that leaves out: files
// that git was told not to look at, and a merge that is not committed. It is
// "" for a clean tree.
func (c *Clone) Dirty(ctx context.Context) (string, error) {
	status, err := c.status(ctx, "normal")
	if err != nil {
		return "", err
	}
	for _, unfinished := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD"} {
		_, err := os.Lstat(filepath.Join(c.Dir, ".git", unfinished))
		if err == nil {
			status = joinLines(status, "not concluded: "+unfinished)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return status, nil
}

// TrackedChanges is Dirty without untracked files.
func (c *Clone) TrackedChanges(ctx context.Context) (string, error) {
	return c.status(ctx, "no")
}

func (c *Clone) status(ctx context.Context, untracked string) (string, error) {
	out, err := c.repo().output(ctx, "status", "--porcelain", "--ignore-submodules=none", "--untracked-files="+untracked)
	if err != nil {
		return "", err
	}
	status := strings.TrimSuffix(out, "\n")
	// <tag> SP <path> NUL, the tag in lower case for assume-unchanged and S
	// for skip-worktree. Either hides the file from git status.
	files, err := c.repo().output(ctx, "ls-files", "-v", "-z")
	if err != nil {
		return "", err
	}
	for entry := range strings.SplitSeq(files, "\x00") {
		tag, path, _ := strings.Cut(entry, " ")
		if tag == "S" || tag != strings.ToUpper(tag) {
			status = joinLines(status, fmt.Sprintf("assume-unchanged or skip-worktree: %q", path))
		}
	}
	return status, nil
}

func joinLines(a, b string) string {
	if a == "" {
		return b
	}
	return a + "\n" + b
}

// CleanUntracked removes untracked files, except ignored ones.
func (c *Clone) CleanUntracked(ctx context.Context) error {
	// The second f is for untracked directories that are repositories.
	_, err := c.repo().output(ctx, "clean", "--quiet", "-d", "-ff")
	return err
}

// ChangedPaths lists the files that differ between base and HEAD. A renamed
// file is listed under both names. base is the commit SyncBase returned: the
// builder can move the clone's own record of it.
//
// The trees are compared directly, not from their merge base, so nothing the
// builder does to the history in the clone, such as a graft, can hide a
// change. That makes base's own later changes look undone, so SyncBase must
// have merged base.
func (c *Clone) ChangedPaths(ctx context.Context, base string) ([]string, error) {
	args, err := diffArgs(base, "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	out, err := c.repo().output(ctx, args...)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), nil
}

// Diff is the patch from base to HEAD, limited to paths if any are given.
// Paths are literal, not patterns. As with ChangedPaths, the trees are
// compared directly, and base is the commit that SyncBase merged.
func (c *Clone) Diff(ctx context.Context, base string, paths ...string) (string, error) {
	args, err := diffArgs(base, "--patch", "--no-color", "--no-ext-diff", "--no-textconv")
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		args = append(args, literal+path)
	}
	return c.repo().output(ctx, args...)
}

// literal keeps git from taking a path for a pattern. The environment
// variable for that would also change git commands in the owner's hooks.
const literal = ":(literal)"

func diffArgs(base string, format ...string) ([]string, error) {
	if err := checkCommit(base); err != nil {
		return nil, err
	}
	args := append([]string{"diff", "--no-renames", "--no-relative", "--ignore-submodules=none"}, format...)
	return append(args, base, "HEAD", "--"), nil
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

// fetchBase updates baseRef in the clone from the owner's origin/<base>, and
// returns the commit that is.
func (c *Clone) fetchBase(ctx context.Context, o Owner, base string) (string, error) {
	// The common directory, because the owner may work in a linked worktree.
	out, err := o.repo().output(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if err := c.repo().fetch(ctx, strings.TrimSuffix(out, "\n"), remoteRef(base), baseRef); err != nil {
		return "", err
	}
	// The builder can change the clone's configuration, and so what a fetch
	// does there.
	want, err := o.repo().output(ctx, "rev-parse", "--verify", remoteRef(base))
	if err != nil {
		return "", err
	}
	got, err := c.repo().output(ctx, "rev-parse", "--verify", baseRef)
	if err != nil {
		return "", err
	}
	if got != want {
		return "", fmt.Errorf("the clone's base is %s after fetching origin/%s, which is %s",
			strings.TrimSpace(got), base, strings.TrimSpace(want))
	}
	return strings.TrimSpace(want), nil
}

// identity matches the settings that decide who a commit is by and how it
// is signed.
const identity = `^(user\.(name|email|signingkey|useconfigonly)|commit\.gpgsign|` +
	`gpg\.(format|program|ssh\.(program|allowedsignersfile|defaultkeycommand)|x509\.program))$`

// copyIdentity gives the clone the settings in effect in the owner's repo,
// which may come from its own configuration or be included for its path.
func (c *Clone) copyIdentity(ctx context.Context, o Owner) error {
	want, err := o.repo().config(ctx, identity)
	if err != nil {
		return err
	}
	have, err := c.repo().config(ctx, identity, "--local")
	if err != nil {
		return err
	}
	for key, values := range want {
		last := values[len(values)-1:]
		if slices.Equal(have[key], last) {
			continue
		}
		if _, err := c.repo().output(ctx, "config", "--local", "--replace-all", "--", key, last[0]); err != nil {
			return err
		}
	}
	for key := range have {
		if want[key] != nil {
			continue
		}
		if _, err := c.repo().output(ctx, "config", "--local", "--unset-all", key); err != nil {
			return err
		}
	}
	return nil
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

var fullHash = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// checkCommit refuses anything but a full hash, which nobody can move.
func checkCommit(commit string) error {
	if !fullHash.MatchString(commit) {
		return fmt.Errorf("%q is not the full hash of a commit", commit)
	}
	return nil
}

// repo is where git runs.
type repo struct {
	dir string
	// isRoot keeps git from using a repository around dir when dir is not
	// one itself. Some commands on clones discard files.
	isRoot bool
	// timeout replaces gitTimeout if set, hooks core.hooksPath.
	timeout time.Duration
	hooks   string
	// secrets are hidden in errors.
	secrets []string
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
		return "", r.failure(res, args[0])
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
	env := []string{
		"GIT_TERMINAL_PROMPT=0",
		// A replaced object would hide what a commit really contains.
		"GIT_NO_REPLACE_OBJECTS=1",
	}
	if r.isRoot {
		env = append(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	}
	argv := []string{"git",
		// Automatic maintenance would run on in the background.
		"-c", "gc.auto=0", "-c", "maintenance.auto=false",
		// A clone's own monitor could keep changes from git status.
		"-c", "core.fsmonitor=false",
		// Adding a worktree would change the format of the owner's repo.
		"-c", "worktree.useRelativePaths=false",
	}
	if r.hooks != "" {
		argv = append(argv, "-c", "core.hooksPath="+r.hooks)
	}
	res, err := proc.Run(ctx, proc.Cmd{
		Dir:     dir,
		Args:    append(argv, args...),
		Env:     env,
		Timeout: cmp.Or(r.timeout, gitTimeout),
	})
	if err != nil {
		err = fmt.Errorf("git %s: %w", args[0], err)
		if detail := message(res, r.secrets); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
	}
	return res, err
}

// config returns the values of all settings whose name matches pattern.
// Variable names are in lower case.
func (r repo) config(ctx context.Context, pattern string, scope ...string) (map[string][]string, error) {
	args := append([]string{"config"}, scope...)
	res, err := r.run(ctx, append(args, "-z", "--get-regexp", pattern)...)
	if err != nil {
		return nil, err
	}
	// 1 means that nothing matches.
	if res.ExitCode != 0 && res.ExitCode != 1 {
		return nil, r.failure(res, "config")
	}
	settings := map[string][]string{}
	for entry := range strings.SplitSeq(strings.TrimSuffix(res.Stdout, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		key, value, ok := strings.Cut(entry, "\n")
		if !ok {
			value = "true" // a key without a value
		}
		settings[key] = append(settings[key], value)
	}
	return settings, nil
}

func (r repo) failure(res proc.Result, subcommand string) error {
	return fmt.Errorf("git %s: exit status %d: %s", subcommand, res.ExitCode, message(res, r.secrets))
}

var (
	urlUser  = regexp.MustCompile(`(://)[^\s'"]*@`)
	urlQuery = regexp.MustCompile(`(://[^\s'"?#]*)[?#][^\s'"]*`)
)

// message is what git printed, without credentials.
func message(res proc.Result, secrets []string) string {
	s := res.Stderr
	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, "***")
	}
	s = urlUser.ReplaceAllString(s, "$1")
	return strings.TrimSpace(urlQuery.ReplaceAllString(s, "$1"))
}
