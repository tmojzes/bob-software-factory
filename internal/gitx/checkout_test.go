package gitx

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tmojzes/bob-software-factory/internal/proc"
)

// checkout makes a new, empty checkout.
func (f *fixture) checkout() *Checkout {
	f.t.Helper()
	dir := filepath.Join(f.root, "verify")
	if err := os.RemoveAll(dir); err != nil {
		f.t.Fatal(err)
	}
	v, err := f.owner.NewCheckout(f.t.Context(), dir)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

// started makes a checkout of what the clone has.
func (f *fixture) started(c *Clone) (v *Checkout, base string) {
	f.t.Helper()
	v = f.checkout()
	base, err := v.FetchBase(f.t.Context(), f.owner, "main")
	if err != nil {
		f.t.Fatal(err)
	}
	work, err := v.FetchJob(f.t.Context(), c, job)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := v.Start(f.t.Context(), job, work); err != nil {
		f.t.Fatal(err)
	}
	return v, base
}

// merged makes a checkout of what the clone has, with the base merged.
func (f *fixture) merged(c *Clone) (v *Checkout, base string) {
	f.t.Helper()
	v, base = f.started(c)
	conflict, err := v.Merge(f.t.Context(), base, "Merge branch 'main'")
	if conflict != nil || err != nil {
		f.t.Fatal(conflict, err)
	}
	return v, base
}

func wantClean(t *testing.T, v *Checkout) {
	t.Helper()
	if dirty, err := v.Dirty(t.Context()); dirty != "" || err != nil {
		t.Errorf("dirty %q, %v", dirty, err)
	}
}

func TestCheckoutTakesOnlyCommits(t *testing.T) {
	f := newFixture(t)
	// The owner's settings for other repositories.
	template := filepath.Join(f.root, "template")
	writeScript(t, filepath.Join(template, "hooks", "post-checkout"), "echo template >> "+f.root+"/hooks-ran\n")
	writeFile(t, filepath.Join(template, "info", "attributes"), "* filter=broken\n")
	hooks := filepath.Join(f.root, "hooks")
	writeScript(t, filepath.Join(hooks, "post-checkout"), "echo global >> "+f.root+"/hooks-ran\n")
	writeScript(t, filepath.Join(hooks, "pre-merge-commit"), "exit 1\n")
	for key, value := range map[string]string{"init.templateDir": template, "core.hooksPath": hooks, "core.fsmonitor": "true",
		"submodule.recurse": "true", "merge.verifySignatures": "true", "merge.ff": "only", "core.editor": "false", "merge.autoStash": "true"} {
		git(t, f.root, "config", "--global", key, value)
	}
	c := f.clone()
	commit(t, c.Dir, "b.txt", "b\n")
	git(t, c.Dir, "config", "branch."+job+".mergeOptions", "--strategy=ours --squash")
	writeFile(t, filepath.Join(c.Dir, "untracked.txt"), "x")
	f.upstream("a.txt", "a\n")
	f.fetch()
	if err := os.RemoveAll(filepath.Join(f.root, "hooks-ran")); err != nil {
		t.Fatal(err)
	}

	v, base := f.merged(c)
	wantClean(t, v)
	if want := git(t, f.origin, "rev-parse", "main"); base != want {
		t.Errorf("base %s, want %s", base, want)
	}
	if got := git(t, v.Dir, "ls-files"); got != ".factory.yml\nTaskfile.yml\na.txt\nb.txt" {
		t.Errorf("files:\n%s", got)
	}
	if contained, err := v.Contains(t.Context(), base); !contained || err != nil {
		t.Errorf("base is an ancestor: %v, %v", contained, err)
	}
	if got := git(t, v.Dir, "log", "-1", "--format=%s"); got != "Merge branch 'main'" {
		t.Errorf("merge message %q", got)
	}
	if branch, err := v.Branch(t.Context()); branch != job || err != nil {
		t.Errorf("branch %q, %v", branch, err)
	}
	for _, name := range []string{"untracked.txt", ".git/info/attributes"} {
		if _, err := os.Stat(filepath.Join(v.Dir, name)); err == nil {
			t.Errorf("%s is there", name)
		}
	}
	if _, err := os.Stat(filepath.Join(f.root, "hooks-ran")); err == nil {
		t.Error("a hook ran")
	}
	// Merging again changes nothing.
	head := git(t, v.Dir, "rev-parse", "HEAD")
	if conflict, err := v.Merge(t.Context(), base, "again"); conflict != nil || err != nil || git(t, v.Dir, "rev-parse", "HEAD") != head {
		t.Error(conflict, err)
	}
	if _, err := f.owner.NewCheckout(t.Context(), v.Dir); err == nil {
		t.Error("a checkout was made over another")
	}
}

func TestAhead(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	v, base := f.started(c)
	if n, err := v.Ahead(t.Context(), base, git(t, v.Dir, "rev-parse", "HEAD")); n != 0 || err != nil {
		t.Errorf("%d, %v", n, err)
	}
	commit(t, c.Dir, "a.txt", "a\n")
	commit(t, c.Dir, "b.txt", "b\n")
	f.upstream("theirs.txt", "x")
	f.fetch()
	if n, err := c.CommitsAhead(t.Context()); n != 2 || err != nil {
		t.Errorf("clone: %d, %v", n, err)
	}
	v, base = f.started(c)
	if n, err := v.Ahead(t.Context(), base, git(t, v.Dir, "rev-parse", "HEAD")); n != 2 || err != nil {
		t.Errorf("%d, %v", n, err)
	}
	if _, err := v.Ahead(t.Context(), "--all", "HEAD"); err == nil {
		t.Error("names that are not hashes are accepted")
	}
}

func TestMergeConflict(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "a.txt", "ours\n")
	commit(t, c.Dir, "odd name", "ours\n")
	commit(t, c.Dir, "fine.txt", "ours\n")
	// Settings of the clone that would hide the conflict.
	writeFile(t, filepath.Join(c.Dir, ".git", "info", "attributes"), "* merge=keep\n")
	git(t, c.Dir, "config", "merge.keep.driver", "true")
	f.upstream("a.txt", "theirs\n")
	f.upstream("odd name", "theirs\n")
	f.fetch()
	v, base := f.started(c)
	conflict, err := v.Merge(t.Context(), base, "m")
	if err != nil || conflict == nil || !slices.Equal(conflict.Paths, []string{"a.txt", "odd name"}) {
		t.Fatalf("%+v, %v", conflict, err)
	}
	// The builder gets the base to merge.
	if err := c.Refresh(t.Context(), f.owner, v, false); err != nil {
		t.Fatal(err)
	}
	if got := git(t, c.Dir, "rev-parse", "refs/factory/base"); got != base {
		t.Errorf("the clone's base is %s, want %s", got, base)
	}
}

