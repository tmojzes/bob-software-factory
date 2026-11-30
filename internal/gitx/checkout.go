package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Checkout is a repository of the program's own, to verify a job in. It takes
// only commits from the job's clone, as data that git checks, and nothing
// else: no configuration, hooks, attributes, index or files.
type Checkout struct{ Dir string }

const (
	// jobRef is the commit to verify, and pushedRef the one pushed before.
	// A clone has the latter too.
	jobRef    = "refs/factory/job"
	pushedRef = "refs/factory/pushed"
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
	// Without the owner's template, which may have hooks and attributes.
	if _, err := v.repo().output(ctx, "init", "--quiet", "--template="); err != nil {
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
	return r.fetchBase(ctx, o, base)
}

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
	r.ofClone = true
	if err := r.fetch(ctx, filepath.Join(dir, ".git"), "refs/heads/"+branch, jobRef); err != nil {
		return "", err
	}
	out, err := r.output(ctx, "rev-parse", "--verify", jobRef+"^{commit}")
	return strings.TrimSpace(out), err
}

// FetchPushed fetches a commit that was pushed earlier, which the owner's
// repository has from that push.
func (v *Checkout) FetchPushed(ctx context.Context, o Owner, commit string) error {
	if err := checkCommit(commit); err != nil {
		return err
	}
	dir, err := o.commonDir(ctx)
	if err != nil {
		return err
	}
	r := v.repo()
	r.settings = slices.Concat(trusted, anyCommit)
	return r.fetch(ctx, dir, commit, pushedRef)
}

// Ahead counts the commits that commit has and base does not.
func (v *Checkout) Ahead(ctx context.Context, base, commit string) (int, error) {
	if err := errors.Join(checkCommit(base), checkCommit(commit)); err != nil {
		return 0, err
	}
	return v.repo().ahead(ctx, base, commit)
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
	res, err := v.repo().run(ctx, "checkout", "--quiet", "--no-track", "-B", branch, commit, "--")
	if err != nil || res.ExitCode == 0 {
		return err
	}
	r := v.repo()
	r.ofClone = true
	return r.failure(res, "checkout")
}

// Related tells whether HEAD and commit have any history in common.
func (v *Checkout) Related(ctx context.Context, commit string) (bool, error) {
	return v.ask(ctx, commit, "merge-base", commit, "HEAD")
}

// Contains tells whether commit is HEAD or an ancestor of it.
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

// Merge merges commit into HEAD, unless HEAD contains it already. message is
// for the merge commit. A conflict is not an error: conflicts are the files
// that have one, and the checkout is of no more use.
func (v *Checkout) Merge(ctx context.Context, commit, message string) (conflicts []string, err error) {
	contained, err := v.Contains(ctx, commit)
	if err != nil || contained {
		return nil, err
	}
	// The flags undo the owner's configuration that would refuse the merge,
	// make it something else, or hide a conflict behind a recorded
	// resolution.
	res, err := v.repo().run(ctx, "merge", "--quiet", "--no-edit", "--ff", "--no-autostash",
		"--no-rerere-autoupdate", "-m", message, commit)
	if err != nil {
		return nil, err
	}
	if res.ExitCode == 0 {
		return nil, nil
	}
	out, err := v.repo().output(ctx, "ls-files", "--unmerged", "-z")
	if err != nil {
		return nil, errors.Join(v.repo().failure(res, "merge"), err)
	}
	// <mode> SP <object> SP <stage> TAB <path> NUL, sorted by path
	for entry := range strings.SplitSeq(out, "\x00") {
		if _, path, ok := strings.Cut(entry, "\t"); ok {
			conflicts = append(conflicts, path)
		}
	}
	if conflicts == nil {
		return nil, v.repo().failure(res, "merge")
	}
	return slices.Compact(conflicts), nil
}

