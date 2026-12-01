// Package gitx does git operations on the owner's repo and on job clones.
// It never changes the owner's working tree, index or branches: in the
// owner's repo it only writes refs/remotes/origin and refs/factory.
package gitx

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	neturl "net/url"
	"os"
	slashpath "path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// ErrClone means that git failed because of what a job's clone has in it. The
// builder controls the clone, so that says nothing about anything else.
var ErrClone = errors.New("the job's clone cannot be used")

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

// Clone is a job's own repository, which the builder works in. It has no
// remote. The builder controls all of it, so what it says about itself is
// only advice; see Checkout.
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
	// Nobody but the program has been in it yet.
	fresh := repo{dir: partial, isRoot: true}
	// The owner's template may have links, and the owner may want refs in
	// tables. checkContained refuses both.
	start := fresh
	start.settings = []string{"init.defaultRefFormat=files"}
	if _, err := start.output(ctx, "init", "--quiet", "--template="); err != nil {
		return nil, err
	}
	if _, err := fresh.fetchBase(ctx, o, base); err != nil {
		return nil, err
	}
	if err := fresh.copyIdentity(ctx, o); err != nil {
		return nil, err
	}
	for _, setting := range [][2]string{
		// The owner's setting would put a socket into the repository when the
		// builder uses git.
		{"core.fsmonitor", "false"},
		// A commit of the builder would start maintenance, which runs on in
		// the background after the builder.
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
// ancestor makes it fail. The owner's hooks run, but in a temporary worktree:
// they see the job's files, and cannot see or change what the owner is
// working on.
func (o Owner) Push(ctx context.Context, from, commit, branch string) (err error) {
	if err := checkBranch(ctx, branch); err != nil {
		return err
	}
	if err := checkCommit(commit); err != nil {
		return err
	}
	from, err = filepath.Abs(from)
	if err != nil {
		return err
	}
	fetch := o.repo()
	fetch.settings = anyCommit
	if err := fetch.fetch(ctx, from, commit, jobRefs+branch); err != nil {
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
	if _, err := add.output(ctx, "worktree", "add", "--quiet", "--detach", push.dir, commit); err != nil {
		return err
	}
	_, err = push.output(ctx, "push", "--quiet", "--no-follow-tags", "--recurse-submodules=no",
		"origin", commit+":refs/heads/"+branch)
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

// maxRead is how large a file of a clone's repository may be that the program
// reads: the configuration and each ref.
const maxRead = 1 << 20

// monitorSocket is what git calls the socket of its file system monitor. There
// may be one in the repository of a submodule, which has the owner's setting.
const monitorSocket = "fsmonitor--daemon.ipc"

// checkContained refuses a clone's repository that has a part elsewhere, where
// git would write to, too, or one that git could wait for. It is ErrClone.
func checkContained(ctx context.Context, gitDir string) error {
	refused := func(err error) error {
		if ctx.Err() != nil || errors.Is(err, syscall.ENOSPC) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrClone, err)
	}
	err := walk(ctx, gitDir, func(path string, d fs.DirEntry) error {
		switch {
		case d.IsDir():
			return nil
		case d.Type() == fs.ModeSocket && d.Name() == monitorSocket:
			return nil // core.fsmonitor is false, so git does not use it
		case !d.Type().IsRegular() || path == gitDir:
			return fmt.Errorf("%s is not a regular file or a directory", path)
		case shared(gitDir, path):
			return nil
		}
		// Git appends to reflogs, which under another name may be any file.
		info, err := d.Info()
		if err != nil {
			return err
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
			return fmt.Errorf("%s is a hard link: the file has other names", path)
		}
		return nil
	})
	if err != nil {
		return refused(err)
	}
	if err := checkRefs(ctx, gitDir); err != nil {
		return refused(err)
	}
	for _, name := range []string{"commondir", "objects/info/alternates"} {
		path := filepath.Join(gitDir, name)
		if _, err := os.Lstat(path); err == nil {
			return refused(fmt.Errorf("%s leads to another repository", path))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return refused(err)
		}
	}

	// The setting that may name a place for the refs.
	config := filepath.Join(gitDir, "config")
	if info, err := os.Lstat(config); err != nil {
		return refused(err)
	} else if info.Size() > maxRead {
		return refused(fmt.Errorf("%s is larger than %d bytes", config, maxRead))
	}
	text, err := os.ReadFile(config)
	if err != nil {
		return refused(err)
	}
	if !bytes.Contains(bytes.ToLower(text), []byte("refstorage")) {
		return nil
	}
	// Beside the clone, not in it, where git would open its repository.
	r := repo{dir: filepath.Dir(filepath.Dir(gitDir)), isRoot: true, fault: ErrClone, hangs: ErrClone}
	settings, err := r.config(ctx, `^extensions\.refstorage$`, "--file", config)
	if err != nil {
		return err
	}
	for _, kind := range settings["extensions.refstorage"] {
		// Git removes the files that a list of tables names, wherever they are.
		if kind != "files" {
			return refused(fmt.Errorf("%s keeps the refs in %s", config, kind))
		}
	}
	return nil
}

// shared tells whether path is in a directory where a local clone, such as that
// of a submodule, has hard links to the objects of its source. The program's
// git commands only add files to the first and do not write to the second.
func shared(gitDir, path string) bool {
	for _, name := range []string{"objects", "modules"} {
		if strings.HasPrefix(path, filepath.Join(gitDir, name)+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// refsOutside are the refs that git keeps beside the directory refs.
var refsOutside = []string{"HEAD", "ORIG_HEAD", "FETCH_HEAD", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD",
	"BISECT_HEAD", "AUTO_MERGE", "MERGE_AUTOSTASH"}

// checkRefs refuses a ref that stands for a file of the repository that is not
// below refs. There must be no links in the repository.
func checkRefs(ctx context.Context, gitDir string) error {
	for _, name := range refsOutside {
		if err := checkRef(filepath.Join(gitDir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return walk(ctx, filepath.Join(gitDir, "refs"), func(path string, d fs.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		return checkRef(path)
	})
}

func checkRef(file string) error {
	info, err := os.Lstat(file)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", file)
	}
	if info.Size() > maxRead {
		return fmt.Errorf("%s is larger than %d bytes", file, maxRead)
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	target, symbolic := strings.CutPrefix(string(text), "ref:")
	target = strings.Trim(target, " \t\r\n")
	if symbolic && !strings.HasPrefix(slashpath.Clean(target), "refs/") {
		return fmt.Errorf("%s stands for %q, which is not below refs", file, target[:min(len(target), 200)])
	}
	return nil
}

// Refresh gives the clone the owner's identity settings, and as refs for the
// builder the base branch and, if pushed is set, the commit that was pushed
// earlier, as the checkout has them.
func (c *Clone) Refresh(ctx context.Context, o Owner, v *Checkout, pushed bool) error {
	if err := c.repo().copyIdentity(ctx, o); err != nil {
		return err
	}
	if err := c.repo().fetch(ctx, v.Dir, baseRef, baseRef); err != nil {
		return err
	}
	if !pushed {
		return nil
	}
	return c.repo().fetch(ctx, v.Dir, pushedRef, pushedRef)
}

// FastForward brings the clone's branch to a commit of the checkout, if that
// is a descendant and no changed file is in the way.
func (c *Clone) FastForward(ctx context.Context, v *Checkout, commit string) error {
	if err := checkCommit(commit); err != nil {
		return err
	}
	r := c.repo()
	r.settings = slices.Concat(r.settings, anyCommit)
	if err := r.fetch(ctx, v.Dir, commit, jobRef); err != nil {
		return err
	}
	_, err := c.repo().output(ctx, "merge", "--quiet", "--ff-only", "--no-squash", "--no-verify-signatures", "--no-overwrite-ignore", commit)
	return err
}

// RemoveStaleLocks removes lock files that a killed git left in the clone.
// Nothing may be running in the clone.
func (c *Clone) RemoveStaleLocks(ctx context.Context) error {
	dir := filepath.Join(c.Dir, ".git")
	if err := checkContained(ctx, dir); err != nil {
		return err
	}
	err := removeLocks(ctx, dir)
	if err == nil || ctx.Err() != nil || errors.Is(err, syscall.ENOSPC) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrClone, err)
}

func removeLocks(ctx context.Context, dir string) error {
	for _, name := range []string{"index.lock", "HEAD.lock", "config.lock", "packed-refs.lock"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return walk(ctx, filepath.Join(dir, "refs"), func(path string, d fs.DirEntry) error {
		if !d.IsDir() && strings.HasSuffix(path, ".lock") {
			return os.Remove(path)
		}
		return nil
	})
}

// walk is filepath.WalkDir, except that a name below root that is gone when it
// gets there is no error: git may be packing in the background, for which it
// removes files and directories.
func walk(ctx context.Context, root string, fn func(path string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			err = fn(path, d)
		}
		if path != root && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}

// Head is the current commit.
func (c *Clone) Head(ctx context.Context) (string, error) { return c.repo().head(ctx) }

// Branch is the current branch, or "" when HEAD is detached.
func (c *Clone) Branch(ctx context.Context) (string, error) { return c.repo().branch(ctx) }

// Dirty lists uncommitted changes and untracked files, one per line as in
// git status --porcelain. It is "" for a clean tree.
func (c *Clone) Dirty(ctx context.Context) (string, error) { return c.repo().status(ctx, "normal") }

// CommitsAhead counts the commits of HEAD that are not in the base branch.
func (c *Clone) CommitsAhead(ctx context.Context) (int, error) {
	return c.repo().ahead(ctx, baseRef, "HEAD")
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
	args := append([]string{"diff", "--no-renames", "--no-relative", "--ignore-submodules=none"}, format...)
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

// copyIdentity gives the repo the settings in effect in the owner's repo,
// which may come from its own configuration or be included for its path.
func (r repo) copyIdentity(ctx context.Context, o Owner) error {
	want, err := o.repo().config(ctx, identity)
	if err != nil {
		return err
	}
	have, err := r.config(ctx, identity, "--local")
	if err != nil {
		return err
	}
	for key, values := range want {
		last := values[len(values)-1:]
		if slices.Equal(have[key], last) {
			continue
		}
		if _, err := r.output(ctx, "config", "--local", "--replace-all", "--", key, last[0]); err != nil {
			return err
		}
	}
	for key := range have {
		if want[key] != nil {
			continue
		}
		if _, err := r.output(ctx, "config", "--local", "--unset-all", key); err != nil {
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
	// gitDir is the repository if set, whose files are in dir and whose parts
	// are in gitDir, whatever it says itself. Git does not run if it leads
	// elsewhere.
	gitDir string
	// fault is whose doing it is, if set, when git fails or cannot start in
	// dir, and hangs when it takes too long.
	fault, hangs error
	// timeout replaces gitTimeout if set, hooks core.hooksPath.
	timeout time.Duration
	hooks   string
	// settings are more configuration, as name=value.
	settings []string
	// input goes to git's standard input.
	input string
	// secrets are hidden in errors.
	secrets []string
}

func (o Owner) repo() repo { return repo{dir: o.Dir} }

func (c *Clone) repo() repo {
	return repo{dir: c.Dir, isRoot: true, gitDir: filepath.Join(c.Dir, ".git"), hooks: os.DevNull,
		fault: ErrClone, hangs: ErrClone,
		settings: []string{"submodule.recurse=false", "fetch.writeCommitGraph=false", "core.fsmonitor=false",
			// It would write to the paths that the repository has on record.
			"rerere.enabled=false",
			// It is not subject to GIT_ALLOW_PROTOCOL.
			"fetch.bundleURI="}}
}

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
	if r.hooks != "" {
		argv = append(argv, "-c", "core.hooksPath="+r.hooks)
	}
	for _, setting := range r.settings {
		argv = append(argv, "-c", setting)
	}
	if r.gitDir != "" {
		gitDir, err := filepath.Abs(r.gitDir)
		if err != nil {
			return proc.Result{}, err
		}
		if err := checkContained(ctx, gitDir); err != nil {
			return proc.Result{}, err
		}
		argv = append(argv, "--git-dir="+gitDir, "--work-tree="+dir)
		// Reading must not write either, such as the index of an embedded
		// repository, which may be anywhere.
		// The clone's settings may name other places to fetch from, and files
		// to write what those send.
		env = append(env, "GIT_COMMON_DIR="+gitDir, "GIT_OPTIONAL_LOCKS=0", "GIT_ALLOW_PROTOCOL=file")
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
