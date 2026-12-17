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
	"io"
	"io/fs"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// ErrClone means that git failed because of what a job's clone has in it. The
// builder controls the clone, so that says nothing about anything else.
var ErrClone = errors.New("the job's clone cannot be used")

// ErrNoFile means the file does not exist on the base branch.
var ErrNoFile = errors.New("no such file")

// ErrLocal means that a push failed at what it does on this machine alone:
// before origin is asked, or in cleaning up after. That is not because of the
// commit or the branch, and origin has not refused anything.
var ErrLocal = errors.New("the push failed on this machine")

// gitTimeout bounds each git command, so that one waiting for a passphrase
// or a credential fails.
var gitTimeout = 2 * time.Minute

// pushTimeout is longer, since the owner's pre-push hook may run tests.
var pushTimeout = 10 * time.Minute

const (
	// baseRef is where a clone keeps the base branch it was last synced to.
	baseRef = "refs/factory/base"
	// jobRefs is where the owner's repo keeps the branches it pushes, and
	// originRefs what origin has of them.
	jobRefs    = "refs/factory/jobs/"
	originRefs = "refs/factory/origin/"

	// Beside a clone there may be an unfinished one, and beside a checkout
	// the worktree it is pushed from and an index for the clone's files.
	partialSuffix = ".partial"
	pushSuffix    = ".push"
	indexSuffix   = ".index"
)

// Owner is the owner's checkout.
type Owner struct {
	Dir string
	// Lock takes the lock that keeps two writes in the owner's repository
	// apart: between jobs of one run and between factory processes. Git
	// refuses the second writer of a ref. Nil means no locking, as in init
	// and in tests. A lock is not reentrant: no code that holds it may call
	// code that takes it.
	Lock func(ctx context.Context) (release func(), err error)
}

// Clone is a job's own repository, which the builder works in. It has no
// remote. The builder controls all of it, so what it says about itself is
// only advice; see Checkout. Once it is made, the program does not write in
// it, other than to remove stale locks, and no git command uses it as its
// repository but the one that Tip asks and FetchJob takes commits from.
type Clone struct{ Dir string }

// RepoID names the repo in the state directory. It depends only on the host
// and the path in the origin URL, so it stays the same when origin is reached
// another way, as over ssh instead of https.
func (o Owner) RepoID(ctx context.Context) (string, error) {
	url, host, err := o.origin(ctx)
	if err != nil {
		return "", err
	}
	key := sameRepo(url, host)
	name := unsafeInName.ReplaceAllString(key[strings.LastIndex(key, "/")+1:], "-")
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s-%x", name, hash[:4]), nil
}

