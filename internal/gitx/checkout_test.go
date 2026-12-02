package gitx

import (
	"encoding/hex"
	"errors"
	"maps"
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
	git(t, c.Dir, "fetch", "--quiet", v.Dir, "+refs/factory/base:refs/factory/base")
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

// Nothing in a clone can make git wait for longer than it may.
func TestCloneThatMakesGitHang(t *testing.T) {
	old := gitTimeout
	t.Cleanup(func() { gitTimeout = old })
	for pipe, inRepository := range map[string]bool{
		".git/config": true, ".git/objects/info/alternates": true, ".git/packed-refs": true,
		".gitignore": false, "sub/.git/HEAD": false,
	} {
		t.Run(pipe, func(t *testing.T) {
			gitTimeout = old
			f := newFixture(t)
			c := f.clone()
			commit(t, c.Dir, "a.txt", "a\n")
			v := f.checkout()
			work, err := v.FetchJob(t.Context(), c, job)
			if err != nil {
				t.Fatal(err)
			}
			git(t, c.Dir, "init", "--quiet", "sub")
			path := filepath.Join(c.Dir, pipe)
			if err := errors.Join(os.RemoveAll(path), syscall.Mkfifo(path, 0o600)); err != nil {
				t.Fatal(err)
			}
			gitTimeout = 3 * time.Second
			hung := func(err error) bool { return errors.Is(err, ErrClone) && errors.Is(err, proc.ErrTimeout) }
			if _, err := v.FetchJob(t.Context(), c, job); hung(err) != inRepository {
				t.Errorf("FetchJob: %v", err)
			}
			if _, err := v.Uncommitted(t.Context(), c, work); hung(err) == inRepository {
				t.Errorf("Uncommitted: %v", err)
			}
		})
	}
}

func TestDiskFullIsNotTheClonesFault(t *testing.T) {
	for stderr, want := range map[string]bool{
		"fatal: bad config line 1":                                   true,
		"error: unable to write file x: No space left on device":     false,
		"fatal: cannot create directory at 'x': Disk quota exceeded": false,
	} {
		err := repo{fault: ErrClone}.failure(proc.Result{ExitCode: 128, Stderr: stderr}, "fetch")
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
	if err := f.owner.Push(t.Context(), v.Dir, pushed, job, ""); err != nil {
		t.Fatal(err)
	}
	if got := git(t, f.origin, "rev-parse", job); got != pushed {
		t.Errorf("pushed %s, want %s", got, pushed)
	}
	for _, name := range []string{"HEAD", job, ""} {
		if err := f.owner.Push(t.Context(), v.Dir, name, job, ""); err == nil {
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
	if err := f.owner.Push(t.Context(), v.Dir, git(t, v.Dir, "rev-parse", "HEAD"), job, ""); err != nil {
		t.Error(err)
	}
	git(t, c.Dir, "fetch", "--quiet", v.Dir, "+refs/factory/pushed:refs/factory/pushed")
	if got := git(t, c.Dir, "rev-parse", "refs/factory/pushed"); got != pushed {
		t.Errorf("refs/factory/pushed is %s, want %s", got, pushed)
	}
}

// FetchFrom takes a commit and nothing else, whatever has become of the rest.
func TestFetchFrom(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, "a.txt", "a\n")
	old, _ := f.merged(c)
	want, err := old.Head(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	git(t, old.Dir, "checkout", "--quiet", "--orphan", "elsewhere")
	git(t, old.Dir, "branch", "-D", job)
	writeFile(t, filepath.Join(old.Dir, ".git", "info", "exclude"), "*\n")
	writeFile(t, filepath.Join(old.Dir, "a.txt"), "changed\n")

	v, err := f.owner.NewCheckout(t.Context(), filepath.Join(f.root, "again"))
	if err != nil {
		t.Fatal(err)
	}
	if err := v.FetchFrom(t.Context(), old, want); err != nil {
		t.Fatal(err)
	}
	if err := v.Start(t.Context(), job, want); err != nil {
		t.Fatal(err)
	}
	wantClean(t, v)
	if got := readFile(t, filepath.Join(v.Dir, "a.txt")); got != "a\n" {
		t.Errorf("a.txt = %q", got)
	}
	if err := v.FetchFrom(t.Context(), old, strings.Repeat("1", len(want))); !errors.Is(err, ErrCheckout) {
		t.Errorf("err = %v", err)
	}
	if err := v.FetchFrom(t.Context(), &Checkout{Dir: t.TempDir()}, strings.Repeat("1", len(want))); !errors.Is(err, ErrCheckout) {
		t.Errorf("err = %v", err)
	}
	if err := v.FetchFrom(t.Context(), old, "HEAD"); err == nil || errors.Is(err, ErrCheckout) {
		t.Errorf("err = %v", err)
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

// uncommitted asks the checkout about the clone, whose files and repository
// must stay as they are.
func (f *fixture) uncommitted(v *Checkout, c *Clone) []string {
	f.t.Helper()
	work, err := v.FetchJob(f.t.Context(), c, job)
	if err != nil {
		f.t.Fatal(err)
	}
	before := snapshot(f.t, c.Dir)
	list, err := v.Uncommitted(f.t.Context(), c, work)
	if err != nil {
		f.t.Fatal(err)
	}
	if after := snapshot(f.t, c.Dir); !maps.Equal(before, after) {
		f.t.Errorf("the clone was\n%q\nand is\n%q", before, after)
	}
	if _, err := os.Lstat(v.Dir + indexSuffix); !errors.Is(err, os.ErrNotExist) {
		f.t.Errorf("the index is still there: %v", err)
	}
	return list
}

func TestUncommitted(t *testing.T) {
	const script = `
		echo a > a.txt; echo b > b.txt; mkdir d; echo c > d/c.txt; echo '*.log' > .gitignore; echo e > e.txt; ln -s a.txt link
		git add . && git commit --quiet -m work && `
	for name, c := range map[string]struct {
		sh   string
		want []string
	}{
		"clean":                {"true", nil},
		"ignored":              {"touch x.log && mkdir -p logs/deep && touch logs/deep/y.log", nil},
		"empty directory":      {"mkdir -p x/y", nil},
		"touched":              {"touch -t 202001010000 a.txt", nil},
		"stashed":              {"echo x > a.txt && git stash --quiet", nil},
		"packed":               {"git gc --quiet && git pack-refs --all", nil},
		"changed":              {"echo x >> a.txt && chmod +x b.txt && rm e.txt && rm link && ln -s b.txt link", []string{" D e.txt", " M a.txt", " M b.txt", " M link"}},
		"staged":               {"echo x >> a.txt && touch new && git add .", []string{" M a.txt", "?? new"}},
		"other type":           {"rm a.txt && ln -s b.txt a.txt", []string{" T a.txt"}},
		"untracked":            {"mkdir -p n/deep && touch n/deep/x 'odd name' ünï $'tab\tx'", []string{`?? "tab\tx"`, "?? n/", "?? odd name", "?? ünï"}},
		"assume-unchanged":     {"git update-index --assume-unchanged a.txt && echo x > a.txt", []string{" M a.txt"}},
		"skip-worktree":        {"git update-index --skip-worktree a.txt && echo x > a.txt", []string{" M a.txt"}},
		"info/exclude":         {"mkdir -p .git/info && echo hidden > .git/info/exclude && touch hidden", []string{"?? hidden"}},
		"info/attributes":      {"mkdir -p .git/info && echo 'a.txt filter=f' > .git/info/attributes && git config filter.f.clean 'touch ran; echo a' && echo x > a.txt", []string{" M a.txt"}},
		"same size and time":   {"git config core.checkStat minimal && git config core.trustctime false && touch -t 202001010000 a.txt && git update-index --refresh && echo x > a.txt && touch -t 202001010000 a.txt", []string{" M a.txt"}},
		"fileMode":             {"git config core.fileMode false && chmod +x a.txt", []string{" M a.txt"}},
		"core.worktree":        {"git config core.worktree /nonexistent && echo x > a.txt", []string{" M a.txt"}},
		"broken index":         {"echo x > .git/index", nil},
		"settings":             {"git config status.showUntrackedFiles no && git config core.excludesFile '*' && touch x", []string{"?? x"}},
		"hooks":                {"mkdir -p .git/hooks && printf '#!/bin/sh\ntouch ran\n' > .git/hooks/post-index-change && chmod +x .git/hooks/post-index-change", nil},
		"fsmonitor":            {"printf '#!/bin/sh\ntouch ran\n' > .git/m && chmod +x .git/m && git config core.fsmonitor .git/m", nil},
		"sparse":               {"git sparse-checkout set --quiet d 2>/dev/null || git sparse-checkout set d", nil},
		"sparse without cone":  {"git sparse-checkout set --no-cone /d/", nil},
		"sparse, changed":      {"git sparse-checkout set d && echo x > d/c.txt && touch new", []string{" M d/c.txt", "?? new"}},
		"embedded":             {"git init --quiet sub && touch sub/x", []string{"?? sub/"}},
		"embedded, committed":  {"git init --quiet sub && cd sub && git commit --quiet --allow-empty -m s && cd .. && git add sub 2>/dev/null && git commit --quiet -m sub && touch sub/x", nil},
		"embedded, moved on":   {"git init --quiet sub && cd sub && git commit --quiet --allow-empty -m s && cd .. && git add sub 2>/dev/null && git commit --quiet -m sub && cd sub && git commit --quiet --allow-empty -m s", nil},
		"embedded, gone":       {"git init --quiet sub && cd sub && git commit --quiet --allow-empty -m s && cd .. && git add sub 2>/dev/null && git commit --quiet -m sub && rm -rf sub", nil},
		"embedded, no .git":    {"git init --quiet sub && cd sub && git commit --quiet --allow-empty -m s && cd .. && git add sub 2>/dev/null && git commit --quiet -m sub && rm -rf sub/.git", nil},
		"worktree elsewhere":   {"git worktree add --quiet ../kept", nil},
		"worktree in the repo": {"git worktree add --quiet kept", []string{"?? kept/"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			clone := f.clone()
			cmd := exec.Command("bash", "-c", script+c.sh)
			cmd.Dir = clone.Dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			// All but reading the clone's commits is in this one process each.
			trace := filepath.Join(f.root, "trace")
			v := f.checkout()
			if _, err := v.FetchJob(t.Context(), clone, job); err != nil {
				t.Fatal(err)
			}
			got := f.uncommitted(v, clone)
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
			t.Setenv("GIT_TRACE", trace)
			if _, err := v.Uncommitted(t.Context(), clone, git(t, v.Dir, "rev-parse", "refs/factory/job")); err != nil {
				t.Error(err)
			}
			if text := readFile(t, trace); !strings.Contains(text, "ls-files") || strings.Contains(text, "run_command") {
				t.Errorf("git ran\n%s", text)
			}
			if _, err := os.Lstat(filepath.Join(clone.Dir, "ran")); err == nil {
				t.Error("a command of the clone ran")
			}
		})
	}
}

// A submodule that the builder adds, and whose files may be missing.
func TestUncommittedSubmodule(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	git(t, c.Dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", f.origin, "sub")
	git(t, c.Dir, "commit", "--quiet", "-m", "submodule")
	v := f.checkout()
	if got := f.uncommitted(v, c); got != nil {
		t.Errorf("%q", got)
	}
	git(t, c.Dir, "submodule", "--quiet", "deinit", "--force", "sub")
	if got := f.uncommitted(v, c); got != nil {
		t.Errorf("%q", got)
	}
	if err := os.Remove(filepath.Join(c.Dir, "sub")); err != nil {
		t.Fatal(err)
	}
	if got := f.uncommitted(v, c); got != nil {
		t.Errorf("%q", got)
	}
}

// What a killed attempt left is in nobody's way.
func TestUncommittedAfterCrash(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	v := f.checkout()
	writeFile(t, filepath.Join(v.Dir+indexSuffix, "index.lock"), "")
	if got := f.uncommitted(v, c); got != nil {
		t.Errorf("%q", got)
	}
	if _, err := v.Uncommitted(t.Context(), c, "HEAD"); err == nil {
		t.Error("a name that is not a hash is accepted")
	}
	if err := os.RemoveAll(c.Dir); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Uncommitted(t.Context(), c, strings.Repeat("0", 40)); !errors.Is(err, ErrClone) {
		t.Errorf("err = %v", err)
	}
}

// A job's .gitattributes cannot hide its diff from the reviewers and the PR.
func TestDiffShowsWhatAttributesHide(t *testing.T) {
	f := newFixture(t)
	c := f.clone()
	commit(t, c.Dir, ".gitattributes", "*.go -diff\n")
	commit(t, c.Dir, "main.go", "package main\n")
	v, base := f.merged(c)
	for _, paths := range [][]string{nil, {"main.go"}} {
		diff, err := v.Diff(t.Context(), base, paths...)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(diff, "\n+package main\n") || strings.Contains(diff, "Binary") {
			t.Errorf("got:\n%s", diff)
		}
	}
}