func TestConflictWithoutFiles(t *testing.T) {
	f := newFixture(t)
	f.upstream("d/a", "the first file\nwith its lines\nto be recognised\n")
	f.upstream("d/b", "another file\nwhose lines\nare different\n")
	f.fetch()
	c := f.clone()
	for _, dir := range []string{"e", "f"} {
		if err := os.Mkdir(filepath.Join(c.Dir, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git(t, c.Dir, "mv", "d/a", "e/a")
	git(t, c.Dir, "mv", "d/b", "f/b")
	git(t, c.Dir, "commit", "--quiet", "-m", "split")
	f.upstream("d/c", "new\n")
	f.fetch()
	v, base := f.started(c)
	// As it would be without the checkout's own configuration.
	git(t, v.Dir, "config", "merge.directoryRenames", "conflict")
	conflict, err := v.Merge(t.Context(), base, "m")
	if err != nil || conflict == nil || len(conflict.Paths) != 0 || !strings.Contains(conflict.Output, "CONFLICT (directory rename split)") {
		t.Errorf("%+v, %v", conflict, err)
	}
}

func TestMergeFailureIsNotAConflict(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "b.txt", "b\n")
	f.upstream("a.txt", "a\n")
	f.fetch()
	git(t, f.root, "config", "--global", "commit.gpgSign", "true")
	git(t, f.root, "config", "--global", "gpg.program", "false")
	v, base := f.started(c)
	conflict, err := v.Merge(t.Context(), base, "m")
	if conflict != nil || err == nil || errors.Is(err, ErrClone) {
		t.Errorf("%+v, %v", conflict, err)
	}
}

func TestRelated(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, c.Dir, "checkout", "--quiet", "--orphan", "new")
	commit(t, c.Dir, "a.txt", "a\n")
	git(t, c.Dir, "branch", "--quiet", "--force", job, "new")
	v, base := f.started(c)
	if related, err := v.Related(t.Context(), base); related || err != nil {
		t.Errorf("%v, %v", related, err)
	}
	if contained, err := v.Contains(t.Context(), base); contained || err != nil {
		t.Errorf("%v, %v", contained, err)
	}
	if _, err := v.Contains(t.Context(), strings.Repeat("0", 40)); err == nil {
		t.Error("a commit that does not exist: no error")
	}
}

func TestRenewAppliesNewAttributes(t *testing.T) {
	f := newFixture(t)
	f.upstream("a.txt", "one\n")
	f.fetch()
	c := f.clone()
	commit(t, c.Dir, "b.txt", "b\n")
	f.upstream(".gitattributes", "a.txt text eol=crlf\n")
	f.fetch()
	v, _ := f.merged(c)
	writeFile(t, filepath.Join(v.Dir, "dir", "untracked"), "x")
	if err := v.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantClean(t, v)
	if got := readFile(t, filepath.Join(v.Dir, "a.txt")); got != "one\r\n" {
		t.Errorf("a.txt is %q", got)
	}
}

// The clone's repository cannot change what the checkout sees.
func TestCheckoutSeesEveryChange(t *testing.T) {
	for name, hide := range map[string]func(t *testing.T, c *Clone){
		"nothing hidden": func(t *testing.T, c *Clone) {},
		"replaced tree": func(t *testing.T, c *Clone) {
			git(t, c.Dir, "replace", "HEAD^{tree}", "refs/factory/base^{tree}")
		},
		"moved base": func(t *testing.T, c *Clone) { git(t, c.Dir, "update-ref", "refs/factory/base", "HEAD") },
		"no base":    func(t *testing.T, c *Clone) { git(t, c.Dir, "update-ref", "-d", "refs/factory/base") },
		"core.worktree": func(t *testing.T, c *Clone) {
			git(t, c.Dir, "config", "core.worktree", t.TempDir())
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := f.clone()
			commit(t, c.Dir, "Taskfile.yml", "weakened\n")
			hide(t, c)
			v, base := f.merged(c)
			paths, err := v.ChangedPaths(t.Context(), base)
			if err != nil || !slices.Equal(paths, []string{"Taskfile.yml"}) {
				t.Errorf("changed paths %q, %v", paths, err)
			}
			if diff, err := v.Diff(t.Context(), base, "Taskfile.yml"); err != nil || !strings.Contains(diff, "+weakened\n") {
				t.Errorf("diff %q, %v", diff, err)
			}
		})
	}
}

