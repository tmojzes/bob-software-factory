package gitx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Checkout is a repository of the program's own, to verify a job in. It takes
// only commits from the job's clone, as data that git checks, and nothing
// else: no configuration, hooks, attributes, index or files.
type Checkout struct{ Dir string }

const (
	// jobRef is the commit to verify, pushedRef the one pushed before, and
	// originRef one that someone else pushed to the job's branch.
	jobRef    = "refs/factory/job"
	pushedRef = "refs/factory/pushed"
	originRef = "refs/factory/origin"
)

// checkoutConfig is more configuration of a checkout. It keeps the owner's
// own settings, which are for repositories that the owner works in, from
// running hooks or getting in the way.
const checkoutConfig = `[core]
	hooksPath = .git/hooks
	fsmonitor = false
[submodule]
	recurse = false
[merge]
	verifySignatures = false
	directoryRenames = false
[fetch]
	fsckObjects = true
[transfer]
	fsckObjects = true
`

// trusted goes with a fetch from the owner's repository. Its history may have
// flaws that fsck objects to, and is not the job's to change.
var trusted = []string{"fetch.fsckObjects=false"}

// anyCommit goes with a fetch of a commit by its hash.
var anyCommit = []string{"protocol.version=2"}

// NewCheckout makes an empty repository at dst, where nothing may be.
func (o Owner) NewCheckout(ctx context.Context, dst string) (*Checkout, error) {
	dst, err := filepath.Abs(dst)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return nil, err
	}
	v := &Checkout{Dir: dst}
	// Without the owner's template, which may have hooks and attributes. Refs
	// are files, as in a clone, whose Branch reads HEAD: a job's builder
	// works in its task repository until the working stage replaces it.
	r := v.repo()
	r.env = []string{"GIT_DEFAULT_REF_FORMAT=files"}
	if _, err := r.output(ctx, "init", "--quiet", "--template="); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dst, ".git", "hooks"), 0o700); err != nil {
		return nil, err
	}
	if err := appendFile(filepath.Join(dst, ".git", "config"), checkoutConfig); err != nil {
		return nil, err
	}
	return v, v.repo().copyIdentity(ctx, o)
}