// sameRepo is what URLs of one repository have in common: the host, in lower
// case, and the path, without a trailing slash or .git. Scheme, user and port
// are left out.
func sameRepo(url, host string) string {
	path := url
	if _, rest, ok := strings.Cut(url, "://"); ok {
		path = ""
		if i := strings.Index(rest, "/"); i >= 0 {
			path = rest[i:]
		}
	} else if host != "" {
		_, path, _ = strings.Cut(url, ":")
	}
	path = strings.TrimSuffix(strings.TrimRight(path, "/"), ".git")
	if host == "" {
		return path
	}
	if path = strings.Trim(path, "/"); path == "" {
		return strings.ToLower(host)
	}
	return strings.ToLower(host) + "/" + path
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

// RemoteHead asks origin which commit is at a branch. It is "" if there is no
// such branch.
func (o Owner) RemoteHead(ctx context.Context, branch string) (string, error) {
	if err := checkBranch(ctx, branch); err != nil {
		return "", err
	}
	repo, err := o.network(ctx)
	if err != nil {
		return "", err
	}
	out, err := repo.output(ctx, "ls-remote", "--quiet", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	return parseRemoteHead(out, branch)
}

// parseRemoteHead finds a branch in the output of ls-remote, which also lists
// refs whose name only ends in the one that was asked for.
func parseRemoteHead(out, branch string) (string, error) {
	for line := range strings.Lines(out) {
		// <commit> TAB <ref>
		commit, ref, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if !ok || checkCommit(commit) != nil {
			return "", fmt.Errorf("git ls-remote: unexpected %q", line)
		}
		if ref == "refs/heads/"+branch {
			return commit, nil
		}
	}
	return "", nil
}

// Fetch updates origin/<base>.
func (o Owner) Fetch(ctx context.Context, base string) error {
	if err := checkBranch(ctx, base); err != nil {
		return err
	}
	return o.locked(ctx, func() error {
		repo, err := o.network(ctx)
		if err != nil {
			return err
		}
		return repo.fetch(ctx, "origin", "refs/heads/"+base, remoteRef(base))
	})
}

// lock takes the owner's lock, if there is one.
func (o Owner) lock(ctx context.Context) (release func(), err error) {
	if o.Lock == nil {
		return func() {}, nil
	}
	return o.Lock(ctx)
}

// locked runs do while it holds the owner's lock. do must not take it.
func (o Owner) locked(ctx context.Context, do func() error) error {
	release, err := o.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	return do()
}

// BaseCommit is the commit at origin/<base> as it was last fetched.
func (o Owner) BaseCommit(ctx context.Context, base string) (string, error) {
	if err := checkBranch(ctx, base); err != nil {
		return "", err
	}
	out, err := o.repo().output(ctx, "rev-parse", "--verify", remoteRef(base)+"^{commit}")
	return strings.TrimSpace(out), err
}

// FetchBranch fetches what origin has on a job's branch, which someone else
// may have pushed there, and returns the commit that is. The owner's repo keeps
// it until Forget.
func (o Owner) FetchBranch(ctx context.Context, branch string) (string, error) {
	if err := checkBranch(ctx, branch); err != nil {
		return "", err
	}
	var commit string
	err := o.locked(ctx, func() error {
		repo, err := o.network(ctx)
		if err != nil {
			return err
		}
		if err := repo.fetch(ctx, "origin", "refs/heads/"+branch, originRefs+branch); err != nil {
			return err
		}
		out, err := o.repo().output(ctx, "rev-parse", "--verify", originRefs+branch+"^{commit}")
		commit = strings.TrimSpace(out)
		return err
	})
	return commit, err
}

// Forget removes what the owner's repo keeps of a job's branch, and the
// worktree that a push from the checkout at from may have left. Other
// worktrees are left alone, also those whose directories are away.
func (o Owner) Forget(ctx context.Context, branch, from string) error {
	if err := checkBranch(ctx, branch); err != nil {
		return err
	}
	from, err := filepath.Abs(from)
	if err != nil {
		return err
	}
	return o.locked(ctx, func() error {
		for _, ref := range []string{jobRefs + branch, originRefs + branch} {
			if _, err := o.repo().output(ctx, "update-ref", "-d", ref); err != nil {
				return err
			}
		}
		return o.removeWorktree(ctx, from+pushSuffix)
	})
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
	// Nobody but the program has been in it yet.
	fresh := repo{dir: partial, isRoot: true}
	// Branch reads HEAD, which only says something if refs are files.
	fresh.env = []string{"GIT_DEFAULT_REF_FORMAT=files"}
	// The owner's template may have links, through which the builder would
	// change files of the owner, as when it installs a hook.
	if _, err := fresh.output(ctx, "init", "--quiet", "--template="); err != nil {
		return nil, err
	}
	if err := o.locked(ctx, func() error {
		_, err := fresh.fetchBase(ctx, o, base)
		return err
	}); err != nil {
		return nil, err
	}
	if err := fresh.copyIdentity(ctx, o); err != nil {
		return nil, err
	}
	for _, setting := range [][2]string{
		// The owner's setting would have the builder's git start a daemon that
		// runs on after the builder.
		{"core.fsmonitor", "false"},
		// A commit of the builder would start maintenance, which runs on in
		// the background after the builder, when stale locks are removed.
		{"gc.auto", "0"},
		{"maintenance.auto", "false"},
	} {
		if _, err := fresh.output(ctx, "config", "--local", setting[0], setting[1]); err != nil {
			return nil, err
		}
	}
	if _, err := fresh.output(ctx, "checkout", "--quiet", "--no-track", "-b", branch, baseRef, "--"); err != nil {
		return nil, err
	}
	if err := os.Rename(partial, dst); err != nil {
		return nil, err
	}
	return &Clone{Dir: dst}, nil
}

// Push pushes a commit, given by its full hash, from the repository at from
// to a branch of origin. It never forces: a remote branch that is not an
// ancestor makes it fail. The owner's hooks for a push run, but in a temporary
// worktree: they see the job's files, and cannot see or change what the owner
// is working on. The PID file records git push, with the hooks, while it runs.
// After an error, RemoteHead tells whether the commit has arrived all the same.
// The owner's lock is held to make the worktree and to remove it, not while
// git push runs. What fails before git push is ErrLocal, unless ctx is done,
// and so is what fails in cleaning up after it.
func (o Owner) Push(ctx context.Context, from, commit, branch, pidFile string) (err error) {
	if err := checkBranch(ctx, branch); err != nil {
		return err
	}
	if err := checkCommit(commit); err != nil {
		return err
	}
	from, err = filepath.Abs(from)
	if err != nil {
		return local(ctx, err)
	}
	// The lock is not held for git push itself: the owner's hooks may take
	// minutes. It writes one thing in the owner's repo, the tracking ref of
	// the branch. That does no harm, as each job has a branch of its own.
	release, err := o.lock(ctx)
	if err != nil {
		return local(ctx, err)
	}
	unlock := sync.OnceFunc(release)
	defer unlock()
	fetch := o.repo()
	fetch.settings = anyCommit
	if err := fetch.fetch(ctx, from, commit, jobRefs+branch); err != nil {
		return local(ctx, err)
	}
	push, err := o.network(ctx)
	if err != nil {
		return local(ctx, err)
	}
	// Unlike every other command, git push has the owner's hooks.
	if push.hooks, err = o.relativeHooks(ctx); err != nil {
		return local(ctx, err)
	}
	push.dir = from + pushSuffix
	push.isRoot = true
	push.timeout = pushTimeout
	push.pidFile = pidFile

	// A killed push may have left its worktree.
	if err := o.removeWorktree(ctx, push.dir); err != nil {
		return local(ctx, err)
	}
	defer func() {
		// The removal happens after a cancel too, so it waits for the lock
		// as long as it takes: every holder is bounded by the git timeouts.
		unlock()
		ctx := context.WithoutCancel(ctx)
		err = errors.Join(err, local(ctx, o.locked(ctx, func() error {
			return o.removeWorktree(ctx, push.dir)
		})))
	}()
	// A hook for checkouts may take longer than adding a worktree may.
	add := o.repo()
	if _, err := add.output(ctx, "worktree", "add", "--quiet", "--detach", push.dir, commit); err != nil {
		return local(ctx, err)
	}
	unlock()
	_, err = push.output(ctx, "push", "--quiet", "--no-follow-tags", "--recurse-submodules=no",
		"origin", commit+":refs/heads/"+branch)
	return err
}

// local marks an error as ErrLocal, if there is one. Once ctx is done, it
// does not: what was only stopped has not failed on this machine.
func local(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("%w: %w", ErrLocal, err)
}

// Has tells whether the owner's repo has a commit, given by its full hash.
func (o Owner) Has(ctx context.Context, commit string) (bool, error) {
	return o.repo().has(ctx, commit)
}

func (r repo) has(ctx context.Context, commit string) (bool, error) {
	if err := checkCommit(commit); err != nil {
		return false, err
	}
	res, err := r.run(ctx, "cat-file", "-e", commit)
	if err != nil {
		return false, err
	}
	if res.ExitCode > 1 || res.ExitCode < 0 {
		return false, r.failure(res, "cat-file")
	}
	return res.ExitCode == 0, nil
}

// relativeHooks is the absolute form of a relative core.hooksPath, or "".
// Git would look for it in the worktree it runs in, where the job could
// have replaced the owner's hooks.
func (o Owner) relativeHooks(ctx context.Context) (string, error) {
	// It reads the setting, so it must not have the one that no hook runs by.
	r := o.repo()
	r.hooks = ""
	res, err := r.run(ctx, "config", "--type=path", "--get", "core.hooksPath")
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(res.Stdout, "\n")
	if res.ExitCode != 0 && res.ExitCode != 1 {
		return "", r.failure(res, "config")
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
	if err := RemoveTree(path); err != nil {
		// Git does not forget a worktree that it finds damaged.
		if _, err := SetAside(path); err != nil {
			return err
		}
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

// SetAside moves what cannot be removed out of the way, and leaves it there.
// It returns where it is now.
func SetAside(path string) (string, error) {
	dir, err := os.MkdirTemp(filepath.Dir(path), filepath.Base(path)+".left-")
	if err != nil {
		return "", err
	}
	to := filepath.Join(dir, filepath.Base(path))
	return to, os.Rename(path, to)
}

// RemoveTree removes a directory, also one with directories in it that
// something has made read-only.
func RemoveTree(dir string) error {
	err := os.RemoveAll(dir)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			os.Chmod(path, 0o700)
		}
		return nil // RemoveAll tells what is wrong
	})
	return os.RemoveAll(dir)
}

// maxHead is how large a HEAD may be.
const maxHead = 4 << 10

// inside calls read with the clone's directory, which no path leads out of. It
// is the clone's doing if that fails, so the error is ErrClone.
func (c *Clone) inside(read func(root *os.Root) error) error {
	// The dot keeps it from waiting for a pipe.
	root, err := os.OpenRoot(c.Dir + "/.")
	if err == nil {
		err = errors.Join(read(root), root.Close())
	}
	if err == nil || errors.Is(err, syscall.ENOSPC) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrClone, err)
}

// RemoveStaleLocks removes lock files that a killed git left in the clone, and
// that would be in the builder's way. Nothing may be running in the clone.
func (c *Clone) RemoveStaleLocks() error {
	return c.inside(func(root *os.Root) error {
		// A link instead would lead to other files.
		for _, dir := range []string{".git", ".git/refs"} {
			if info, err := root.Lstat(dir); err != nil {
				return err
			} else if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", dir)
			}
		}
		for _, name := range []string{".git/index.lock", ".git/HEAD.lock"} {
			if err := removeLock(root, name); err != nil {
				return err
			}
		}
		return fs.WalkDir(root.FS(), ".git/refs", func(path string, d fs.DirEntry, err error) error {
			if err == nil && strings.HasSuffix(path, ".lock") {
				err = removeLock(root, path)
			}
			// Git may be packing in the background, and removes directories.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		})
	})
}

func removeLock(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err == nil && info.Mode().IsRegular() {
		err = root.Remove(name)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Branch is the branch that is checked out, or "" when HEAD is detached.
func (c *Clone) Branch() (branch string, err error) {
	err = c.inside(func(root *os.Root) error {
		const name = ".git/HEAD"
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > maxHead {
			return fmt.Errorf("%s is not a regular file of at most %d bytes", name, maxHead)
		}
		text, err := root.ReadFile(name)
		if err != nil {
			return err
		}
		ref, symbolic := strings.CutPrefix(string(text), "ref:")
		if !symbolic {
			return nil
		}
		branch = strings.TrimPrefix(strings.TrimSpace(ref), "refs/heads/")
		if branch == ".invalid" {
			return errors.New("it keeps its refs in tables")
		}
		return nil
	})
	return branch, err
}

// sparse tells whether files may be missing from the clone on purpose.
func (c *Clone) sparse() (sparse bool, err error) {
	err = c.inside(func(root *os.Root) error {
		info, err := root.Lstat(".git/info/sparse-checkout")
		sparse = err == nil && info.Mode().IsRegular()
		return nil
	})
	return sparse, err
}

func (r repo) head(ctx context.Context) (string, error) {
	out, err := r.output(ctx, "rev-parse", "--verify", "HEAD")
	return strings.TrimSpace(out), err
}

func (r repo) branch(ctx context.Context) (string, error) {
	res, err := r.run(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", err
	}
	if res.ExitCode == 1 {
		return "", nil
	}
	if res.ExitCode != 0 {
		return "", r.failure(res, "symbolic-ref")
	}
	return strings.TrimPrefix(strings.TrimSpace(res.Stdout), "refs/heads/"), nil
}

func (r repo) status(ctx context.Context, untracked string) (string, error) {
	out, err := r.output(ctx, "status", "--porcelain", "--ignore-submodules=none", "--untracked-files="+untracked)
	return strings.TrimSuffix(out, "\n"), err
}

func (r repo) ahead(ctx context.Context, base, commit string) (int, error) {
	out, err := r.output(ctx, "rev-list", "--count", base+".."+commit, "--")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

// literal keeps git from taking a path for a pattern. The environment
// variable for that would also change git commands in the owner's hooks.
const literal = ":(literal)"

func diffArgs(base string, format ...string) ([]string, error) {
	if err := checkCommit(base); err != nil {
		return nil, err
	}
	// With --text, a committed .gitattributes cannot hide what a file has.
	args := append([]string{"diff", "--text", "--no-renames", "--no-relative", "--ignore-submodules=none"}, format...)
	return append(args, base, "HEAD", "--"), nil
}

func remoteRef(base string) string { return "refs/remotes/origin/" + base }

// commonDir is the owner's repository. The owner may work in a linked worktree
// of it.
func (o Owner) commonDir(ctx context.Context) (string, error) {
	out, err := o.repo().output(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return strings.TrimSuffix(out, "\n"), err
}

// fetchBase updates baseRef from the owner's origin/<base>, and returns the
// commit that is.
func (r repo) fetchBase(ctx context.Context, o Owner, base string) (string, error) {
	dir, err := o.commonDir(ctx)
	if err != nil {
		return "", err
	}
	if err := r.fetch(ctx, dir, remoteRef(base), baseRef); err != nil {
		return "", err
	}
	want, err := o.repo().output(ctx, "rev-parse", "--verify", remoteRef(base))
	if err != nil {
		return "", err
	}
	got, err := r.output(ctx, "rev-parse", "--verify", baseRef)
	if err != nil {
		return "", err
	}
	if got != want {
		return "", fmt.Errorf("the base is %s after fetching origin/%s, which is %s",
			strings.TrimSpace(got), base, strings.TrimSpace(want))
	}
	return strings.TrimSpace(want), nil
}

// identity matches the settings that decide who a commit is by and how it
// is signed.
const identity = `^(user\.(name|email|signingkey|useconfigonly)|commit\.gpgsign|` +
	`gpg\.(format|program|ssh\.(program|allowedsignersfile|defaultkeycommand)|x509\.program))$`

// copyIdentity gives a new repo the settings in effect in the owner's repo,
// which may come from its own configuration or be included for its path.
func (r repo) copyIdentity(ctx context.Context, o Owner) error {
	return r.copyIdentityFrom(ctx, o.repo())
}

// copyIdentityFrom gives a new repo the identity settings that from has, in
// the scopes given, such as --local, or in all if there are none.
func (r repo) copyIdentityFrom(ctx context.Context, from repo, scope ...string) error {
	want, err := from.config(ctx, identity, scope...)
	if err != nil {
		return err
	}
	for key, values := range want {
		if _, err := r.output(ctx, "config", "--local", "--", key, values[len(values)-1]); err != nil {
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
	if _, ok := validBranches.Load(name); ok {
		return nil
	}
	invalid := fmt.Errorf("%w %q", errInvalidBranch, name)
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
	validBranches.Store(name, true)
	return nil
}

// errInvalidBranch is a name that is not one of a branch.
var errInvalidBranch = errors.New("invalid branch name")

// validBranches are the names that git has accepted: there are few, and each
// is used many times.
var validBranches sync.Map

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
	// one itself. Some commands on checkouts discard files.
	isRoot bool
	// gitDir is the repository if set, whose working tree is dir.
	gitDir string
	// fault is whose doing it is, if set, when git fails or cannot start in
	// dir, and hangs when it takes too long.
	fault, hangs error
	// timeout replaces gitTimeout if set, hooks core.hooksPath.
	timeout time.Duration
	hooks   string
	// pidFile is where the process group is recorded while git runs.
	pidFile string
	// settings are more configuration, as name=value.
	settings []string
	// env is more environment.
	env []string
	// input goes to git's standard input.
	input string
	// secrets are hidden in errors.
	secrets []string
}

// repo is the owner's repository, where no hook runs. Only git push runs the
// owner's hooks: Push sets them for it.
func (o Owner) repo() repo { return repo{dir: o.Dir, hooks: os.DevNull} }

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
		// Adding a worktree would change the format of the owner's repo.
		"-c", "worktree.useRelativePaths=false",
	}
	env = append(env, r.env...)
	if r.hooks != "" {
		argv = append(argv, "-c", "core.hooksPath="+r.hooks)
	}
	for _, setting := range r.settings {
		argv = append(argv, "-c", setting)
	}
	if r.gitDir != "" {
		argv = append(argv, "--git-dir="+r.gitDir, "--work-tree="+dir)
	}
	if r.fault != nil {
		// diskFull knows English.
		env = append(env, "LC_ALL=C")
	}
	var stdin io.Reader
	if r.input != "" {
		stdin = strings.NewReader(r.input)
	}
	res, err := proc.Run(ctx, proc.Cmd{
		Dir:     dir,
		Stdin:   stdin,
		Args:    append(argv, args...),
		Env:     env,
		Timeout: cmp.Or(r.timeout, gitTimeout),
		PIDFile: r.pidFile,
	})
	if err != nil {
		err = fmt.Errorf("git %s: %w", args[0], err)
		if detail := message(res, r.secrets); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		switch {
		case ctx.Err() != nil:
		case r.hangs != nil && errors.Is(err, proc.ErrTimeout):
			err = fmt.Errorf("%w: %w", r.hangs, err)
		case r.fault != nil && cannotStart(err):
			err = fmt.Errorf("%w: %w", r.fault, err)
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
	err := fmt.Errorf("git %s: exit status %d: %s", subcommand, res.ExitCode, message(res, r.secrets))
	if r.fault != nil && !diskFull(res.Stderr) {
		return fmt.Errorf("%w: %w", r.fault, err)
	}
	return err
}

// cannotStart tells whether a command did not start because of the directory
// to run it in. A program that is not installed is something else.
func cannotStart(err error) bool {
	for _, cause := range []error{fs.ErrNotExist, fs.ErrPermission, syscall.ENOTDIR, syscall.ELOOP} {
		if errors.Is(err, cause) {
			return true
		}
	}
	return false
}

// diskFull tells whether git failed for a reason that is not in the repo.
func diskFull(stderr string) bool {
	return strings.Contains(stderr, "No space left on device") || strings.Contains(stderr, "Disk quota exceeded")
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