func TestBrokenClones(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, c *Clone){
		"no repository": func(t *testing.T, c *Clone) { os.RemoveAll(filepath.Join(c.Dir, ".git")) },
		"no clone":      func(t *testing.T, c *Clone) { os.RemoveAll(c.Dir) },
		"bad config":    func(t *testing.T, c *Clone) { writeFile(t, filepath.Join(c.Dir, ".git", "config"), "[") },
		"no branch":     func(t *testing.T, c *Clone) { git(t, c.Dir, "update-ref", "-d", "refs/heads/"+job) },
		"grafts": func(t *testing.T, c *Clone) {
			head := git(t, c.Dir, "rev-parse", "HEAD")
			writeFile(t, filepath.Join(c.Dir, ".git", "info", "grafts"), git(t, c.Dir, "rev-parse", "refs/factory/base")+" "+head+"\n")
		},
		"changed object": func(t *testing.T, c *Clone) {
			object := func(rev string) string {
				hash := git(t, c.Dir, "rev-parse", rev)
				return filepath.Join(c.Dir, ".git", "objects", hash[:2], hash[2:])
			}
			content := readFile(t, object("HEAD:Taskfile.yml"))
			path := object("HEAD:a.txt")
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			writeFile(t, path, content)
		},
		"object that git refuses": func(t *testing.T, c *Clone) {
			blob := git(t, c.Dir, "rev-parse", "HEAD:a.txt")
			cmd := exec.Command("sh", "-c", `printf '100644 blob `+blob+`\t.GIT\n' | git mktree | xargs git commit-tree -p HEAD -m evil | xargs git update-ref refs/heads/`+job)
			cmd.Dir = c.Dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := f.clone()
			commit(t, c.Dir, "a.txt", "a\n")
			damage(t, c)
			v := f.checkout()
			if _, err := v.FetchBase(t.Context(), f.owner, "main"); err != nil {
				t.Fatal(err)
			}
			if _, err := v.FetchJob(t.Context(), c, job); !errors.Is(err, ErrClone) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestCloneThatMakesGitHang(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	writeFile(t, filepath.Join(c.Dir, ".git", "info", "attributes"), "* filter=slow\n")
	git(t, c.Dir, "config", "filter.slow.clean", "sleep 60; cat")
	writeFile(t, filepath.Join(c.Dir, "Taskfile.yml"), "changed\n")
	old := gitTimeout
	gitTimeout = time.Second
	t.Cleanup(func() { gitTimeout = old })
	if _, err := c.Dirty(t.Context()); !errors.Is(err, ErrClone) || !errors.Is(err, proc.ErrTimeout) {
		t.Errorf("err = %v", err)
	}
}

func TestDiskFullIsNotTheClonesFault(t *testing.T) {
	c := &Clone{Dir: t.TempDir()}
	for stderr, want := range map[string]bool{
		"fatal: bad config line 1":                                   true,
		"error: unable to write file x: No space left on device":     false,
		"fatal: cannot create directory at 'x': Disk quota exceeded": false,
	} {
		err := c.repo().failure(proc.Result{ExitCode: 128, Stderr: stderr}, "fetch")
		if errors.Is(err, ErrClone) != want {
			t.Errorf("%v", err)
		}
	}
}

func TestOldFlawsInBaseAreNotTheJobs(t *testing.T) {
	f := newFixture(t)
	// A tree with a zero-padded mode, as old tools wrote them.
	blob, err := hex.DecodeString(git(t, f.other, "rev-parse", "HEAD:Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(f.root, "tree")
	writeFile(t, tree, "0100644 old\x00"+string(blob))
	old := git(t, f.other, "commit-tree", git(t, f.other, "hash-object", "-t", "tree", "-w", "--literally", tree), "-p", "HEAD", "-m", "old")
	git(t, f.other, "push", "--quiet", "origin", git(t, f.other, "commit-tree", "HEAD^{tree}", "-p", old, "-m", "new")+":refs/heads/main")
	f.fetch()
	c := f.clone()
	commit(t, c.Dir, "a.txt", "a\n")
	v, base := f.merged(c)
	if paths, err := v.ChangedPaths(t.Context(), base); err != nil || !slices.Equal(paths, []string{"a.txt"}) {
		t.Errorf("%q, %v", paths, err)
	}
}

func TestChangedPathsSeesRenameSource(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, f.root, "config", "--global", "diff.renames", "copies")
	git(t, c.Dir, "mv", "Taskfile.yml", "Moved.yml")
	git(t, c.Dir, "commit", "--quiet", "-m", "rename")
	odd := []string{"with space.txt", "new\nline.txt", "ünï\"code\t.txt"}
	for _, name := range odd {
		commit(t, c.Dir, name, "x\n")
	}
	f.upstream("theirs.txt", "not ours\n")
	f.fetch()
	v, base := f.merged(c)
	paths, err := v.ChangedPaths(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]string{"Moved.yml", "Taskfile.yml"}, odd...)
	slices.Sort(want)
	slices.Sort(paths)
	if !slices.Equal(paths, want) {
		t.Errorf("got %q, want %q", paths, want)
	}
	if paths, err := v.ChangedPaths(t.Context(), git(t, v.Dir, "rev-parse", "HEAD")); err != nil || len(paths) != 0 {
		t.Errorf("nothing changed, got %q, %v", paths, err)
	}
	for _, name := range []string{"", "HEAD", "refs/factory/base", "--cached", base[:12]} {
		if _, err := v.ChangedPaths(t.Context(), name); err == nil {
			t.Errorf("ChangedPaths accepts %q", name)
		}
		if _, err := v.Diff(t.Context(), name); err == nil {
			t.Errorf("Diff accepts %q", name)
		}
	}
}

func TestDiff(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, f.root, "config", "--global", "color.ui", "always")
	git(t, f.root, "config", "--global", "diff.external", "false")
	t.Setenv("GIT_EXTERNAL_DIFF", "false")
	git(t, c.Dir, "mv", "Taskfile.yml", "Moved.yml")
	git(t, c.Dir, "commit", "--quiet", "-m", "rename")
	commit(t, c.Dir, "-a*.txt", "starred\n")
	commit(t, c.Dir, "-ab.txt", "plain\n")
	v, base := f.merged(c)

	all, err := v.Diff(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"deleted file mode", "+++ b/Moved.yml\n", "\n-version: 3\n", "\n+version: 3\n", "\n+starred\n", "\n+plain\n"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in:\n%s", want, all)
		}
	}
	some, err := v.Diff(t.Context(), base, "-a*.txt", "Taskfile.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(some, "+starred\n") || !strings.Contains(some, "-version: 3\n") ||
		strings.Contains(some, "plain") || strings.Contains(some, "Moved.yml") {
		t.Errorf("got:\n%s", some)
	}
}

func TestCheckoutState(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, ".gitignore", "*.cache\n")
	v, _ := f.started(c)
	check := func(dirty, tracked string) {
		t.Helper()
		if got, err := v.Dirty(t.Context()); err != nil || got != dirty {
			t.Errorf("Dirty %q, %v; want %q", got, err, dirty)
		}
		if got, err := v.After(t.Context()); err != nil || got.Changes != tracked || got.Branch != job || got.Head != git(t, v.Dir, "rev-parse", "HEAD") {
			t.Errorf("After %+v, %v; want %q", got, err, tracked)
		}
	}
	writeFile(t, filepath.Join(v.Dir, "x.cache"), "")
	check("", "")
	writeFile(t, filepath.Join(v.Dir, "out", "coverage"), "")
	check("?? out/", "")
	writeFile(t, filepath.Join(v.Dir, "Taskfile.yml"), "edited\n")
	check(" M Taskfile.yml\n?? out/", " M Taskfile.yml")
}