func appendFile(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

func (v *Checkout) repo() repo { return repo{dir: v.Dir, isRoot: true} }

// FetchBase fetches the owner's origin/<base> and returns the commit that is.
func (v *Checkout) FetchBase(ctx context.Context, o Owner, base string) (string, error) {
	if err := checkBranch(ctx, base); err != nil {
		return "", err
	}
	r := v.repo()
	r.settings = trusted
	// It reads origin/<base> twice, and fails if that moved in between.
	var commit string
	err := o.locked(ctx, func() (err error) {
		commit, err = r.fetchBase(ctx, o, base)
		return err
	})
	return commit, err
}

// fromClone is the environment of git when it reads a clone. What the clone
// lacks must not be fetched, since the clone says where from, and git would
// write it there.
var fromClone = []string{"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=file"}

// FetchJob fetches the branch from the job's clone and returns the commit
// that is. If that fails, it is the clone's doing, so the error is ErrClone.
func (v *Checkout) FetchJob(ctx context.Context, c *Clone, branch string) (string, error) {
	if err := checkBranch(ctx, branch); err != nil {
		return "", err
	}
	dir, err := filepath.Abs(c.Dir)
	if err != nil {
		return "", err
	}
	r := v.repo()
	r.env = fromClone
	r.fault, r.hangs = ErrClone, ErrClone
	if err := r.fetch(ctx, filepath.Join(dir, ".git"), "refs/heads/"+branch, jobRef); err != nil {
		return "", err
	}
	out, err := r.output(ctx, "rev-parse", "--verify", jobRef+"^{commit}")
	return strings.TrimSpace(out), err
}

// Tip asks the clone which commit its branch is at. It is "" if there is no
// such branch. If that fails, it is the clone's doing, so the error is ErrClone.
func (c *Clone) Tip(ctx context.Context, branch string) (string, error) {
	if err := checkBranch(ctx, branch); err != nil {
		return "", err
	}
	dir, err := filepath.Abs(c.Dir)
	if err != nil {
		return "", err
	}
	// Asking takes no repository of one's own, so it is none. Without --heads,
	// git would look at all other refs, too.
	r := repo{dir: filepath.Dir(dir), isRoot: true, env: fromClone, fault: ErrClone, hangs: ErrClone}
	out, err := r.output(ctx, "ls-remote", "--quiet", "--heads", "--", filepath.Join(dir, ".git"), "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	tip, err := parseRemoteHead(out, branch)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrClone, err)
	}
	return tip, nil
}

// FetchPushed fetches a commit that was pushed earlier, which the owner's
// repository has from that push.
func (v *Checkout) FetchPushed(ctx context.Context, o Owner, commit string) error {
	return v.fetchOwned(ctx, o, commit, pushedRef)
}

// FetchOrigin fetches a commit that someone else pushed to a job's branch,
// which the owner's repository has from FetchBranch.
func (v *Checkout) FetchOrigin(ctx context.Context, o Owner, commit string) error {
	return v.fetchOwned(ctx, o, commit, originRef)
}

// fetchOwned fetches a commit of the owner's repository to ref.
func (v *Checkout) fetchOwned(ctx context.Context, o Owner, commit, ref string) error {
	if err := checkCommit(commit); err != nil {
		return err
	}
	dir, err := o.commonDir(ctx)
	if err != nil {
		return err
	}
	r := v.repo()
	r.settings = slices.Concat(trusted, anyCommit)
	return r.fetch(ctx, dir, commit, ref)
}

// FetchFrom fetches a commit, with its history, from another checkout, which
// something may have run in. If that fails, it is the other checkout's doing,
// so the error is ErrCheckout.
func (v *Checkout) FetchFrom(ctx context.Context, from *Checkout, commit string) error {
	if err := checkCommit(commit); err != nil {
		return err
	}
	dir, err := filepath.Abs(from.Dir)
	if err != nil {
		return err
	}
	r := v.repo()
	r.settings = slices.Concat(trusted, anyCommit)
	r.env = fromClone
	r.fault, r.hangs = ErrCheckout, ErrCheckout
	return r.fetch(ctx, filepath.Join(dir, ".git"), commit, jobRef)
}

// Ahead counts the commits that commit has and base does not.
func (v *Checkout) Ahead(ctx context.Context, base, commit string) (int, error) {
	if err := errors.Join(checkCommit(base), checkCommit(commit)); err != nil {
		return 0, err
	}
	return v.repo().ahead(ctx, base, commit)
}

// Uncommitted lists how the files of the clone differ from commit, which must
// be in the checkout, and the untracked files, one per line as in git status
// --porcelain. It is only advice, and leaves out submodules, and missing files
// of a sparse checkout. If it fails, it is the clone's doing, so the error is
// ErrClone.
//
// It uses the repository of the checkout and an index of its own, so the
// clone's have no say in it. Git runs nothing in embedded repositories.
func (v *Checkout) Uncommitted(ctx context.Context, c *Clone, commit string) (list []string, err error) {
	if err := checkCommit(commit); err != nil {
		return nil, err
	}
	sparse, err := c.sparse()
	if err != nil {
		return nil, err
	}
	// A directory, for the lock that goes with the index. A killed attempt may
	// have left it.
	temp := v.Dir + indexSuffix
	if err := os.RemoveAll(temp); err != nil {
		return nil, err
	}
	if err := os.Mkdir(temp, 0o700); err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(temp)) }()

	r := repo{dir: c.Dir, gitDir: filepath.Join(v.Dir, ".git"), fault: ErrClone, hangs: ErrClone,
		// The checkout's own setting is relative, so the clone's hooks would
		// run when the index changes.
		hooks: os.DevNull,
		env:   slices.Concat(fromClone, []string{"GIT_INDEX_FILE=" + filepath.Join(temp, "index")})}
	if _, err := r.output(ctx, "read-tree", commit); err != nil {
		return nil, err
	}
	// Its exit status is 1 if something differs.
	res, err := r.run(ctx, "update-index", "-q", "--ignore-submodules", "--really-refresh")
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 && res.ExitCode != 1 {
		return nil, r.failure(res, "update-index")
	}
	diff := []string{"diff-files", "--name-status", "--ignore-submodules=all", "-z"}
	if sparse {
		diff = append(diff, "--diff-filter=d")
	}
	out, err := r.output(ctx, diff...)
	if err != nil {
		return nil, err
	}
	// <status> NUL <path> NUL
	for entry := range slices.Chunk(strings.Split(out, "\x00"), 2) {
		if len(entry) == 2 {
			list = append(list, " "+entry[0]+" "+printable(entry[1]))
		}
	}
	out, err = r.output(ctx, "ls-files", "--others", "--exclude-standard", "--directory", "--no-empty-directory", "-z")
	if err != nil {
		return nil, err
	}
	for path := range strings.SplitSeq(out, "\x00") {
		if path != "" {
			list = append(list, "?? "+printable(path))
		}
	}
	return list, nil
}

