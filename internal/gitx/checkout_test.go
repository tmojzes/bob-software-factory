package gitx

import (
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	conflicts, err := v.Merge(f.t.Context(), base, "Merge branch 'main'")
	if conflicts != nil || err != nil {
		f.t.Fatal(conflicts, err)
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
	if conflicts, err := v.Merge(t.Context(), base, "again"); conflicts != nil || err != nil || git(t, v.Dir, "rev-parse", "HEAD") != head {
		t.Error(conflicts, err)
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
	conflicts, err := v.Merge(t.Context(), base, "m")
	if !slices.Equal(conflicts, []string{"a.txt", "odd name"}) || err != nil {
		t.Errorf("conflicts %q, %v", conflicts, err)
	}
	// The builder gets the base to merge.
	if err := c.Refresh(t.Context(), f.owner, v, false); err != nil {
		t.Fatal(err)
	}
	if got := git(t, c.Dir, "rev-parse", "refs/factory/base"); got != base {
		t.Errorf("the clone's base is %s, want %s", got, base)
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
	conflicts, err := v.Merge(t.Context(), base, "m")
	if conflicts != nil || err == nil || errors.Is(err, ErrClone) {
		t.Errorf("conflicts %q, %v", conflicts, err)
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
	writeScript(t, filepath.Join(c.Dir, ".git", "monitor"), "sleep 60\n")
	git(t, c.Dir, "config", "core.fsmonitor", filepath.Join(c.Dir, ".git", "monitor"))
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
		if got, err := v.TrackedChanges(t.Context()); err != nil || got != tracked {
			t.Errorf("TrackedChanges %q, %v; want %q", got, err, tracked)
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
	// Not when it would lose something.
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
	if conflicts, err := v.Merge(t.Context(), pushed, "m"); conflicts != nil || err != nil {
		t.Fatal(conflicts, err)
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
	bad := map[string]string{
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
		"folded":      "INHERITED/x",
	}
	good := map[string]string{
		"fine":      "x.txt",
		"deep/fine": "../x.txt",
		"dirlink":   "deep",
		"into":      "dirlink/fine",
		"dangling":  "no/such/file",
		"round":     "deep/../deep/./fine",
		"dots":      "..x",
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

func TestLongLinkChain(t *testing.T) {
	links := map[string]string{}
	for i := range maxLinks + 1 {
		links[strconv.Itoa(i)] = strconv.Itoa(i + 1)
	}
	if leadsOutside(links, "0") == "" || leadsOutside(links, "1") != "" {
		t.Error("the limit is not where it should be")
	}
}