func TestCloneDirtyUsesTheCloneItself(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	elsewhere := t.TempDir()
	git(t, c.Dir, "config", "core.worktree", elsewhere)
	git(t, c.Dir, "config", "status.showUntrackedFiles", "no")
	writeFile(t, filepath.Join(c.Dir, "new.txt"), "x")
	if got, err := c.Dirty(t.Context()); got != "?? new.txt" || err != nil {
		t.Errorf("%q, %v", got, err)
	}
	// Nor does moving the clone on touch another directory.
	writeFile(t, filepath.Join(elsewhere, "Taskfile.yml"), "precious")
	f.upstream("a.txt", "a\n")
	f.upstream("Taskfile.yml", "changed\n")
	f.fetch()
	v, _ := f.merged(c)
	if err := c.FastForward(t.Context(), v, git(t, v.Dir, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(elsewhere, "Taskfile.yml")); got != "precious" {
		t.Errorf("Taskfile.yml elsewhere is %q", got)
	}
	if got := readFile(t, filepath.Join(c.Dir, "Taskfile.yml")); got != "changed\n" {
		t.Errorf("Taskfile.yml is %q", got)
	}
}

func TestFastForward(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "b.txt", "b\n")
	git(t, c.Dir, "config", "branch."+job+".mergeOptions", "--squash")
	writeScript(t, filepath.Join(c.Dir, ".git", "hooks", "post-merge"), "touch hook-ran\n")
	f.upstream("a.txt", "a\n")
	f.fetch()
	v, _ := f.merged(c)
	head := git(t, v.Dir, "rev-parse", "HEAD")
	if err := c.FastForward(t.Context(), v, head); err != nil {
		t.Fatal(err)
	}
	if got := git(t, c.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD is %s, want %s", got, head)
	}
	if got, err := c.Dirty(t.Context()); got != "" || err != nil {
		t.Errorf("dirty %q, %v", got, err)
	}
	// Not when it would lose something, also if that is ignored.
	f.upstream(".gitignore", "local.txt\n")
	f.fetch()
	v, _ = f.merged(c)
	if err := c.FastForward(t.Context(), v, git(t, v.Dir, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	head = git(t, c.Dir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(c.Dir, "local.txt"), "precious\n")
	writeFile(t, filepath.Join(f.other, "local.txt"), "theirs\n")
	git(t, f.other, "add", "--force", "local.txt")
	f.upstream("c.txt", "c\n")
	f.fetch()
	v, _ = f.merged(c)
	if err := c.FastForward(t.Context(), v, git(t, v.Dir, "rev-parse", "HEAD")); !errors.Is(err, ErrClone) {
		t.Errorf("err = %v", err)
	}
	if got := readFile(t, filepath.Join(c.Dir, "local.txt")); got != "precious\n" || git(t, c.Dir, "rev-parse", "HEAD") != head {
		t.Errorf("local.txt is %q", got)
	}
	commit(t, c.Dir, "b.txt", "more\n")
	ahead := git(t, c.Dir, "rev-parse", "HEAD")
	git(t, v.Dir, "commit", "--quiet", "--allow-empty", "-m", "diverged")
	if err := c.FastForward(t.Context(), v, git(t, v.Dir, "rev-parse", "HEAD")); !errors.Is(err, ErrClone) {
		t.Errorf("err = %v", err)
	}
	if got := git(t, c.Dir, "rev-parse", "HEAD"); got != ahead {
		t.Errorf("HEAD moved to %s", got)
	}
}

func TestPushedCommit(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "b.txt", "b\n")
	f.upstream("a.txt", "a\n")
	f.fetch()
	v, _ := f.merged(c)
	pushed := git(t, v.Dir, "rev-parse", "HEAD")
	// Only the named commit is pushed, whatever the refs say.
	git(t, v.Dir, "commit", "--quiet", "--allow-empty", "-m", "later")
	if err := f.owner.Push(t.Context(), v.Dir, pushed, job); err != nil {
		t.Fatal(err)
	}
	if got := git(t, f.origin, "rev-parse", job); got != pushed {
		t.Errorf("pushed %s, want %s", got, pushed)
	}
	for _, name := range []string{"HEAD", job, ""} {
		if err := f.owner.Push(t.Context(), v.Dir, name, job); err == nil {
			t.Errorf("Push accepts %q", name)
		}
		if err := v.FetchPushed(t.Context(), f.owner, name); err == nil {
			t.Errorf("FetchPushed accepts %q", name)
		}
	}

	// The clone never got that merge.
	commit(t, c.Dir, "b.txt", "more\n")
	v, _ = f.started(c)
	if err := v.FetchPushed(t.Context(), f.owner, pushed); err != nil {
		t.Fatal(err)
	}
	if conflict, err := v.Merge(t.Context(), pushed, "m"); conflict != nil || err != nil {
		t.Fatal(conflict, err)
	}
	if err := f.owner.Push(t.Context(), v.Dir, git(t, v.Dir, "rev-parse", "HEAD"), job); err != nil {
		t.Error(err)
	}
	if err := c.Refresh(t.Context(), f.owner, v, true); err != nil {
		t.Fatal(err)
	}
	if got := git(t, c.Dir, "rev-parse", "refs/factory/pushed"); got != pushed {
		t.Errorf("refs/factory/pushed is %s, want %s", got, pushed)
	}
}

func TestBadLinks(t *testing.T) {
	f := newFixture(t)
	link := func(dir, path, target string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, path)); err != nil {
			t.Fatal(err)
		}
	}
	link(f.other, "inherited", "../outside")
	git(t, f.other, "add", ".")
	f.upstream("x.txt", "x")
	f.fetch()
	c := f.clone()
	// What is spelled differently is a matter for the engine's tests.
	bad := map[string]string{
		"deep/fine":   "../x.txt",
		"round":       "deep/../deep/./fine",
		"absolute":    "/etc/hosts",
		"up":          "../clone/.git/hidden",
		"deep/up":     "../../verify",
		"chain1":      "chain2",
		"chain2":      "deep/chain3",
		"deep/chain3": "../../x",
		"loop1":       "loop2",
		"loop2":       "loop1",
		"self":        "self",
		"git":         ".git/config",
		"via":         "dirlink/../../x",
		"old":         "inherited/x",
	}
	good := map[string]string{
		"fine":       "x.txt",
		"deep/below": "lower/x",
		"dirlink":    "deep",
		"into":       "dirlink/./below",
		"dangling":   "no/such/file",
		"dots":       "..x",
	}
	for path, target := range bad {
		link(c.Dir, path, target)
	}
	for path, target := range good {
		link(c.Dir, path, target)
	}
	git(t, c.Dir, "add", ".")
	git(t, c.Dir, "commit", "--quiet", "-m", "links")
	v, base := f.merged(c)
	links, err := v.BadLinks(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range links {
		if bad[l.Path] != l.Target || l.Why == "" || !strings.Contains(l.String(), l.Path+" -> "+l.Target) {
			t.Errorf("unexpected %+v", l)
		}
		delete(bad, l.Path)
	}
	if len(bad) != 0 {
		t.Errorf("not reported: %v", bad)
	}

	// A link that was there before may be removed, or stay, but not change.
	git(t, c.Dir, "rm", "--quiet", "-r", ".")
	link(c.Dir, "inherited", "../elsewhere")
	git(t, c.Dir, "add", ".")
	git(t, c.Dir, "commit", "--quiet", "-m", "changed")
	v, base = f.merged(c)
	links, err = v.BadLinks(t.Context(), base)
	if err != nil || len(links) != 1 || links[0].Path != "inherited" {
		t.Errorf("%+v, %v", links, err)
	}
}