// Start checks out commit on the branch. If that cannot be done, the reason
// is in the commit, so the error is ErrClone.
func (v *Checkout) Start(ctx context.Context, branch, commit string) error {
	if err := checkBranch(ctx, branch); err != nil {
		return err
	}
	if err := checkCommit(commit); err != nil {
		return err
	}
	r := v.repo()
	r.fault = ErrClone
	_, err := r.output(ctx, "checkout", "--quiet", "--no-track", "-B", branch, commit, "--")
	return err
}

// Has tells whether the checkout has a commit, given by its full hash.
func (v *Checkout) Has(ctx context.Context, commit string) (bool, error) {
	return v.repo().has(ctx, commit)
}

// Related tells whether HEAD and commit have any history in common.
func (v *Checkout) Related(ctx context.Context, commit string) (bool, error) {
	return v.ask(ctx, commit, "merge-base", commit, "HEAD")
}

// Contains tells whether commit, which the checkout must have, is HEAD or an
// ancestor of it.
func (v *Checkout) Contains(ctx context.Context, commit string) (bool, error) {
	return v.ask(ctx, commit, "merge-base", "--is-ancestor", commit, "HEAD")
}

// ask runs a git command about commit that answers with its exit status.
func (v *Checkout) ask(ctx context.Context, commit string, args ...string) (bool, error) {
	if err := checkCommit(commit); err != nil {
		return false, err
	}
	res, err := v.repo().run(ctx, args...)
	if err != nil {
		return false, err
	}
	if res.ExitCode > 1 || res.ExitCode < 0 {
		return false, v.repo().failure(res, args[0])
	}
	return res.ExitCode == 0, nil
}

// Conflict is why a merge is not possible.
type Conflict struct {
	// Paths are the files that have a conflict. There may be none, as for a
	// directory that was split.
	Paths []string
	// Output is what git says about it.
	Output string
}

// Merge merges commit into HEAD, unless HEAD contains it already. message is
// for the merge commit. A conflict is not an error, but the checkout is of no
// more use.
func (v *Checkout) Merge(ctx context.Context, commit, message string) (*Conflict, error) {
	return v.merge(ctx, v.repo(), commit, message)
}

// MergeWork is Merge for a commit that a worker made. If git fails for what
// the commit has in it, such as paths that this file system cannot hold, it is
// the worker's doing, so the error is ErrClone. Renew or Undo makes the
// checkout of use again.
func (v *Checkout) MergeWork(ctx context.Context, commit, message string) (*Conflict, error) {
	r := v.repo()
	r.fault = ErrClone
	return v.merge(ctx, r, commit, message)
}

// merge is Merge, with r running the merge itself.
func (v *Checkout) merge(ctx context.Context, r repo, commit, message string) (*Conflict, error) {
	contained, err := v.Contains(ctx, commit)
	if err != nil || contained {
		return nil, err
	}
	// The flags undo the owner's configuration that would refuse the merge,
	// make it something else, or hide a conflict behind a recorded
	// resolution.
	res, err := r.run(ctx, "merge", "--no-edit", "--ff", "--no-autostash",
		"--no-rerere-autoupdate", "-m", message, commit)
	if err != nil || res.ExitCode == 0 {
		return nil, err
	}
	failure := r.failure(res, "merge")
	out, err := v.repo().output(ctx, "ls-files", "--unmerged", "-z")
	if err != nil {
		return nil, errors.Join(failure, err)
	}
	conflict := &Conflict{Output: strings.TrimSpace(res.Stdout + res.Stderr)}
	// <mode> SP <object> SP <stage> TAB <path> NUL, sorted by path
	for entry := range strings.SplitSeq(out, "\x00") {
		if _, path, ok := strings.Cut(entry, "\t"); ok {
			conflict.Paths = append(conflict.Paths, path)
		}
	}
	conflict.Paths = slices.Compact(conflict.Paths)
	if conflict.Paths != nil {
		return conflict, nil
	}
	// A merge that only could not be committed ends with another status.
	if _, err := os.Lstat(filepath.Join(v.Dir, ".git", "MERGE_HEAD")); err != nil || res.ExitCode != 1 {
		return nil, failure
	}
	return conflict, nil
}