// Renew replaces all files by those of HEAD. A merge leaves the files it does
// not change as they were, also if HEAD has new attributes for them.
func (v *Checkout) Renew(ctx context.Context) error {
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
	_, err = v.repo().output(ctx, "reset", "--quiet", "--hard")
	return err
}

// Head is the current commit.
func (v *Checkout) Head(ctx context.Context) (string, error) { return v.repo().head(ctx) }

// Branch is the current branch, or "" when HEAD is detached.
func (v *Checkout) Branch(ctx context.Context) (string, error) { return v.repo().branch(ctx) }

// Dirty is Clone.Dirty.
func (v *Checkout) Dirty(ctx context.Context) (string, error) {
	return v.repo().status(ctx, "normal")
}

// TrackedChanges is Dirty without untracked files.
func (v *Checkout) TrackedChanges(ctx context.Context) (string, error) {
	return v.repo().status(ctx, "no")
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

// BadLinks lists the symbolic links that HEAD adds or changes compared with
// base and that lead outside its tree, where a check would find what is not
// in the commit.
func (v *Checkout) BadLinks(ctx context.Context, base string) ([]Link, error) {
	args, err := diffArgs(base, "--raw", "--no-abbrev", "-z")
	if err != nil {
		return nil, err
	}
	out, err := v.repo().output(ctx, args...)
	if err != nil {
		return nil, err
	}
	// :<mode> SP <mode> SP <object> SP <object> SP <status> NUL <path> NUL
	var changed []string
	fields := strings.Split(out, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		if info := strings.Fields(fields[i]); len(info) == 5 && info[1] == linkMode {
			changed = append(changed, fields[i+1])
		} else if len(info) != 5 {
			return nil, fmt.Errorf("git diff: unexpected entry %q", fields[i])
		}
	}
	if changed == nil {
		return nil, nil
	}
	links, err := v.links(ctx)
	if err != nil {
		return nil, err
	}
	var bad []Link
	for _, path := range changed {
		target, ok := links[path]
		if !ok {
			return nil, fmt.Errorf("git has no link %q in HEAD", path)
		}
		if why := leadsOutside(links, path); why != "" {
			bad = append(bad, Link{Path: path, Target: target, Why: why})
		}
	}
	return bad, nil
}

const linkMode = "120000"

// links maps all symbolic links in HEAD to their targets.
func (v *Checkout) links(ctx context.Context) (map[string]string, error) {
	out, err := v.repo().output(ctx, "ls-tree", "-r", "-z", "--full-tree", "HEAD")
	if err != nil {
		return nil, err
	}
	links := map[string]string{}
	for entry := range strings.SplitSeq(out, "\x00") {
		// <mode> SP <type> SP <object> TAB <path>
		info, path, _ := strings.Cut(entry, "\t")
		fields := strings.Fields(info)
		if len(fields) != 3 || fields[0] != linkMode {
			continue
		}
		if links[path], err = v.repo().output(ctx, "cat-file", "blob", fields[2]); err != nil {
			return nil, err
		}
	}
	return links, nil
}

// maxLinks is how many links one may lead through, as for the Linux kernel.
const maxLinks = 40

// leadsOutside tells why following the link at path ends up outside the tree
// that has these links, or "" if it does not.
func leadsOutside(links map[string]string, path string) string {
	// Where the file system ignores case, a link is found by any spelling.
	folded := map[string]string{}
	for p, target := range links {
		folded[strings.ToLower(p)] = target
	}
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
		here := strings.Join(at, "/")
		if strings.EqualFold(at[0], ".git") {
			return "leads into .git"
		}
		target, ok := links[here]
		if !ok {
			target, ok = folded[strings.ToLower(here)]
		}
		if !ok {
			continue
		}
		if followed++; followed > maxLinks {
			return "leads in a loop"
		}
		if strings.HasPrefix(target, "/") {
			return "leads to an absolute path"
		}
		at = at[:len(at)-1]
		rest = append(strings.Split(target, "/"), rest...)
	}
	return ""
}