func TestLinkWithNUL(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	blob := filepath.Join(f.root, "blob")
	writeFile(t, blob, "..\x00/x")
	git(t, c.Dir, "update-index", "--add", "--cacheinfo", "120000,"+git(t, c.Dir, "hash-object", "-w", blob)+",a")
	if err := os.Symlink("a/clone/.git/hidden", filepath.Join(c.Dir, "result.txt")); err != nil {
		t.Fatal(err)
	}
	git(t, c.Dir, "add", "result.txt")
	git(t, c.Dir, "commit", "--quiet", "-m", "links")
	v, base := f.merged(c)
	links, err := v.BadLinks(t.Context(), base)
	if err != nil || len(links) != 2 || links[0].Path != "a" || !strings.Contains(links[0].Why, "not text") || links[1].Path != "result.txt" {
		t.Errorf("%+v, %v", links, err)
	}
}

func TestLinkThatIsNotText(t *testing.T) {
	for target, want := range map[string]string{
		"a/b": "", "a/..b/c": "", "./a": "", "\u00e9": "",
		"a\x00b": "not text", "a\xffb": "not text", "/a": "absolute", "..": "..", "a/../b": "..",
	} {
		if got := notPlain(target); (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%q: %q", target, got)
		}
	}
}

// A loop of the base branch leads nowhere, until the job breaks it.
func TestLoopThatIsBroken(t *testing.T) {
	f := newFixture(t)
	for path, target := range map[string]string{"a": "b/../../x", "b": "c", "c": "b"} {
		if err := os.Symlink(target, filepath.Join(f.other, path)); err != nil {
			t.Fatal(err)
		}
	}
	git(t, f.other, "add", ".")
	f.upstream("x.txt", "x")
	f.fetch()
	c := f.clone()
	commit(t, c.Dir, "y.txt", "y")
	v, base := f.merged(c)
	if links, err := v.BadLinks(t.Context(), base); err != nil || len(links) != 0 {
		t.Errorf("%+v, %v", links, err)
	}
	git(t, c.Dir, "rm", "--quiet", "c")
	commit(t, c.Dir, "c/x", "x")
	v, base = f.merged(c)
	links, err := v.BadLinks(t.Context(), base)
	if err != nil || len(links) != 1 || links[0].Path != "a" {
		t.Errorf("%+v, %v", links, err)
	}
}