// Renew replaces all files by those of HEAD. A merge leaves the files it does
// not change as they were, also if HEAD has new attributes for them. It also
// ends a merge that is not finished.
func (v *Checkout) Renew(ctx context.Context) error {
	return v.renew(ctx, "HEAD")
}

// Undo moves the current branch back to commit, which the checkout must have,
// and replaces all files by those of commit, as Renew does. It is for a merge
// that must not count.
func (v *Checkout) Undo(ctx context.Context, commit string) error {
	if err := checkCommit(commit); err != nil {
		return err
	}
	return v.renew(ctx, commit)
}

// renew replaces all files by those of commit, and moves the current branch
// there.
func (v *Checkout) renew(ctx context.Context, commit string) error {
	entries, err := os.ReadDir(v.Dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(v.Dir, entry.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(v.Dir, ".git", "index")); err != nil {
		return err
	}
	_, err = v.repo().output(ctx, "reset", "--quiet", "--hard", commit, "--")
	return err
}

// Head is the current commit.
func (v *Checkout) Head(ctx context.Context) (string, error) { return v.repo().head(ctx) }

// Branch is the current branch, or "" when HEAD is detached.
func (v *Checkout) Branch(ctx context.Context) (string, error) { return v.repo().branch(ctx) }

// Dirty lists uncommitted changes and untracked files, one per line as in git
// status --porcelain. It is "" for a clean tree.
func (v *Checkout) Dirty(ctx context.Context) (string, error) {
	return v.repo().status(ctx, "normal")
}

// ErrCheckout means that git failed because of what has become of a checkout.
var ErrCheckout = errors.New("the checkout is broken")

// After is how something that ran in a checkout left it.
type After struct {
	Branch, Head string
	// Changes are those of tracked files, as by Dirty.
	Changes string
}

// After looks at a checkout that something ran in. That can have done
// anything to it, so git failing there is ErrCheckout.
func (v *Checkout) After(ctx context.Context) (After, error) {
	r := v.repo()
	r.fault = ErrCheckout
	var a After
	var err error
	if a.Changes, err = r.status(ctx, "no"); err != nil {
		return After{}, err
	}
	if a.Branch, err = r.branch(ctx); err != nil {
		return After{}, err
	}
	a.Head, err = r.head(ctx)
	return a, err
}

// ChangedPaths lists the files that differ between base, which HEAD must
// contain, and HEAD. A renamed file is listed under both names.
func (v *Checkout) ChangedPaths(ctx context.Context, base string) ([]string, error) {
	args, err := diffArgs(base, "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	out, err := v.repo().output(ctx, args...)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), nil
}

// ChangedSince lists the files that HEAD changed since its history and that
// of commit went apart: what commit would be merged with.
func (v *Checkout) ChangedSince(ctx context.Context, commit string) ([]string, error) {
	if err := checkCommit(commit); err != nil {
		return nil, err
	}
	out, err := v.repo().output(ctx, "diff", "--text", "--no-renames", "--no-relative", "--ignore-submodules=none",
		"--name-only", "-z", commit+"...HEAD", "--")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), nil
}

// Diff is the patch from base, which HEAD must contain, to HEAD, limited to
// paths if any are given. Paths are literal, not patterns.
func (v *Checkout) Diff(ctx context.Context, base string, paths ...string) (string, error) {
	args, err := diffArgs(base, "--patch", "--no-color", "--no-ext-diff", "--no-textconv")
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		args = append(args, literal+path)
	}
	return v.repo().output(ctx, args...)
}

// Link is a symbolic link that a job may not commit.
type Link struct{ Path, Target, Why string }

func (l Link) String() string {
	return fmt.Sprintf("%s -> %s (%s)", printable(l.Path), printable(l.Target), l.Why)
}

func printable(s string) string {
	if quoted := strconv.Quote(s); quoted != `"`+s+`"` {
		return quoted
	}
	return s
}