func TestLinkThatIsNotAsCommitted(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	if err := os.Symlink("Taskfile.yml", filepath.Join(c.Dir, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, c.Dir, "add", "link")
	git(t, c.Dir, "commit", "--quiet", "-m", "link")
	for name, change := range map[string]func(path string) error{
		"other target": func(path string) error { return os.Symlink(".factory.yml", path) },
		"file":         func(path string) error { return os.WriteFile(path, []byte("Taskfile.yml"), 0o600) },
		"missing":      func(path string) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			v, base := f.merged(c)
			if err := os.Remove(filepath.Join(v.Dir, "link")); err != nil {
				t.Fatal(err)
			}
			if err := change(filepath.Join(v.Dir, "link")); err != nil {
				t.Fatal(err)
			}
			links, err := v.BadLinks(t.Context(), base)
			if err != nil || len(links) != 1 || !strings.Contains(links[0].Why, "checked out") {
				t.Errorf("%+v, %v", links, err)
			}
		})
	}
}

func TestLongLinkChain(t *testing.T) {
	links := map[string]string{}
	for i := range maxLinks + 1 {
		links[strconv.Itoa(i)] = strconv.Itoa(i + 1)
	}
	if follow("0", inTree(links)) == "" || follow("1", inTree(links)) != "" {
		t.Error("the limit is not where it should be")
	}
}

func TestCloneWithAPartElsewhere(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "a.txt", "a\n")
	v := f.checkout()
	if _, err := v.FetchBase(t.Context(), f.owner, "main"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(c.Dir, ".git")
	config := readFile(t, filepath.Join(dir, "config"))
	kept := filepath.Join(f.root, "kept")
	if err := os.CopyFS(kept, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		t.Helper()
		if err := errors.Join(os.RemoveAll(dir), os.CopyFS(dir, os.DirFS(kept))); err != nil {
			t.Fatal(err)
		}
	}
	// link replaces a part of the repository by a link to the owner's.
	link := func(t *testing.T, name string) {
		path := filepath.Join(dir, name)
		err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.RemoveAll(path),
			os.Symlink(filepath.Join(f.owner.Dir, ".git"), path))
		if err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func(t *testing.T){
		"commondir":       func(t *testing.T) { writeFile(t, filepath.Join(dir, "commondir"), f.owner.Dir+"/.git\n") },
		"alternates file": func(t *testing.T) { writeFile(t, filepath.Join(dir, "objects/info/alternates"), "/x\n") },
		"ref storage": func(t *testing.T) {
			writeFile(t, filepath.Join(dir, "config"), config+"[Extensions]\n\tRefStorage = \"files:///x\"\n")
		},
		"no config": func(t *testing.T) { os.Remove(filepath.Join(dir, "config")) },
		"no refs":   func(t *testing.T) { os.RemoveAll(filepath.Join(dir, "refs")) },
	}
	for _, name := range []string{"config", "refs", "objects", "index", "HEAD", "packed-refs", "logs", "objects/info", "objects/pack",
		"objects/info/alternates", "objects/info/commit-graphs", "objects/aa/x", "refs/factory", "refs/heads/x", "logs/HEAD", "ORIG_HEAD",
		"info", "modules/x/config", "modules/x/fsmonitor--daemon.ipc", "anything/else", "hooks", "hooks/v", "hooks/v/w", "modules/x/hooks"} {
		cases["link "+name] = func(t *testing.T) { link(t, name) }
	}
	for _, name := range []string{"config", "HEAD", "refs/heads/x", "fsmonitor--daemon.ipc", "anything/else", "hooks"} {
		cases["pipe "+name] = func(t *testing.T) {
			path := filepath.Join(dir, name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.RemoveAll(path), syscall.Mkfifo(path, 0o600)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{"HEAD", "anything/else"} {
		cases["socket "+name] = func(t *testing.T) { listen(t, filepath.Join(dir, name)) }
	}
	for _, name := range []string{"HEAD", "ORIG_HEAD", "FETCH_HEAD", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD",
		"BISECT_HEAD", "AUTO_MERGE", "MERGE_AUTOSTASH", "refs/x", "refs/factory/base", "refs/heads/" + job} {
		cases["ref "+name] = func(t *testing.T) { writeFile(t, filepath.Join(dir, name), "ref: hooks/x\n") }
	}
	for _, text := range []string{"ref:hooks/x", "ref:\t\n hooks/x", "ref: HEAD", "ref: refs", "ref: refs/", "ref: refs/../hooks/x", "ref: /refs/x",
		"ref: ./hooks/refs/x", "ref: \vrefs/x", "ref:", "ref: refs/heads/x" + strings.Repeat("\n", maxRead)} {
		cases[fmt.Sprintf("ref with %.30q", text)] = func(t *testing.T) { writeFile(t, filepath.Join(dir, "refs/heads/x"), text) }
	}
	for _, name := range []string{"logs/HEAD", "logs/refs/factory/base", "index", "packed-refs", "hooks/x", "logs/objects/x"} {
		cases["second name for "+name] = func(t *testing.T) {
			path := filepath.Join(dir, name)
			err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.RemoveAll(path), os.Link(filepath.Join(f.owner.Dir, "Taskfile.yml"), path))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	cases["ref storage in tables"] = func(t *testing.T) {
		writeFile(t, filepath.Join(dir, "config"), config+"[extensions]\n\trefstorage = reftable\n")
	}
	cases["large config"] = func(t *testing.T) {
		writeFile(t, filepath.Join(dir, "config"), config+"#"+strings.Repeat("x", maxRead))
	}
	cases["ref storage on the line of the section"] = func(t *testing.T) {
		writeFile(t, filepath.Join(dir, "config"), config+"[extensions] REFSTORAGE = \"fi\"les:///x\n")
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			defer restore()
			damage(t)
			if err := c.RemoveStaleLocks(t.Context()); !errors.Is(err, ErrClone) {
				t.Errorf("RemoveStaleLocks: %v", err)
			}
			if err := c.Refresh(t.Context(), f.owner, v, false); !errors.Is(err, ErrClone) {
				t.Errorf("Refresh: %v", err)
			}
			if _, err := c.Dirty(t.Context()); !errors.Is(err, ErrClone) {
				t.Errorf("Dirty: %v", err)
			}
			if _, err := v.FetchJob(t.Context(), c, job); !errors.Is(err, ErrClone) {
				t.Errorf("FetchJob: %v", err)
			}
		})
	}
	// Other settings, refs and hooks are fine, and so are objects that a local
	// clone, as of a submodule, shares with where it is from.
	writeFile(t, filepath.Join(dir, "config"), strings.Replace(config, "repositoryformatversion = 0", "repositoryformatversion = 1", 1)+
		"[extensions]\n\trefstorage = files\n")
	for name, text := range map[string]string{"refs/remotes/x/HEAD": "ref: refs/heads/" + job + "\n", "refs/heads/x": "ref:\t refs/heads/y",
		"COMMIT_EDITMSG": "ref: hooks/x\n", "hooks/post-merge": "ref: hooks/x\n"} {
		writeFile(t, filepath.Join(dir, name), text)
	}
	for _, name := range []string{"objects/aa/" + strings.Repeat("a", 38), "modules/x/objects/aa/x"} {
		path := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.Link(filepath.Join(f.owner.Dir, "Taskfile.yml"), path)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Refresh(t.Context(), f.owner, v, false); err != nil {
		t.Error(err)
	}
}

// listen puts a socket at path.
func listen(t *testing.T, path string) net.Listener {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.RemoveAll(path)); err != nil {
		t.Fatal(err)
	}
	// The path of a socket must be short.
	back, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Base(path))
	if err := errors.Join(err, os.Chdir(back)); err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false) // its path is relative
	t.Cleanup(func() { l.Close() })
	return l
}