// BadLinks lists the symbolic links in HEAD through which a gate could find
// what is not in the commit. Those are the links that HEAD adds or changes
// compared with base, unless they plainly lead further down and are checked
// out as they are, and those that lead outside the checkout on the file
// system. A link that led outside in base, too, is none of them. The checkout
// must be fresh.
func (v *Checkout) BadLinks(ctx context.Context, base string) ([]Link, error) {
	if err := checkCommit(base); err != nil {
		return nil, err
	}
	links, err := v.links(ctx, "HEAD")
	if err != nil || len(links) == 0 {
		return nil, err
	}
	before, err := v.links(ctx, base)
	if err != nil {
		return nil, err
	}
	// Relative to this, no path is too long, and none leads out.
	root, err := os.OpenRoot(v.Dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	look, err := onDisk(root)
	if err != nil {
		return nil, err
	}
	var bad []Link
	for _, path := range slices.Sorted(maps.Keys(links)) {
		target := links[path]
		why, was := "", ""
		if old, ok := before[path]; ok && old == target {
			was = follow(path, inTree(before))
		} else if why = notPlain(target); why == "" {
			if got, err := root.Readlink(path); err != nil || got != target {
				why = "is not checked out like that"
			}
		}
		if why == "" {
			why = follow(path, look)
		}
		if why != "" && (was == "" || was == loops && why != loops) {
			bad = append(bad, Link{Path: path, Target: target, Why: why})
		}
	}
	return bad, nil
}

// notPlain tells why a link to target may not be added.
func notPlain(target string) string {
	switch {
	case strings.Contains(target, "\x00"), !utf8.ValidString(target):
		return "has a target that is not text"
	case strings.HasPrefix(target, "/"):
		return "leads to an absolute path"
	case slices.Contains(strings.Split(target, "/"), ".."):
		return "has .. in its target"
	}
	return ""
}

const linkMode = "120000"

// links maps all symbolic links of a commit to their targets.
func (v *Checkout) links(ctx context.Context, commit string) (map[string]string, error) {
	out, err := v.repo().output(ctx, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	var paths []string
	var objects strings.Builder
	for entry := range strings.SplitSeq(out, "\x00") {
		// <mode> SP <type> SP <object> TAB <path>
		info, path, _ := strings.Cut(entry, "\t")
		if fields := strings.Fields(info); len(fields) == 3 && fields[0] == linkMode {
			paths = append(paths, path)
			fmt.Fprintln(&objects, fields[2])
		}
	}
	links := map[string]string{}
	if paths == nil {
		return links, nil
	}
	r := v.repo()
	r.input = objects.String()
	contents, err := r.output(ctx, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		// <object> SP blob SP <size> LF <content> LF
		header, rest, _ := strings.Cut(contents, "\n")
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[1] != "blob" {
			return nil, fmt.Errorf("git cat-file: unexpected %q", header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size >= len(rest) {
			return nil, fmt.Errorf("git cat-file: unexpected %q", header)
		}
		links[path], contents = rest[:size], rest[size+1:]
	}
	return links, nil
}

// maxLinks is how many links one may lead through, as for the Linux kernel.
const maxLinks = 40

// loops is what follow says of a link that leads nowhere.
const loops = "leads in a loop"

// A lookup tells what follow meets at a path: the target, if it is a link, and
// why it must not be there, if so. What does not exist is like a directory.
type lookup func(path string) (target, why string)

// inTree looks links up in a commit.
func inTree(links map[string]string) lookup {
	return func(path string) (string, string) {
		if path == ".git" {
			return "", "leads into .git"
		}
		return links[path], ""
	}
}

// onDisk looks links up in a checkout, as the file system has them.
func onDisk(root *os.Root) (lookup, error) {
	git, err := root.Lstat(".git")
	if err != nil {
		return nil, err
	}
	return func(path string) (string, string) {
		info, err := root.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			return "", ""
		case err != nil:
			return "", "cannot be followed"
		case os.SameFile(info, git):
			return "", "leads into .git"
		case info.Mode()&fs.ModeSymlink == 0:
			return "", ""
		}
		target, err := root.Readlink(path)
		if err != nil {
			return "", "cannot be followed"
		}
		return target, ""
	}, nil
}

// follow tells why following the link at path, one name after the other, ends
// up outside the tree that look knows, or "" if it does not.
func follow(path string, look lookup) string {
	var at []string
	rest := strings.Split(path, "/")
	for followed := 0; len(rest) > 0; {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if len(at) == 0 {
				return "leads outside the repository"
			}
			at = at[:len(at)-1]
			continue
		}
		at = append(slices.Clip(at), name)
		target, why := look(strings.Join(at, "/"))
		if why != "" {
			return why
		}
		if target == "" {
			continue
		}
		if followed++; followed > maxLinks {
			return loops
		}
		if strings.HasPrefix(target, "/") {
			return "leads to an absolute path"
		}
		at = at[:len(at)-1]
		rest = append(strings.Split(target, "/"), rest...)
	}
	return ""
}