// everyCommand runs all that the program does with a clone.
func everyCommand(t *testing.T, f *fixture, c *Clone) {
	t.Helper()
	if err := c.RemoveStaleLocks(t.Context()); err != nil {
		t.Errorf("RemoveStaleLocks: %v", err)
	}
	if dirty, err := c.Dirty(t.Context()); err != nil || dirty != "" {
		t.Errorf("Dirty: %q, %v", dirty, err)
	}
	v, _ := f.merged(c)
	if err := c.Refresh(t.Context(), f.owner, v, false); err != nil {
		t.Errorf("Refresh: %v", err)
	}
	if err := c.FastForward(t.Context(), v, git(t, v.Dir, "rev-parse", "HEAD")); err != nil {
		t.Errorf("FastForward: %v", err)
	}
}

// With the owner's core.fsmonitor, git puts a socket into the repository of a
// submodule that the builder initialises. The program's commands do not use it.
func TestCloneWithMonitorOfSubmodule(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, c.Dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", f.origin, "sub")
	git(t, c.Dir, "commit", "--quiet", "-m", "submodule")
	f.upstream("b.txt", "b\n")
	f.fetch()
	for _, name := range []string{".git", ".git/modules/sub"} {
		dir := filepath.Join(c.Dir, name)
		git(t, c.Dir, "config", "--file", filepath.Join(dir, "config"), "core.fsmonitor", "true")
		l := listen(t, filepath.Join(dir, "fsmonitor--daemon.ipc"))
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				conn.Close()
				t.Errorf("git asked the monitor in %s", name)
			}
		}()
	}
	everyCommand(t, f, c)
}
